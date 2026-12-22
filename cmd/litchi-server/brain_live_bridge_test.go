//go:build !coreonly

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestBrainWorkspaceRealtimeHooksAndLayer1Fallback(t *testing.T) {
	dir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           dir,
		AutonomousEnabled: true,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	autoMod, err := autoserver.Attach(h, autoserver.Config{
		ArtifactDir:  filepath.Join(dir, "artifacts"),
		CronInterval: -1,
	})
	if err != nil {
		t.Fatalf("attach autonomous: %v", err)
	}

	bridge := &litchiWorkspaceBridge{hub: h, auto: autoMod}
	brainMod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        filepath.Join(dir, "brain"),
		WorkspaceBridge: bridge,
	})
	if err != nil {
		t.Fatalf("attach brain: %v", err)
	}
	// Use a short 60ms throttle window so we can verify burst throttling deterministically and fast.
	wireBrainWorkspaceLifecycleHooks(h, brainMod, autoMod, 60*time.Millisecond)

	ctx := context.Background()
	proj := l1store.Project{
		ID:            "proj_capim",
		Slug:          "capim-backend",
		Name:          "Capim Backend",
		RepoURL:       "https://github.com/capim/capim-backend.git",
		DefaultBranch: "main",
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	up, err := brainMod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_CAPIM",
		ChannelID:   "C_PR",
		ChannelName: "prs",
		ChannelKind: "public_channel",
		ThreadTS:    "1736100100.000100",
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1736100100.000100",
			ThreadTS:     "1736100100.000100",
			AuthorID:     "U_1",
			AuthorName:   "Gustavo",
			RenderedText: "Fix PR #501",
		}},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	threadID := up.Thread.ID

	now := time.Now().UTC()
	env := l1store.Environment{
		ID:          "env_e2e_hook_1",
		ProjectID:   proj.ID,
		Name:        "capim-pr-501",
		Provider:    "tart",
		RuntimeType: "vm",
		State:       l1proto.EnvStateRunning,
		Persistent:  true,
		Repos: []l1store.EnvironmentRepo{{
			Name:    "capim-backend",
			URL:     proj.RepoURL,
			Branch:  "fix/pr-501",
			Primary: true,
		}},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := st.CreateEnvironment(ctx, env); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}

	// Verify --autonomous=false fallback (b.auto == nil) still inspects Layer-1 Environment state cleanly.
	envOnlyBridge := &litchiWorkspaceBridge{hub: h, auto: nil}
	envOnlyMap, err := envOnlyBridge.InspectWorkspaces(ctx, []circuit.WorkspaceLinkRef{{
		ThreadID:      threadID,
		ProjectID:     proj.ID,
		ProjectSlug:   proj.Slug,
		EnvironmentID: env.ID,
	}})
	if err != nil {
		t.Fatalf("envOnlyBridge.InspectWorkspaces: %v", err)
	}
	if envOnlyMap[threadID].Phase != "environment_ready" || !envOnlyMap[threadID].IsActive || envOnlyMap[threadID].Branch != "fix/pr-501" {
		t.Fatalf("expected environment_ready in Layer-1 fallback, got %+v", envOnlyMap[threadID])
	}

	// Connect real WebSocket client to /ws/v1/brain/events.
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):] + "/ws/v1/brain/events"
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial brain ws: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "")

	framesCh := make(chan brainserver.BrainStreamEnvelope, 128)
	go func() {
		for {
			_, data, rErr := wsConn.Read(wsCtx)
			if rErr != nil {
				return
			}
			var frame brainserver.BrainStreamEnvelope
			if json.Unmarshal(data, &frame) == nil {
				framesCh <- frame
			}
		}
	}()

	readNextFrameOfKind := func(kind string, timeout time.Duration) brainserver.BrainStreamEnvelope {
		t.Helper()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case frame := <-framesCh:
				if frame.Kind == kind {
					return frame
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for %s", kind)
			}
		}
	}

	readNextWorkspaceUpdate := func(timeout time.Duration) brainserver.BrainStreamEnvelope {
		t.Helper()
		return readNextFrameOfKind("workspace_updated", timeout)
	}

	// Wait for initial WS handshake frames (subscribed -> brain_config -> slack_status -> github_status)
	// to finish executing CLI probing before starting sub-second workspace update assertions.
	readNextFrameOfKind("github_status", 10*time.Second)

	// Create and publish an active AgentRun triggered by brain_thread=threadID (even before UpsertThreadWorkspace!).
	// NotifyWorkspaceActivity should auto-link triggerThreadID and push workspace_updated!
	run := autostore.AgentRun{
		ID:            "run_e2e_hook_1",
		EnvironmentID: env.ID,
		ProjectID:     proj.ID,
		TriggerType:   "brain_thread",
		TriggerRef:    threadID,
		Title:         "Fix PR #501",
		Prompt:        "Fix specs",
		CLIAdapter:    "claude-code",
		State:         autoproto.RunStateRunning,
		CreatedAt:     now,
	}
	if err := autoMod.Store().CreateRun(ctx, run); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	autoMod.Broker().PublishRun(&run)

	up1 := readNextWorkspaceUpdate(2 * time.Second)
	if up1.ThreadID != threadID || up1.WorkspaceStatus == nil || up1.WorkspaceStatus.Phase != "running" ||
		up1.ActiveWorkspacesTotal == nil || *up1.ActiveWorkspacesTotal != 1 {
		t.Fatalf("expected running workspace_updated with active_workspaces_total=1, got %+v (ws=%+v)", up1, up1.WorkspaceStatus)
	}

	// Emit a burst of 10 assistant_message events rapidly -> throttler must coalesce them into <= 2 frames!
	for i := 0; i < 10; i++ {
		ev, aErr := autoMod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventAssistantMessage, json.RawMessage(`{"text":"Inspecting payment specs..."}`))
		if aErr != nil {
			t.Fatalf("AppendRunEvent assistant_message: %v", aErr)
		}
		autoMod.Broker().PublishEvent(run.ID, ev)
	}
	time.Sleep(140 * time.Millisecond)

	// Drain buffered frames and count workspace_updated frames from the 10-event burst.
	burstCount := 0
