package controlplane

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
)

var (
	ErrNoOnlineNodes = errors.New("no online nodes available")
	ErrNodeOffline   = errors.New("node is offline")
)

type OnlineNodeInfo struct {
	ID           string
	Name         string
	Tags         []string
	Capabilities protocol.NodeCapabilities
}

type nodeConn struct {
	id   string
	name string
	tags []string
	ymx  *yamux.Session
	rpc  *protocol.RPCConn
	caps protocol.NodeCapabilities
}

// NodeHub manages outbound WebSocket + yamux tunnels from litchi-node daemons.
type NodeHub struct {
	store            *store.Store
	broker           *Broker
	nodeToken        string
	allowUnauthNodes bool

	onStateNotify   func(sess *store.Session, state protocol.SessionState, reason string)
	onLLMProxyConn  func(ctx context.Context, hdr protocol.StreamHeader, conn net.Conn)

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu     sync.RWMutex
	closed bool
	nodes  map[string]*nodeConn
	active map[*yamux.Session]struct{}
	wg     sync.WaitGroup
}

func NewNodeHub(st *store.Store, broker *Broker, nodeToken string) *NodeHub {
	ctx, cancel := context.WithCancel(context.Background())
	return &NodeHub{
		store:      st,
		broker:     broker,
		nodeToken:  nodeToken,
		baseCtx:    ctx,
		baseCancel: cancel,
		nodes:      make(map[string]*nodeConn),
		active:     make(map[*yamux.Session]struct{}),
	}
}

// SetAllowUnauthNodes permits unauthenticated node tunnel connections when no
// global NodeToken is configured. Disabled by default so nodes must present
// either the global NodeToken or an enrolled per-node credential.
func (h *NodeHub) SetAllowUnauthNodes(allow bool) {
	h.mu.Lock()
	h.allowUnauthNodes = allow
	h.mu.Unlock()
}

// Close closes all active node tunnels cleanly and waits for handlers to finish.
func (h *NodeHub) Close() {
	h.baseCancel()

	h.mu.Lock()
	h.closed = true
	sessions := make([]*yamux.Session, 0, len(h.active))
	for y := range h.active {
		sessions = append(sessions, y)
	}
	h.mu.Unlock()

	for _, y := range sessions {
		_ = y.Close()
	}

	h.wg.Wait()
}

