package hub

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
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
	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

var (
	ErrNoOnlineNodes = errors.New("no online nodes available")
	ErrNodeOffline   = errors.New("node is offline")
)

// OnlineNodeInfo describes a currently connected node tunnel and its advertised capabilities.
type OnlineNodeInfo struct {
	ID           string
	Name         string
	Tags         []string
	Capabilities protocol.NodeCapabilities
}

// NodeStreamHandler handles an incoming node-initiated yamux stream of a custom StreamKind
// (used by Layer 2 plugins such as the LLM Proxy stream).
type NodeStreamHandler func(ctx context.Context, nodeID string, hdr protocol.StreamHeader, conn net.Conn)

type nodeConn struct {
	id   string
	name string
	tags []string
	ymx  *yamux.Session
	rpc  *protocol.RPCConn
	caps protocol.NodeCapabilities
}

// NodeHub manages outbound WebSocket + yamux tunnels from litchi-node daemons
// and provides IoC registration hooks for Layer 2 RPC methods and stream kinds.
type NodeHub struct {
	store            *store.Store
	broker           *EnvBroker
	nodeToken        string
	allowUnauthNodes bool

	enrichEnv        func(ctx context.Context, env *store.Environment) *EnvironmentResponse
	enrichPreview    func(env *store.Environment, prev store.EnvironmentPreview) PreviewResponse
	onEnvStateChange func(ctx context.Context, env *store.Environment, prevState, nextState protocol.EnvState, reason string)
	onSnapshotStatus func(ctx context.Context, nodeID string, notif protocol.SnapshotStatusNotification)
	onNodeRegistered func(nodeID string, caps protocol.NodeCapabilities)

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu           sync.RWMutex
	closed       bool
	nodes        map[string]*nodeConn
	active       map[*yamux.Session]struct{}
	extraRPC     map[string]protocol.RPCHandler
	extraStreams map[protocol.StreamKind]NodeStreamHandler
	wg           sync.WaitGroup
}

func NewNodeHub(st *store.Store, broker *EnvBroker, nodeToken string) *NodeHub {
	ctx, cancel := context.WithCancel(context.Background())
	return &NodeHub{
		store:        st,
		broker:       broker,
		nodeToken:    nodeToken,
		baseCtx:      ctx,
		baseCancel:   cancel,
		nodes:        make(map[string]*nodeConn),
		active:       make(map[*yamux.Session]struct{}),
		extraRPC:     make(map[string]protocol.RPCHandler),
		extraStreams: make(map[protocol.StreamKind]NodeStreamHandler),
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

// RegisterRPCHandler registers an additional Node->Server JSON-RPC handler
// (for example Layer 2 run/artifact/event notifications). It installs the
// handler on both future and already-connected nodes.
func (h *NodeHub) RegisterRPCHandler(method string, handler protocol.RPCHandler) {
	if method == "" || handler == nil {
		return
	}
	h.mu.Lock()
	h.extraRPC[method] = handler
	conns := make([]*nodeConn, 0, len(h.nodes))
	for _, nc := range h.nodes {
		conns = append(conns, nc)
	}
	h.mu.Unlock()

	for _, nc := range conns {
		if nc.rpc != nil {
			nc.rpc.Handle(method, handler)
		}
	}
}

// RegisterStreamHandler registers a handler for node-initiated yamux streams
// matching kind (for example Layer 2 StreamLLMProxy).
func (h *NodeHub) RegisterStreamHandler(kind protocol.StreamKind, handler NodeStreamHandler) {
	if kind == "" || handler == nil {
		return
	}
	h.mu.Lock()
	h.extraStreams[kind] = handler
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
		WriteJSONError(w, http.StatusUnauthorized, "invalid node token")
		return
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		WriteJSONError(w, http.StatusServiceUnavailable, "server shutting down")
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

	// Register L1 core RPC handlers.
	rpc.Handle(protocol.RPCServerNodeRegister, func(ctx context.Context, params json.RawMessage) (any, error) {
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
			ID:             nodeID,
			Name:           name,
			Tags:           tags,
			Status:         "online",
			Provider:       p.Capabilities.Provider,
			ProviderKind:   p.Capabilities.ProviderKind,
			ConnectionMode: "tunnel",
			Region:         p.Capabilities.Region,
			Capabilities:   p.Capabilities,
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

		log.Printf("[hub] node registered: id=%s name=%s driver=%s", nodeID, name, p.Capabilities.Driver)
		if h.onNodeRegistered != nil {
			onReg := h.onNodeRegistered
			capsCopy := p.Capabilities
			go onReg(nodeID, capsCopy)
		}
		return protocol.NodeRegisterResult{
			Accepted: true,
			NodeID:   nodeID,
		}, nil
	})

	rpc.Handle(protocol.RPCServerNodeHeartbeat, func(ctx context.Context, params json.RawMessage) (any, error) {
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

	rpc.Handle(protocol.RPCServerEnvState, h.handleEnvStateRPC)
	rpc.Handle(protocol.RPCServerEnvLog, h.handleEnvLogRPC)
	rpc.Handle(protocol.RPCServerEnvPreview, h.handleEnvPreviewRPC)
	rpc.Handle(protocol.RPCServerSnapshotStatus, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p protocol.SnapshotStatusNotification
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid snapshot status params: %v", err)}
		}
		if strings.TrimSpace(p.SnapshotID) == "" {
			return nil, &protocol.RPCError{Code: -32602, Message: "snapshot_id is required"}
		}
		if h.onSnapshotStatus != nil {
			h.onSnapshotStatus(ctx, getBoundNodeID(), p)
		}
		return map[string]bool{"ok": true}, nil
	})

	// Attach any registered Layer 2 RPC handlers.
	h.mu.RLock()
	for method, fn := range h.extraRPC {
		rpc.Handle(method, fn)
	}
	h.mu.RUnlock()

	// Accept additional node-initiated streams concurrently with RPC.
	go h.acceptNodeStreams(connCtx, ymx, getBoundNodeID)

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
				log.Printf("[hub] failed to mark node %s offline: %v", nodeID, err)
			}
			offCancel()
			log.Printf("[hub] node disconnected: id=%s", nodeID)
		}
	}
}

