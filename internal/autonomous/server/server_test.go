package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

type testStack struct {
	t      *testing.T
	store  *l1store.Store
	hub    *hub.Hub
	mod    *Module
	server *httptest.Server
}

func newTestStack(t *testing.T, hubMut func(*hub.Config), modMut func(*Config)) *testStack {
	t.Helper()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	dataDir := t.TempDir()
	hCfg := hub.Config{
		Store:             st,
		DataDir:           dataDir,
		NodeToken:         "node-secret",
		AutonomousEnabled: true,
		IdleSweepInterval: -1,
		PreviewDomain:     "preview.litchi.dev",
		PreviewScheme:     "https",
	}
	if hubMut != nil {
		hubMut(&hCfg)
	}
	h := hub.New(hCfg)

	mCfg := Config{
		CronInterval: -1,
	}
	if modMut != nil {
		modMut(&mCfg)
	}
	mod, err := Attach(h, mCfg)
	if err != nil {
		t.Fatalf("attach autonomous module: %v", err)
	}

	ts := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = h.Close()
		_ = st.Close()
	})
	return &testStack{
		t:      t,
		store:  st,
		hub:    h,
		mod:    mod,
		server: ts,
	}
}

func (s *testStack) doJSON(method, path string, body any, headers map[string]string) *http.Response {
	s.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			s.t.Fatalf("marshal: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, s.server.URL+path, r)
	if err != nil {
		s.t.Fatalf("new req: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func decodeJSON(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read resp: %v", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", string(raw), err)
	}
}

type fakeAutoNode struct {
	t      *testing.T
	nodeID string
	ymx    *yamux.Session
	rpc    *l1proto.RPCConn
	cancel context.CancelFunc
	done   chan struct{}

	mu         sync.Mutex
	envCreates []l1proto.EnvCreateParams
	runStarts  []autoproto.RunStartParams
	runStops   []autoproto.RunActionParams
	runMsgs    []autoproto.RunMessageParams
	humanReps  []autoproto.RunHumanReplyParams
	takeovers  []autoproto.RunTakeoverParams
	onTCP      func(hdr l1proto.StreamHeader, conn net.Conn)
	autoState  autoproto.RunState
	pushResult l1proto.EnvGitPushResult
}

func (s *testStack) connectNode(nodeID string) *fakeAutoNode {
	s.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wsURL := "ws" + strings.TrimPrefix(s.server.URL, "http") + "/ws/node"
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + s.hub.Config().NodeToken}},
	})
	if err != nil {
		cancel()
		s.t.Fatalf("dial /ws/node: %v", err)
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
		pushResult: l1proto.EnvGitPushResult{
			Branch:    "litchi/feature",
			CommitSHA: "deadbeef1234",
			Pushed:    true,
		},
	}

	// L1 node RPCs
	rpc.Handle(l1proto.RPCNodeEnvCreate, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvCreateParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.envCreates = append(fn.envCreates, p)
		fn.mu.Unlock()
		return l1proto.EnvCreateResult{
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3Fake",
			Services: []l1proto.VMServiceStatus{
				{Name: "app", Port: 3000, Preview: true, Status: "healthy", Ready: true},
			},
		}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvHibernate, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvStop, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvResume, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvResumeParams
		_ = json.Unmarshal(params, &p)
		return l1proto.EnvResumeResult{OK: true, InstanceName: p.InstanceName}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvDestroy, func(ctx context.Context, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvGitDiff, func(ctx context.Context, params json.RawMessage) (any, error) {
		return l1proto.EnvGitDiffResult{
			Branch:       "litchi/test",
			Diff:         "+hello",
			ChangedFiles: []string{"README.md"},
		}, nil
	})
	rpc.Handle(l1proto.RPCNodeEnvGitPush, func(ctx context.Context, params json.RawMessage) (any, error) {
		fn.mu.Lock()
		res := fn.pushResult
		fn.mu.Unlock()
		return res, nil
	})

	// L2 nodeplugin RPCs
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
	rpc.Handle(autoproto.RPCNodeRunHumanReply, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunHumanReplyParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.humanReps = append(fn.humanReps, p)
		fn.mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	rpc.Handle(autoproto.RPCNodeRunTakeover, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p autoproto.RunTakeoverParams
		_ = json.Unmarshal(params, &p)
		fn.mu.Lock()
		fn.takeovers = append(fn.takeovers, p)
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
				fn.mu.Lock()
				tcpFn := fn.onTCP
				fn.mu.Unlock()
				if sh.Kind == l1proto.StreamTCPDial && tcpFn != nil {
					tcpFn(sh, conn)
					return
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
		cancel()
		_ = rpc.Close()
		_ = ymx.Close()
		<-fn.done
	})
	return fn
}

func waitFor(t *testing.T, timeout time.Duration, check func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestRunLifecycleInlineAndAttachLeaseRules(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-auto")

	// Verify NO legacy /api/v1/sessions shims exist.
	legResp := s.doJSON(http.MethodGet, "/api/v1/sessions", nil, nil)
	if legResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on removed legacy /api/v1/sessions, got %d", legResp.StatusCode)
	}
	legResp.Body.Close()

	// 1. Mode B: Inline run creation provisions L1 env, acquires exclusive lease, calls node.run.start.
	cResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"prompt":           "Add unit tests for parser",
		"repo_url":         "https://github.com/acme/demo.git",
		"cli_adapter":      "claude-code",
		"idle_timeout_sec": 60,
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create run status=%d", cResp.StatusCode)
	}
	var run autostore.AgentRun
	decodeJSON(t, cResp, &run)
	if !run.OwnsEnvironment || run.EnvironmentID == "" {
		t.Fatalf("expected inline run owning environment, got %+v", run)
	}

	waitFor(t, 3*time.Second, func() bool {
		fn.mu.Lock()
		defer fn.mu.Unlock()
		return len(fn.runStarts) == 1
	}, "node.run.start dispatched")

	// Simulate node uploading an artifact & event, then check GET /api/v1/runs/{id} + /api/v1/artifacts/{id}.
	var artRes autoproto.ArtifactUploadResult
	if err := fn.rpc.Call(context.Background(), autoproto.RPCServerRunArtifact, autoproto.ArtifactUploadParams{
		RunID:    run.ID,
		EnvID:    run.EnvironmentID,
		Name:     "shot.png",
		Kind:     "screenshot",
		MimeType: "image/png",
		DataB64:  base64.StdEncoding.EncodeToString([]byte("png-bytes")),
	}, &artRes); err != nil {
		t.Fatalf("upload artifact RPC: %v", err)
	}

	getResp := s.doJSON(http.MethodGet, "/api/v1/runs/"+run.ID, nil, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("get run status=%d", getResp.StatusCode)
	}
	var detail RunDetailResponse
	decodeJSON(t, getResp, &detail)
	if detail.Environment == nil || len(detail.Artifacts) != 1 || len(detail.Previews) == 0 {
		t.Fatalf("unexpected run detail: env=%v arts=%d prevs=%d", detail.Environment != nil, len(detail.Artifacts), len(detail.Previews))
	}
	if !strings.HasPrefix(detail.Previews[0].URL, "https://") {
		t.Fatalf("expected wildcard preview URL on run detail, got %q", detail.Previews[0].URL)
	}

	artHTTP := s.doJSON(http.MethodGet, artRes.URL, nil, nil)
	artBytes, _ := io.ReadAll(artHTTP.Body)
	artHTTP.Body.Close()
	if artHTTP.StatusCode != http.StatusOK || string(artBytes) != "png-bytes" {
		t.Fatalf("unexpected artifact download: status=%d body=%q", artHTTP.StatusCode, string(artBytes))
	}

	// Verify IdleVeto blocks idle hibernation while run is running.
	future := time.Now().UTC().Add(10 * time.Minute)
	s.hub.SweepIdleEnvironmentsOnce(future)
	envCur, _ := s.hub.GetEnvironment(context.Background(), run.EnvironmentID)
	if envCur.State != l1proto.EnvStateRunning {
		t.Fatalf("expected IdleVeto to block hibernation while run running, got %q", envCur.State)
	}

	// Transition run to ready_for_review -> exclusive lease released -> idle hibernation succeeds!
	if err := fn.rpc.Call(context.Background(), autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: run.ID,
		EnvID: run.EnvironmentID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("server.run.state ready_for_review: %v", err)
	}
	s.hub.SweepIdleEnvironmentsOnce(future)
	envCur, _ = s.hub.GetEnvironment(context.Background(), run.EnvironmentID)
	if envCur.State != l1proto.EnvStateHibernated {
		t.Fatalf("expected hibernated after ready_for_review + idle sweep, got %q", envCur.State)
	}

	// Delete inline run (default destroy_environment = OwnsEnvironment = true) destroys L1 env.
	delResp := s.doJSON(http.MethodDelete, "/api/v1/runs/"+run.ID, nil, nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete run status=%d", delResp.StatusCode)
	}
	delResp.Body.Close()
	envCur, _ = s.hub.GetEnvironment(context.Background(), run.EnvironmentID)
	if envCur.State != l1proto.EnvStateDestroyed {
		t.Fatalf("expected owned environment destroyed on DELETE run, got %q", envCur.State)
	}

	// 2. Mode A: Attach to existing shared SSH/client environment -> 409 without force, succeeds with force,
	//    blocks second autonomous run even with force, and restores shared lease on stop!
	envResp := s.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":             "SSH Dev",
		"slug":             "ssh-dev",
		"lease_owner_type": "client",
		"lease_owner_id":   "client-wt-1",
		"lease_mode":       "shared",
		"wait_ready":       true,
	}, nil)
	if envResp.StatusCode != http.StatusCreated {
		t.Fatalf("create shared env status=%d", envResp.StatusCode)
	}
	var sharedEnv hub.EnvironmentResponse
	decodeJSON(t, envResp, &sharedEnv)

	// Without force_acquire_lease -> 409 environment_leased.
	conflictResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"environment_id": sharedEnv.ID,
		"prompt":         "Fix bug",
	}, nil)
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 attaching to shared env without force, got %d", conflictResp.StatusCode)
	}
	var errBody hub.APIErrorBody
	decodeJSON(t, conflictResp, &errBody)
	if errBody.Code != "environment_leased" || errBody.Lease == nil || errBody.Lease.OwnerType != "client" {
		t.Fatalf("unexpected 409 lease conflict: %+v", errBody)
	}

	// With force_acquire_lease=true -> preempts shared client lease!
	attachResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"environment_id":      sharedEnv.ID,
		"force_acquire_lease": true,
		"prompt":              "Fix bug",
	}, nil)
	if attachResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 attaching with force_acquire_lease, got %d", attachResp.StatusCode)
	}
	var attachedRun autostore.AgentRun
	decodeJSON(t, attachResp, &attachedRun)
	if attachedRun.OwnsEnvironment {
		t.Fatalf("attached run MUST have owns_environment=false")
	}

	// Second run on same env MUST FAIL 409 EVEN WITH force_acquire_lease=true!
	secondResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"environment_id":      sharedEnv.ID,
		"force_acquire_lease": true,
		"prompt":              "Second concurrent run",
	}, nil)
	if secondResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 blocking concurrent autonomous run even with force, got %d", secondResp.StatusCode)
	}
	secondResp.Body.Close()

	// Wait for attachedRun start so it transitions cleanly to ready_for_review.
	waitFor(t, 3*time.Second, func() bool {
		fn.mu.Lock()
		defer fn.mu.Unlock()
		return len(fn.runStarts) >= 2
	}, "attached run started")

	// Transition attached run to ready_for_review -> restores shared client lease while preserving priorLeases!
	if err := fn.rpc.Call(context.Background(), autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: attachedRun.ID,
		EnvID: sharedEnv.ID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("attached run ready_for_review: %v", err)
	}
	reviewEnv, _ := s.hub.GetEnvironment(context.Background(), sharedEnv.ID)
	if reviewEnv.Lease.Mode != l1store.LeaseModeShared || reviewEnv.Lease.OwnerType != "client" || reviewEnv.Lease.OwnerID != "client-wt-1" {
		t.Fatalf("expected shared client lease restored during ready_for_review, got %+v", reviewEnv.Lease)
	}

	// Follow-up message after ready_for_review MUST succeed (re-acquiring exclusive lease over remembered client lease)!
	msgResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+attachedRun.ID+"/messages", map[string]any{
		"message": "Also update docs",
	}, nil)
	if msgResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(msgResp.Body)
		msgResp.Body.Close()
		t.Fatalf("expected 200 on follow-up message after ready_for_review, got %d: %s", msgResp.StatusCode, string(raw))
	}
	msgResp.Body.Close()
	reacqEnv, _ := s.hub.GetEnvironment(context.Background(), sharedEnv.ID)
	if reacqEnv.Lease.Mode != l1store.LeaseModeExclusive || reacqEnv.Lease.OwnerType != l1store.LeaseOwnerAutonomous || reacqEnv.Lease.OwnerID != attachedRun.ID {
		t.Fatalf("expected exclusive autonomous lease re-acquired on follow-up message, got %+v", reacqEnv.Lease)
	}
	reacqRun, _ := s.mod.Store().GetRun(context.Background(), attachedRun.ID)
	if reacqRun.State != autoproto.RunStateRunning {
		t.Fatalf("expected attached run state=running after follow-up message, got %q", reacqRun.State)
	}

	// If another exclusive lease holds the environment while attachedRun is in ready_for_review,
	// follow-up message MUST still fail 409 even with force_acquire_lease=true!
	if err := fn.rpc.Call(context.Background(), autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: attachedRun.ID,
		EnvID: sharedEnv.ID,
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("attached run second ready_for_review: %v", err)
	}
	if _, err := s.store.AcquireEnvironmentLease(context.Background(), sharedEnv.ID, l1store.LeaseModeExclusive, l1store.LeaseOwnerAutonomous, "other-run-id", time.Hour, true); err != nil {
		t.Fatalf("simulate competing exclusive lease: %v", err)
	}
	blockedMsg := s.doJSON(http.MethodPost, "/api/v1/runs/"+attachedRun.ID+"/messages", map[string]any{
		"message":             "Should be blocked",
		"force_acquire_lease": true,
	}, nil)
	if blockedMsg.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when competing exclusive lease holds env, got %d", blockedMsg.StatusCode)
	}
	blockedMsg.Body.Close()
	// Release competing lease back to client shared lease, re-acquire via follow-up message, then stop.
	_ = s.store.ReleaseEnvironmentLease(context.Background(), sharedEnv.ID, "other-run-id", "client", "client-wt-1")
	msgResp2 := s.doJSON(http.MethodPost, "/api/v1/runs/"+attachedRun.ID+"/messages", map[string]any{
		"message": "Proceed now",
	}, nil)
	if msgResp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on second follow-up message, got %d", msgResp2.StatusCode)
	}
	msgResp2.Body.Close()

	// Stop attached run -> restores shared client lease and clears remembered prior lease!
	stopResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+attachedRun.ID+"/stop", nil, nil)
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("stop run status=%d", stopResp.StatusCode)
	}
	stopResp.Body.Close()

	restoredEnv, _ := s.hub.GetEnvironment(context.Background(), sharedEnv.ID)
	if restoredEnv.Lease.Mode != l1store.LeaseModeShared || restoredEnv.Lease.OwnerType != "client" || restoredEnv.Lease.OwnerID != "client-wt-1" {
		t.Fatalf("expected shared client lease restored after stop, got %+v", restoredEnv.Lease)
	}
	if _, stillTracked := s.mod.getPriorLease(attachedRun.ID); stillTracked {
		t.Fatalf("expected priorLeases entry cleared after stop")
	}

	// Delete attached run (default destroy_environment = false) MUST keep shared environment running!
	delAttached := s.doJSON(http.MethodDelete, "/api/v1/runs/"+attachedRun.ID, nil, nil)
	if delAttached.StatusCode != http.StatusOK {
		t.Fatalf("delete attached run status=%d", delAttached.StatusCode)
	}
	delAttached.Body.Close()
	afterDelEnv, _ := s.hub.GetEnvironment(context.Background(), sharedEnv.ID)
	if afterDelEnv.State != l1proto.EnvStateRunning {
		t.Fatalf("expected attached shared env to remain running after deleting run, got %q", afterDelEnv.State)
	}
}