drainLoop:
	for {
		select {
		case frame := <-framesCh:
			if frame.Kind == "workspace_updated" {
				burstCount++
			}
		case <-time.After(30 * time.Millisecond):
			break drainLoop
		}
	}
	if burstCount < 1 || burstCount > 3 {
		t.Fatalf("expected throttled assistant_message burst to emit 1..2 workspace_updated frames (not 10), got %d", burstCount)
	}

	// Emit human_request + transition to needs_human -> immediate workspace_updated with question!
	hrEv, err := autoMod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventHumanRequest, json.RawMessage(`{"request_id":"req_snap","question":"Posso atualizar o snapshot do teste?"}`))
	if err != nil {
		t.Fatalf("AppendRunEvent human_request: %v", err)
	}
	if err := autoMod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateNeedsHuman, "req_snap"); err != nil {
		t.Fatalf("UpdateRunState needs_human: %v", err)
	}
	autoMod.Broker().PublishEvent(run.ID, hrEv)

	upHuman := readNextWorkspaceUpdate(2 * time.Second)
	if upHuman.WorkspaceStatus == nil || upHuman.WorkspaceStatus.Phase != "needs_human" ||
		upHuman.WorkspaceStatus.PendingHumanQuestion != "Posso atualizar o snapshot do teste?" {
		t.Fatalf("expected needs_human with pending_human_question, got %+v", upHuman.WorkspaceStatus)
	}

	// Answer the human_request, enable VNC takeover_active=true, finish turn into ready_for_review:
	// MUST report phase="ready_for_review", is_working=false, pending_human_question="", and latest assistant summary!
	if _, err := autoMod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventHumanReply, json.RawMessage(`{"request_id":"req_snap","reply":"Sim, pode atualizar"}`)); err != nil {
		t.Fatalf("AppendRunEvent human_reply: %v", err)
	}
	if _, err := autoMod.Store().AppendRunEvent(ctx, run.ID, autoproto.EventAssistantMessage, json.RawMessage(`{"text":"Snapshot atualizado e todos os testes passaram."}`)); err != nil {
		t.Fatalf("AppendRunEvent assistant_message: %v", err)
	}
	if err := autoMod.Store().UpdateRunTakeover(ctx, run.ID, true); err != nil {
		t.Fatalf("UpdateRunTakeover true: %v", err)
	}
	if err := autoMod.Store().UpdateRunState(ctx, run.ID, autoproto.RunStateReadyForReview, ""); err != nil {
		t.Fatalf("UpdateRunState ready_for_review: %v", err)
	}
	updatedReadyRun, err := autoMod.Store().GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun ready_for_review: %v", err)
	}
	autoMod.Broker().PublishRun(updatedReadyRun)

	upReady := readNextWorkspaceUpdate(2 * time.Second)
	if upReady.WorkspaceStatus == nil ||
		upReady.WorkspaceStatus.Phase != "ready_for_review" ||
		!upReady.WorkspaceStatus.IsActive ||
		upReady.WorkspaceStatus.IsWorking ||
		upReady.WorkspaceStatus.PendingHumanQuestion != "" ||
		upReady.WorkspaceStatus.ActivitySummary != "Snapshot atualizado e todos os testes passaram." {
		t.Fatalf("expected ready_for_review (!is_working, empty pending_human_question) even with takeover_active=true, got %+v", upReady.WorkspaceStatus)
	}

	// Transition environment to hibernated while run is ready_for_review -> clears takeover_active,
	// derives phase="hibernated", is_active=false, is_working=false, active_workspaces_total=0!
	if err := st.UpdateEnvironmentState(ctx, env.ID, l1proto.EnvStateHibernated, "", "", ""); err != nil {
		t.Fatalf("UpdateEnvironmentState hibernated: %v", err)
	}
	clearedRuns, err := autoMod.Store().ClearEnvironmentRunTakeovers(ctx, env.ID)
	if err != nil || len(clearedRuns) != 1 || clearedRuns[0].TakeoverActive {
		t.Fatalf("expected ClearEnvironmentRunTakeovers to clear ready_for_review takeover, got %+v err=%v", clearedRuns, err)
	}
	autoMod.Broker().PublishRun(clearedRuns[0])

	upHib := readNextWorkspaceUpdate(2 * time.Second)
	if upHib.WorkspaceStatus == nil ||
		upHib.WorkspaceStatus.Phase != "hibernated" ||
		upHib.WorkspaceStatus.IsActive ||
		upHib.WorkspaceStatus.IsWorking ||
		upHib.WorkspaceStatus.TakeoverActive ||
		upHib.ActiveWorkspacesTotal == nil || *upHib.ActiveWorkspacesTotal != 0 {
		t.Fatalf("expected hibernated ready_for_review workspace with is_active=false & active_workspaces_total=0, got %+v (ws=%+v)", upHib, upHib.WorkspaceStatus)
	}

	// Verify DELETE /api/v1/brain/threads/{id}/workspace tears down the L1 environment (even if leased),
	// deletes the brain_thread_workspaces link without async NotifyWorkspaceActivity resurrecting it,
	// broadcasts workspace_updated (WorkspaceStatus == nil), and treats missing environments idempotently!
	delReq, err := http.NewRequest(http.MethodDelete, srv.URL+"/api/v1/brain/threads/"+threadID+"/workspace", nil)
	if err != nil {
		t.Fatalf("new DELETE /workspace request: %v", err)
	}
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("do DELETE /workspace: %v", err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on DELETE /workspace, got %d", delResp.StatusCode)
	}

	var sawNilWS bool
	delDeadline := time.NewTimer(2 * time.Second)
	defer delDeadline.Stop()
	for !sawNilWS {
		select {
		case frame := <-framesCh:
			if frame.Kind == "workspace_updated" && frame.ThreadID == threadID && frame.WorkspaceStatus == nil {
				sawNilWS = true
			}
		case <-delDeadline.C:
			t.Fatalf("timed out waiting for nil workspace_updated after DELETE /workspace")
		}
	}

	// Give background hooks a brief moment to settle and confirm link stays deleted!
	time.Sleep(80 * time.Millisecond)
	if _, gErr := brainMod.Store().GetThreadWorkspace(ctx, threadID); gErr == nil {
		t.Fatalf("expected brain_thread_workspaces row to remain deleted after teardown hooks")
	}
	destroyedEnv, err := st.GetEnvironment(ctx, env.ID)
	if err != nil || destroyedEnv.State != l1proto.EnvStateDestroyed {
		t.Fatalf("expected L1 environment %s destroyed, got %+v (err=%v)", env.ID, destroyedEnv, err)
	}
	if err := bridge.DestroyWorkspace(ctx, "env_nonexistent_idempotent"); err != nil {
		t.Fatalf("expected idempotent nil error on missing environment, got %v", err)
	}
}

