package controlplane_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/hashicorp/yamux"
)

type simNode struct {
	ws      *websocket.Conn
	netConn net.Conn
	ymx     *yamux.Session
	rpc     *protocol.RPCConn
	cancel  context.CancelFunc
	done    chan struct{}

	streamHandler func(hdr protocol.StreamHeader, stream net.Conn)
}

func connectSimNode(t *testing.T, serverURL, token string, onStream func(hdr protocol.StreamHeader, stream net.Conn)) *simNode {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/ws/node"
	ctx, cancel := context.WithCancel(context.Background())

	opts := &websocket.DialOptions{}
	if token != "" {
		opts.HTTPHeader = http.Header{"Authorization": []string{"Bearer " + token}}
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
	ws, _, err := websocket.Dial(dialCtx, wsURL, opts)
	dialCancel()
	if err != nil {
		cancel()
		t.Fatalf("dial /ws/node: %v", err)
	}

	netConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	ymx, err := yamux.Client(netConn, protocol.YamuxConfig())
	if err != nil {
		_ = netConn.Close()
		cancel()
		t.Fatalf("yamux.Client: %v", err)
	}

	rpcStream, err := ymx.OpenStream()
	if err != nil {
		_ = ymx.Close()
		cancel()
		t.Fatalf("OpenStream RPC: %v", err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		_ = rpcStream.Close()
		_ = ymx.Close()
		cancel()
		t.Fatalf("WriteStreamHeader RPC: %v", err)
	}

	rpc := protocol.NewRPCConn(rpcStream)
	sn := &simNode{
		ws:            ws,
		netConn:       netConn,
		ymx:           ymx,
		rpc:           rpc,
		cancel:        cancel,
		done:          make(chan struct{}),
		streamHandler: onStream,
	}

	go func() {
		defer close(sn.done)
		_ = rpc.Serve()
	}()

	go func() {
		for {
			st, err := ymx.AcceptStream()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				hdr, err := protocol.ReadStreamHeader(conn)
				if err != nil {
					_ = conn.Close()
					return
				}
				if sn.streamHandler != nil {
					sn.streamHandler(hdr, conn)
				} else {
					_ = conn.Close()
				}
			}(st)
		}
	}()

	return sn
}

func (n *simNode) Close() {
	n.cancel()
	_ = n.rpc.Close()
	_ = n.ymx.Close()
	_ = n.netConn.Close()
	<-n.done
}

func newTestServer(t *testing.T, nodeToken, authToken string) (*controlplane.Server, *httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:", t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cp := controlplane.New(controlplane.Config{
		Store:     st,
		NodeToken: nodeToken,
		AuthToken: authToken,
	})
	ts := httptest.NewServer(cp.Handler())
	t.Cleanup(func() {
		_ = cp.Close()
		ts.Close()
		_ = st.Close()
	})
	return cp, ts, st
}