// HandleNodeWS accepts outbound WebSocket connections from litchi-node at GET /ws/node.
func (h *NodeHub) HandleNodeWS(w http.ResponseWriter, r *http.Request) {
	authedNodeID, ok := h.authorizeNode(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid node token")
		return
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	h.wg.Add(1)
	h.mu.Unlock()
	defer h.wg.Done()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}

	connCtx, cancel := context.WithCancel(h.baseCtx)
	defer cancel()

	netConn := websocket.NetConn(connCtx, ws, websocket.MessageBinary)
	ymx, err := yamux.Server(netConn, protocol.YamuxConfig())
	if err != nil {
		_ = netConn.Close()
		return
	}

	h.mu.Lock()
	h.active[ymx] = struct{}{}
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.active, ymx)
		h.mu.Unlock()
		_ = ymx.Close()
		_ = netConn.Close()
	}()

	// Accept the Node's primary StreamRPC stream.
	rpcStream, err := ymx.AcceptStream()
	if err != nil {
		return
	}
	hdr, err := protocol.ReadStreamHeader(rpcStream)
	if err != nil || hdr.Kind != protocol.StreamRPC {
		_ = rpcStream.Close()
		return
	}

	rpc := protocol.NewRPCConn(rpcStream)
	defer rpc.Close()

	nc := &nodeConn{
		ymx: ymx,
		rpc: rpc,
	}

	var (
		boundMu     sync.Mutex
		boundNodeID string
	)
	getBoundNodeID := func() string {
		boundMu.Lock()
		defer boundMu.Unlock()
		return boundNodeID
	}

	rpc.Handle("server.node.register", func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.NodeRegisterParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid register params: %v", err)}
		}
		nodeID := strings.TrimSpace(p.NodeID)
		if authedNodeID != "" {
			if nodeID != "" && nodeID != authedNodeID {
				return nil, &protocol.RPCError{Code: -32001, Message: "node_id does not match authenticated node credential"}
			}
			nodeID = authedNodeID
		}
		if nodeID == "" {
			if strings.TrimSpace(p.Name) != "" {
				nodeID = strings.TrimSpace(p.Name)
			} else {
				nodeID = uuid.NewString()
			}
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = nodeID
		}
		tags := p.Tags
		if tags == nil {
			tags = []string{}
		}

		if err := h.store.UpsertNode(ctx, store.Node{
			ID:           nodeID,
			Name:         name,
			Tags:         tags,
			Status:       "online",
			Capabilities: p.Capabilities,
		}); err != nil {
			return nil, fmt.Errorf("upsert node: %w", err)
		}

		boundMu.Lock()
		prevID := boundNodeID
		boundNodeID = nodeID
		boundMu.Unlock()

		var replaced *nodeConn
		h.mu.Lock()
		if prevID != "" && prevID != nodeID {
			if existing, ok := h.nodes[prevID]; ok && existing == nc {
				delete(h.nodes, prevID)
			}
		}
		if existing, ok := h.nodes[nodeID]; ok && existing != nc {
			replaced = existing
		}
		nc.id = nodeID
		nc.name = name
		nc.tags = append([]string(nil), tags...)
		nc.caps = p.Capabilities
		h.nodes[nodeID] = nc
		h.mu.Unlock()

		if replaced != nil {
			_ = replaced.ymx.Close()
		}

		log.Printf("[controlplane] node registered: id=%s name=%s driver=%s", nodeID, name, p.Capabilities.Driver)
		return protocol.NodeRegisterResult{
			Accepted: true,
			NodeID:   nodeID,
		}, nil
	})

	rpc.Handle("server.node.heartbeat", func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.NodeHeartbeatParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid heartbeat params: %v", err)}
		}
		nodeID := strings.TrimSpace(p.NodeID)
		if bound := getBoundNodeID(); bound != "" {
			if nodeID != "" && nodeID != bound {
				return nil, &protocol.RPCError{Code: -32001, Message: "heartbeat node_id mismatch"}
			}
			nodeID = bound
		} else if authedNodeID != "" {
			if nodeID != "" && nodeID != authedNodeID {
				return nil, &protocol.RPCError{Code: -32001, Message: "heartbeat node_id mismatch"}
			}
			nodeID = authedNodeID
		}
		if nodeID == "" {
			return nil, &protocol.RPCError{Code: -32000, Message: "node not registered"}
		}

		if err := h.store.UpdateNodeHeartbeat(ctx, nodeID, p.Capabilities); err != nil {
			return nil, fmt.Errorf("update heartbeat: %w", err)
		}

		h.mu.Lock()
		if cur, ok := h.nodes[nodeID]; ok && cur == nc {
			cur.caps = p.Capabilities
		}
		h.mu.Unlock()

		return map[string]bool{"ok": true}, nil
	})

	rpc.Handle("server.session.state", h.handleSessionStateRPC)
	rpc.Handle("server.session.event", h.handleSessionEventRPC)
	rpc.Handle("server.session.artifact", h.handleSessionArtifactRPC)
	rpc.Handle("server.session.preview", h.handleSessionPreviewRPC)

	// Accept additional node-initiated streams (e.g. StreamLLMProxy) concurrently with RPC.
	go h.acceptNodeStreams(connCtx, ymx)

	// Block serving RPC messages until node disconnects or server closes.
	_ = rpc.Serve()

	// Clean up node registration and mark offline if this connection is still active.
	if nodeID := getBoundNodeID(); nodeID != "" {
		wasActive := false
		h.mu.Lock()
		if cur, ok := h.nodes[nodeID]; ok && cur == nc {
			delete(h.nodes, nodeID)
			wasActive = true
		}
		h.mu.Unlock()

		if wasActive {
			offCtx, offCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := h.store.MarkNodeOffline(offCtx, nodeID); err != nil {
				log.Printf("[controlplane] failed to mark node %s offline: %v", nodeID, err)
			}
			offCancel()
			log.Printf("[controlplane] node disconnected: id=%s", nodeID)
		}
	}
}

