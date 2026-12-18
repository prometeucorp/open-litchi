package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type pipeAddr struct{}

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
