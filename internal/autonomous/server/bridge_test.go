package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type pipeAddr struct{}

var bridgeNodePTYHandlers sync.Map // map[*fakeAutoNode]func(hdr l1proto.StreamHeader, conn net.Conn)

func setBridgeNodePTYHandler(fn *fakeAutoNode, h func(hdr l1proto.StreamHeader, conn net.Conn)) {
	if h == nil {
		bridgeNodePTYHandlers.Delete(fn)
		return
	}
	bridgeNodePTYHandlers.Store(fn, h)
}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "in-memory-pipe" }

type inMemoryListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newInMemoryListener() *inMemoryListener {
	return &inMemoryListener{
		conns:  make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *inMemoryListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *inMemoryListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *inMemoryListener) Addr() net.Addr { return pipeAddr{} }

func (l *inMemoryListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.conns <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, errors.New("listener closed")
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

type bridgePipeStack struct {
	t   *testing.T
	hub *hub.Hub
	mod *Module
	lis *inMemoryListener
}

func newBridgePipeStack(t *testing.T) *bridgePipeStack {
	t.Helper()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           t.TempDir(),
		NodeToken:         "node-secret",
		AutonomousEnabled: true,
		IdleSweepInterval: -1,
	})
	mod, err := Attach(h, Config{CronInterval: -1})
	if err != nil {
		t.Fatalf("attach module: %v", err)
	}
	lis := newInMemoryListener()
	srv := &http.Server{Handler: h.Handler()}
	go func() { _ = srv.Serve(lis) }()

	t.Cleanup(func() {
		_ = lis.Close()
		_ = srv.Close()
		_ = h.Close()
		_ = st.Close()
	})
	return &bridgePipeStack{t: t, hub: h, mod: mod, lis: lis}
}

func (s *bridgePipeStack) doJSON(method, path string, body any, dst any, wantStatus int) {
	s.t.Helper()
	var buf []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			s.t.Fatalf("marshal: %v", err)
		}
		buf = b
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(buf))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.hub.Handler().ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		s.t.Fatalf("%s %s status=%d, want %d; body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
	}
	if dst != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			s.t.Fatalf("unmarshal %s: %v", rec.Body.String(), err)
		}
	}
}

func (s *bridgePipeStack) connectNode(nodeID string) *fakeAutoNode {
	s.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	httpCli := &http.Client{
		Transport: &http.Transport{
			DialContext: s.lis.DialContext,
		},
	}
	ws, _, err := websocket.Dial(ctx, "ws://pipe.local/ws/node", &websocket.DialOptions{
		HTTPClient: httpCli,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + s.hub.Config().NodeToken}},
	})
	if err != nil {
		cancel()
		s.t.Fatalf("dial /ws/node over pipe: %v", err)
	}
	netConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	ymx, err := yamux.Client(netConn, l1proto.YamuxConfig())
	if err != nil {
		cancel()
		s.t.Fatalf("yamux: %v", err)
	}
	rpcStream, err := ymx.OpenStream()
	if err != nil {
		cancel()
		s.t.Fatalf("open rpc: %v", err)
	}
	if err := l1proto.WriteStreamHeader(rpcStream, l1proto.StreamHeader{Kind: l1proto.StreamRPC}); err != nil {
		cancel()
		s.t.Fatalf("write rpc hdr: %v", err)
	}
	rpc := l1proto.NewRPCConn(rpcStream)
	fn := &fakeAutoNode{
		t:      s.t,
		nodeID: nodeID,
		ymx:    ymx,
		rpc:    rpc,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	rpc.Handle(l1proto.RPCNodeEnvCreate, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvCreateParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.envCreates = append(fn.envCreates, p)
		fn.mu.Unlock()
		return l1proto.EnvCreateResult{
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3Fake",
		}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvDestroy, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(autoproto.RPCNodeRunStart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunStartParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runStarts = append(fn.runStarts, p)
		fn.mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(autoproto.RPCNodeRunStop, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunActionParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runStops = append(fn.runStops, p)
		fn.mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(autoproto.RPCNodeRunSendMessage, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunMessageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runMsgs = append(fn.runMsgs, p)
		fn.mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})

	go func() {
		defer close(fn.done)
		_ = rpc.Serve()
	}()

	go func() {
		for {
			st, aErr := ymx.AcceptStream()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				sh, rErr := l1proto.ReadStreamHeader(conn)
				if rErr != nil {
					_ = conn.Close()
					return
				}
				if sh.Kind == l1proto.StreamPTY {
					if v, ok := bridgeNodePTYHandlers.Load(fn); ok && v != nil {
						v.(func(l1proto.StreamHeader, net.Conn))(sh, conn)
						return
					}
				}
				_ = conn.Close()
			}(st)
		}
	}()

	var regRes l1proto.NodeRegisterResult
	if err := rpc.Call(ctx, l1proto.RPCServerNodeRegister, l1proto.NodeRegisterParams{
		NodeID: nodeID,
		Name:   nodeID,
		Capabilities: l1proto.NodeCapabilities{
			Driver:              "incus",
			Provider:            "incus",
			AutonomousSupported: true,
			MemoryFreeMB:        16384,
		},
	}, &regRes); err != nil || !regRes.Accepted {
		cancel()
		s.t.Fatalf("register node: %v", err)
	}

	s.t.Cleanup(func() {
		bridgeNodePTYHandlers.Delete(fn)
		cancel()
		_ = rpc.Close()
		_ = ymx.Close()
		<-fn.done
	})
	return fn
}

func TestLaunchWorkspaceOneToOneReuseAndFollowUp(t *testing.T) {
	s := newBridgePipeStack(t)
	fn := s.connectNode("node-bridge-1")

	// Register a project so project_slug="auto" and explicit slug resolution work.
	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Payments API",
		"slug":           "payments-api",
		"repo_url":       "https://github.com/acme/payments-api.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, &proj, http.StatusCreated)

	ctx := context.Background()

	// 1. Initial LaunchWorkspace creates 1 environment + 1 agent_run with TriggerType="brain_thread".
	first, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_payments_bug",
		ProjectSlug:    "auto",
		Title:          "Fix webhook retry race",
		Prompt:         "Investigate duplicate charge in webhook handler",
		CLIAdapter:     "claude",
		RunMode:        "agent_run",
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("first LaunchWorkspace: %v", err)
	}
	if first.Reused || first.Mode != "new_run" || first.EnvironmentID == "" || first.RunID == "" {
		t.Fatalf("unexpected first launch outcome: %+v", first)
	}
	if first.ProjectSlug != "payments-api" {
		t.Fatalf("expected resolved slug payments-api, got %q", first.ProjectSlug)
	}

	// Wait for async node.run.start so the run transitions to running.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run, rErr := s.mod.GetRun(ctx, first.RunID)
		if rErr == nil && run != nil && run.State == autoproto.RunStateRunning {
			if run.TriggerType != "brain_thread" || run.TriggerRef != "th_payments_bug" {
				t.Fatalf("unexpected trigger metadata: type=%q ref=%q", run.TriggerType, run.TriggerRef)
			}
			if run.CLIAdapter != "claude-code" {
				t.Fatalf("expected normalized cli_adapter=claude-code, got %q", run.CLIAdapter)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	fn.mu.Lock()
	initialEnvCreates := len(fn.envCreates)
	fn.mu.Unlock()
	if initialEnvCreates != 1 {
		t.Fatalf("expected 1 environment created, got %d", initialEnvCreates)
	}

	// 2. Second LaunchWorkspace with ReuseWorkspace=true sends a follow-up message to the active run (0 new VMs!).
	second, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_payments_bug",
		ProjectSlug:           "payments-api",
		Title:                 "Follow-up context",
		Prompt:                "Also check idempotency key TTL in Redis",
		CLIAdapter:            "claude",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("second LaunchWorkspace (follow-up): %v", err)
	}
	if !second.Reused || second.Mode != "followup_message" || second.EnvironmentID != first.EnvironmentID || second.RunID != first.RunID {
		t.Fatalf("expected followup_message on same env/run, got %+v", second)
	}

	fn.mu.Lock()
	afterFollowupEnvCreates := len(fn.envCreates)
	followupMsgs := len(fn.runMsgs)
	fn.mu.Unlock()
	if afterFollowupEnvCreates != 1 {
		t.Fatalf("expected 0 duplicate VMs on follow-up, envCreates=%d", afterFollowupEnvCreates)
	}
	if followupMsgs != 1 {
		t.Fatalf("expected 1 RPCNodeRunSendMessage call, got %d", followupMsgs)
	}

	// 3. Mark first run completed, then send another task: attaches a new run to the SAME environment (0 new VMs!).
	if err := s.mod.Store().UpdateRunState(ctx, first.RunID, autoproto.RunStateCompleted, ""); err != nil {
		t.Fatalf("mark first run completed: %v", err)
	}
	s.mod.releaseRunLease(ctx, first.RunID, first.EnvironmentID, true)

	third, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_payments_bug",
		ProjectSlug:           "payments-api",
		Title:                 "Add regression test",
		Prompt:                "Add unit test covering idempotency TTL expiration",
		CLIAdapter:            "codex",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("third LaunchWorkspace (attached run): %v", err)
	}
	if !third.Reused || third.Mode != "attached_run" || third.EnvironmentID != first.EnvironmentID || third.RunID == "" || third.RunID == first.RunID {
		t.Fatalf("expected attached_run on same env with new RunID, got %+v", third)
	}

	fn.mu.Lock()
	afterAttachEnvCreates := len(fn.envCreates)
	fn.mu.Unlock()
	if afterAttachEnvCreates != 1 {
		t.Fatalf("expected 0 duplicate VMs on attached run, envCreates=%d", afterAttachEnvCreates)
	}

	// 4. Pure environment_only launch and 1:1 reuse.
	envOnly1, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_env_only",
		ProjectSlug:    "payments-api",
		Title:          "Manual Debug VM",
		RunMode:        "environment_only",
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("envOnly1 LaunchWorkspace: %v", err)
	}
	if envOnly1.Reused || envOnly1.Mode != "new_environment" || envOnly1.EnvironmentID == "" || envOnly1.RunID != "" {
		t.Fatalf("unexpected envOnly1 outcome: %+v", envOnly1)
	}

	// Wait briefly for async env creation to mark running.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if env, gErr := s.hub.GetEnvironment(ctx, envOnly1.EnvironmentID); gErr == nil && env != nil && env.State == "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	envOnly2, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_env_only",
		ProjectSlug:           "payments-api",
		Title:                 "Manual Debug VM Reuse",
		RunMode:               "environment_only",
		ExistingEnvironmentID: envOnly1.EnvironmentID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("envOnly2 LaunchWorkspace: %v", err)
	}
	if !envOnly2.Reused || envOnly2.Mode != "reused_environment" || envOnly2.EnvironmentID != envOnly1.EnvironmentID {
		t.Fatalf("unexpected envOnly2 outcome: %+v", envOnly2)
	}
}