func (h *NodeHub) acceptNodeStreams(ctx context.Context, ymx *yamux.Session, getBoundNodeID func() string) {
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
			h.mu.RLock()
			handler := h.extraStreams[hdr.Kind]
			h.mu.RUnlock()
			if handler != nil {
				handler(ctx, getBoundNodeID(), hdr, conn)
				return
			}
			_ = conn.Close()
		}(stream)
	}
}

func (h *NodeHub) handleEnvStateRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.EnvStateNotification
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid env state params: %v", err)}
	}
	if p.EnvID == "" {
		return nil, &protocol.RPCError{Code: -32602, Message: "env_id is required"}
	}

	cur, err := h.store.GetEnvironment(ctx, p.EnvID)
	if err != nil {
		return nil, fmt.Errorf("get environment %s: %w", p.EnvID, err)
	}

	nextState := p.State
	if nextState == "" {
		nextState = cur.State
	}
	if !nextState.IsValid() {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid environment state %q", nextState)}
	}

	errMsg := cur.ErrorMessage
	if nextState == protocol.EnvStateError && strings.TrimSpace(p.Reason) != "" {
		errMsg = strings.TrimSpace(p.Reason)
	} else if nextState == protocol.EnvStateRunning {
		errMsg = ""
	}

	if err := h.store.UpdateEnvironmentState(ctx, p.EnvID, nextState, errMsg, p.InstanceName, p.SSHHostPublicKey); err != nil {
		return nil, fmt.Errorf("update environment state: %w", err)
	}

	if p.State != "" {
		payload, _ := json.Marshal(struct {
			State        protocol.EnvState `json:"state"`
			Reason       string            `json:"reason,omitempty"`
			InstanceName string            `json:"instance_name,omitempty"`
		}{
			State:        nextState,
			Reason:       p.Reason,
			InstanceName: p.InstanceName,
		})
		ev, err := h.store.AppendEnvironmentEvent(ctx, p.EnvID, protocol.EnvEventStateChange, payload)
		if err != nil {
			return nil, fmt.Errorf("append state_change event: %w", err)
		}
		h.broker.PublishEvent(p.EnvID, ev)
	}

	if updated, err := h.store.GetEnvironment(ctx, p.EnvID); err == nil {
		if h.enrichEnv != nil {
			h.broker.PublishEnvironment(h.enrichEnv(ctx, updated))
		}
		if h.onEnvStateChange != nil && p.State != "" && p.State != cur.State {
			h.onEnvStateChange(ctx, updated, cur.State, nextState, p.Reason)
		}
	}

	return map[string]bool{"ok": true}, nil
}

func (h *NodeHub) handleEnvLogRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.EnvLogNotification
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid env log params: %v", err)}
	}
	if p.EnvID == "" {
		return nil, &protocol.RPCError{Code: -32602, Message: "env_id is required"}
	}
	evType := p.Type
	if evType == "" {
		evType = protocol.EnvEventLog
	}
	payload := p.Payload
	if len(payload) == 0 || !json.Valid(payload) {
		payload = json.RawMessage("{}")
	}

	ev, err := h.store.AppendEnvironmentEvent(ctx, p.EnvID, evType, payload)
	if err != nil {
		return nil, fmt.Errorf("append environment event: %w", err)
	}
	h.broker.PublishEvent(p.EnvID, ev)

	return map[string]any{"ok": true, "seq": ev.Seq}, nil
}