func (h *NodeHub) handleSessionStateRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.SessionStateNotification
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid session state params: %v", err)}
	}
	if p.SessionID == "" {
		return nil, &protocol.RPCError{Code: -32602, Message: "session_id is required"}
	}

	cur, err := h.store.GetSession(ctx, p.SessionID)
	if err != nil {
		return nil, fmt.Errorf("get session %s: %w", p.SessionID, err)
	}

	nextState := p.State
	if nextState == "" {
		nextState = cur.State
	}
	pendingID := p.PendingHumanRequestID
	if nextState == protocol.StateNeedsHuman && pendingID == "" {
		pendingID = cur.PendingHumanRequestID
	}

	if p.TakeoverActive != nil {
		if err := h.store.UpdateSessionTakeover(ctx, p.SessionID, *p.TakeoverActive); err != nil {
			return nil, fmt.Errorf("update session takeover: %w", err)
		}
	}

	if err := h.store.UpdateSessionState(ctx, p.SessionID, nextState, pendingID, p.InstanceName); err != nil {
		return nil, fmt.Errorf("update session state: %w", err)
	}

	if p.State != "" {
		payload, _ := json.Marshal(struct {
			State                 protocol.SessionState `json:"state"`
			Reason                string                `json:"reason,omitempty"`
			PendingHumanRequestID string                `json:"pending_human_request_id,omitempty"`
			InstanceName          string                `json:"instance_name,omitempty"`
		}{
			State:                 nextState,
			Reason:                p.Reason,
			PendingHumanRequestID: pendingID,
			InstanceName:          p.InstanceName,
		})
		ev, err := h.store.AppendEvent(ctx, p.SessionID, protocol.EventStateChange, payload)
		if err != nil {
			return nil, fmt.Errorf("append state_change event: %w", err)
		}
		h.broker.PublishEvent(p.SessionID, ev)
	}

	if updated, err := h.store.GetSession(ctx, p.SessionID); err == nil {
		h.broker.PublishSession(updated)
		if h.onStateNotify != nil && p.State != "" && p.State != cur.State {
			h.onStateNotify(updated, nextState, p.Reason)
		}
	}

	return map[string]bool{"ok": true}, nil
}

func (h *NodeHub) acceptNodeStreams(ctx context.Context, ymx *yamux.Session) {
	for {
		stream, err := ymx.AcceptStream()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			hdr, rErr := protocol.ReadStreamHeader(conn)
			if rErr != nil {
				_ = conn.Close()
				return
			}
			switch hdr.Kind {
			case protocol.StreamLLMProxy:
				if h.onLLMProxyConn != nil {
					h.onLLMProxyConn(ctx, hdr, conn)
					return
				}
			}
			_ = conn.Close()
		}(stream)
	}
}

func (h *NodeHub) handleSessionEventRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.SessionEventNotification
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid session event params: %v", err)}
	}
	if p.SessionID == "" || p.Type == "" {
		return nil, &protocol.RPCError{Code: -32602, Message: "session_id and type are required"}
	}
	payload := p.Payload
	if len(payload) == 0 || !json.Valid(payload) {
		payload = json.RawMessage("{}")
	}

	ev, err := h.store.AppendEvent(ctx, p.SessionID, p.Type, payload)
	if err != nil {
		return nil, fmt.Errorf("append event: %w", err)
	}
	h.broker.PublishEvent(p.SessionID, ev)

	return map[string]any{"ok": true, "seq": ev.Seq}, nil
}