func TestLaunchWorkspaceQueuesEarlyFollowupDuringProvisioningAndReplaysAfterStart(t *testing.T) {
	s := newBridgePipeStack(t)
	fn := s.connectNode("node-bridge-prov-1")

	envCreateEntered := make(chan struct{}, 1)
	releaseEnvCreate := make(chan struct{})

	var orderMu sync.Mutex
	var rpcOrder []string

	fn.rpc.Handle(l1proto.RPCNodeEnvCreate, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvCreateParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.envCreates = append(fn.envCreates, p)
		fn.mu.Unlock()
		select {
		case envCreateEntered <- struct{}{}:
		default:
		}
		select {
		case <-releaseEnvCreate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return l1proto.EnvCreateResult{
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3Fake",
			Services: []l1proto.VMServiceStatus{
				{Name: "app", Port: 3000, Preview: true, Status: "healthy", Ready: true},
			},
		}, nil
	})
	fn.rpc.Handle(autoproto.RPCNodeRunStart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunStartParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runStarts = append(fn.runStarts, p)
		fn.mu.Unlock()
		orderMu.Lock()
		rpcOrder = append(rpcOrder, "run.start")
		orderMu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	fn.rpc.Handle(autoproto.RPCNodeRunSendMessage, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunMessageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runMsgs = append(fn.runMsgs, p)
		fn.mu.Unlock()
		orderMu.Lock()
		rpcOrder = append(rpcOrder, "run.send_message:"+p.Message)
		orderMu.Unlock()
		return map[string]bool{"ok": true}, nil
	})

	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Payments API",
		"slug":           "payments-api",
		"repo_url":       "https://github.com/acme/payments-api.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, nil, http.StatusCreated)

	ctx := context.Background()
	first, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_prov_queue",
		ProjectSlug:    "payments-api",
		Title:          "Initial provisioning task",
		Prompt:         "Initial task prompt",
		CLIAdapter:     "claude",
		RunMode:        "agent_run",
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("initial LaunchWorkspace: %v", err)
	}

	select {
	case <-envCreateEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for RPCNodeEnvCreate to start")
	}

	// Send follow-ups via LaunchWorkspace, direct SendRunMessage, and POST /api/v1/runs/{id}/messages while provisioning!
	early1, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_prov_queue",
		ProjectSlug:           "payments-api",
		Prompt:                "Early follow-up #1",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("early1 LaunchWorkspace: %v", err)
	}
	if !early1.Reused || early1.Mode != "followup_message" {
		t.Fatalf("expected queued early1 to report followup_message reuse, got %+v", early1)
	}

	ev2, err := s.mod.SendRunMessage(ctx, first.RunID, "Early follow-up #2 via SendRunMessage", true)
	if err != nil || ev2 == nil {
		t.Fatalf("direct SendRunMessage while provisioning failed: err=%v ev=%+v", err, ev2)
	}

	s.doJSON(http.MethodPost, "/api/v1/runs/"+first.RunID+"/messages", map[string]any{
		"message": "Early follow-up #3 via HTTP",
	}, nil, http.StatusOK)

	fn.mu.Lock()
	if len(fn.runStarts) != 0 || len(fn.runMsgs) != 0 {
		fn.mu.Unlock()
		t.Fatalf("expected 0 run RPCs while env creation is gated")
	}
	fn.mu.Unlock()

	// Release environment provisioning and verify RPCNodeRunStart is followed by all 3 queued messages in FIFO order!
	close(releaseEnvCreate)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fn.mu.Lock()
		starts := len(fn.runStarts)
		msgs := len(fn.runMsgs)
		fn.mu.Unlock()
		if starts == 1 && msgs == 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	fn.mu.Lock()
	gotEnvCreates := len(fn.envCreates)
	gotStarts := len(fn.runStarts)
	gotMsgs := len(fn.runMsgs)
	fn.mu.Unlock()
	if gotEnvCreates != 1 || gotStarts != 1 || gotMsgs != 3 {
		t.Fatalf("expected 1 envCreate, 1 runStart, and 3 replayed runMsgs, got env=%d start=%d msgs=%d", gotEnvCreates, gotStarts, gotMsgs)
	}

	orderMu.Lock()
	gotOrder := append([]string(nil), rpcOrder...)
	orderMu.Unlock()
	wantOrder := []string{
		"run.start",
		"run.send_message:Early follow-up #1",
		"run.send_message:Early follow-up #2 via SendRunMessage",
		"run.send_message:Early follow-up #3 via HTTP",
	}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("unexpected RPC replay order: got %v, want %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("RPC replay order[%d] = %q, want %q (full=%v)", i, gotOrder[i], wantOrder[i], gotOrder)
		}
	}
}

func TestStopDuringProvisioningFollowupReplayAbortsRemainingMessagesAndNeverRestartsAgent(t *testing.T) {
	s := newBridgePipeStack(t)
	fn := s.connectNode("node-bridge-stop-1")

	envCreateEntered := make(chan struct{}, 4)
	releaseEnvCreate := make(chan struct{})
	msg1Entered := make(chan struct{}, 1)
	releaseMsg1 := make(chan struct{})

	var orderMu sync.Mutex
	var rpcOrder []string
	record := func(step string) {
		orderMu.Lock()
		rpcOrder = append(rpcOrder, step)
		orderMu.Unlock()
	}

	fn.rpc.Handle(l1proto.RPCNodeEnvCreate, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvCreateParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.envCreates = append(fn.envCreates, p)
		fn.mu.Unlock()
		select {
		case envCreateEntered <- struct{}{}:
		default:
		}
		select {
		case <-releaseEnvCreate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return l1proto.EnvCreateResult{
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3Fake",
		}, nil
	})
	fn.rpc.Handle(autoproto.RPCNodeRunStart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunStartParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runStarts = append(fn.runStarts, p)
		fn.mu.Unlock()
		record("run.start")
		return map[string]bool{"ok": true}, nil
	})
	fn.rpc.Handle(autoproto.RPCNodeRunSendMessage, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunMessageParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runMsgs = append(fn.runMsgs, p)
		fn.mu.Unlock()
		record("send_enter:" + p.Message)
		if p.Message == "msg1" {
			select {
			case msg1Entered <- struct{}{}:
			default:
			}
			<-releaseMsg1
		}
		record("send_exit:" + p.Message)
		return map[string]bool{"ok": true}, nil
	})
	fn.rpc.Handle(autoproto.RPCNodeRunStop, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunActionParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.runStops = append(fn.runStops, p)
		fn.mu.Unlock()
		record("run.stop")
		return map[string]bool{"ok": true}, nil
	})

	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Payments API",
		"slug":           "payments-api",
		"repo_url":       "https://github.com/acme/payments-api.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, nil, http.StatusCreated)

	ctx := context.Background()
	first, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_stop_replay",
		ProjectSlug:    "payments-api",
		Title:          "Stop during replay test",
		Prompt:         "Initial prompt",
		CLIAdapter:     "claude",
		RunMode:        "agent_run",
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("initial LaunchWorkspace: %v", err)
	}

	select {
	case <-envCreateEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for RPCNodeEnvCreate")
	}

	// Queue 3 follow-ups (msg1, msg2, msg3) while provisioning is in flight.
	for _, m := range []string{"msg1", "msg2", "msg3"} {
		if _, sErr := s.mod.SendRunMessage(ctx, first.RunID, m, true); sErr != nil {
			t.Fatalf("queue %s: %v", m, sErr)
		}
	}

	// Unblock env creation so startRunAsync runs RPCNodeRunStart and enters RPCNodeRunSendMessage(msg1).
	close(releaseEnvCreate)
	select {
	case <-msg1Entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for msg1 to enter RPCNodeRunSendMessage")
	}

	// Invoke POST /api/v1/runs/{id}/stop concurrently while msg1 is blocked on the node!
	// Because sendCtx derives from runExecCtx, POST /stop cancels sendCtx immediately,
	// dispatches compensating + explicit RPCNodeRunStop, and returns 200 OK without hanging!
	stopDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+first.RunID+"/stop", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.hub.Handler().ServeHTTP(rec, req)
		stopDone <- rec.Code
	}()

	select {
	case code := <-stopDone:
		if code != http.StatusOK {
			t.Fatalf("POST /api/v1/runs/%s/stop status=%d, want 200", first.RunID, code)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for POST /stop to complete while msg1 was blocked")
	}

	// Unblock msg1 on the mock node and allow background goroutines to settle.
	close(releaseMsg1)
	time.Sleep(40 * time.Millisecond)

	fn.mu.Lock()
	gotMsgs := len(fn.runMsgs)
	gotStops := len(fn.runStops)
	fn.mu.Unlock()
	if gotMsgs != 1 {
		t.Fatalf("expected ONLY msg1 (1 RPCNodeRunSendMessage) and msg2/msg3 dropped on stop, got %d", gotMsgs)
	}
	if gotStops < 1 {
		t.Fatalf("expected >=1 RPCNodeRunStop call (compensating + explicit stop), got %d", gotStops)
	}

	orderMu.Lock()
	gotOrder := append([]string(nil), rpcOrder...)
	orderMu.Unlock()
	if len(gotOrder) < 3 || gotOrder[0] != "run.start" || gotOrder[1] != "send_enter:msg1" {
		t.Fatalf("expected run.start -> send_enter:msg1 before run.stop, got %v", gotOrder)
	}
	sawStopAfterMsg1Enter := false
	for _, step := range gotOrder[2:] {
		if step == "run.stop" {
			sawStopAfterMsg1Enter = true
		}
		if step == "send_enter:msg2" || step == "send_enter:msg3" {
			t.Fatalf("expected msg2/msg3 NEVER to enter RPCNodeRunSendMessage, got %v", gotOrder)
		}
	}
	if !sawStopAfterMsg1Enter {
		t.Fatalf("expected run.stop after send_enter:msg1, got %v", gotOrder)
	}

	stoppedRun, err := s.mod.GetRun(ctx, first.RunID)
	if err != nil || stoppedRun.State != autoproto.RunStateCancelled {
		t.Fatalf("expected run final state=cancelled, got err=%v run=%+v", err, stoppedRun)
	}

	// Simulate a late VM emitStateSync(RunStateRunning) arriving after cancellation (e.g. >2s slow VM start):
	// handleRunStateRPC MUST ignore the stale non-terminal transition (keeping state=cancelled)
	// and dispatch a compensating RPCNodeRunStop!
	fn.mu.Lock()
	stopsBeforeLateSync := len(fn.runStops)
	fn.mu.Unlock()
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: first.RunID,
		EnvID: first.EnvironmentID,
		State: autoproto.RunStateRunning,
	}, nil); err != nil {
		t.Fatalf("late RPCServerRunState call failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fn.mu.Lock()
		curStops := len(fn.runStops)
		fn.mu.Unlock()
		if curStops > stopsBeforeLateSync {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	afterLateSync, err := s.mod.GetRun(ctx, first.RunID)
	if err != nil || afterLateSync.State != autoproto.RunStateCancelled {
		t.Fatalf("expected late running state sync to be ignored on cancelled run, got %+v", afterLateSync)
	}
	fn.mu.Lock()
	stopsAfterLateSync := len(fn.runStops)
	fn.mu.Unlock()
	if stopsAfterLateSync <= stopsBeforeLateSync {
		t.Fatalf("expected compensating RPCNodeRunStop on late running state sync (%d -> %d)", stopsBeforeLateSync, stopsAfterLateSync)
	}

	// Sending another message directly to the cancelled run MUST return 409 Conflict without touching the node!
	s.doJSON(http.MethodPost, "/api/v1/runs/"+first.RunID+"/messages", map[string]any{
		"message": "Should be rejected on cancelled run",
	}, nil, http.StatusConflict)

	// A GitHub PR comment webhook on a PR owned by the cancelled (terminal) run MUST fall through
	// cleanly with 200 OK instead of returning 500 on errRunTerminal!
	prURL := "https://github.com/acme/payments-api/pull/42"
	if err := s.mod.Store().UpdateRunPRURL(ctx, first.RunID, prURL); err != nil {
		t.Fatalf("set pr_url: %v", err)
	}
	ghPayload, _ := json.Marshal(map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":   42,
			"html_url": "https://github.com/acme/payments-api/issues/42",
			"pull_request": map[string]any{
				"html_url": prURL,
			},
		},
		"comment": map[string]any{
			"body": "Follow-up review comment after run was cancelled",
			"user": map[string]any{"login": "alice"},
		},
	})
	ghReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(ghPayload))
	ghReq.Header.Set("Content-Type", "application/json")
	ghReq.Header.Set("X-GitHub-Event", "issue_comment")
	ghRec := httptest.NewRecorder()
	s.hub.Handler().ServeHTTP(ghRec, ghReq)
	if ghRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on GitHub PR comment webhook for terminal run, got %d: %s", ghRec.Code, ghRec.Body.String())
	}

	fn.mu.Lock()
	afterPostStopMsgs := len(fn.runMsgs)
	fn.mu.Unlock()
	if afterPostStopMsgs != 1 {
		t.Fatalf("expected 0 node messages sent to cancelled run, got %d", afterPostStopMsgs)
	}

	// Attach a new run (run_new) onto the SAME reused environment, then send a late running state sync,
	// POST /stop, and DELETE for the old cancelled run (first.RunID): NONE of them may dispatch
	// RPCNodeRunStop while run_new is active on first.EnvironmentID!
	attached, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_stop_replay",
		ProjectSlug:           "payments-api",
		Title:                 "Fresh attached run after stop",
		Prompt:                "New task on reused env",
		CLIAdapter:            "claude",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("attach new run on reused env: %v", err)
	}
	if !attached.Reused || attached.Mode != "attached_run" || attached.RunID == "" || attached.RunID == first.RunID {
		t.Fatalf("expected attached_run with new RunID, got %+v", attached)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		fn.mu.Lock()
		starts := len(fn.runStarts)
		fn.mu.Unlock()
		if starts >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	fn.mu.Lock()
	stopsBeforeOldUpdates := len(fn.runStops)
	fn.mu.Unlock()

	// 1) Late RPCServerRunState(running) from old cancelled run must NOT dispatch compensating stop!
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: first.RunID,
		EnvID: first.EnvironmentID,
		State: autoproto.RunStateRunning,
	}, nil); err != nil {
		t.Fatalf("late state sync for old run while new run active: %v", err)
	}
	// 2) Duplicate POST /stop on old cancelled run must return 200 OK without touching node!
	s.doJSON(http.MethodPost, "/api/v1/runs/"+first.RunID+"/stop", map[string]any{}, nil, http.StatusOK)
	// 3) DELETE old attached/cancelled run (destroy_environment=false) must NOT stop active run_new!
	s.doJSON(http.MethodDelete, "/api/v1/runs/"+first.RunID+"?destroy_environment=false", nil, nil, http.StatusOK)

	time.Sleep(50 * time.Millisecond)
	fn.mu.Lock()
	stopsAfterOldUpdates := len(fn.runStops)
	fn.mu.Unlock()
	if stopsAfterOldUpdates != stopsBeforeOldUpdates {
		t.Fatalf("expected 0 RPCNodeRunStop calls from old run updates while new run %s is active (%d -> %d)",
			attached.RunID, stopsBeforeOldUpdates, stopsAfterOldUpdates)
	}

	// Now transition attached (run_new) to RunStateFailed (simulating a failed CLI turn whose
	// persistent subprocess is still running in the VM) with NO replacement run active yet:
	// POST /api/v1/runs/{attached.RunID}/stop MUST dispatch RPCNodeRunStop(RunID=attached.RunID)
	// and preserve its failed state!
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID:  attached.RunID,
		EnvID:  first.EnvironmentID,
		State:  autoproto.RunStateFailed,
		Reason: "cli result error while process still alive",
	}, nil); err != nil {
		t.Fatalf("transition attached run to failed: %v", err)
	}

	fn.mu.Lock()
	stopsBeforeFailedStop := len(fn.runStops)
	fn.mu.Unlock()

	var stoppedFailedRun struct {
		ID    string             `json:"id"`
		State autoproto.RunState `json:"state"`
	}
	s.doJSON(http.MethodPost, "/api/v1/runs/"+attached.RunID+"/stop", map[string]any{"force": true}, &stoppedFailedRun, http.StatusOK)
	if stoppedFailedRun.State != autoproto.RunStateFailed {
		t.Fatalf("expected stopping a failed run to preserve state=failed, got %q", stoppedFailedRun.State)
	}

	fn.mu.Lock()
	stopsAfterFailedStop := len(fn.runStops)
	var lastStop autoproto.RunActionParams
	if stopsAfterFailedStop > 0 {
		lastStop = fn.runStops[stopsAfterFailedStop-1]
	}
	fn.mu.Unlock()
	if stopsAfterFailedStop != stopsBeforeFailedStop+1 || lastStop.RunID != attached.RunID {
		t.Fatalf("expected 1 RPCNodeRunStop with RunID=%s for failed run without replacement (%d -> %d, last=%+v)",
			attached.RunID, stopsBeforeFailedStop, stopsAfterFailedStop, lastStop)
	}

	// Once a replacement run is attached onto that same environment, POST /stop on the failed
	// attached.RunID returns 200 OK with ZERO RPCNodeRunStop calls!
	replacement, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_stop_replay",
		ProjectSlug:           "payments-api",
		Title:                 "Replacement after failed run",
		Prompt:                "Retry after failed run",
		CLIAdapter:            "claude",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         attached.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil || replacement.RunID == "" || replacement.RunID == attached.RunID {
		t.Fatalf("attach replacement run after failed run: err=%v out=%+v", err, replacement)
	}
	s.doJSON(http.MethodPost, "/api/v1/runs/"+attached.RunID+"/stop", map[string]any{}, nil, http.StatusOK)
	fn.mu.Lock()
	stopsAfterReplacement := len(fn.runStops)
	fn.mu.Unlock()
	if stopsAfterReplacement != stopsAfterFailedStop {
		t.Fatalf("expected 0 RPCNodeRunStop calls when stopping old failed run while replacement %s is active (%d -> %d)",
			replacement.RunID, stopsAfterFailedStop, stopsAfterReplacement)
	}
}