func doJSONReq(t *testing.T, method, url string, body any, headers map[string]string, cookies []*http.Cookie) *http.Response {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func TestHealthWebUIAndAuthMiddleware(t *testing.T) {
	_, ts, _ := newTestServer(t, "node-secret", "operator+secret/1=")

	// Health endpoint must be accessible without auth token.
	resp := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/health", nil, nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d, want 200", resp.StatusCode)
	}
	var health struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil || !health.OK || health.Version == "" || health.Commit == "" {
		t.Fatalf("unexpected health response: %+v %v", health, err)
	}

	// Root Web UI and SPA routes return HTML without auth; .gitkeep is never leaked.
	for _, path := range []string{"/", "/sessions/123", "/.gitkeep"} {
		r := doJSONReq(t, http.MethodGet, ts.URL+path, nil, nil, nil)
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, r.StatusCode)
		}
		if !strings.Contains(r.Header.Get("Content-Type"), "text/html") {
			t.Fatalf("GET %s content-type = %q, want text/html", path, r.Header.Get("Content-Type"))
		}
		if len(body) == 0 {
			t.Fatalf("GET %s returned empty body", path)
		}
	}

	// Protected routes reject missing or wrong operator token.
	for _, path := range []string{"/api/v1/nodes", "/api/v1/sessions", "/ws/sessions/abc/events", "/preview/abc/3000/"} {
		r := doJSONReq(t, http.MethodGet, ts.URL+path, nil, nil, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s without token = %d, want 401", path, r.StatusCode)
		}
		rWrong := doJSONReq(t, http.MethodGet, ts.URL+path, nil, map[string]string{"Authorization": "Bearer wrong"}, nil)
		rWrong.Body.Close()
		if rWrong.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s with wrong token = %d, want 401", path, rWrong.StatusCode)
		}
	}

	// Authorization: Bearer works.
	rBearer := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes", nil, map[string]string{
		"Authorization": "Bearer operator+secret/1=",
	}, nil)
	rBearer.Body.Close()
	if rBearer.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes with bearer = %d, want 200", rBearer.StatusCode)
	}

	// Cookie litchi_token works (both raw and encodeURIComponent-encoded as set by web UI).
	rCookie := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes", nil, nil, []*http.Cookie{
		{Name: "litchi_token", Value: "operator+secret/1="},
	})
	rCookie.Body.Close()
	if rCookie.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes with cookie = %d, want 200", rCookie.StatusCode)
	}
	rEncodedCookie := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes", nil, nil, []*http.Cookie{
		{Name: "litchi_token", Value: "operator%2Bsecret%2F1%3D"},
	})
	rEncodedCookie.Body.Close()
	if rEncodedCookie.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes with URL-encoded cookie = %d, want 200", rEncodedCookie.StatusCode)
	}

	// Unknown /api/ path returns 404 JSON (not HTML fallback).
	r404 := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nonexistent", nil, map[string]string{
		"Authorization": "Bearer operator+secret/1=",
	}, nil)
	r404.Body.Close()
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /api/v1/nonexistent = %d, want 404", r404.StatusCode)
	}

	// /ws/node rejects wrong node token (even if operator token is passed) and accepts valid node token.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/node"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, respBad, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer operator+secret/1="}},
	})
	if err == nil {
		t.Fatal("expected /ws/node with operator token to fail")
	}
	if respBad != nil && respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/ws/node wrong token status = %d, want 401", respBad.StatusCode)
	}

	node := connectSimNode(t, ts.URL, "node-secret", nil)
	defer node.Close()
	var regRes protocol.NodeRegisterResult
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "node-auth-1",
		Name:   "Auth Node",
	}, &regRes); err != nil {
		t.Fatalf("register node failed: %v", err)
	}
	if !regRes.Accepted || regRes.NodeID != "node-auth-1" {
		t.Fatalf("unexpected register result: %+v", regRes)
	}
}