func (h *NodeHub) handleEnvPreviewRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.EnvPreviewRegisterParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("invalid preview params: %v", err)}
	}
	if p.EnvID == "" || p.Port < 1 || p.Port > 65535 {
		return nil, &protocol.RPCError{Code: -32602, Message: "valid env_id and port (1-65535) are required"}
	}
	if protocol.IsBlockedPreviewPort(p.Port) {
		return nil, &protocol.RPCError{Code: -32602, Message: fmt.Sprintf("port %d is reserved and cannot be exposed as a preview", p.Port)}
	}

	env, err := h.store.GetEnvironment(ctx, p.EnvID)
	if err != nil {
		return nil, fmt.Errorf("get environment %s: %w", p.EnvID, err)
	}

	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = fmt.Sprintf("port-%d", p.Port)
	}
	proto := strings.TrimSpace(p.Protocol)
	if proto == "" {
		proto = "http"
	}

	saved, err := h.store.UpsertEnvironmentPreview(ctx, store.EnvironmentPreview{
		ID:            uuid.NewString(),
		EnvironmentID: env.ID,
		Name:          name,
		VMPort:        p.Port,
		Protocol:      proto,
		ReadyURL:      strings.TrimSpace(p.ReadyURL),
		Healthy:       true,
	})
	if err != nil {
		return nil, fmt.Errorf("upsert preview: %w", err)
	}

	var prevView PreviewResponse
	if h.enrichPreview != nil {
		prevView = h.enrichPreview(env, *saved)
	} else {
		prevView = PreviewResponse{
			EnvironmentPreview: *saved,
			URL:                saved.Path,
			FallbackURL:        saved.Path,
		}
	}

	evPayload, _ := json.Marshal(struct {
		ID          string `json:"id"`
		PreviewID   string `json:"preview_id"`
		Name        string `json:"name"`
		VMPort      int    `json:"vm_port"`
		Port        int    `json:"port"`
		Path        string `json:"path"`
		URL         string `json:"url,omitempty"`
		FallbackURL string `json:"fallback_url,omitempty"`
	}{
		ID:          saved.ID,
		PreviewID:   saved.ID,
		Name:        saved.Name,
		VMPort:      saved.VMPort,
		Port:        saved.VMPort,
		Path:        saved.Path,
		URL:         prevView.URL,
		FallbackURL: prevView.FallbackURL,
	})
	ev, err := h.store.AppendEnvironmentEvent(ctx, env.ID, protocol.EnvEventPreviewRegistered, evPayload)
	if err != nil {
		return nil, fmt.Errorf("append preview_registered event: %w", err)
	}

	h.broker.PublishPreview(env.ID, &prevView)
	h.broker.PublishEvent(env.ID, ev)

	return protocol.EnvPreviewRegisterResult{
		PreviewID:   saved.ID,
		Path:        saved.Path,
		URL:         prevView.URL,
		FallbackURL: prevView.FallbackURL,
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

// GetNodeCapabilities returns the latest reported capabilities for an online node.
func (h *NodeHub) GetNodeCapabilities(nodeID string) (protocol.NodeCapabilities, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	nc, ok := h.nodes[nodeID]
	if !ok || nc == nil {
		return protocol.NodeCapabilities{}, false
	}
	return nc.caps, true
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
	if err := h.CallNode(ctx, nodeID, protocol.RPCNodeSelfUpdate, protocol.NodeSelfUpdateParams{
		Version: strings.TrimSpace(targetVersion),
	}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// UpdateNodeBaseImage invokes node.update_base_image on a connected node.
func (h *NodeHub) UpdateNodeBaseImage(ctx context.Context, nodeID string, rebuildLocally bool, targetVersion string) (*protocol.NodeActionResponse, error) {
	var res protocol.NodeActionResponse
	if err := h.CallNode(ctx, nodeID, protocol.RPCNodeUpdateBaseImage, protocol.NodeUpdateBaseImageParams{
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
	tok, hasBearer := ParseBearerToken(r.Header.Get("Authorization"))
	if hasBearer {
		if h.nodeToken != "" && ConstantTimeEqual(tok, h.nodeToken) {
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

// ParseBearerToken parses an HTTP "Authorization: Bearer <token>" header value.
func ParseBearerToken(header string) (string, bool) {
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

// ConstantTimeEqual compares two strings in constant time.
func ConstantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