func TestLaunchWorkspaceRepoURLProjectMatchBranchOverridesAndPRURLLinking(t *testing.T) {
	s := newBridgePipeStack(t)
	fn := s.connectNode("node-bridge-gh-1")

	// Register two projects: first is "legacy-monolith", second is "checkout-worker".
	// Launching with ProjectSlug="auto" and RepoURL="https://github.com/acme/checkout-worker.git"
	// MUST select "checkout-worker" rather than falling back to projects[0]!
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Legacy Monolith",
		"slug":           "legacy-monolith",
		"repo_url":       "https://github.com/acme/legacy-monolith.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, nil, http.StatusCreated)

	var targetProj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Checkout Worker",
		"slug":           "checkout-worker",
		"repo_url":       "https://github.com/acme/checkout-worker.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, &targetProj, http.StatusCreated)

	ctx := context.Background()
	prURL := "https://github.com/acme/checkout-worker/pull/88"
	out, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "thr_gh_pr_88",
		ProjectSlug:    "auto",
		Title:          "Resolve checkout-worker #88",
		Prompt:         "Address PR review comments and fix CI failure on feat/pr-88",
		CLIAdapter:     "claude",
		RunMode:        "agent_run",
		RepoURL:        "https://github.com/acme/checkout-worker.git",
		Branch:         "feat/pr-88",
		PRURL:          prURL,
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace with RepoURL/Branch/PRURL: %v", err)
	}
	if out.ProjectID != targetProj.ID || out.ProjectSlug != "checkout-worker" {
		t.Fatalf("expected auto RepoURL match to pick checkout-worker (%s), got %+v", targetProj.ID, out)
	}

	// Verify the provisioned environment checked out Branch="feat/pr-88" via BranchOverrides!
	env, err := s.hub.GetEnvironment(ctx, out.EnvironmentID)
	if err != nil || env == nil {
		t.Fatalf("GetEnvironment %s: %v", out.EnvironmentID, err)
	}
	if len(env.Repos) != 1 || env.Repos[0].Branch != "feat/pr-88" {
		t.Fatalf("expected environment repo branch=feat/pr-88, got %+v", env.Repos)
	}

	// Verify AgentRun has PRURL persisted immediately so GitHub PR webhooks also route to it!
	run, err := s.mod.GetRun(ctx, out.RunID)
	if err != nil || run == nil {
		t.Fatalf("GetRun %s: %v", out.RunID, err)
	}
	if run.PRURL != prURL {
		t.Fatalf("expected run.PRURL=%q, got %q", prURL, run.PRURL)
	}

	// Wait for initial run to reach running, mark it completed, then attach a follow-up run with an updated PRURL.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r, gErr := s.mod.GetRun(ctx, out.RunID); gErr == nil && r != nil && r.State == autoproto.RunStateRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = fn
	if err := s.mod.Store().UpdateRunState(ctx, out.RunID, autoproto.RunStateCompleted, ""); err != nil {
		t.Fatalf("complete run: %v", err)
	}
	s.mod.releaseRunLease(ctx, out.RunID, out.EnvironmentID, true)

	prURL2 := "https://github.com/acme/checkout-worker/pull/89"
	attached, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "thr_gh_pr_88",
		ProjectSlug:           "checkout-worker",
		Title:                 "Attached PR task",
		Prompt:                "Address follow-up review on PR #89",
		CLIAdapter:            "claude",
		RunMode:               "agent_run",
		PRURL:                 prURL2,
		ExistingEnvironmentID: out.EnvironmentID,
		ExistingRunID:         out.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("attached LaunchWorkspace: %v", err)
	}
	if attached.Mode != "attached_run" {
		t.Fatalf("expected attached_run, got %+v", attached)
	}
	attachedRun, err := s.mod.GetRun(ctx, attached.RunID)
	if err != nil || attachedRun.PRURL != prURL2 {
		t.Fatalf("expected attachedRun.PRURL=%q, got err=%v run=%+v", prURL2, err, attachedRun)
	}
}