func TestFullSessionLifecycleRPCAndWSEvents(t *testing.T) {
	_, ts, _ := newTestServer(t, "tok-123", "")

	var (
		mu             sync.Mutex
		startParams    *protocol.SessionStartParams
		humanReplyGot  *protocol.SessionHumanReplyParams
		sendMsgGot     *protocol.SessionMessageParams
		takeoverGot    *protocol.SessionTakeoverParams
		stopCalled     bool
		destroyCalled  bool
		startStartedCh = make(chan struct{}, 1)
	)

	node := connectSimNode(t, ts.URL, "tok-123", nil)

	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		startParams = &p
		mu.Unlock()
		select {
		case startStartedCh <- struct{}{}:
		default:
		}
		return protocol.SessionStartResult{InstanceName: "litchi-vm-1"}, nil
	})
	node.rpc.Handle("node.session.human_reply", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionHumanReplyParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		humanReplyGot = &p
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.send_message", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionMessageParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		sendMsgGot = &p
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.takeover", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionTakeoverParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		takeoverGot = &p
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.diff", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return protocol.SessionDiffResult{
			Diff:         "diff --git a/main.go b/main.go\n+hello\n",
			ChangedFiles: []string{"main.go"},
			Branch:       "litchi/test",
		}, nil
	})
	node.rpc.Handle("node.session.stop", func(ctx context.Context, raw json.RawMessage) (any, error) {
		mu.Lock()
		stopCalled = true
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.destroy", func(ctx context.Context, raw json.RawMessage) (any, error) {
		mu.Lock()
		destroyCalled = true
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Register node and send heartbeat.
	var regRes protocol.NodeRegisterResult
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "dell-1",
		Name:   "Dell OptiPlex",
		Tags:   []string{"homelab"},
		Capabilities: protocol.NodeCapabilities{
			Driver:        "mock",
			OS:            "linux",
			Arch:          "amd64",
			CPUCores:      6,
			MemoryTotalMB: 18432,
			MemoryFreeMB:  10240,
			DiskFreeGB:    115,
		},
	}, &regRes); err != nil {
		t.Fatalf("server.node.register: %v", err)
	}
	if !regRes.Accepted {
		t.Fatalf("expected registration accepted")
	}

	if err := node.rpc.Call(ctx, "server.node.heartbeat", protocol.NodeHeartbeatParams{
		NodeID: "dell-1",
		Capabilities: protocol.NodeCapabilities{
			Driver:         "mock",
			CPUCores:       6,
			MemoryTotalMB:  18432,
			MemoryFreeMB:   9999,
			ActiveSessions: 1,
		},
		Timestamp: time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("server.node.heartbeat: %v", err)
	}

	// Verify GET /api/v1/nodes.
	rNodes := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes", nil, nil, nil)
	var nodes []store.Node
	if err := json.NewDecoder(rNodes.Body).Decode(&nodes); err != nil {
		t.Fatalf("decode nodes: %v", err)
	}
	rNodes.Body.Close()
	if len(nodes) != 1 || nodes[0].ID != "dell-1" || nodes[0].Status != "online" || nodes[0].Capabilities.MemoryFreeMB != 9999 {
		t.Fatalf("unexpected nodes: %+v", nodes)
	}

	// 2. Create project with blueprint.
	bpYAML := "version: 1\nname: demo\nruntime:\n  type: container\n  vcpu: 4\n  memory: 6GiB\n  disk: 30GiB\nagent:\n  default_cli: claude-code\n"
	rProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "demo-app",
		"repo_url":       "https://example.com/demo.git",
		"default_branch": "main",
		"blueprint_yaml": bpYAML,
	}, nil, nil)
	if rProj.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects status = %d, want 201", rProj.StatusCode)
	}
	var proj store.Project
	_ = json.NewDecoder(rProj.Body).Decode(&proj)
	rProj.Body.Close()

	// 3. Create session inheriting blueprint defaults.
	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id": proj.ID,
		"prompt":     "Implement dark mode toggle\nWith tests",
	}, nil, nil)
	if rSess.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(rSess.Body)
		t.Fatalf("POST /sessions status = %d body=%s", rSess.StatusCode, string(body))
	}
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()

	if sess.NodeID != "dell-1" || sess.VCPU != 4 || sess.MemoryMB != 6144 || sess.DiskGB != 30 || sess.RuntimeType != "container" {
		t.Fatalf("blueprint defaults not applied: %+v", sess)
	}
	if sess.Title != "Implement dark mode toggle" {
		t.Fatalf("unexpected derived title: %q", sess.Title)
	}
	if !strings.HasPrefix(sess.BranchName, "litchi/") {
		t.Fatalf("unexpected branch name: %q", sess.BranchName)
	}

	// Wait for async node.session.start RPC.
	select {
	case <-startStartedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for node.session.start RPC")
	}
	mu.Lock()
	if startParams == nil || startParams.SessionID != sess.ID || startParams.RepoURL != "https://example.com/demo.git" {
		t.Fatalf("unexpected startParams: %+v", startParams)
	}
	mu.Unlock()

	// 4. Connect WebSocket to /ws/sessions/{id}/events.
	evWSURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/sessions/" + sess.ID + "/events"
	evWS, _, err := websocket.Dial(ctx, evWSURL, nil)
	if err != nil {
		t.Fatalf("dial events ws: %v", err)
	}
	defer evWS.Close(websocket.StatusNormalClosure, "")

	readEnv := func() controlplane.StreamEnvelope {
		t.Helper()
		rCtx, rCancel := context.WithTimeout(ctx, 3*time.Second)
		defer rCancel()
		_, data, err := evWS.Read(rCtx)
		if err != nil {
			t.Fatalf("evWS.Read: %v", err)
		}
		var env controlplane.StreamEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		return env
	}

	// Initial snapshot sends session + queued state_change event.
	first := readEnv()
	if first.Kind != "session" || first.Session == nil || first.Session.ID != sess.ID {
		t.Fatalf("expected initial session envelope, got %+v", first)
	}
	second := readEnv()
	if second.Kind != "event" || second.Event == nil || second.Event.Type != protocol.EventStateChange {
		t.Fatalf("expected initial state_change event envelope, got %+v", second)
	}

	// Drain envelopes helper until a predicate matches.
	waitEnv := func(desc string, match func(controlplane.StreamEnvelope) bool) controlplane.StreamEnvelope {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			env := readEnv()
			if match(env) {
				return env
			}
		}
		t.Fatalf("timed out waiting for envelope: %s", desc)
		return controlplane.StreamEnvelope{}
	}

	// 5. Node emits state=running, assistant_message event, artifact, preview, and state=needs_human.
	if err := node.rpc.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID:    sess.ID,
		State:        protocol.StateRunning,
		InstanceName: "litchi-vm-1",
	}, nil); err != nil {
		t.Fatalf("server.session.state running: %v", err)
	}
	waitEnv("session running", func(e controlplane.StreamEnvelope) bool {
		return e.Kind == "session" && e.Session != nil && e.Session.State == protocol.StateRunning && e.Session.VMInstanceName == "litchi-vm-1"
	})

	if err := node.rpc.Call(ctx, "server.session.event", protocol.SessionEventNotification{
		SessionID: sess.ID,
		Type:      protocol.EventAssistantMessage,
		Payload:   json.RawMessage(`{"text":"Working on it"}`),
		Timestamp: time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("server.session.event: %v", err)
	}
	waitEnv("assistant_message event", func(e controlplane.StreamEnvelope) bool {
		return e.Kind == "event" && e.Event != nil && e.Event.Type == protocol.EventAssistantMessage
	})

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	var artRes protocol.ArtifactUploadResult
	if err := node.rpc.Call(ctx, "server.session.artifact", protocol.ArtifactUploadParams{
		SessionID: sess.ID,
		Name:      "home.png",
		Kind:      "screenshot",
		MimeType:  "image/png",
		DataB64:   base64.StdEncoding.EncodeToString(pngBytes),
	}, &artRes); err != nil {
		t.Fatalf("server.session.artifact: %v", err)
	}
	if artRes.ArtifactID == "" || !strings.HasPrefix(artRes.URL, "/api/v1/artifacts/") {
		t.Fatalf("unexpected artRes: %+v", artRes)
	}
	waitEnv("artifact envelope", func(e controlplane.StreamEnvelope) bool {
		return e.Kind == "artifact" && e.Artifact != nil && e.Artifact.ID == artRes.ArtifactID
	})

	// Download artifact and verify headers & bytes.
	rArt := doJSONReq(t, http.MethodGet, ts.URL+artRes.URL, nil, nil, nil)
	gotArtBytes, _ := io.ReadAll(rArt.Body)
	rArt.Body.Close()
	if rArt.StatusCode != http.StatusOK {
		t.Fatalf("GET artifact status = %d", rArt.StatusCode)
	}
	if rArt.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("artifact Content-Type = %q, want image/png", rArt.Header.Get("Content-Type"))
	}
	if rArt.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("artifact missing nosniff header")
	}
	if !bytes.Equal(gotArtBytes, pngBytes) {
		t.Fatalf("artifact bytes mismatch: got %x want %x", gotArtBytes, pngBytes)
	}

	var prevRes protocol.PreviewRegisterResult
	if err := node.rpc.Call(ctx, "server.session.preview", protocol.PreviewRegisterParams{
		SessionID: sess.ID,
		Name:      "web",
		Port:      3000,
	}, &prevRes); err != nil {
		t.Fatalf("server.session.preview: %v", err)
	}
	wantPreviewPath := "/preview/" + sess.ID + "/3000/"
	if prevRes.Path != wantPreviewPath {
		t.Fatalf("preview path = %q, want %q", prevRes.Path, wantPreviewPath)
	}
	waitEnv("preview envelope", func(e controlplane.StreamEnvelope) bool {
		return e.Kind == "preview" && e.Preview != nil && e.Preview.VMPort == 3000
	})

	// Verify GET /api/v1/sessions/{id} returns session, artifacts, previews.
	rDetail := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil, nil)
	var detail struct {
		Session   store.Session    `json:"session"`
		Artifacts []store.Artifact `json:"artifacts"`
		Previews  []store.Preview  `json:"previews"`
	}
	if err := json.NewDecoder(rDetail.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	rDetail.Body.Close()
	if len(detail.Artifacts) != 1 || len(detail.Previews) != 1 || detail.Session.State != protocol.StateRunning {
		t.Fatalf("unexpected session detail: %+v", detail)
	}

	// 6. Trigger needs_human and verify POST /messages routes to human_reply and clears pending request.
	if err := node.rpc.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID:             sess.ID,
		State:                 protocol.StateNeedsHuman,
		PendingHumanRequestID: "hr-42",
	}, nil); err != nil {
		t.Fatalf("server.session.state needs_human: %v", err)
	}
	waitEnv("session needs_human", func(e controlplane.StreamEnvelope) bool {
		return e.Kind == "session" && e.Session != nil && e.Session.PendingHumanRequestID == "hr-42"
	})

	rReply := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"message": "Approved, go ahead",
	}, nil, nil)
	rReply.Body.Close()
	if rReply.StatusCode != http.StatusOK {
		t.Fatalf("POST human reply status = %d", rReply.StatusCode)
	}
	mu.Lock()
	if humanReplyGot == nil || humanReplyGot.RequestID != "hr-42" || humanReplyGot.Reply != "Approved, go ahead" {
		t.Fatalf("unexpected human_reply RPC params: %+v", humanReplyGot)
	}
	mu.Unlock()

	// Next POST /messages routes to send_message because pending request was cleared.
	rMsg := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"message": "Also check mobile viewport",
	}, nil, nil)
	rMsg.Body.Close()
	if rMsg.StatusCode != http.StatusOK {
		t.Fatalf("POST send_message status = %d", rMsg.StatusCode)
	}
	mu.Lock()
	if sendMsgGot == nil || sendMsgGot.Message != "Also check mobile viewport" {
		t.Fatalf("unexpected send_message RPC params: %+v", sendMsgGot)
	}
	mu.Unlock()

	// 7. Takeover toggle.
	rTake := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/takeover", map[string]any{
		"active": true,
	}, nil, nil)
	if rTake.StatusCode != http.StatusOK {
		t.Fatalf("POST takeover status = %d", rTake.StatusCode)
	}
	var updatedSess store.Session
	_ = json.NewDecoder(rTake.Body).Decode(&updatedSess)
	rTake.Body.Close()
	if !updatedSess.TakeoverActive {
		t.Fatal("expected takeover_active=true")
	}
	mu.Lock()
	if takeoverGot == nil || !takeoverGot.Active {
		t.Fatalf("unexpected takeover RPC: %+v", takeoverGot)
	}
	mu.Unlock()
	waitEnv("takeover_change event", func(e controlplane.StreamEnvelope) bool {
		return e.Kind == "event" && e.Event != nil && e.Event.Type == protocol.EventTakeoverChange
	})

	// 8. Diff, Events list with after_seq, Stop, and Delete.
	rDiff := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/diff", nil, nil, nil)
	var diffRes protocol.SessionDiffResult
	_ = json.NewDecoder(rDiff.Body).Decode(&diffRes)
	rDiff.Body.Close()
	if len(diffRes.ChangedFiles) != 1 || diffRes.ChangedFiles[0] != "main.go" {
		t.Fatalf("unexpected diff result: %+v", diffRes)
	}

	rEvs := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/events?after_seq=1", nil, nil, nil)
	var evs []store.SessionEvent
	_ = json.NewDecoder(rEvs.Body).Decode(&evs)
	rEvs.Body.Close()
	if len(evs) == 0 || evs[0].Seq <= 1 {
		t.Fatalf("expected events with seq > 1, got %+v", evs)
	}

	rStop := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/stop", nil, nil, nil)
	rStop.Body.Close()
	if rStop.StatusCode != http.StatusOK {
		t.Fatalf("POST stop status = %d", rStop.StatusCode)
	}
	mu.Lock()
	if !stopCalled {
		t.Fatal("expected node.session.stop to be called")
	}
	mu.Unlock()

	rDel := doJSONReq(t, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil, nil)
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE session status = %d", rDel.StatusCode)
	}
	mu.Lock()
	if !destroyCalled {
		t.Fatal("expected node.session.destroy to be called")
	}
	mu.Unlock()

	rGone := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil, nil)
	rGone.Body.Close()
	if rGone.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted session = %d, want 404", rGone.StatusCode)
	}

	// 9. Disconnect node and confirm it is marked offline in store.
	node.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/nodes", nil, nil, nil)
		var list []store.Node
		_ = json.NewDecoder(r.Body).Decode(&list)
		r.Body.Close()
		if len(list) == 1 && list[0].Status == "offline" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("node was not marked offline after disconnect")
}