func (h *NodeHub) handleSessionArtifactRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.ArtifactUploadParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid artifact params: %v", err)}
	}
	if p.SessionID == "" {
		return nil, &protocol.RPCError{Code: -32602, Message: "session_id is required"}
	}

	data, err := decodeBase64Flexible(p.DataB64)
	if err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid data_b64: %v", err)}
	}

	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "artifact"
	}
	kind := strings.TrimSpace(p.Kind)
	if kind == "" {
		kind = "report"
	}
	mimeType := strings.TrimSpace(p.MimeType)
	if mimeType == "" {
		if len(data) > 0 {
			mimeType = http.DetectContentType(data)
		} else {
			mimeType = "application/octet-stream"
		}
	}

	saved, err := h.store.SaveArtifact(ctx, store.Artifact{
		ID:        uuid.NewString(),
		SessionID: p.SessionID,
		Name:      name,
		Kind:      kind,
		MimeType:  mimeType,
	}, data)
	if err != nil {
		return nil, fmt.Errorf("save artifact: %w", err)
	}

	evPayload, _ := json.Marshal(struct {
		ID         string `json:"id"`
		ArtifactID string `json:"artifact_id"`
		Name       string `json:"name"`
		Kind       string `json:"kind"`
		MimeType   string `json:"mime_type"`
		URL        string `json:"url"`
		SizeBytes  int64  `json:"size_bytes"`
	}{
		ID:         saved.ID,
		ArtifactID: saved.ID,
		Name:       saved.Name,
		Kind:       saved.Kind,
		MimeType:   saved.MimeType,
		URL:        saved.URL,
		SizeBytes:  saved.SizeBytes,
	})
	ev, err := h.store.AppendEvent(ctx, p.SessionID, protocol.EventArtifact, evPayload)
	if err != nil {
		return nil, fmt.Errorf("append artifact event: %w", err)
	}

	h.broker.PublishArtifact(p.SessionID, saved)
	h.broker.PublishEvent(p.SessionID, ev)

	return protocol.ArtifactUploadResult{
		ArtifactID: saved.ID,
		URL:        saved.URL,
	}, nil
}

func (h *NodeHub) handleSessionPreviewRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.PreviewRegisterParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid preview params: %v", err)}
	}
	if p.SessionID == "" || p.Port <= 0 || p.Port > 65535 {
		return nil, &protocol.RPCError{Code: -32602, Message: "valid session_id and port (1-65535) are required"}
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = fmt.Sprintf("port-%d", p.Port)
	}

	saved, err := h.store.UpsertPreview(ctx, store.Preview{
		ID:        uuid.NewString(),
		SessionID: p.SessionID,
		Name:      name,
		VMPort:    p.Port,
	})
	if err != nil {
		return nil, fmt.Errorf("upsert preview: %w", err)
	}

	evPayload, _ := json.Marshal(struct {
		ID        string `json:"id"`
		PreviewID string `json:"preview_id"`
		Name      string `json:"name"`
		VMPort    int    `json:"vm_port"`
		Port      int    `json:"port"`
		Path      string `json:"path"`
	}{
		ID:        saved.ID,
		PreviewID: saved.ID,
		Name:      saved.Name,
		VMPort:    saved.VMPort,
		Port:      saved.VMPort,
		Path:      saved.Path,
	})
	ev, err := h.store.AppendEvent(ctx, p.SessionID, protocol.EventPreviewRegistered, evPayload)
	if err != nil {
		return nil, fmt.Errorf("append preview_registered event: %w", err)
	}

	h.broker.PublishPreview(p.SessionID, saved)
	h.broker.PublishEvent(p.SessionID, ev)

	return protocol.PreviewRegisterResult{
		PreviewID: saved.ID,
		Path:      saved.Path,
	}, nil
}

// OpenNodeStream opens a new multiplexed yamux stream to nodeID and writes hdr.
func (h *NodeHub) OpenNodeStream(nodeID string, hdr protocol.StreamHeader) (net.Conn, error) {
	nc, ok := h.getNode(nodeID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNodeOffline, nodeID)
	}
	stream, err := nc.ymx.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("open stream to node %s: %w", nodeID, err)
	}
	if err := protocol.WriteStreamHeader(stream, hdr); err != nil {
		_ = stream.Close()
		return nil, fmt.Errorf("write stream header: %w", err)
	}
	return stream, nil
}

// CallNode invokes a JSON-RPC method on a connected node.
func (h *NodeHub) CallNode(ctx context.Context, nodeID, method string, params, out any) error {
	nc, ok := h.getNode(nodeID)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNodeOffline, nodeID)
	}
	return nc.rpc.Call(ctx, method, params, out)
}