func TestInspectWorkspaceLinkPhaseDerivationActivityAndRunObserver(t *testing.T) {
	s := newBridgePipeStack(t)
	ctx := context.Background()

	// 1. Verify RunBroker.RegisterObserver receives PublishRun & PublishEvent and unsubscribes cleanly.
	var obsMu sync.Mutex
	var observed []RunStreamEnvelope
	unsub := s.mod.Broker().RegisterObserver(func(env RunStreamEnvelope) {
		obsMu.Lock()
		observed = append(observed, env)
		obsMu.Unlock()
	})

	// Seed project + Layer-1 environment directly in store so we can deterministically step through all states.
	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Capim Backend",
		"slug":           "capim-backend",
		"repo_url":       "https://github.com/capim/capim-backend.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, &proj, http.StatusCreated)

	now := time.Now().UTC()
	env := l1store.Environment{
		ID:          "env_live_inspect_1",
		ProjectID:   proj.ID,
		Name:        "pr-412-fix",
		Provider:    "tart",
		RuntimeType: "vm",
		State:       l1proto.EnvStateCreating,
		Persistent:  true,
		Repos: []l1store.EnvironmentRepo{{
			Name:          "capim-backend",
			URL:           "https://github.com/capim/capim-backend.git",
			Branch:        "fix/pr-412",
			DefaultBranch: "main",
			Primary:       true,
		}},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.hub.Store().CreateEnvironment(ctx, env); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}

	// Environment-only while creating -> phase="provisioning", is_active=true, is_working=true.
	insEnvCreating := s.mod.InspectWorkspaceLink(ctx, "", "auto", env.ID, "", "thr_412")
	if insEnvCreating.Phase != "provisioning" || !insEnvCreating.IsActive || !insEnvCreating.IsWorking {
		t.Fatalf("expected creating env -> provisioning active+working, got %+v", insEnvCreating)
	}
	if insEnvCreating.ProjectSlug != "capim-backend" || insEnvCreating.Branch != "fix/pr-412" {
		t.Fatalf("expected project_slug=capim-backend branch=fix/pr-412, got %+v", insEnvCreating)
	}
	if insEnvCreating.ActivitySummary != "Provisioning VM & preparing repository..." {
		t.Fatalf("unexpected creating fallback summary: %q", insEnvCreating.ActivitySummary)
	}

	// Environment-only running -> phase="environment_ready", is_active=true, is_working=false.
	if err := s.hub.Store().UpdateEnvironmentState(ctx, env.ID, l1proto.EnvStateRunning, "", "", ""); err != nil {
		t.Fatalf("UpdateEnvironmentState running: %v", err)
	}
	insEnvReady := s.mod.InspectWorkspaceLink(ctx, proj.ID, "", env.ID, "", "thr_412")
	if insEnvReady.Phase != "environment_ready" || !insEnvReady.IsActive || insEnvReady.IsWorking {
		t.Fatalf("expected environment_ready active && !working, got %+v", insEnvReady)
	}

	// Create Run 1 in provisioning -> phase="provisioning".
	run1 := autostore.AgentRun{
		ID:            "run_live_1",
		EnvironmentID: env.ID,
		ProjectID:     proj.ID,
		TriggerType:   "brain_thread",
		TriggerRef:    "thr_412",
		Title:         "Fix PR #412 Rubocop & specs",
		Prompt:        "Fix failing specs",
		CLIAdapter:    "claude-code",
		State:         autoproto.RunStateProvisioning,
		PRURL:         "https://github.com/capim/capim-backend/pull/412",
		CreatedAt:     now,
	}
	if err := s.mod.Store().CreateRun(ctx, run1); err != nil {
		t.Fatalf("CreateRun run1: %v", err)
	}
	s.mod.Broker().PublishRun(&run1)

	insProv := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run1.ID, "thr_412")
	if insProv.Phase != "provisioning" || !insProv.IsActive || !insProv.IsWorking {
		t.Fatalf("expected run provisioning -> phase=provisioning, got %+v", insProv)
	}

	// Transition Run 1 to running + emit tool_call event -> phase="running" with tool summary.
	if err := s.mod.Store().UpdateRunState(ctx, run1.ID, autoproto.RunStateRunning, ""); err != nil {
		t.Fatalf("UpdateRunState running: %v", err)
	}
	tcEv, err := s.mod.Store().AppendRunEvent(ctx, run1.ID, autoproto.EventToolCall, json.RawMessage(`{"name":"Bash","input":{"command":"bundle exec rspec spec/services/payment_spec.rb"}}`))
	if err != nil {
		t.Fatalf("AppendRunEvent tool_call: %v", err)
	}
	// Pass empty RunID inside event copy to verify PublishEvent populates Event.RunID for observers.
	evNoRunID := *tcEv
	evNoRunID.RunID = ""
	s.mod.Broker().PublishEvent(run1.ID, &evNoRunID)

	insRunning := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run1.ID, "thr_412")
	if insRunning.Phase != "running" || !insRunning.IsActive || !insRunning.IsWorking {
		t.Fatalf("expected phase=running active+working, got %+v", insRunning)
	}
	if insRunning.ActivitySummary != "Bash: bundle exec rspec spec/services/payment_spec.rb" {
		t.Fatalf("unexpected tool_call activity_summary: %q", insRunning.ActivitySummary)
	}

	// Transition Run 1 to needs_human + emit human_request -> PendingHumanQuestion & ActivitySummary populated.
	if _, err := s.mod.Store().AppendRunEvent(ctx, run1.ID, autoproto.EventHumanRequest, json.RawMessage(`{"request_id":"req_1","question":"Devo fazer force-push na branch fix/pr-412 ou criar commit incremental?"}`)); err != nil {
		t.Fatalf("AppendRunEvent human_request: %v", err)
	}
	if err := s.mod.Store().UpdateRunState(ctx, run1.ID, autoproto.RunStateNeedsHuman, "req_1"); err != nil {
		t.Fatalf("UpdateRunState needs_human: %v", err)
	}
	insHuman := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run1.ID, "thr_412")
	if insHuman.Phase != "needs_human" || !insHuman.IsActive || !insHuman.IsWorking {
		t.Fatalf("expected phase=needs_human active+working, got %+v", insHuman)
	}
	if insHuman.PendingHumanQuestion != "Devo fazer force-push na branch fix/pr-412 ou criar commit incremental?" {
		t.Fatalf("unexpected pending_human_question: %q", insHuman.PendingHumanQuestion)
	}

	// Transition Run 1 to ready_for_review -> is_active=true, is_working=false.
	if _, err := s.mod.Store().AppendRunEvent(ctx, run1.ID, autoproto.EventProgress, json.RawMessage(`{"summary":"All 42 specs green; ready for PR review"}`)); err != nil {
		t.Fatalf("AppendRunEvent progress: %v", err)
	}
	if err := s.mod.Store().UpdateRunState(ctx, run1.ID, autoproto.RunStateReadyForReview, ""); err != nil {
		t.Fatalf("UpdateRunState ready_for_review: %v", err)
	}
	insReview := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run1.ID, "thr_412")
	if insReview.Phase != "ready_for_review" || !insReview.IsActive || insReview.IsWorking {
		t.Fatalf("expected phase=ready_for_review active && !working, got %+v", insReview)
	}
	if insReview.ActivitySummary != "All 42 specs green; ready for PR review" {
		t.Fatalf("unexpected progress activity_summary: %q", insReview.ActivitySummary)
	}

	// Transition Run 1 to completed -> phase="completed", is_active=false, is_working=false, FinishedAt != "".
	if err := s.mod.Store().UpdateRunState(ctx, run1.ID, autoproto.RunStateCompleted, ""); err != nil {
		t.Fatalf("UpdateRunState completed: %v", err)
	}
	insCompleted := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run1.ID, "thr_412")
	if insCompleted.Phase != "completed" || insCompleted.IsActive || insCompleted.IsWorking || insCompleted.FinishedAt == "" {
		t.Fatalf("expected phase=completed inactive+finished_at, got %+v", insCompleted)
	}

	// Start a second run directly on the same environment (simulating user starting Run 2 from Autonomous UI),
	// while Brain's stored link still passes run1.ID -> InspectWorkspaceLink MUST track the newer Run 2!
	run2 := autostore.AgentRun{
		ID:            "run_live_2",
		EnvironmentID: env.ID,
		ProjectID:     proj.ID,
		TriggerType:   "ui",
		Title:         "Second run on same VM",
		Prompt:        "Run rubocop",
		CLIAdapter:    "codex",
		State:         autoproto.RunStateFailed,
		CreatedAt:     now.Add(time.Second),
	}
	if err := s.mod.Store().CreateRun(ctx, run2); err != nil {
		t.Fatalf("CreateRun run2: %v", err)
	}
	if _, err := s.mod.Store().AppendRunEvent(ctx, run2.ID, autoproto.EventError, json.RawMessage(`{"message":"Rubocop offenses detected in payment_service.rb"}`)); err != nil {
		t.Fatalf("AppendRunEvent error: %v", err)
	}
	insFailed := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run1.ID, "thr_412")
	if insFailed.RunID != run2.ID || insFailed.Phase != "failed" || insFailed.IsActive || insFailed.IsWorking {
		t.Fatalf("expected latest run2 phase=failed, got %+v", insFailed)
	}
	if insFailed.ActivitySummary != "Rubocop offenses detected in payment_service.rb" {
		t.Fatalf("unexpected failed activity_summary: %q", insFailed.ActivitySummary)
	}

	// Destroy the VM -> phase MUST become "inactive" (never stuck in failed/completed/active_workspace!).
	if err := s.hub.Store().UpdateEnvironmentState(ctx, env.ID, l1proto.EnvStateDestroyed, "", "", ""); err != nil {
		t.Fatalf("UpdateEnvironmentState destroyed: %v", err)
	}
	insDestroyed := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", env.ID, run2.ID, "thr_412")
	if insDestroyed.Phase != "inactive" || insDestroyed.IsActive || insDestroyed.IsWorking {
		t.Fatalf("expected destroyed VM -> phase=inactive, got %+v", insDestroyed)
	}

	// Missing VM ID -> environment_state="missing", phase="inactive".
	insMissing := s.mod.InspectWorkspaceLink(ctx, proj.ID, "capim-backend", "env_does_not_exist", "", "thr_missing")
	if insMissing.EnvironmentState != "missing" || insMissing.Phase != "inactive" {
		t.Fatalf("expected missing VM -> environment_state=missing phase=inactive, got %+v", insMissing)
	}

	// Verify observer saw both PublishRun and PublishEvent with populated RunID, and stops after unsub().
	obsMu.Lock()
	obsCountBeforeUnsub := len(observed)
	var sawRun, sawEventWithRunID bool
	for _, item := range observed {
		if item.Run != nil && item.Run.ID == run1.ID {
			sawRun = true
		}
		if item.Event != nil && item.Event.RunID == run1.ID {
			sawEventWithRunID = true
		}
	}
	obsMu.Unlock()
	if !sawRun || !sawEventWithRunID {
		t.Fatalf("expected observer to capture run and event with RunID=%s, got %d items", run1.ID, obsCountBeforeUnsub)
	}

	unsub()
	s.mod.Broker().PublishRun(&run2)
	obsMu.Lock()
	obsCountAfterUnsub := len(observed)
	obsMu.Unlock()
	if obsCountAfterUnsub != obsCountBeforeUnsub {
		t.Fatalf("expected observer not invoked after unsub (%d -> %d)", obsCountBeforeUnsub, obsCountAfterUnsub)
	}
}

func TestLaunchWorkspacePRBranchGuardrailAndRunGitIdentity(t *testing.T) {
	s := newBridgePipeStack(t)
	fn := s.connectNode("node-pr-guardrail-1")
	fn.rpc.Handle(l1proto.RPCNodeEnvHibernate, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	fn.rpc.Handle(l1proto.RPCNodeEnvResume, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvResumeParams
		_ = json.Unmarshal(params, &p)
		return l1proto.EnvResumeResult{
			OK:               true,
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3FakeResumed",
		}, nil
	})

	// Configure Git Commit Identity via Layer-1 settings endpoint.
	var savedID hub.GitIdentityStatus
	s.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "Gustavo Brancaglione",
		"email": "45099000+gbrancaglione@users.noreply.github.com",
	}, &savedID, http.StatusOK)
	if savedID.Source != hub.GitIdentitySourceVault {
		t.Fatalf("expected source=vault, got %+v", savedID)
	}

	// 1. Registered project `capim-backend` with default_branch="main" + PR branch "prometeu/prego-longo-3428".
	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Capim Backend",
		"slug":           "capim-backend",
		"repo_url":       "https://github.com/capim/capim-backend.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, &proj, http.StatusCreated)

	ctx := context.Background()
	const prBranch = "prometeu/prego-longo-3428"

	outProj, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:    "th_pr_7379",
		ProjectSlug: "capim-backend",
		Title:       "Review PR #7379",
		Prompt:      "Fix PR #7379 comments and push",
		CLIAdapter:  "claude-code",
		RunMode:     "agent_run",
		RepoURL:     "https://github.com/capim/capim-backend.git",
		Branch:      prBranch,
		PRURL:       "https://github.com/capim/capim-backend/pull/7379",
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace(project): %v", err)
	}

	waitForRunState := func(runID string, want autoproto.RunState) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if r, rErr := s.mod.GetRun(ctx, runID); rErr == nil && r != nil && r.State == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for run %s to reach %s", runID, want)
	}
	waitForRunState(outProj.RunID, autoproto.RunStateRunning)

	fn.mu.Lock()
	if len(fn.envCreates) != 1 || len(fn.runStarts) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 envCreate and 1 runStart, got creates=%d starts=%d", len(fn.envCreates), len(fn.runStarts))
	}
	ec1 := fn.envCreates[0]
	rs1 := fn.runStarts[0]
	fn.mu.Unlock()

	if ec1.DefaultBranch != "main" {
		t.Fatalf("project PR launch: expected EnvCreateParams.DefaultBranch=\"main\", got %q", ec1.DefaultBranch)
	}
	if ec1.BranchName != prBranch {
		t.Fatalf("project PR launch: expected EnvCreateParams.BranchName=%q, got %q", prBranch, ec1.BranchName)
	}
	if slices.Contains(ec1.ProtectBranches, prBranch) {
		t.Fatalf("project PR launch: PR branch %q must NOT be in ProtectBranches: %v", prBranch, ec1.ProtectBranches)
	}
	if ec1.Env["GIT_CONFIG_GLOBAL"] != hub.VMRuntimeGitConfigPath ||
		ec1.Env["GIT_AUTHOR_NAME"] != "Gustavo Brancaglione" ||
		ec1.Env["GIT_AUTHOR_EMAIL"] != "45099000+gbrancaglione@users.noreply.github.com" {
		t.Fatalf("project PR launch: missing git identity in EnvCreateParams.Env: %+v", ec1.Env)
	}
	if rs1.Env["GIT_AUTHOR_NAME"] != "Gustavo Brancaglione" ||
		rs1.Env["GIT_AUTHOR_EMAIL"] != "45099000+gbrancaglione@users.noreply.github.com" ||
		rs1.Env["GIT_COMMITTER_NAME"] != "Gustavo Brancaglione" ||
		rs1.Env["GIT_COMMITTER_EMAIL"] != "45099000+gbrancaglione@users.noreply.github.com" {
		t.Fatalf("project PR launch: missing git identity in RunStartParams.Env: %+v", rs1.Env)
	}

	// Transition run to ready_for_review, hibernate the VM, update git identity in Settings,
	// then send follow-up message -> deliverMessageToRun auto-resumes VM and re-dispatches
	// RPCNodeRunStart with updated identity!
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: outProj.RunID,
		EnvID: outProj.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("RPCServerRunState ready_for_review: %v", err)
	}
	if _, err := s.hub.HibernateEnvironment(ctx, outProj.EnvironmentID, "idle_test", false); err != nil {
		t.Fatalf("HibernateEnvironment: %v", err)
	}
	s.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "Gustavo Resumed Run",
		"email": "resumed@capim.com.br",
	}, nil, http.StatusOK)

	if _, err := s.mod.SendRunMessage(ctx, outProj.RunID, "Push the fix now", true); err != nil {
		t.Fatalf("SendRunMessage after hibernate: %v", err)
	}
	fn.mu.Lock()
	if len(fn.runStarts) != 2 {
		fn.mu.Unlock()
		t.Fatalf("expected 2nd RPCNodeRunStart on resume, got %d", len(fn.runStarts))
	}
	rsResume := fn.runStarts[1]
	fn.mu.Unlock()
	if rsResume.Env["GIT_AUTHOR_NAME"] != "Gustavo Resumed Run" ||
		rsResume.Env["GIT_AUTHOR_EMAIL"] != "resumed@capim.com.br" ||
		rsResume.Env["GIT_COMMITTER_NAME"] != "Gustavo Resumed Run" ||
		rsResume.Env["GIT_COMMITTER_EMAIL"] != "resumed@capim.com.br" {
		t.Fatalf("resumed RunStartParams missing updated git identity: %+v", rsResume.Env)
	}

	// 2. Ad-hoc repo launch (`proj == nil`) in both `agent_run` and `environment_only` modes keeps DefaultBranch="main".
	outAdHocRun, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID: "th_adhoc_run",
		Title:    "Ad-hoc PR Run",
		Prompt:   "Fix ad-hoc PR",
		RunMode:  "agent_run",
		RepoURL:  "https://github.com/other-org/unregistered-repo.git",
		Branch:   prBranch,
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace(ad-hoc agent_run): %v", err)
	}
	waitForRunState(outAdHocRun.RunID, autoproto.RunStateRunning)

	outAdHocEnv, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID: "th_adhoc_env",
		Title:    "Ad-hoc PR Env",
		RunMode:  "environment_only",
		RepoURL:  "https://github.com/other-org/unregistered-env-repo.git",
		Branch:   prBranch,
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace(ad-hoc environment_only): %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e, gErr := s.hub.GetEnvironment(ctx, outAdHocEnv.EnvironmentID); gErr == nil && e != nil && e.State == l1proto.EnvStateRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	fn.mu.Lock()
	if len(fn.envCreates) != 3 {
		fn.mu.Unlock()
		t.Fatalf("expected 3 total envCreates, got %d", len(fn.envCreates))
	}
	ecAdHocRun := fn.envCreates[1]
	ecAdHocEnv := fn.envCreates[2]
	fn.mu.Unlock()

	if ecAdHocRun.RepoURL != "https://github.com/other-org/unregistered-repo.git" {
		t.Fatalf("ad-hoc agent_run: expected RepoURL=%q, got %q", "https://github.com/other-org/unregistered-repo.git", ecAdHocRun.RepoURL)
	}
	if ecAdHocEnv.RepoURL != "https://github.com/other-org/unregistered-env-repo.git" {
		t.Fatalf("ad-hoc environment_only: expected RepoURL=%q, got %q", "https://github.com/other-org/unregistered-env-repo.git", ecAdHocEnv.RepoURL)
	}
	for label, ec := range map[string]l1proto.EnvCreateParams{
		"ad-hoc agent_run":        ecAdHocRun,
		"ad-hoc environment_only": ecAdHocEnv,
	} {
		if ec.DefaultBranch != "main" {
			t.Fatalf("%s: expected DefaultBranch=\"main\", got %q", label, ec.DefaultBranch)
		}
		if ec.BranchName != prBranch {
			t.Fatalf("%s: expected BranchName=%q, got %q", label, prBranch, ec.BranchName)
		}
		if slices.Contains(ec.ProtectBranches, prBranch) {
			t.Fatalf("%s: PR branch %q must NOT be in ProtectBranches: %v", label, prBranch, ec.ProtectBranches)
		}
	}
}