func TestRunMessagesTakeoverVNCAndEnvTeardownCleanup(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-vnc")

	fn.mu.Lock()
	fn.onTCP = func(hdr l1proto.StreamHeader, conn net.Conn) {
		defer conn.Close()
		if hdr.Target == "127.0.0.1:5900" {
			_, _ = conn.Write([]byte("RFB 003.008\n"))
			_, _ = io.Copy(conn, conn)
		}
	}
	fn.mu.Unlock()

	cResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"prompt": "Open login page",
	}, nil)
	var run autostore.AgentRun
	decodeJSON(t, cResp, &run)

	waitFor(t, 3*time.Second, func() bool {
		fn.mu.Lock()
		defer fn.mu.Unlock()
		return len(fn.runStarts) == 1
	}, "run started")

	// Takeover ON -> sends node.run.takeover and blocks idle hibernation.
	tkResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/takeover", map[string]any{"active": true}, nil)
	if tkResp.StatusCode != http.StatusOK {
		t.Fatalf("takeover status=%d", tkResp.StatusCode)
	}
	tkResp.Body.Close()

	// VNC WebSocket at /ws/v1/runs/{id}/vnc proxies to 127.0.0.1:5900 via OpenEnvTCP!
	wsBase := "ws" + strings.TrimPrefix(s.server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	vncWS, _, err := websocket.Dial(ctx, wsBase+"/ws/v1/runs/"+run.ID+"/vnc", &websocket.DialOptions{
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		t.Fatalf("dial vnc ws: %v", err)
	}
	_, banner, err := vncWS.Read(ctx)
	if err != nil || string(banner) != "RFB 003.008\n" {
		t.Fatalf("unexpected VNC banner: err=%v data=%q", err, string(banner))
	}
	_ = vncWS.Close(websocket.StatusNormalClosure, "")

	// Auth login human reply MUST be redacted in run_events!
	_ = fn.rpc.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID:                 run.ID,
		EnvID:                 run.EnvironmentID,
		State:                 autoproto.RunStateNeedsHuman,
		PendingHumanRequestID: "agy-auth-123",
	}, nil)
	replyResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+run.ID+"/messages", map[string]any{
		"message": "super-secret-oauth-code-999",
	}, nil)
	if replyResp.StatusCode != http.StatusOK {
		t.Fatalf("human reply status=%d", replyResp.StatusCode)
	}
	replyResp.Body.Close()

	events, _ := s.mod.Store().ListRunEvents(ctx, run.ID, 0)
	for _, ev := range events {
		if strings.Contains(string(ev.Payload), "super-secret-oauth-code-999") {
			t.Fatalf("auth_login code leaked into run_events: %s", string(ev.Payload))
		}
	}

	// Force-hibernating the underlying L1 environment MUST trigger BeforeHibernate hook
	// calling node.run.stop and marking the active run cancelled!
	hibResp := s.doJSON(http.MethodPost, "/api/v1/environments/"+run.EnvironmentID+"/hibernate?force=true", nil, nil)
	if hibResp.StatusCode != http.StatusOK {
		t.Fatalf("force hibernate status=%d", hibResp.StatusCode)
	}
	hibResp.Body.Close()

	updatedRun, _ := s.mod.Store().GetRun(ctx, run.ID)
	if updatedRun.State != autoproto.RunStateCancelled {
		t.Fatalf("expected active run marked cancelled on env hibernate, got %q", updatedRun.State)
	}
	fn.mu.Lock()
	stopCount := len(fn.runStops)
	fn.mu.Unlock()
	if stopCount == 0 {
		t.Fatalf("expected BeforeHibernate hook to dispatch node.run.stop")
	}
}