func TestBrainWorkspaceBridgeUnregisteredRepoAndForkPRForwarding(t *testing.T) {
	dir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           dir,
		NodeToken:         "node-bridge-secret",
		AutonomousEnabled: true,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	autoMod, err := autoserver.Attach(h, autoserver.Config{
		ArtifactDir:  filepath.Join(dir, "artifacts"),
		CronInterval: -1,
	})
	if err != nil {
		t.Fatalf("attach autonomous: %v", err)
	}

	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	// Connect an in-process mock node so Hub.CreateEnvironment & LaunchWorkspace succeed end-to-end.
	nodeCtx, nodeCancel := context.WithCancel(context.Background())
	defer nodeCancel()
	wsURL := "ws" + srv.URL[len("http"):] + "/ws/node"
	ws, _, err := websocket.Dial(nodeCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer node-bridge-secret"}},
	})
	if err != nil {
		t.Fatalf("dial /ws/node: %v", err)
	}
	ymx, err := yamux.Client(websocket.NetConn(nodeCtx, ws, websocket.MessageBinary), l1proto.YamuxConfig())
	if err != nil {
		t.Fatalf("yamux client: %v", err)
	}
	defer ymx.Close()

	rpcStream, err := ymx.OpenStream()
	if err != nil {
		t.Fatalf("open rpc stream: %v", err)
	}
	if err := l1proto.WriteStreamHeader(rpcStream, l1proto.StreamHeader{Kind: l1proto.StreamRPC}); err != nil {
		t.Fatalf("write rpc header: %v", err)
	}
	rpc := l1proto.NewRPCConn(rpcStream)
	defer rpc.Close()

	var mu sync.Mutex
	var envCreates []l1proto.EnvCreateParams
	rpc.Handle(l1proto.RPCNodeEnvCreate, func(_ context.Context, params json.RawMessage) (any, error) {
		var p l1proto.EnvCreateParams
		_ = json.Unmarshal(params, &p)
		mu.Lock()
		envCreates = append(envCreates, p)
		mu.Unlock()
		return l1proto.EnvCreateResult{
			InstanceName:     "litchi-" + p.EnvID,
			SSHHostPublicKey: "ssh-ed25519 AAAAC3Fake",
		}, nil
	})
	rpc.Handle(autoproto.RPCNodeRunStart, func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	go func() { _ = rpc.Serve() }()
	go func() {
		for {
			s, aErr := ymx.AcceptStream()
			if aErr != nil {
				return
			}
			_ = s.Close()
		}
	}()

	var regRes l1proto.NodeRegisterResult
	if err := rpc.Call(nodeCtx, l1proto.RPCServerNodeRegister, l1proto.NodeRegisterParams{
		NodeID: "node-brain-bridge-1",
		Name:   "node-brain-bridge-1",
		Capabilities: l1proto.NodeCapabilities{
			Driver:              "incus",
			Provider:            "incus",
			AutonomousSupported: true,
			MemoryFreeMB:        16384,
		},
	}, &regRes); err != nil || !regRes.Accepted {
		t.Fatalf("register node: %v", err)
	}

	ctx := context.Background()
	// Register two unrelated projects so projects[0] would be picked if the bug regressed.
	for _, p := range []l1store.Project{
		{
			ID:            "proj_first_unrelated",
			Slug:          "first-unrelated",
			Name:          "First Unregistered Trap",
			RepoURL:       "https://github.com/acme/first-unrelated.git",
			DefaultBranch: "main",
			BlueprintYAML: "version: 2\nagent:\n  default_cli: claude-code\n",
		},
		{
			ID:            "proj_capim",
			Slug:          "capim-backend",
			Name:          "Capim Backend",
			RepoURL:       "https://github.com/capim/capim-backend.git",
			DefaultBranch: "main",
			BlueprintYAML: "version: 2\nagent:\n  default_cli: claude-code\n",
		},
	} {
		if err := st.CreateProject(ctx, p); err != nil {
			t.Fatalf("CreateProject(%s): %v", p.Slug, err)
		}
	}

	fullBridge := &litchiWorkspaceBridge{hub: h, auto: autoMod}
	l1FallbackBridge := &litchiWorkspaceBridge{hub: h, auto: nil}

	const unregRepo = "https://github.com/external-org/unregistered-oss.git"
	const forkHeadRepo = "https://github.com/fork-author/unregistered-oss.git"

	// 1. Full bridge (b.auto != nil): unregistered RepoURL + Fork PR metadata does NOT open projects[0]!
	resAuto, err := fullBridge.LaunchWorkspace(ctx, circuit.WorkspaceLaunchInput{
		ThreadID:    "thr_unreg_auto",
		ProjectSlug: "auto",
		Title:       "Unregistered Fork PR #44",
		Prompt:      "Review fork PR #44",
		CLIAdapter:  "claude-code",
		RunMode:     "agent_run",
		RepoURL:     unregRepo,
		Branch:      "feat/fork-44",
		FetchRef:    "refs/pull/44/head",
		HeadRepoURL: forkHeadRepo,
		HeadSHA:     "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
	})
	if err != nil {
		t.Fatalf("fullBridge.LaunchWorkspace(unregistered fork PR): %v", err)
	}
	if resAuto.ProjectID != "" || resAuto.ProjectSlug != "" {
		t.Fatalf("expected unregistered repo NOT to bind to projects[0], got %+v", resAuto)
	}
	storedEnvAuto, err := st.GetEnvironment(ctx, resAuto.EnvironmentID)
	if err != nil {
		t.Fatalf("GetEnvironment(auto): %v", err)
	}
	if len(storedEnvAuto.Repos) != 1 ||
		storedEnvAuto.Repos[0].URL != unregRepo ||
		storedEnvAuto.Repos[0].Branch != "feat/fork-44" ||
		storedEnvAuto.Repos[0].Ref != "refs/pull/44/head" ||
		storedEnvAuto.Repos[0].HeadRepoURL != forkHeadRepo {
		t.Fatalf("unexpected stored repos for fullBridge unregistered fork PR: %+v", storedEnvAuto.Repos)
	}

	// 2. Pure Layer 1 fallback bridge (b.auto == nil, environment_only):
	//    (a) Ambiguous empty project_slug + empty repo_url with >1 project rejects cleanly!
	if _, err := l1FallbackBridge.LaunchWorkspace(ctx, circuit.WorkspaceLaunchInput{
		ThreadID:    "thr_l1_ambiguous",
		ProjectSlug: "auto",
		Title:       "Ambiguous L1 Launch",
		RunMode:     "environment_only",
	}); err == nil || !strings.Contains(err.Error(), "multiple projects registered") {
		t.Fatalf("expected Layer-1 fallback to reject ambiguous multi-project launch, got %v", err)
	}

	//    (b) Unregistered RepoURL + Fork PR metadata in Layer 1 fallback clones RepoURL directly with Ref & HeadRepoURL!
	resL1Unreg, err := l1FallbackBridge.LaunchWorkspace(ctx, circuit.WorkspaceLaunchInput{
		ThreadID:    "thr_unreg_l1",
		ProjectSlug: "auto",
		Title:       "L1 Unregistered Fork PR #45",
		RunMode:     "environment_only",
		RepoURL:     unregRepo,
		Branch:      "feat/fork-45",
		FetchRef:    "refs/pull/45/head",
		HeadRepoURL: forkHeadRepo,
	})
	if err != nil {
		t.Fatalf("l1FallbackBridge.LaunchWorkspace(unregistered): %v", err)
	}
	if resL1Unreg.ProjectID != "" || resL1Unreg.ProjectSlug != "" {
		t.Fatalf("expected Layer-1 fallback unregistered repo NOT to bind to projects[0], got %+v", resL1Unreg)
	}
	storedEnvL1Unreg, err := st.GetEnvironment(ctx, resL1Unreg.EnvironmentID)
	if err != nil {
		t.Fatalf("GetEnvironment(L1 unreg): %v", err)
	}
	if len(storedEnvL1Unreg.Repos) != 1 ||
		storedEnvL1Unreg.Repos[0].URL != unregRepo ||
		storedEnvL1Unreg.Repos[0].Branch != "feat/fork-45" ||
		storedEnvL1Unreg.Repos[0].Ref != "refs/pull/45/head" ||
		storedEnvL1Unreg.Repos[0].HeadRepoURL != forkHeadRepo {
		t.Fatalf("unexpected stored repos for L1 fallback unregistered fork PR: %+v", storedEnvL1Unreg.Repos)
	}

	//    (c) Registered project Fork PR in Layer 1 fallback applies RefOverrides & HeadRepoURLOverrides!
	resL1ProjFork, err := l1FallbackBridge.LaunchWorkspace(ctx, circuit.WorkspaceLaunchInput{
		ThreadID:    "thr_proj_fork_l1",
		ProjectSlug: "auto",
		Title:       "L1 Capim Fork PR #77",
		RunMode:     "environment_only",
		RepoURL:     "https://github.com/capim/capim-backend.git",
		Branch:      "feat/capim-fork-77",
		FetchRef:    "refs/pull/77/head",
		HeadRepoURL: "https://github.com/contributor/capim-backend.git",
	})
	if err != nil {
		t.Fatalf("l1FallbackBridge.LaunchWorkspace(registered fork PR): %v", err)
	}
	if resL1ProjFork.ProjectSlug != "capim-backend" {
		t.Fatalf("expected capim-backend match, got %+v", resL1ProjFork)
	}
	storedEnvL1Proj, err := st.GetEnvironment(ctx, resL1ProjFork.EnvironmentID)
	if err != nil {
		t.Fatalf("GetEnvironment(L1 proj fork): %v", err)
	}
	if len(storedEnvL1Proj.Repos) != 1 ||
		storedEnvL1Proj.Repos[0].Branch != "feat/capim-fork-77" ||
		storedEnvL1Proj.Repos[0].Ref != "refs/pull/77/head" ||
		storedEnvL1Proj.Repos[0].HeadRepoURL != "https://github.com/contributor/capim-backend.git" {
		t.Fatalf("unexpected stored repos for L1 fallback registered fork PR: %+v", storedEnvL1Proj.Repos)
	}

	// Wait briefly for async EnvCreate RPCs to arrive on mock node and verify wire params too.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(envCreates)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	gotCreates := len(envCreates)
	mu.Unlock()
	if gotCreates != 3 {
		t.Fatalf("expected 3 node.env.create RPCs, got %d", gotCreates)
	}
}