func TestInspectWorkspaceLinkStaleNeedsHumanHistoricalRequestHibernatedAndMultiTurnStartedAt(t *testing.T) {
	s := newBridgePipeStack(t)
	ctx := context.Background()

	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Capim Backend",
		"slug":           "capim-backend",
		"repo_url":       "https://github.com/capimbr/capim-backend.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, &proj, http.StatusCreated)

	turn1Start := time.Date(2026, 12, 20, 3, 37, 22, 0, time.UTC)
	env := l1store.Environment{
		ID:          "env_2c99d7c5778d",
		ProjectID:   proj.ID,
		Name:        "capim-pr-7379",
		Provider:    "tart",
		RuntimeType: "vm",
		State:       l1proto.EnvStateRunning,
		Persistent:  true,
		Repos: []l1store.EnvironmentRepo{{
			Name:          "capim-backend",
			URL:           "https://github.com/capimbr/capim-backend.git",
			Branch:        "prometeu/prego-longo-3428",
			DefaultBranch: "main",
			Primary:       true,
		}},
		CreatedAt: turn1Start,
		UpdatedAt: turn1Start,
	}
	if err := s.hub.Store().CreateEnvironment(ctx, env); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}

	run := autostore.AgentRun{
		ID:             "run_7454edb0c6cb",
		EnvironmentID:  env.ID,
		ProjectID:      proj.ID,
		TriggerType:    "brain_thread",
		TriggerRef:     "thr_86a4e1a0b6a748db",
		Title:          "Review PR #7379",
		Prompt:         "Fix specs on PR #7379",
		CLIAdapter:     "claude-code",
		State:          autoproto.RunStateReadyForReview,
		TakeoverActive: true, // Leaked VNC takeover flag on a ready_for_review run!
		PRURL:          "https://github.com/capimbr/capim-backend/pull/7379",
		StartedAt:      &turn1Start,
		CreatedAt:      turn1Start,
	}
	if err := s.mod.Store().CreateRun(ctx, run); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	db := s.mod.Store().Base().DB()
	// Pin SQLite DEFAULT 'now' created_at/updated_at/last_activity_at columns to turn1Start so historical timestamps are deterministic regardless of wall clock.
	if _, err := db.ExecContext(ctx, `UPDATE environments SET created_at = ?, updated_at = ?, last_activity_at = ? WHERE id = ?`,
		turn1Start.Format(time.RFC3339Nano), turn1Start.Format(time.RFC3339Nano), turn1Start.Format(time.RFC3339Nano), env.ID); err != nil {
		t.Fatalf("pin env timestamps: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE agent_runs SET created_at = ? WHERE id = ?`,
		turn1Start.Format(time.RFC3339Nano), run.ID); err != nil {
		t.Fatalf("pin run created_at: %v", err)
	}
	seq := int64(0)
	insertTimedEvent := func(evType autoproto.EventType, ts time.Time, payload any) {
		t.Helper()
		seq++
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO run_events (run_id, seq, type, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, run.ID, seq, string(evType), string(b), ts.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("insert timed run_event seq=%d: %v", seq, err)
		}
	}

	// Turn 1: initial run at 03:37:22Z -> ready_for_review at 03:40:00Z.
	insertTimedEvent(autoproto.EventStateChange, turn1Start, map[string]any{"state": "running"})
	insertTimedEvent(autoproto.EventAssistantMessage, turn1Start.Add(2*time.Minute), map[string]any{"text": "Initial PR changes ready."})
	insertTimedEvent(autoproto.EventStateChange, turn1Start.Add(3*time.Minute), map[string]any{"state": "ready_for_review"})

	// Verify Turn-1-only run falls back to run.StartedAt cleanly.
	insTurn1 := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insTurn1.StartedAt != turn1Start.Format(time.RFC3339) {
		t.Fatalf("expected Turn-1-only StartedAt=%s, got %q", turn1Start.Format(time.RFC3339), insTurn1.StartedAt)
	}

	// Turn 2 (12:15Z): historical Antigravity auth_login human_request + auth expiry progress + human_reply -> ready_for_review.
	authAt := time.Date(2026, 12, 20, 12, 15, 14, 0, time.UTC)
	insertTimedEvent(autoproto.EventHumanRequest, authAt, map[string]any{
		"request_id": "agy-auth-44890866",
		"kind":       "auth_login",
		"question":   "Sign in with your Google account to authenticate Antigravity.",
	})
	insertTimedEvent(autoproto.EventProgress, authAt.Add(10*time.Second), map[string]any{
		"phase":   "auth",
		"summary": "Google Antigravity sign-in link expired; generated a fresh link",
	})
	insertTimedEvent(autoproto.EventHumanReply, authAt.Add(36*time.Second), map[string]any{
		"request_id": "agy-auth-44890866",
		"reply":      "Authorization code submitted (redacted)",
		"redacted":   true,
		"kind":       "auth_login",
	})
	insertTimedEvent(autoproto.EventStateChange, authAt.Add(60*time.Second), map[string]any{"state": "ready_for_review"})

	// VNC takeover click at 13:08:32Z while ready_for_review.
	insertTimedEvent(autoproto.EventTakeoverChange, time.Date(2026, 12, 20, 13, 8, 32, 0, time.UTC), map[string]any{"active": true})

	// Turn 6 (22:46:35Z -> 22:46:42Z, 7s duration) with >20 tool_call events so start of turn is outside a 15-event tail!
	turn6Start := time.Date(2026, 12, 20, 22, 46, 35, 0, time.UTC)
	turn6End := time.Date(2026, 12, 20, 22, 46, 42, 0, time.UTC)
	insertTimedEvent(autoproto.EventStateChange, turn6Start, map[string]any{"state": "running"})
	insertTimedEvent(autoproto.EventUserMessage, turn6Start, map[string]any{"message": "Force-push it"})
	for i := 0; i < 20; i++ {
		insertTimedEvent(autoproto.EventToolCall, turn6Start.Add(time.Duration(i)*100*time.Millisecond), map[string]any{
			"name":  "Bash",
			"input": map[string]any{"command": "git status"},
		})
	}
	insertTimedEvent(autoproto.EventAssistantMessage, turn6Start.Add(6*time.Second), map[string]any{
		"text": "Signed and force-pushed the last 2 commits to prometeu/prego-longo-3428.",
	})
	insertTimedEvent(autoproto.EventStateChange, turn6End, map[string]any{"state": "ready_for_review"})

	// 1. Case 1: ready_for_review + takeover_active=true + historical answered auth_login human_request:
	//    MUST derive phase="ready_for_review", is_working=false, pending_human_question="",
	//    activity_summary from latest assistant message, and StartedAt from Turn 6 (22:46:35Z, NOT 03:37:22Z)!
	phase, isActive, isWorking := DeriveWorkspacePhase("running", true, autoproto.RunStateReadyForReview, true)
	if phase != "ready_for_review" || !isActive || isWorking {
		t.Fatalf("DeriveWorkspacePhase(running, ready_for_review, takeover=true) = (%q, %v, %v), want (ready_for_review, true, false)",
			phase, isActive, isWorking)
	}

	insReady := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insReady.Phase != "ready_for_review" || !insReady.IsActive || insReady.IsWorking {
		t.Fatalf("expected ready_for_review active && !working, got %+v", insReady)
	}
	if insReady.PendingHumanQuestion != "" {
		t.Fatalf("expected empty pending_human_question on ready_for_review run, got %q", insReady.PendingHumanQuestion)
	}
	if insReady.ActivitySummary != "Signed and force-pushed the last 2 commits to prometeu/prego-longo-3428." {
		t.Fatalf("expected latest assistant activity_summary, got %q", insReady.ActivitySummary)
	}
	if insReady.StartedAt != turn6Start.Format(time.RFC3339) || insReady.UpdatedAt != turn6End.Format(time.RFC3339) {
		t.Fatalf("expected multi-turn StartedAt=%s UpdatedAt=%s (7s turn), got StartedAt=%q UpdatedAt=%q",
			turn6Start.Format(time.RFC3339), turn6End.Format(time.RFC3339), insReady.StartedAt, insReady.UpdatedAt)
	}

	// Also verify stale progress(phase:"auth") is skipped when a newer state_change(ready_for_review) exists
	// even if no assistant_message followed an auth progress event.
	insertTimedEvent(autoproto.EventProgress, turn6End.Add(time.Second), map[string]any{
		"phase":   "auth",
		"summary": "Google Antigravity sign-in link expired",
	})
	insertTimedEvent(autoproto.EventStateChange, turn6End.Add(2*time.Second), map[string]any{"state": "ready_for_review"})
	insAfterStaleAuthProg := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insAfterStaleAuthProg.ActivitySummary != "Signed and force-pushed the last 2 commits to prometeu/prego-longo-3428." {
		t.Fatalf("expected stale auth progress to be skipped after ready_for_review, got %q", insAfterStaleAuthProg.ActivitySummary)
	}

	// 2. Case 2: Genuine needs_human with PendingHumanRequestID matches ONLY the active request_id
	//    (and defensive empty PendingHumanRequestID rejects superseded requests while accepting unanswered ones).
	if err := s.mod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateNeedsHuman, ""); err != nil {
		t.Fatalf("UpdateRunState needs_human empty reqID: %v", err)
	}
	insDefensiveSuperseded := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insDefensiveSuperseded.PendingHumanQuestion != "" {
		t.Fatalf("expected superseded historical human_request to be rejected when PendingHumanRequestID is empty, got %q",
			insDefensiveSuperseded.PendingHumanQuestion)
	}

	activeQAt := turn6End.Add(10 * time.Second)
	insertTimedEvent(autoproto.EventHumanRequest, activeQAt, map[string]any{
		"request_id": "req_active_7379",
		"question":   "Posso atualizar a migration antes do merge?",
	})
	// Push >25 log events after the active human_request so SQL fallback by request_id is also exercised!
	for i := 0; i < 28; i++ {
		insertTimedEvent(autoproto.EventLog, activeQAt.Add(time.Duration(i+1)*10*time.Millisecond), map[string]any{
			"stream": "stdout",
			"text":   "waiting for human response...",
		})
	}
	if err := s.mod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateNeedsHuman, "req_nonexistent"); err != nil {
		t.Fatalf("UpdateRunState mismatched reqID: %v", err)
	}
	insMismatchedReq := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insMismatchedReq.PendingHumanQuestion != "" {
		t.Fatalf("expected mismatched PendingHumanRequestID not to match other human_request, got %q", insMismatchedReq.PendingHumanQuestion)
	}

	if err := s.mod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateNeedsHuman, "req_active_7379"); err != nil {
		t.Fatalf("UpdateRunState matching reqID: %v", err)
	}
	insGenuineHuman := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insGenuineHuman.Phase != "needs_human" || !insGenuineHuman.IsActive || !insGenuineHuman.IsWorking {
		t.Fatalf("expected genuine needs_human active+working, got %+v", insGenuineHuman)
	}
	if insGenuineHuman.PendingHumanQuestion != "Posso atualizar a migration antes do merge?" {
		t.Fatalf("expected matching pending_human_question, got %q", insGenuineHuman.PendingHumanQuestion)
	}

	// 3. Case 3: ready_for_review (and cancelled) on hibernated / hibernating environment -> phase="hibernated", is_active=false, is_working=false.
	if err := s.mod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateReadyForReview, ""); err != nil {
		t.Fatalf("UpdateRunState ready_for_review: %v", err)
	}
	if err := s.hub.Store().UpdateEnvironmentState(ctx, env.ID, l1proto.EnvStateHibernated, "", "", ""); err != nil {
		t.Fatalf("UpdateEnvironmentState hibernated: %v", err)
	}
	insHibernated := s.mod.InspectWorkspaceLink(ctx, proj.ID, proj.Slug, env.ID, run.ID, "thr_86a4e1a0b6a748db")
	if insHibernated.Phase != "hibernated" || insHibernated.IsActive || insHibernated.IsWorking {
		t.Fatalf("expected ready_for_review on hibernated VM -> phase=hibernated !active !working, got %+v", insHibernated)
	}

	for _, envSt := range []string{"hibernated", "hibernating"} {
		for _, rSt := range []autoproto.RunState{autoproto.RunStateReadyForReview, autoproto.RunStateCancelled} {
			p, act, wrk := DeriveWorkspacePhase(envSt, true, rSt, false)
			if p != "hibernated" || act || wrk {
				t.Fatalf("DeriveWorkspacePhase(%q, true, %q) = (%q, %v, %v), want (hibernated, false, false)",
					envSt, rSt, p, act, wrk)
			}
		}
	}
}