func TestSessionStartFailureMarksFailed(t *testing.T) {
	_, ts, _ := newTestServer(t, "tok-fail", "")
	node := connectSimNode(t, ts.URL, "tok-fail", nil)
	defer node.Close()

	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return nil, errors.New("insufficient RAM on host")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "node-fail",
		Name:   "Fail Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt": "Trigger failure",
	}, nil, nil)
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions status = %d, want 201", rSess.StatusCode)
	}
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()

	// Poll until state flips to failed and error event is recorded.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil, nil)
		var detail struct {
			Session store.Session `json:"session"`
		}
		_ = json.NewDecoder(r.Body).Decode(&detail)
		r.Body.Close()
		if detail.Session.State == protocol.StateFailed {
			rEv := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/events?after_seq=0", nil, nil, nil)
			var evs []store.SessionEvent
			_ = json.NewDecoder(rEv.Body).Decode(&evs)
			rEv.Body.Close()
			hasErr := false
			for _, ev := range evs {
				if ev.Type == protocol.EventError && strings.Contains(string(ev.Payload), "insufficient RAM") {
					hasErr = true
				}
			}
			if !hasErr {
				t.Fatalf("expected error event with failure reason, got %+v", evs)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("session did not transition to failed on node.session.start error")
}

func TestProxiesTerminalVNCAndHTTPPreview(t *testing.T) {
	// Upstream HTTP server simulating an app inside the VM on port 3000.
	var (
		upMu       sync.Mutex
		gotHost    string
		gotXFH     string
		gotFwd     string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upMu.Lock()
		gotHost = r.Host
		gotXFH = r.Header.Get("X-Forwarded-Host")
		gotFwd = r.Header.Get("Forwarded")
		upMu.Unlock()
		w.Header().Set("X-Upstream", "ok")
		_, _ = io.WriteString(w, "path="+r.URL.Path+" query="+r.URL.RawQuery)
	}))
	defer upstream.Close()
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")

	_, ts, _ := newTestServer(t, "tok-proxy", "")

	resizeCh := make(chan protocol.PTYResizeParams, 1)
	ptyHdrCh := make(chan protocol.StreamHeader, 1)
	vncHdrCh := make(chan protocol.StreamHeader, 1)

	node := connectSimNode(t, ts.URL, "tok-proxy", func(hdr protocol.StreamHeader, stream net.Conn) {
		defer stream.Close()
		switch hdr.Kind {
		case protocol.StreamPTY:
			ptyHdrCh <- hdr
			_, _ = io.Copy(stream, stream)
		case protocol.StreamTCPDial:
			if hdr.Target == "127.0.0.1:5900" {
				vncHdrCh <- hdr
				_, _ = stream.Write([]byte("RFB 003.008\n"))
				_, _ = io.Copy(stream, stream)
				return
			}
			if hdr.Target == "127.0.0.1:3000" {
				up, err := net.Dial("tcp", upstreamAddr)
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(up, stream)
					if tc, ok := up.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
					close(done)
				}()
				_, _ = io.Copy(stream, up)
				<-done
			}
		}
	})
	defer node.Close()

	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return protocol.SessionStartResult{InstanceName: "litchi-proxy-1"}, nil
	})
	node.rpc.Handle("node.session.pty_resize", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.PTYResizeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		resizeCh <- p
		return map[string]bool{"ok": true}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "node-proxy",
		Name:   "Proxy Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt": "Proxy test session",
	}, nil, nil)
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()

	// 1. Terminal WS proxy + resize RPC.
	termURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/sessions/" + sess.ID + "/terminal?cols=100&rows=40"
	termWS, _, err := websocket.Dial(ctx, termURL, nil)
	if err != nil {
		t.Fatalf("dial terminal ws: %v", err)
	}
	select {
	case hdr := <-ptyHdrCh:
		if hdr.Cols != 100 || hdr.Rows != 40 || hdr.SessionID != sess.ID {
			t.Fatalf("unexpected PTY header: %+v", hdr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PTY stream header")
	}

	if err := termWS.Write(ctx, websocket.MessageBinary, []byte("echo hi\n")); err != nil {
		t.Fatalf("termWS.Write binary: %v", err)
	}
	mt, got, err := termWS.Read(ctx)
	if err != nil || mt != websocket.MessageBinary || string(got) != "echo hi\n" {
		t.Fatalf("unexpected PTY echo: mt=%v data=%q err=%v", mt, string(got), err)
	}

	if err := termWS.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":140,"rows":50}`)); err != nil {
		t.Fatalf("termWS.Write resize: %v", err)
	}
	select {
	case rp := <-resizeCh:
		if rp.SessionID != sess.ID || rp.Cols != 140 || rp.Rows != 50 {
			t.Fatalf("unexpected resize RPC params: %+v", rp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pty_resize RPC")
	}
	_ = termWS.Close(websocket.StatusNormalClosure, "")

	// 2. VNC WS proxy with "binary" subprotocol.
	vncURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/sessions/" + sess.ID + "/vnc"
	vncWS, _, err := websocket.Dial(ctx, vncURL, &websocket.DialOptions{
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		t.Fatalf("dial vnc ws: %v", err)
	}
	if vncWS.Subprotocol() != "binary" {
		t.Fatalf("vnc subprotocol = %q, want binary", vncWS.Subprotocol())
	}
	select {
	case hdr := <-vncHdrCh:
		if hdr.Target != "127.0.0.1:5900" || hdr.SessionID != sess.ID {
			t.Fatalf("unexpected VNC header: %+v", hdr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for VNC stream header")
	}
	mt, banner, err := vncWS.Read(ctx)
	if err != nil || mt != websocket.MessageBinary || string(banner) != "RFB 003.008\n" {
		t.Fatalf("unexpected VNC banner: mt=%v data=%q err=%v", mt, string(banner), err)
	}
	if err := vncWS.Write(ctx, websocket.MessageBinary, []byte("RFB 003.008\n")); err != nil {
		t.Fatalf("vncWS.Write: %v", err)
	}
	mt, echoed, err := vncWS.Read(ctx)
	if err != nil || mt != websocket.MessageBinary || string(echoed) != "RFB 003.008\n" {
		t.Fatalf("unexpected VNC echo: mt=%v data=%q err=%v", mt, string(echoed), err)
	}
	// Verify large binary frames (>32 KiB default read limit, e.g. clipboard paste) pass through intact.
	vncWS.SetReadLimit(1 << 20)
	largePayload := bytes.Repeat([]byte("CLIPBOARD-VNC-FRAME-"), 6400) // ~128 KiB
	if err := vncWS.Write(ctx, websocket.MessageBinary, largePayload); err != nil {
		t.Fatalf("vncWS.Write large payload: %v", err)
	}
	var gotLarge bytes.Buffer
	for gotLarge.Len() < len(largePayload) {
		mt, chunk, rErr := vncWS.Read(ctx)
		if rErr != nil || mt != websocket.MessageBinary {
			t.Fatalf("vncWS.Read large echo (got %d/%d bytes): mt=%v err=%v", gotLarge.Len(), len(largePayload), mt, rErr)
		}
		gotLarge.Write(chunk)
	}
	if !bytes.Equal(gotLarge.Bytes(), largePayload) {
		t.Fatalf("large VNC payload mismatch: got %d bytes, want %d bytes", gotLarge.Len(), len(largePayload))
	}
	_ = vncWS.Close(websocket.StatusNormalClosure, "")

	// 3. HTTP Preview reverse proxy + prefix stripping + forwarded-host stripping + redirect without trailing slash.
	rPrev := doJSONReq(t, http.MethodGet, ts.URL+"/preview/"+sess.ID+"/3000/hello/world?foo=bar", nil, map[string]string{
		"X-Forwarded-Host": "vps.tailnet.ts.net:8448",
		"Forwarded":        "for=100.64.0.1;host=vps.tailnet.ts.net:8448;proto=https",
	}, nil)
	prevBody, _ := io.ReadAll(rPrev.Body)
	rPrev.Body.Close()
	if rPrev.StatusCode != http.StatusOK {
		t.Fatalf("preview proxy status = %d body=%s", rPrev.StatusCode, string(prevBody))
	}
	if rPrev.Header.Get("X-Upstream") != "ok" {
		t.Fatalf("missing X-Upstream header")
	}
	if string(prevBody) != "path=/hello/world query=foo=bar" {
		t.Fatalf("unexpected preview body: %q", string(prevBody))
	}
	upMu.Lock()
	if gotHost != "127.0.0.1:3000" {
		t.Fatalf("upstream Host = %q, want 127.0.0.1:3000", gotHost)
	}
	if gotXFH != "" {
		t.Fatalf("upstream X-Forwarded-Host = %q, want stripped", gotXFH)
	}
	if gotFwd != "" {
		t.Fatalf("upstream Forwarded = %q, want stripped", gotFwd)
	}
	upMu.Unlock()

	// Verify /preview/{id}/{port} without trailing slash redirects cleanly.
	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	rRedir, err := noRedirectClient.Get(ts.URL + "/preview/" + sess.ID + "/3000?a=1")
	if err != nil {
		t.Fatalf("GET preview redirect: %v", err)
	}
	rRedir.Body.Close()
	if rRedir.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("preview redirect status = %d, want 307", rRedir.StatusCode)
	}
	if loc := rRedir.Header.Get("Location"); loc != "/preview/"+sess.ID+"/3000/?a=1" {
		t.Fatalf("preview redirect Location = %q", loc)
	}
}

func TestEventsWSDeliversOutOfOrderSeqAndDeduplicates(t *testing.T) {
	cp, ts, st := newTestServer(t, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sessID := "sess-ooo-1"
	if err := st.CreateSession(ctx, store.Session{
		ID:            sessID,
		Title:         "Out-of-order test",
		Prompt:        "test",
		DefaultBranch: "main",
		BranchName:    "litchi/ooo",
		CLIAdapter:    "claude-code",
		RuntimeType:   "vm",
		VCPU:          2,
		MemoryMB:      4096,
		DiskGB:        25,
		State:         protocol.StateRunning,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	ev1, err := st.AppendEvent(ctx, sessID, protocol.EventLog, json.RawMessage(`{"msg":"one"}`))
	if err != nil {
		t.Fatalf("AppendEvent 1: %v", err)
	}
	ev2, err := st.AppendEvent(ctx, sessID, protocol.EventLog, json.RawMessage(`{"msg":"two"}`))
	if err != nil {
		t.Fatalf("AppendEvent 2: %v", err)
	}

	// Connect with after_seq=1: snapshot delivers seq=2 (not seq=1).
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/sessions/" + sessID + "/events?after_seq=1"
	ws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial events ws: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	readEnv := func() controlplane.StreamEnvelope {
		t.Helper()
		rCtx, rCancel := context.WithTimeout(ctx, 2*time.Second)
		defer rCancel()
		_, data, err := ws.Read(rCtx)
		if err != nil {
			t.Fatalf("ws.Read: %v", err)
		}
		var env controlplane.StreamEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return env
	}

	// Initial session + seq=2 from snapshot.
	if env := readEnv(); env.Kind != "session" {
		t.Fatalf("expected session snapshot, got %+v", env)
	}
	if env := readEnv(); env.Kind != "event" || env.Event == nil || env.Event.Seq != 2 {
		t.Fatalf("expected snapshot seq=2, got %+v", env)
	}

	// Simulate concurrent writers publishing seq=1 (<= after_seq), duplicate seq=2,
	// then seq=4 BEFORE seq=3! Both seq=4 and seq=3 must arrive; seq=1 and dup seq=2 must be skipped.
	ev3, err := st.AppendEvent(ctx, sessID, protocol.EventHumanReply, json.RawMessage(`{"reply":"ok"}`))
	if err != nil {
		t.Fatalf("AppendEvent 3: %v", err)
	}
	ev4, err := st.AppendEvent(ctx, sessID, protocol.EventStateChange, json.RawMessage(`{"state":"ready_for_review"}`))
	if err != nil {
		t.Fatalf("AppendEvent 4: %v", err)
	}

	cp.Broker().PublishEvent(sessID, ev1)
	cp.Broker().PublishEvent(sessID, ev2)
	cp.Broker().PublishEvent(sessID, ev4) // seq 4 published before seq 3
	cp.Broker().PublishEvent(sessID, ev3) // seq 3 published after seq 4

	gotA := readEnv()
	gotB := readEnv()
	if gotA.Kind != "event" || gotA.Event == nil || gotA.Event.Seq != 4 {
		t.Fatalf("expected live event seq=4 first, got %+v", gotA)
	}
	if gotB.Kind != "event" || gotB.Event == nil || gotB.Event.Seq != 3 || gotB.Event.Type != protocol.EventHumanReply {
		t.Fatalf("expected live out-of-order event seq=3 (human_reply) second, got %+v", gotB)
	}
}