func TestLLMProxyPerProviderSelectiveAndBudgetCap(t *testing.T) {
	// Fake Anthropic upstream returning token usage worth > $0.05.
	anthropicUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "real-anth-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "claude-3-5-sonnet",
			"usage": map[string]int64{
				"input_tokens":  10000,
				"output_tokens": 5000, // 10k*$3/1M + 5k*$15/1M = $0.03 + $0.075 = $0.105
			},
		})
	}))
	defer anthropicUp.Close()

	// Webhook receiver for budget_exceeded notification.
	notifCh := make(chan string, 1)
	notifSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		notifCh <- string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer notifSrv.Close()

	s := newTestStack(t, nil, func(c *Config) {
		c.EnableLLMProxy = true
		c.AnthropicUpstream = anthropicUp.URL
	})
	fn := s.connectNode("node-llm")

	// Seed Vault with CLAUDE_CODE_OAUTH_TOKEN + OPENAI_API_KEY + ANTHROPIC_API_KEY.
	saveSec := func(id, key, val string) {
		ct, n, _ := s.hub.Vault().Encrypt([]byte(val))
		_, _ = s.store.UpsertSecret(context.Background(), l1store.Secret{
			ID: id, Scope: "global", Key: key, Ciphertext: ct, Nonce: n,
		})
	}
	saveSec("s1", "CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-sub")
	saveSec("s2", "OPENAI_API_KEY", "sk-real-openai")
	saveSec("s3", "ANTHROPIC_API_KEY", "real-anth-key")
	saveSec("s4", "GEMINI_API_KEY", "real-gemini-key")

	// 0. Pure-L1 environment creation MUST NOT inject dead 127.0.0.1:9102 LLM proxy
	//    URLs (no :9102 relay is started during L1 vm.setup/vm.resume).
	l1EnvResp := s.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Pure L1 SSH Env",
		"slug":       "pure-l1-env",
		"wait_ready": true,
	}, nil)
	if l1EnvResp.StatusCode != http.StatusCreated {
		t.Fatalf("create pure-L1 env status=%d", l1EnvResp.StatusCode)
	}
	l1EnvResp.Body.Close()

	fn.mu.Lock()
	if len(fn.envCreates) == 0 {
		fn.mu.Unlock()
		t.Fatalf("expected node.env.create recorded for pure-L1 env")
	}
	l1RuntimeEnv := fn.envCreates[0].Env
	fn.mu.Unlock()
	for _, k := range []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "GOOGLE_GEMINI_BASE_URL", "GEMINI_API_BASE_URL"} {
		if strings.Contains(l1RuntimeEnv[k], "127.0.0.1:9102") {
			t.Fatalf("pure-L1 env must NOT inject dead :9102 proxy into %s=%q", k, l1RuntimeEnv[k])
		}
	}

	// Register webhook notification channel.
	nResp := s.doJSON(http.MethodPost, "/api/v1/notifications", map[string]any{
		"name":   "alerts",
		"kind":   "webhook",
		"config": map[string]string{"url": notifSrv.URL},
		"events": []string{"budget_exceeded"},
	}, nil)
	if nResp.StatusCode != http.StatusCreated {
		t.Fatalf("create notification status=%d", nResp.StatusCode)
	}
	nResp.Body.Close()

	// 1. Selective per-provider check (without AnthropicUpstream forced):
	//    When CLAUDE_CODE_OAUTH_TOKEN is set and OPENAI_API_KEY is in Vault,
	//    providers.Anthropic MUST stay false while providers.OpenAI is true!
	s.mod.cfg.AnthropicUpstream = ""
	testEnv := map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-sub",
		"OPENAI_API_KEY":          "sk-real-openai",
		"ANTHROPIC_API_KEY":       "real-anth-key",
	}
	selCfg := s.mod.buildLLMProxyConfig(context.Background(), "", "env_sel", "", "claude-code", 0, testEnv, false)
	if selCfg == nil || selCfg.Providers.Anthropic || !selCfg.Providers.OpenAI {
		t.Fatalf("expected selective OpenAI-only proxy (preserving Claude OAuth), got %+v", selCfg)
	}
	if testEnv["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-sub" {
		t.Fatalf("CLAUDE_CODE_OAUTH_TOKEN was clobbered!")
	}
	if _, hasRawOpenAI := testEnv["OPENAI_API_KEY"]; hasRawOpenAI {
		t.Fatalf("raw OPENAI_API_KEY should have been stripped when proxied")
	}

	// Restore AnthropicUpstream for budget cap test over real yamux StreamLLMProxy!
	s.mod.cfg.AnthropicUpstream = anthropicUp.URL

	// 2. Create run with budget_usd = $0.05 -> first call spends $0.105 -> second call gets 429 budget_exceeded!
	cResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"prompt":        "Budget test",
		"cli_adapter":   "claude-code",
		"budget_usd":    0.05,
		"use_llm_proxy": true,
	}, nil)
	var run autostore.AgentRun
	decodeJSON(t, cResp, &run)

	waitFor(t, 3*time.Second, func() bool {
		fn.mu.Lock()
		defer fn.mu.Unlock()
		return len(fn.runStarts) == 1
	}, "run start with llm proxy")

	fn.mu.Lock()
	llmTok := fn.runStarts[0].LLMProxy.Token
	fn.mu.Unlock()
	if llmTok == "" {
		t.Fatalf("expected non-empty LLM proxy token")
	}

	// Send first Anthropic request over yamux StreamLLMProxy!
	callViaStream := func() int {
		st, err := fn.ymx.OpenStream()
		if err != nil {
			t.Fatalf("open llm stream: %v", err)
		}
		if err := l1proto.WriteStreamHeader(st, l1proto.StreamHeader{
			Kind:  autoproto.StreamLLMProxy,
			EnvID: run.EnvironmentID,
		}); err != nil {
			t.Fatalf("write llm hdr: %v", err)
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return st, nil
			},
			DisableKeepAlives: true,
		}
		cli := &http.Client{Transport: tr}
		req, _ := http.NewRequest(http.MethodPost, "http://litchi.local/llm-proxy/anthropic/v1/messages", strings.NewReader(`{"model":"claude-3-5-sonnet"}`))
		req.Header.Set("x-api-key", llmTok)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("stream llm request: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := callViaStream(); code != http.StatusOK {
		t.Fatalf("first LLM call expected 200, got %d", code)
	}
	if code := callViaStream(); code != http.StatusTooManyRequests {
		t.Fatalf("second LLM call expected 429 budget_exceeded, got %d", code)
	}

	updated, _ := s.mod.Store().GetRun(context.Background(), run.ID)
	if updated.SpentUSD <= 0.05 || updated.State != autoproto.RunStateNeedsHuman {
		t.Fatalf("expected spent_usd > 0.05 and state=needs_human, got spent=%.4f state=%q", updated.SpentUSD, updated.State)
	}
	select {
	case msg := <-notifCh:
		if !strings.Contains(msg, "budget_exceeded") {
			t.Fatalf("unexpected notification payload: %s", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for budget_exceeded webhook notification")
	}
}

func TestAutomationsCronWebhookGitHubPRAndNotifications(t *testing.T) {
	// Mock GitHub API server.
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pulls"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"html_url":"https://github.com/acme/demo/pull/42"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghAPI.Close()

	s := newTestStack(t, nil, func(c *Config) {
		c.GitHubWebhookSecret = "gh-wh-secret"
		c.GitHubAPIBase = ghAPI.URL
	})
	fn := s.connectNode("node-gh")

	// Seed GITHUB_TOKEN and OPENAI_API_KEY so codex run exercises LLMProxy across hibernate-resume.
	ct, nonce, _ := s.hub.Vault().Encrypt([]byte("ghp_test_token"))
	_, _ = s.store.UpsertSecret(context.Background(), l1store.Secret{
		ID: "sec-gh", Scope: "global", Key: "GITHUB_TOKEN", Ciphertext: ct, Nonce: nonce,
	})
	oaiCT, oaiNonce, _ := s.hub.Vault().Encrypt([]byte("sk-codex-test-key"))
	_, _ = s.store.UpsertSecret(context.Background(), l1store.Secret{
		ID: "sec-oai", Scope: "global", Key: "OPENAI_API_KEY", Ciphertext: oaiCT, Nonce: oaiNonce,
	})

	// 1. Create a webhook automation & manually trigger -> returns {"run": ...}.
	aResp := s.doJSON(http.MethodPost, "/api/v1/automations", map[string]any{
		"name":            "Deploy Triage",
		"kind":            "webhook",
		"config":          map[string]string{"secret": "auto-secret"},
		"prompt_template": "Investigate {{alert}}",
	}, nil)
	if aResp.StatusCode != http.StatusCreated {
		t.Fatalf("create automation status=%d", aResp.StatusCode)
	}
	var auto autostore.Automation
	decodeJSON(t, aResp, &auto)

	trigResp := s.doJSON(http.MethodPost, "/api/v1/automations/"+auto.ID+"/trigger", map[string]string{"alert": "500 spike"}, nil)
	if trigResp.StatusCode != http.StatusCreated {
		t.Fatalf("trigger automation status=%d", trigResp.StatusCode)
	}
	var trigBody struct {
		Run *autostore.AgentRun `json:"run"`
	}
	decodeJSON(t, trigResp, &trigBody)
	if trigBody.Run == nil || trigBody.Run.Prompt != "Investigate 500 spike" {
		t.Fatalf("unexpected trigger response: %+v", trigBody)
	}

	// Webhook with invalid signature MUST return 401; valid HMAC succeeds.
	badWH := s.doJSON(http.MethodPost, "/api/v1/webhooks/"+auto.ID, map[string]string{"alert": "bad"}, map[string]string{
		"X-Litchi-Signature-256": "sha256=deadbeef",
	})
	if badWH.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad webhook signature, got %d", badWH.StatusCode)
	}
	badWH.Body.Close()

	// 2. Create codex run with repo_url + budget -> open GitHub PR -> hibernate env -> PR comment webhook auto-resumes via node.run.start!
	runResp := s.doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"prompt":        "Implement feature X",
		"repo_url":      "https://github.com/acme/demo.git",
		"cli_adapter":   "codex",
		"budget_usd":    1.50,
		"use_llm_proxy": true,
	}, nil)
	var prRun autostore.AgentRun
	decodeJSON(t, runResp, &prRun)
	waitFor(t, 3*time.Second, func() bool {
		fn.mu.Lock()
		defer fn.mu.Unlock()
		return len(fn.runStarts) >= 2
	}, "pr run started")

	prResp := s.doJSON(http.MethodPost, "/api/v1/runs/"+prRun.ID+"/pr", map[string]any{
		"title": "Feature X",
	}, nil)
	if prResp.StatusCode != http.StatusOK {
		t.Fatalf("create PR status=%d", prResp.StatusCode)
	}
	var prOut createPRResponse
	decodeJSON(t, prResp, &prOut)
	if prOut.PRURL != "https://github.com/acme/demo/pull/42" {
		t.Fatalf("unexpected PR URL: %+v", prOut)
	}

	// Transition run to ready_for_review and hibernate environment.
	_ = fn.rpc.Call(context.Background(), autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: prRun.ID, EnvID: prRun.EnvironmentID, State: autoproto.RunStateReadyForReview,
	}, nil)
	s.doJSON(http.MethodPost, "/api/v1/environments/"+prRun.EnvironmentID+"/hibernate", nil, nil).Body.Close()

	fn.mu.Lock()
	startsBeforeResume := len(fn.runStarts)
	fn.mu.Unlock()

	// Send signed GitHub issue_comment webhook for PR #42 -> auto-resumes env & dispatches node.run.start!
	commentBody := []byte(`{
		"action": "created",
		"comment": {"body": "Please add a nil check", "user": {"login": "reviewer"}},
		"issue": {"number": 42, "pull_request": {"html_url": "https://github.com/acme/demo/pull/42"}},
		"repository": {"full_name": "acme/demo", "clone_url": "https://github.com/acme/demo.git"}
	}`)
	mac := hmac.New(sha256.New, []byte("gh-wh-secret"))
	mac.Write(commentBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req, _ := http.NewRequest(http.MethodPost, s.server.URL+"/api/v1/webhooks/github", bytes.NewReader(commentBody))
	req.Header.Set("X-GitHub-Event", "issue_comment")
	req.Header.Set("X-Hub-Signature-256", sig)
	ghResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("github webhook: %v", err)
	}
	var ghOut map[string]any
	decodeJSON(t, ghResp, &ghOut)
	if ghResp.StatusCode != http.StatusOK || ghOut["resumed"] != true || ghOut["delivered"] != true {
		t.Fatalf("expected resumed=true delivered=true on PR comment webhook, got status=%d body=%+v", ghResp.StatusCode, ghOut)
	}

	// Verify hibernate-resume dispatched node.run.start (preserving cli_adapter, LLMProxy, timeout, and comment prompt)!
	fn.mu.Lock()
	startsAfterResume := len(fn.runStarts)
	var resumedStart autoproto.RunStartParams
	if startsAfterResume > startsBeforeResume {
		resumedStart = fn.runStarts[startsAfterResume-1]
	}
	msgCount := len(fn.runMsgs)
	fn.mu.Unlock()
	if startsAfterResume != startsBeforeResume+1 {
		t.Fatalf("expected node.run.start on hibernate resume (got starts before=%d after=%d, send_message=%d)", startsBeforeResume, startsAfterResume, msgCount)
	}
	if resumedStart.RunID != prRun.ID || resumedStart.CLIAdapter != "codex" {
		t.Fatalf("expected resumed node.run.start to preserve run_id and cli_adapter=codex, got %+v", resumedStart)
	}
	if !strings.Contains(resumedStart.Prompt, "Please add a nil check") {
		t.Fatalf("expected resumed node.run.start prompt to carry PR comment, got %q", resumedStart.Prompt)
	}
	if resumedStart.LLMProxy == nil || !resumedStart.LLMProxy.Enabled || resumedStart.LLMProxy.Token == "" || !resumedStart.LLMProxy.Providers.OpenAI {
		t.Fatalf("expected resumed node.run.start to carry LLMProxy config for codex, got %+v", resumedStart.LLMProxy)
	}
	if resumedStart.TimeoutSec <= 0 {
		t.Fatalf("expected positive TimeoutSec on resumed node.run.start, got %d", resumedStart.TimeoutSec)
	}
	resumedRun, _ := s.mod.Store().GetRun(context.Background(), prRun.ID)
	if resumedRun.State != autoproto.RunStateRunning {
		t.Fatalf("expected run state=running after hibernate resume, got %q", resumedRun.State)
	}
	runEvents, _ := s.mod.Store().ListRunEvents(context.Background(), prRun.ID, 0)
	foundUserMsg := false
	for _, ev := range runEvents {
		if ev.Type == autoproto.EventUserMessage && strings.Contains(string(ev.Payload), "Please add a nil check") {
			foundUserMsg = true
			break
		}
	}
	if !foundUserMsg {
		t.Fatalf("expected EventUserMessage persisted after hibernate resume")
	}

	// 3. GitHub webhook MUST fail closed when AuthToken is configured and no GITHUB_WEBHOOK_SECRET exists!
	authStack := newTestStack(t, func(hc *hub.Config) {
		hc.AuthToken = "operator-secret-token"
	}, nil)
	unauthGH := authStack.doJSON(http.MethodPost, "/api/v1/webhooks/github", map[string]any{"zen": "test"}, map[string]string{
		"X-GitHub-Event": "ping",
	})
	if unauthGH.StatusCode != http.StatusServiceUnavailable && unauthGH.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected GitHub webhook to fail closed (503/401) when AuthToken is set without secret, got %d", unauthGH.StatusCode)
	}
	unauthGH.Body.Close()

	// Keyless dev mode (AuthToken == "" and no secret) still permits unsigned webhook testing.
	devStack := newTestStack(t, nil, nil)
	devGH := devStack.doJSON(http.MethodPost, "/api/v1/webhooks/github", map[string]any{"zen": "dev"}, map[string]string{
		"X-GitHub-Event": "ping",
	})
	if devGH.StatusCode != http.StatusOK {
		t.Fatalf("expected keyless dev GitHub ping to return 200, got %d", devGH.StatusCode)
	}
	devGH.Body.Close()

	// 4. Cron schedule check.
	ok, err := MatchCron("*/15 * * * *", time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC))
	if err != nil || !ok {
		t.Fatalf("MatchCron expected true, got ok=%v err=%v", ok, err)
	}
}