func TestLaunchWorkspaceUnregisteredRepoForkPRAndGitIdentityPreservation(t *testing.T) {
	s := newBridgePipeStack(t)
	fn := s.connectNode("node-bridge-greptile")
	ctx := context.Background()

	// Configure Hub git identity so we can also verify caller GIT_CONFIG_GLOBAL & attached runs are NOT clobbered.
	s.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "Hub Default Bot",
		"email": "bot@hub.litchi.local",
	}, nil, http.StatusOK)

	// Register two unrelated projects ("legacy-monolith" is projects[0], "capim-backend" is projects[1]).
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Legacy Monolith",
		"slug":           "legacy-monolith",
		"repo_url":       "https://github.com/acme/legacy-monolith.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, nil, http.StatusCreated)
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Capim Backend",
		"slug":           "capim-backend",
		"repo_url":       "https://github.com/capim/capim-backend.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, nil, http.StatusCreated)

	waitForRunState := func(runID string, want autoproto.RunState) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if r, rErr := s.mod.GetRun(ctx, runID); rErr == nil && r != nil && r.State == want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for run %s to reach %s", runID, want)
	}

	// 1. Ambiguous launch (empty project_slug/auto AND empty repo_url with >1 project) MUST error instead of picking projects[0]!
	if _, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:    "th_ambiguous",
		ProjectSlug: "auto",
		Title:       "Ambiguous Slack Thread",
		Prompt:      "Do something",
		RunMode:     "agent_run",
	}); err == nil || !strings.Contains(err.Error(), "multiple projects registered") {
		t.Fatalf("expected ambiguous multi-project launch error, got %v", err)
	}

	// 2. Unregistered RepoURL (both with ProjectSlug="auto" AND with a stale mismatched ProjectSlug="capim-backend")
	//    MUST NOT fall back to projects[0] or capim-backend — it must launch RepoURL directly!
	const unregRepo = "https://github.com/external-org/unregistered-service.git"
	outUnreg, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:    "th_unreg_1",
		ProjectSlug: "auto",
		Title:       "Unregistered PR #12",
		Prompt:      "Fix unregistered repo PR",
		RunMode:     "agent_run",
		RepoURL:     unregRepo,
		Branch:      "feat/external-12",
		FetchRef:    "refs/pull/12/head",
		HeadRepoURL: "https://github.com/fork-contributor/unregistered-service.git",
		HeadSHA:     "1111111222222233333334444444555555566666",
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace(unregistered auto): %v", err)
	}
	if outUnreg.ProjectID != "" || outUnreg.ProjectSlug != "" {
		t.Fatalf("expected empty ProjectID/ProjectSlug for unregistered repo, got %+v", outUnreg)
	}
	waitForRunState(outUnreg.RunID, autoproto.RunStateRunning)

	outStaleSlug, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:    "th_unreg_stale_slug",
		ProjectSlug: "capim-backend", // Mismatched slug from stale action item!
		Title:       "Unregistered Env Only",
		RunMode:     "environment_only",
		RepoURL:     unregRepo,
		Branch:      "feat/external-13",
		FetchRef:    "refs/pull/13/head",
		HeadRepoURL: "https://github.com/fork-contributor/unregistered-service.git",
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace(unregistered stale slug): %v", err)
	}
	if outStaleSlug.ProjectID != "" || outStaleSlug.ProjectSlug != "" {
		t.Fatalf("expected stale mismatched ProjectSlug not to hijack unregistered RepoURL, got %+v", outStaleSlug)
	}

	// 3. Fork PR on a registered project forwards FetchRef & HeadRepoURL into EnvCreateParams.Repos[0]!
	outForkProj, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:    "th_fork_proj",
		ProjectSlug: "auto",
		Title:       "Capim Fork PR #901",
		Prompt:      "Review fork PR #901",
		RunMode:     "agent_run",
		RepoURL:     "https://github.com/capim/capim-backend.git",
		Branch:      "feat/fork-901",
		FetchRef:    "refs/pull/901/head",
		HeadRepoURL: "https://github.com/external-contributor/capim-backend.git",
		HeadSHA:     "abcdef1234567890abcdef1234567890abcdef12",
	})
	if err != nil {
		t.Fatalf("LaunchWorkspace(fork registered project): %v", err)
	}
	if outForkProj.ProjectSlug != "capim-backend" {
		t.Fatalf("expected capim-backend project match, got %+v", outForkProj)
	}
	waitForRunState(outForkProj.RunID, autoproto.RunStateRunning)

	fn.mu.Lock()
	if len(fn.envCreates) < 3 {
		fn.mu.Unlock()
		t.Fatalf("expected >= 3 envCreates, got %d", len(fn.envCreates))
	}
	ecUnreg := fn.envCreates[0]
	ecStale := fn.envCreates[1]
	ecForkProj := fn.envCreates[2]
	fn.mu.Unlock()

	if ecUnreg.RepoURL != unregRepo || len(ecUnreg.Repos) != 1 ||
		ecUnreg.Repos[0].Ref != "refs/pull/12/head" ||
		ecUnreg.Repos[0].HeadRepoURL != "https://github.com/fork-contributor/unregistered-service.git" {
		t.Fatalf("unexpected unregistered agent_run EnvCreateParams: repoURL=%q repos=%+v", ecUnreg.RepoURL, ecUnreg.Repos)
	}
	if ecStale.RepoURL != unregRepo || len(ecStale.Repos) != 1 ||
		ecStale.Repos[0].Ref != "refs/pull/13/head" ||
		ecStale.Repos[0].HeadRepoURL != "https://github.com/fork-contributor/unregistered-service.git" {
		t.Fatalf("unexpected stale-slug environment_only EnvCreateParams: repoURL=%q repos=%+v", ecStale.RepoURL, ecStale.Repos)
	}
	if ecForkProj.RepoURL != "https://github.com/capim/capim-backend.git" || len(ecForkProj.Repos) != 1 ||
		ecForkProj.Repos[0].Branch != "feat/fork-901" ||
		ecForkProj.Repos[0].Ref != "refs/pull/901/head" ||
		ecForkProj.Repos[0].HeadRepoURL != "https://github.com/external-contributor/capim-backend.git" {
		t.Fatalf("unexpected registered fork PR EnvCreateParams: repoURL=%q repos=%+v", ecForkProj.RepoURL, ecForkProj.Repos)
	}

	// 4. Real git verification of ensurePRHeadCheckedOut when attaching/reusing an existing workspace
	//    (or older VM agent where origin lacks refs/pull/<n>/head and HEAD is still on main):
	//    create local origin repo (main only) + fork repo (feat/fork-sync commit) + workspace clone of origin.
	if gitBin, gErr := exec.LookPath("git"); gErr == nil && gitBin != "" {
		tmp := t.TempDir()
		originDir := filepath.Join(tmp, "origin.git")
		forkWork := filepath.Join(tmp, "fork")
		vmWorkspace := filepath.Join(tmp, "vm-workspace")

		runGit := func(dir string, args ...string) string {
			t.Helper()
			cmd := exec.Command(gitBin, args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, cErr := cmd.CombinedOutput()
			if cErr != nil {
				t.Fatalf("git %v in %s failed: %v\n%s", args, dir, cErr, string(out))
			}
			return strings.TrimSpace(string(out))
		}

		if err := os.MkdirAll(originDir, 0o755); err != nil {
			t.Fatalf("mkdir origin: %v", err)
		}
		runGit(originDir, "init", "--bare", "-b", "main")
		runGit(tmp, "clone", originDir, vmWorkspace)
		if err := os.WriteFile(filepath.Join(vmWorkspace, "README.md"), []byte("base\n"), 0o644); err != nil {
			t.Fatalf("write base: %v", err)
		}
		runGit(vmWorkspace, "add", "README.md")
		runGit(vmWorkspace, "commit", "-m", "base commit")
		runGit(vmWorkspace, "push", "origin", "main")

		// Clone fork from origin and create a fork-only branch commit NOT present in origin!
		runGit(tmp, "clone", originDir, forkWork)
		runGit(forkWork, "checkout", "-b", "feat/fork-sync")
		if err := os.WriteFile(filepath.Join(forkWork, "FORK_CHANGE.txt"), []byte("from fork\n"), 0o644); err != nil {
			t.Fatalf("write fork change: %v", err)
		}
		runGit(forkWork, "add", "FORK_CHANGE.txt")
		runGit(forkWork, "commit", "-m", "fork PR commit")
		forkHeadSHA := runGit(forkWork, "rev-parse", "HEAD")

		// Wire PTY stream handler on fn to execute hdr.Command rewriting "/workspace" -> vmWorkspace!
		setBridgeNodePTYHandler(fn, func(hdr l1proto.StreamHeader, conn net.Conn) {
			defer conn.Close()
			if len(hdr.Command) >= 5 {
				args := append([]string(nil), hdr.Command[1:]...)
				for i := range args {
					if strings.HasPrefix(args[i], "/workspace") {
						args[i] = vmWorkspace
					}
				}
				c := exec.Command(hdr.Command[0], args...)
				out, _ := c.CombinedOutput()
				_, _ = conn.Write(out)
			}
		})

		// Complete first run on outForkProj.EnvironmentID, then attach a new run with HeadRepoURL=forkWork!
		if err := s.mod.Store().UpdateRunState(ctx, outForkProj.RunID, autoproto.RunStateCompleted, ""); err != nil {
			t.Fatalf("complete outForkProj run: %v", err)
		}
		s.mod.releaseRunLease(ctx, outForkProj.RunID, outForkProj.EnvironmentID, true)

		reusedFork, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
			ThreadID:              "th_fork_proj",
			ProjectSlug:           "capim-backend",
			Title:                 "Attached Fork PR Sync",
			Prompt:                "Verify fork commit is checked out",
			RunMode:               "agent_run",
			Branch:                "feat/fork-sync",
			FetchRef:              "refs/pull/999/head", // missing on origin -> falls back to HeadRepoURL!
			HeadRepoURL:           forkWork,
			HeadSHA:               forkHeadSHA,
			ExistingEnvironmentID: outForkProj.EnvironmentID,
			ExistingRunID:         outForkProj.RunID,
			ReuseWorkspace:        true,
		})
		if err != nil {
			t.Fatalf("LaunchWorkspace(reused fork sync): %v", err)
		}
		if reusedFork.Mode != "attached_run" {
			t.Fatalf("expected attached_run, got %+v", reusedFork)
		}
		waitForRunState(reusedFork.RunID, autoproto.RunStateRunning)

		gotSHA := runGit(vmWorkspace, "rev-parse", "HEAD")
		gotBranch := runGit(vmWorkspace, "symbolic-ref", "--short", "HEAD")
		gotPushRemote := runGit(vmWorkspace, "config", "--get", "branch.feat/fork-sync.pushRemote")
		if gotSHA != forkHeadSHA || gotBranch != "feat/fork-sync" || gotPushRemote != "fork" {
			t.Fatalf("expected ensurePRHeadCheckedOut to check out %s on feat/fork-sync with pushRemote=fork, got sha=%s branch=%s pushRemote=%s",
				forkHeadSHA, gotSHA, gotBranch, gotPushRemote)
		}
		setBridgeNodePTYHandler(fn, nil)
	}

	// 5. Greptile P1 #1 Layer 2 checks:
	//    (a) Inline run with caller GIT_CONFIG_GLOBAL (no GIT_AUTHOR_*) must NOT be clobbered by Hub Default Bot.
	var inlineCustomGit autostore.AgentRun
	s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"title":          "Caller GIT_CONFIG_GLOBAL Run",
		"prompt":         "Commit with caller gitconfig",
		"cli_adapter":    "claude-code",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
		"env": map[string]string{
			"GIT_CONFIG_GLOBAL": "/run/litchi/runtime/git/gitconfig",
		},
	}, &inlineCustomGit, http.StatusCreated)
	waitForRunState(inlineCustomGit.ID, autoproto.RunStateRunning)

	//    (b) Attached run (!OwnsEnvironment) on an existing CLI-created environment must NOT inject Hub Default Bot
	//        into RunStartParams.Env (so the VM's base caller-forwarded git/gitconfig identity is preserved).
	if err := s.mod.Store().UpdateRunState(ctx, outUnreg.RunID, autoproto.RunStateCompleted, ""); err != nil {
		t.Fatalf("complete outUnreg: %v", err)
	}
	s.mod.releaseRunLease(ctx, outUnreg.RunID, outUnreg.EnvironmentID, true)
	var attachedPreserved autostore.AgentRun
	s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"environment_id":      outUnreg.EnvironmentID,
		"force_acquire_lease": true,
		"title":               "Attached Run Preserving Env Git Identity",
		"prompt":              "Commit preserving CLI identity",
		"cli_adapter":         "claude-code",
	}, &attachedPreserved, http.StatusCreated)
	waitForRunState(attachedPreserved.ID, autoproto.RunStateRunning)

	fn.mu.Lock()
	var customGitStart, attachedGitStart *autoproto.RunStartParams
	for i := range fn.runStarts {
		switch fn.runStarts[i].RunID {
		case inlineCustomGit.ID:
			cp := fn.runStarts[i]
			customGitStart = &cp
		case attachedPreserved.ID:
			cp := fn.runStarts[i]
			attachedGitStart = &cp
		}
	}
	fn.mu.Unlock()

	if customGitStart == nil {
		t.Fatalf("missing RunStartParams for inlineCustomGit")
	}
	if customGitStart.Env["GIT_CONFIG_GLOBAL"] != "/run/litchi/runtime/git/gitconfig" ||
		customGitStart.Env["GIT_AUTHOR_NAME"] != "" ||
		customGitStart.Env["GIT_COMMITTER_NAME"] != "" {
		t.Fatalf("expected caller GIT_CONFIG_GLOBAL not to be clobbered by Hub identity, got %+v", customGitStart.Env)
	}
	if attachedGitStart == nil {
		t.Fatalf("missing RunStartParams for attachedPreserved")
	}
	if attachedGitStart.Env["GIT_AUTHOR_NAME"] != "" || attachedGitStart.Env["GIT_COMMITTER_NAME"] != "" {
		t.Fatalf("expected attached run (!OwnsEnvironment) not to overwrite VM git identity with Hub Default Bot, got %+v", attachedGitStart.Env)
	}
}