// PickNode returns preferredNodeID if it is online, or the first online node
// (sorted by ID for deterministic selection) when preferredNodeID is empty.
func (h *NodeHub) PickNode(preferredNodeID string) (string, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if preferredNodeID != "" {
		if _, ok := h.nodes[preferredNodeID]; ok {
			return preferredNodeID, nil
		}
		return "", fmt.Errorf("%w: %s", ErrNodeOffline, preferredNodeID)
	}

	if len(h.nodes) == 0 {
		return "", ErrNoOnlineNodes
	}
	ids := make([]string, 0, len(h.nodes))
	for id := range h.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids[0], nil
}

// OnlineNodes returns a snapshot of all currently connected nodes and their metadata.
func (h *NodeHub) OnlineNodes() []OnlineNodeInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()

	out := make([]OnlineNodeInfo, 0, len(h.nodes))
	for _, nc := range h.nodes {
		out = append(out, OnlineNodeInfo{
			ID:           nc.id,
			Name:         nc.name,
			Tags:         append([]string(nil), nc.tags...),
			Capabilities: nc.caps,
		})
	}
	return out
}

// IsNodeOnline reports whether nodeID currently has an active tunnel.
func (h *NodeHub) IsNodeOnline(nodeID string) bool {
	_, ok := h.getNode(nodeID)
	return ok
}

// DisconnectNode forcibly closes an active node's yamux session and removes it
// from the hub (e.g., on node revocation or deletion).
func (h *NodeHub) DisconnectNode(nodeID string) {
	h.mu.Lock()
	nc, ok := h.nodes[nodeID]
	if ok {
		delete(h.nodes, nodeID)
	}
	h.mu.Unlock()
	if ok && nc != nil {
		if nc.rpc != nil {
			_ = nc.rpc.Close()
		}
		if nc.ymx != nil {
			_ = nc.ymx.Close()
		}
	}
}

// SelfUpdateNode invokes node.self_update on a connected node.
func (h *NodeHub) SelfUpdateNode(ctx context.Context, nodeID, targetVersion string) (*protocol.NodeActionResponse, error) {
	var res protocol.NodeActionResponse
	if err := h.CallNode(ctx, nodeID, "node.self_update", protocol.NodeSelfUpdateParams{
		Version: strings.TrimSpace(targetVersion),
	}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// UpdateNodeBaseImage invokes node.update_base_image on a connected node.
func (h *NodeHub) UpdateNodeBaseImage(ctx context.Context, nodeID string, rebuildLocally bool, targetVersion string) (*protocol.NodeActionResponse, error) {
	var res protocol.NodeActionResponse
	if err := h.CallNode(ctx, nodeID, "node.update_base_image", protocol.NodeUpdateBaseImageParams{
		RebuildLocally: rebuildLocally,
		Version:        strings.TrimSpace(targetVersion),
	}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (h *NodeHub) getNode(nodeID string) (*nodeConn, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	nc, ok := h.nodes[nodeID]
	return nc, ok
}

func (h *NodeHub) authorizeNode(r *http.Request) (string, bool) {
	tok, hasBearer := parseBearerToken(r.Header.Get("Authorization"))
	if hasBearer {
		if h.nodeToken != "" && constantTimeEqual(tok, h.nodeToken) {
			return "", true
		}
		if h.store != nil {
			nodeID, ok, err := h.store.ValidateNodeCredential(r.Context(), sha256Hex(tok))
			if err == nil && ok {
				return nodeID, true
			}
		}
		return "", false
	}

	h.mu.RLock()
	allowUnauth := h.allowUnauthNodes
	h.mu.RUnlock()
	if h.nodeToken == "" && allowUnauth {
		return "", true
	}
	return "", false
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func parseBearerToken(header string) (string, bool) {
	if header == "" {
		return "", false
	}
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func decodeBase64Flexible(s string) ([]byte, error) {
	cleaned := strings.TrimSpace(s)
	if cleaned == "" {
		return []byte{}, nil
	}
	if b, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(cleaned)
}