func TestPRHeadSyncPreservesLocalCommitsRejectsDivergedAndTargetsExactMultiRepo(t *testing.T) {
	gitBin, gErr := exec.LookPath("git")
	if gErr != nil || gitBin == "" {
		t.Skip("git binary not available")
	}

	s := newBridgePipeStack(t)
	fn := s.connectNode("node-pr-sync-safety")
	fn.rpc.Handle(l1proto.RPCNodeEnvHibernate, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	fn.rpc.Handle(l1proto.RPCNodeEnvResume, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvResumeParams
		_ = json.Unmarshal(params, &p)
		return l1proto.EnvResumeResult{
			OK:               true,
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3FakeResumed",
		}, nil
	})

	ctx := context.Background()
	tmp := t.TempDir()

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// 1. Setup multi-repo workspace on disk:
	//    - Repo 0 ("sdk-dep"): dependency pinned with Ref="v1.0.0" at /workspace/sdk-dep
	//    - Repo 1 ("payments-app"): target PR repository at /workspace/payments-app
	depOrigin := filepath.Join(tmp, "sdk-dep-origin.git")
	depSeed := filepath.Join(tmp, "sdk-dep-seed")
	runGit("", "init", "--bare", "-b", "main", depOrigin)
	runGit("", "clone", depOrigin, depSeed)
	if err := os.WriteFile(filepath.Join(depSeed, "sdk.go"), []byte("package sdk // v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(depSeed, "add", "sdk.go")
	runGit(depSeed, "-c", "commit.gpgsign=false", "commit", "-m", "release v1.0.0")
	runGit(depSeed, "tag", "v1.0.0")
	depV1SHA := runGit(depSeed, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(depSeed, "sdk.go"), []byte("package sdk // v2-unreleased\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(depSeed, "add", "sdk.go")
	runGit(depSeed, "-c", "commit.gpgsign=false", "commit", "-m", "main v2")
	runGit(depSeed, "push", "origin", "main", "--tags")

	appOrigin := filepath.Join(tmp, "payments-app-origin.git")
	appSeed := filepath.Join(tmp, "payments-app-seed")
	appFork := filepath.Join(tmp, "payments-app-fork.git")
	appForkWork := filepath.Join(tmp, "payments-app-fork-work")
	runGit("", "init", "--bare", "-b", "main", appOrigin)
	runGit("", "clone", appOrigin, appSeed)
	if err := os.WriteFile(filepath.Join(appSeed, "app.go"), []byte("package app // base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(appSeed, "add", "app.go")
	runGit(appSeed, "-c", "commit.gpgsign=false", "commit", "-m", "initial app main")
	runGit(appSeed, "push", "origin", "main")

	// Create fork PR commit #1 on feat/pr-8 and publish to both fork and appOrigin refs/pull/8/head.
	runGit("", "clone", "--bare", appOrigin, appFork)
	runGit("", "clone", appFork, appForkWork)
	runGit(appForkWork, "checkout", "-b", "feat/pr-8")
	if err := os.WriteFile(filepath.Join(appForkWork, "pr.go"), []byte("package app // pr commit 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(appForkWork, "add", "pr.go")
	runGit(appForkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: pr commit 1")
	prCommit1 := runGit(appForkWork, "rev-parse", "HEAD")
	runGit(appForkWork, "push", "-u", "origin", "feat/pr-8")
	runGit(appForkWork, "push", appOrigin, prCommit1+":refs/pull/8/head")

	// Prepare simulated VM filesystem under vmWorkspaceRoot with sdk-dep pinned detached at v1.0.0
	// and payments-app initially cloned on main.
	vmWorkspaceRoot := filepath.Join(tmp, "vm-workspace")
	vmDepDir := filepath.Join(vmWorkspaceRoot, "sdk-dep")
	vmAppDir := filepath.Join(vmWorkspaceRoot, "payments-app")
	if err := os.MkdirAll(vmWorkspaceRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit("", "clone", depOrigin, vmDepDir)
	runGit(vmDepDir, "checkout", "--detach", "v1.0.0")
	runGit("", "clone", appOrigin, vmAppDir)

	setBridgeNodePTYHandler(fn, func(hdr l1proto.StreamHeader, conn net.Conn) {
		defer conn.Close()
		if len(hdr.Command) >= 5 {
			args := append([]string(nil), hdr.Command[1:]...)
			for i := range args {
				if args[i] == "/workspace" {
					args[i] = vmWorkspaceRoot
				} else if strings.HasPrefix(args[i], "/workspace/") {
					rel := strings.TrimPrefix(args[i], "/workspace/")
					args[i] = filepath.Join(vmWorkspaceRoot, filepath.FromSlash(rel))
				}
			}
			c := exec.Command(hdr.Command[0], args...)
			out, _ := c.CombinedOutput()
			_, _ = conn.Write(out)
		}
	})
	defer setBridgeNodePTYHandler(fn, nil)

	// Register multi-repo project where Repos[0] is pinned by Ref="v1.0.0" and Repos[1] is target PR repo!
	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name": "Multi-Repo Payments",
		"slug": "multi-payments",
		"repos": []map[string]any{
			{
				"name":           "sdk-dep",
				"url":            depOrigin,
				"default_branch": "main",
				"ref":            "v1.0.0",
				"path":           "/workspace/sdk-dep",
				"primary":        false,
			},
			{
				"name":           "payments-app",
				"url":            appOrigin,
				"default_branch": "main",
				"path":           "/workspace/payments-app",
				"primary":        true,
			},
		},
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, &proj, http.StatusCreated)

	waitForRunState := func(runID string, want autoproto.RunState) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if r, rErr := s.mod.GetRun(ctx, runID); rErr == nil && r != nil && r.State == want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		cur, _ := s.mod.GetRun(ctx, runID)
		t.Fatalf("timed out waiting for run %s to reach %s (current=%+v)", runID, want, cur)
	}

	// Launch run targeting Repos[1] (appOrigin): ensurePRHeadCheckedOut MUST sync ONLY payments-app
	// and leave sdk-dep (Repos[0] pinned with Ref="v1.0.0") 100% untouched!
	first, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_multi_pr_8",
		ProjectSlug:    "multi-payments",
		Title:          "Review PR #8 on payments-app",
		Prompt:         "Implement review fix on payments-app",
		CLIAdapter:     "claude-code",
		RunMode:        "agent_run",
		RepoURL:        appOrigin,
		Branch:         "feat/pr-8",
		FetchRef:       "refs/pull/8/head",
		HeadRepoURL:    appFork,
		HeadSHA:        prCommit1,
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("initial multi-repo LaunchWorkspace: %v", err)
	}
	waitForRunState(first.RunID, autoproto.RunStateRunning)

	// Verify Repos[1] (payments-app) checked out feat/pr-8 at prCommit1 with pushRemote=fork.
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != prCommit1 {
		t.Fatalf("expected payments-app HEAD=%s, got %s", prCommit1, got)
	}
	if got := runGit(vmAppDir, "symbolic-ref", "--short", "HEAD"); got != "feat/pr-8" {
		t.Fatalf("expected payments-app branch=feat/pr-8, got %s", got)
	}
	if got := runGit(vmAppDir, "config", "--get", "branch.feat/pr-8.pushRemote"); got != "fork" {
		t.Fatalf("expected payments-app pushRemote=fork, got %q", got)
	}

	// Verify Repos[0] (sdk-dep) was NOT touched: still detached at depV1SHA, no fork remote, no feat/pr-8 branch!
	if got := runGit(vmDepDir, "rev-parse", "HEAD"); got != depV1SHA {
		t.Fatalf("expected sdk-dep HEAD untouched at v1.0.0 (%s), got %s", depV1SHA, got)
	}
	if out, cErr := exec.Command(gitBin, "-C", vmDepDir, "remote", "get-url", "fork").CombinedOutput(); cErr == nil {
		t.Fatalf("expected NO fork remote on dependency repo sdk-dep, found: %s", string(out))
	}
	if out, cErr := exec.Command(gitBin, "-C", vmDepDir, "show-ref", "--verify", "refs/heads/feat/pr-8").CombinedOutput(); cErr == nil {
		t.Fatalf("expected NO feat/pr-8 branch on dependency repo sdk-dep, found: %s", string(out))
	}

	// Verify mismatched target RepoURL on follow-up fails explicitly instead of falling back to Repos[0]!
	if _, badRepoErr := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_multi_pr_8",
		ProjectSlug:           "multi-payments",
		Prompt:                "Should fail for unknown repo",
		RunMode:               "agent_run",
		RepoURL:               "https://github.com/unrelated/nonexistent-repo.git",
		Branch:                "feat/pr-8",
		FetchRef:              "refs/pull/8/head",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	}); badRepoErr == nil || !strings.Contains(badRepoErr.Error(), "is not present in environment") {
		t.Fatalf("expected explicit error for non-member target RepoURL, got: %v", badRepoErr)
	}

	// 2. Agent commits locally on PR branch (unpushed commit ahead of FETCH_HEAD, git status clean):
	//    Both LaunchWorkspace follow-up AND hibernate/resume MUST preserve the local commit!
	if err := os.WriteFile(filepath.Join(vmAppDir, "agent_fix.go"), []byte("package app // local agent commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(vmAppDir, "add", "agent_fix.go")
	runGit(vmAppDir, "-c", "commit.gpgsign=false", "commit", "-m", "fix: unpushed agent commit")
	agentLocalCommit1 := runGit(vmAppDir, "rev-parse", "HEAD")
	if agentLocalCommit1 == prCommit1 {
		t.Fatalf("expected distinct local commit SHA")
	}

	// (2a) Follow-up via LaunchWorkspace while environment is running (even omitting RepoURL so stored spec repoURL is used!).
	followup1, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_multi_pr_8",
		ProjectSlug:           "multi-payments",
		Prompt:                "Now add tests on top of your local commit",
		RunMode:               "agent_run",
		Branch:                "feat/pr-8",
		FetchRef:              "refs/pull/8/head",
		HeadRepoURL:           appFork,
		HeadSHA:               prCommit1,
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("follow-up with local unpushed commit failed: %v", err)
	}
	if followup1.Mode != "followup_message" {
		t.Fatalf("expected followup_message, got %+v", followup1)
	}
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != agentLocalCommit1 {
		t.Fatalf("follow-up discarded local commit! HEAD=%s, want %s (prCommit1=%s)", got, agentLocalCommit1, prCommit1)
	}
	if got := runGit(vmDepDir, "rev-parse", "HEAD"); got != depV1SHA {
		t.Fatalf("expected sdk-dep still untouched at %s, got %s", depV1SHA, got)
	}

	// (2b) Hibernate environment, clear in-memory runPRHeadSpecs to also test reconstruction,
	//      then resume via SendRunMessage -> local commit MUST still be 100% preserved!
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: first.RunID,
		EnvID: first.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("set ready_for_review: %v", err)
	}
	if _, err := s.hub.HibernateEnvironment(ctx, first.EnvironmentID, "idle_test", false); err != nil {
		t.Fatalf("HibernateEnvironment: %v", err)
	}
	clearRunPRHeadSpec(first.RunID)

	if _, err := s.mod.SendRunMessage(ctx, first.RunID, "Continue after hibernation", true); err != nil {
		t.Fatalf("SendRunMessage resume with local unpushed commit failed: %v", err)
	}
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != agentLocalCommit1 {
		t.Fatalf("resume discarded local commit! HEAD=%s, want %s", got, agentLocalCommit1)
	}
	if got := runGit(vmDepDir, "rev-parse", "HEAD"); got != depV1SHA {
		t.Fatalf("expected sdk-dep still untouched after resume at %s, got %s", depV1SHA, got)
	}

	// 3. Fast-forward when behind & clean: push agentLocalCommit1 + a new remote commit remoteCommit2
	//    to fork & origin refs/pull/8/head -> follow-up fast-forwards cleanly to remoteCommit2!
	runGit(vmAppDir, "push", "fork", "feat/pr-8")
	runGit(appForkWork, "pull", "--ff-only", "origin", "feat/pr-8")
	if err := os.WriteFile(filepath.Join(appForkWork, "reviewer_followup.go"), []byte("package app // remote commit 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(appForkWork, "add", "reviewer_followup.go")
	runGit(appForkWork, "-c", "commit.gpgsign=false", "commit", "-m", "chore: remote commit 2")
	remoteCommit2 := runGit(appForkWork, "rev-parse", "HEAD")
	runGit(appForkWork, "push", "origin", "feat/pr-8")
	runGit(appForkWork, "push", appOrigin, remoteCommit2+":refs/pull/8/head")

	if _, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_multi_pr_8",
		ProjectSlug:           "multi-payments",
		Prompt:                "Sync clean behind branch to remoteCommit2",
		RunMode:               "agent_run",
		RepoURL:               appOrigin,
		Branch:                "feat/pr-8",
		FetchRef:              "refs/pull/8/head",
		HeadRepoURL:           appFork,
		HeadSHA:               remoteCommit2,
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	}); err != nil {
		t.Fatalf("fast-forward follow-up failed: %v", err)
	}
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != remoteCommit2 {
		t.Fatalf("expected clean behind branch to fast-forward to %s, got %s", remoteCommit2, got)
	}

	// 4. Diverged commit on remote PR while local branch has unpushed commits:
	//    Sync MUST refuse to overwrite local commits and return a clear error across:
	//    (a) LaunchWorkspace follow-up, (b) environment_only reuse, (c) hibernated resume, and (d) attached new run!
	if err := os.WriteFile(filepath.Join(vmAppDir, "local_work_2.go"), []byte("package app // precious unpushed local work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(vmAppDir, "add", "local_work_2.go")
	runGit(vmAppDir, "-c", "commit.gpgsign=false", "commit", "-m", "feat: precious unpushed local work")
	preciousLocalSHA := runGit(vmAppDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(appForkWork, "remote_diverged.go"), []byte("package app // conflicting remote commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(appForkWork, "add", "remote_diverged.go")
	runGit(appForkWork, "-c", "commit.gpgsign=false", "commit", "-m", "feat: diverged remote PR commit")
	remoteDivergedSHA := runGit(appForkWork, "rev-parse", "HEAD")
	runGit(appForkWork, "push", "origin", "feat/pr-8")
	runGit(appForkWork, "push", appOrigin, remoteDivergedSHA+":refs/pull/8/head")

	fn.mu.Lock()
	msgsBeforeDiverged := len(fn.runMsgs)
	fn.mu.Unlock()

	// (4a) Follow-up via LaunchWorkspace must error and NEVER send follow-up prompt or discard preciousLocalSHA!
	_, divErr := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_multi_pr_8",
		ProjectSlug:           "multi-payments",
		Prompt:                "This follow-up must stop before losing local commits",
		RunMode:               "agent_run",
		RepoURL:               appOrigin,
		Branch:                "feat/pr-8",
		FetchRef:              "refs/pull/8/head",
		HeadRepoURL:           appFork,
		HeadSHA:               remoteDivergedSHA,
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if divErr == nil || !strings.Contains(divErr.Error(), "has commits missing from fetched PR head") {
		t.Fatalf("expected diverged PR sync error on follow-up, got: %v", divErr)
	}
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != preciousLocalSHA {
		t.Fatalf("diverged follow-up lost local commit! HEAD=%s, want %s", got, preciousLocalSHA)
	}
	fn.mu.Lock()
	msgsAfterDiverged := len(fn.runMsgs)
	fn.mu.Unlock()
	if msgsAfterDiverged != msgsBeforeDiverged {
		t.Fatalf("expected 0 RPCNodeRunSendMessage calls when PR sync fails (%d -> %d)", msgsBeforeDiverged, msgsAfterDiverged)
	}

	// (4b) environment_only reuse must also return the clear error and preserve preciousLocalSHA!
	_, envOnlyErr := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_multi_pr_8",
		ProjectSlug:           "multi-payments",
		RunMode:               "environment_only",
		RepoURL:               appOrigin,
		Branch:                "feat/pr-8",
		FetchRef:              "refs/pull/8/head",
		HeadRepoURL:           appFork,
		HeadSHA:               remoteDivergedSHA,
		ExistingEnvironmentID: first.EnvironmentID,
		ReuseWorkspace:        true,
	})
	if envOnlyErr == nil || !strings.Contains(envOnlyErr.Error(), "has commits missing from fetched PR head") {
		t.Fatalf("expected diverged PR sync error on environment_only reuse, got: %v", envOnlyErr)
	}
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != preciousLocalSHA {
		t.Fatalf("environment_only reuse lost local commit! HEAD=%s, want %s", got, preciousLocalSHA)
	}

	// (4c) Hibernated resume via SendRunMessage must fail cleanly, release lease, and preserve preciousLocalSHA!
	if err := fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: first.RunID,
		EnvID: first.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("set ready_for_review before diverged hibernate: %v", err)
	}
	if _, err := s.hub.HibernateEnvironment(ctx, first.EnvironmentID, "idle_test", false); err != nil {
		t.Fatalf("HibernateEnvironment before diverged resume: %v", err)
	}
	if _, resumeErr := s.mod.SendRunMessage(ctx, first.RunID, "Resume on diverged branch", true); resumeErr == nil ||
		!strings.Contains(resumeErr.Error(), "has commits missing from fetched PR head") {
		t.Fatalf("expected diverged PR sync error on resume SendRunMessage, got: %v", resumeErr)
	}
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != preciousLocalSHA {
		t.Fatalf("resume lost local commit! HEAD=%s, want %s", got, preciousLocalSHA)
	}

	// (4d) Complete first run and attach a new run onto the diverged environment:
	//      startRunAsync MUST failRunStart with the clear sync error while preserving preciousLocalSHA!
	if err := s.mod.Store().UpdateRunState(ctx, first.RunID, autoproto.RunStateCompleted, ""); err != nil {
		t.Fatalf("complete first run: %v", err)
	}
	s.mod.releaseRunLease(ctx, first.RunID, first.EnvironmentID, true)

	attachedDiv, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_multi_pr_8",
		ProjectSlug:           "multi-payments",
		Title:                 "Attached run on diverged branch",
		Prompt:                "Attempt attached run",
		RunMode:               "agent_run",
		RepoURL:               appOrigin,
		Branch:                "feat/pr-8",
		FetchRef:              "refs/pull/8/head",
		HeadRepoURL:           appFork,
		HeadSHA:               remoteDivergedSHA,
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("attach run launch: %v", err)
	}
	waitForRunState(attachedDiv.RunID, autoproto.RunStateFailed)
	if got := runGit(vmAppDir, "rev-parse", "HEAD"); got != preciousLocalSHA {
		t.Fatalf("attached run start lost local commit! HEAD=%s, want %s", got, preciousLocalSHA)
	}
	if _, statErr := os.Stat(filepath.Join(vmAppDir, "local_work_2.go")); statErr != nil {
		t.Fatalf("expected local_work_2.go preserved on disk: %v", statErr)
	}

	// 5. Untouched origin/main workspace syncing a PR whose head is an older ancestor of origin/main
	//    (e.g. fork PR opened from fork:main before upstream origin/main advanced):
	//    ensurePRHeadCheckedOut MUST check out the PR ancestor commit first, then preserve subsequent local commits!
	ancOrigin := filepath.Join(tmp, "anc-origin.git")
	ancSeed := filepath.Join(tmp, "anc-seed")
	ancWorkspace := filepath.Join(tmp, "anc-vm-workspace")
	runGit("", "init", "--bare", "-b", "main", ancOrigin)
	runGit("", "clone", ancOrigin, ancSeed)
	if err := os.WriteFile(filepath.Join(ancSeed, "file.txt"), []byte("c1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(ancSeed, "add", "file.txt")
	runGit(ancSeed, "-c", "commit.gpgsign=false", "commit", "-m", "commit C1")
	ancC1 := runGit(ancSeed, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(ancSeed, "file.txt"), []byte("c2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(ancSeed, "add", "file.txt")
	runGit(ancSeed, "-c", "commit.gpgsign=false", "commit", "-m", "commit C2 on main")
	ancC2 := runGit(ancSeed, "rev-parse", "HEAD")
	runGit(ancSeed, "push", "origin", "main")
	runGit(ancSeed, "push", "origin", ancC1+":refs/pull/7/head")

	runGit("", "clone", ancOrigin, ancWorkspace)
	if got := runGit(ancWorkspace, "rev-parse", "HEAD"); got != ancC2 {
		t.Fatalf("expected untouched clone at C2 (%s), got %s", ancC2, got)
	}

	setBridgeNodePTYHandler(fn, func(hdr l1proto.StreamHeader, conn net.Conn) {
		defer conn.Close()
		if len(hdr.Command) >= 5 {
			args := append([]string(nil), hdr.Command[1:]...)
			for i := range args {
				if args[i] == "/workspace" {
					args[i] = ancWorkspace
				}
			}
			c := exec.Command(hdr.Command[0], args...)
			out, _ := c.CombinedOutput()
			_, _ = conn.Write(out)
		}
	})

	ancEnv := &l1store.Environment{
		ID:     "env-anc-pr7",
		NodeID: "node-pr-sync-safety",
		Repos: []l1store.EnvironmentRepo{{
			Name:          "workspace",
			URL:           ancOrigin,
			Branch:        "main",
			DefaultBranch: "main",
			Path:          "/workspace",
			Primary:       true,
		}},
	}
	if err := s.mod.ensurePRHeadCheckedOut(ctx, ancEnv, ancOrigin, "main", "refs/pull/7/head", "", ancC1); err != nil {
		t.Fatalf("ensurePRHeadCheckedOut ancestor PR head failed: %v", err)
	}
	if got := runGit(ancWorkspace, "rev-parse", "HEAD"); got != ancC1 {
		t.Fatalf("expected untouched origin/main to check out PR ancestor %s, got %s (origin/main=%s)", ancC1, got, ancC2)
	}

	// Local commit on top of ancC1 must now be preserved on subsequent sync!
	if err := os.WriteFile(filepath.Join(ancWorkspace, "local_on_c1.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(ancWorkspace, "add", "local_on_c1.txt")
	runGit(ancWorkspace, "-c", "commit.gpgsign=false", "commit", "-m", "local commit on C1")
	localOnC1 := runGit(ancWorkspace, "rev-parse", "HEAD")

	if err := s.mod.ensurePRHeadCheckedOut(ctx, ancEnv, ancOrigin, "main", "refs/pull/7/head", "", ancC1); err != nil {
		t.Fatalf("second ensurePRHeadCheckedOut with local commit failed: %v", err)
	}
	if got := runGit(ancWorkspace, "rev-parse", "HEAD"); got != localOnC1 {
		t.Fatalf("expected local commit %s preserved after PR sync, got %s", localOnC1, got)
	}
}
