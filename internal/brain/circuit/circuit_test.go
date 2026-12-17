package circuit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type mockWorkspaceBridge struct {
	mu       sync.Mutex
	projects []ProjectSummary
	launches []WorkspaceLaunchInput
}

func (b *mockWorkspaceBridge) ListProjects(_ context.Context) ([]ProjectSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]ProjectSummary(nil), b.projects...), nil
}

func (b *mockWorkspaceBridge) LaunchWorkspace(_ context.Context, in WorkspaceLaunchInput) (*WorkspaceLaunchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.launches = append(b.launches, in)

	if in.ReuseWorkspace && in.ExistingEnvironmentID != "" {
		return &WorkspaceLaunchResult{
			ProjectID:     "proj_1",
			ProjectSlug:   firstNonEmpty(in.ProjectSlug, "payments-api"),
			EnvironmentID: in.ExistingEnvironmentID,
			RunID:         firstNonEmpty(in.ExistingRunID, "run_followup_1"),
			Reused:        true,
			Mode:          "followup_message",
		}, nil
	}

	slug := in.ProjectSlug
	if slug == "" || slug == "auto" {
		slug = "payments-api"
	}
	return &WorkspaceLaunchResult{
		ProjectID:     "proj_1",
		ProjectSlug:   slug,
		EnvironmentID: "env_brain_1",
		RunID:         "run_brain_1",
		Reused:        false,
		Mode:          "new_run",
	}, nil
}

func newTestCircuitEnv(t *testing.T) (*Engine, *workspace.Manager, *brainstore.Store, *mockWorkspaceBridge) {
	t.Helper()
	l1, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = l1.Close() })

	bs, err := brainstore.New(l1)
	if err != nil {
		t.Fatalf("new brain store: %v", err)
	}

	wsMgr := workspace.NewManager(t.TempDir())
	if err := wsMgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("bootstrap workspace: %v", err)
	}

	bridge := &mockWorkspaceBridge{
		projects: []ProjectSummary{
			{
				ID:            "proj_1",
				Slug:          "payments-api",
				Name:          "Payments API",
				RepoURL:       "https://github.com/acme/payments-api.git",
				DefaultBranch: "main",
				RepoURLs:      []string{"https://github.com/acme/payments-api.git"},
			},
		},
	}

	// Disable host CLI binary lookup in unit tests so tests are fast, deterministic, and offline-safe.
	runner := &agents.Runner{DisableHostPath: true}

	eng := NewEngine(EngineConfig{
		Workspace:       wsMgr,
		Store:           bs,
		AgentRunner:     runner,
		WorkspaceBridge: bridge,
	})
	return eng, wsMgr, bs, bridge
}

func TestExecuteFlowDryRunInhibitionLiveOverseeAndWorkspaceReuse(t *testing.T) {
	eng, wsMgr, bs, bridge := newTestCircuitEnv(t)
	ctx := context.Background()

	triageFlow, err := wsMgr.GetFlow("90-default-triage")
	if err != nil {
		t.Fatalf("load starter 90-default-triage flow: %v", err)
	}

	// Seed an engineering bug thread in SQLite.
	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-payments",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734400000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Permalink:      "https://capim.slack.com/archives/C_ENG/p1734400000000100",
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734400000.000100",
				ThreadTS:     "1734400000.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RenderedText: "Urgent bug in payments-api: webhook retry query is causing a 500 timeout error in prod. Decidimos adicionar lock idempotente — consegue debuggar o código?",
				MessageTime:  time.Now().UTC(),
			},
		},
	})
	if err != nil {
		t.Fatalf("seed bug thread: %v", err)
	}
	bugThread := *upRes.Thread
	bugMsgs := upRes.Messages

	// 1. Dry-run simulation must persist FlowRun(mode="dry_run"), propose actions,
	//    and NEVER insert live brain_action_items or invoke WorkspaceBridge.LaunchWorkspace.
	simRes, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          *triageFlow,
		Thread:        bugThread,
		Messages:      bugMsgs,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow dry_run: %v", err)
	}
	if simRes.Run == nil || simRes.Run.Mode != brainstore.FlowRunModeDryRun {
		t.Fatalf("expected persisted dry_run FlowRun, got %+v", simRes.Run)
	}
	if len(simRes.ProposedActions) == 0 {
		t.Fatalf("expected proposed_actions from dry_run simulation, got 0")
	}
	pendingCount, _ := bs.PendingOverseeCount(ctx)
	if pendingCount != 0 {
		t.Fatalf("expected 0 persisted live action items after dry_run, got %d", pendingCount)
	}
	bridge.mu.Lock()
	if len(bridge.launches) != 0 {
		t.Fatalf("expected 0 external workspace launches during dry_run, got %d", len(bridge.launches))
	}
	bridge.mu.Unlock()

	// 2. Live execution with default_policy="oversee" persists pending_oversee items (including litchi_workspace).
	liveRes, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          *triageFlow,
		Thread:        bugThread,
		Messages:      bugMsgs,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "manual",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow live: %v", err)
	}
	var wsItem, memItem *brainstore.ActionItem
	for i := range liveRes.PersistedItems {
		it := liveRes.PersistedItems[i]
		if it.Status != brainstore.ActionStatusPendingOversee {
			t.Fatalf("expected pending_oversee item in oversee flow, got %s (%s)", it.Status, it.Kind)
		}
		switch it.Kind {
		case brainstore.ActionKindLitchiWorkspace:
			cp := it
			wsItem = &cp
		case brainstore.ActionKindMemoryFact:
			cp := it
			memItem = &cp
		}
	}
	if wsItem == nil {
		t.Fatalf("expected litchi_workspace action item on payments-api bug thread, got %+v", liveRes.PersistedItems)
	}
	if wsItem.Payload["project_slug"] != "payments-api" {
		t.Fatalf("expected auto project matching to select payments-api, got %v", wsItem.Payload["project_slug"])
	}

	// Execute memory_fact effector -> appends dated bullet to learned_memory.md.
	if memItem != nil {
		execMem, _, mErr := eng.ExecuteActionItem(ctx, *memItem, nil)
		if mErr != nil || execMem.Status != brainstore.ActionStatusExecuted {
			t.Fatalf("ExecuteActionItem memory_fact failed: err=%v item=%+v", mErr, execMem)
		}
		memDoc, gErr := wsMgr.GetContextDoc("learned_memory.md")
		if gErr != nil || !strings.Contains(memDoc.Content, "eng-payments") {
			t.Fatalf("expected learned_memory.md to contain appended thread bullet, got:\n%s", memDoc.Content)
		}
	}

	// Execute litchi_workspace effector -> launches env_brain_1 & binds brain_thread_workspaces.
	execWS1, savedWS1, wErr := eng.ExecuteActionItem(ctx, *wsItem, nil)
	if wErr != nil || execWS1.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("first ExecuteActionItem litchi_workspace: err=%v item=%+v", wErr, execWS1)
	}
	if savedWS1 == nil || savedWS1.EnvironmentID != "env_brain_1" || savedWS1.LastRunID != "run_brain_1" {
		t.Fatalf("expected saved 1:1 ThreadWorkspace env_brain_1/run_brain_1, got %+v", savedWS1)
	}

	// Second litchi_workspace execution on the SAME thread reuses env_brain_1 / run_brain_1!
	execWS2, _, wErr2 := eng.ExecuteActionItem(ctx, brainstore.ActionItem{
		ThreadID: bugThread.ID,
		Kind:     brainstore.ActionKindLitchiWorkspace,
		Title:    "Follow-up workspace task",
		Payload: map[string]any{
			"project_slug":           "payments-api",
			"prompt":                 "Also add regression test for duplicate webhook delivery",
			"reuse_thread_workspace": true,
		},
	}, nil)
	if wErr2 != nil {
		t.Fatalf("second ExecuteActionItem litchi_workspace: %v", wErr2)
	}
	if execWS2.Result["reused"] != true || execWS2.Result["environment_id"] != "env_brain_1" {
		t.Fatalf("expected 1:1 workspace reuse on second turn, got result=%+v", execWS2.Result)
	}

	// 3. Inhibitory synapse test: when follow-up message says "PR merged, issue resolved!",
	//    n_gate_eng (`resolves_open_item < 0.65`) MUST inhibit n_workspace while n_gate_active
	//    activates n_synth -> n_outbox and emits `resolve_items`!
	resolvedMsgs := append(bugMsgs, brainstore.ThreadMessage{
		MessageTS:    "1734400120.000200",
		ThreadTS:     "1734400000.000100",
		AuthorID:     "U_ALICE",
		AuthorName:   "Alice",
		RenderedText: "Resolvido! PR merged e deployado em produção, tudo voltou ao normal (all green).",
		MessageTime:  time.Now().UTC(),
	})
	resRun, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          *triageFlow,
		Thread:        bugThread,
		Messages:      resolvedMsgs,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow resolved message: %v", err)
	}
	traceStatus := make(map[string]string)
	for _, tr := range resRun.Run.NodeTraces {
		traceStatus[tr.NodeID] = tr.Status
	}
	if traceStatus["n_gate_eng"] != brainstore.NodeStatusInhibited || traceStatus["n_workspace"] != brainstore.NodeStatusInhibited {
		t.Fatalf("expected n_gate_eng and n_workspace to be inhibited on resolved thread, got traces=%+v", traceStatus)
	}
	if traceStatus["n_gate_active"] != brainstore.NodeStatusActivated || traceStatus["n_outbox"] != brainstore.NodeStatusActivated {
		t.Fatalf("expected merge node n_outbox to remain activated via n_gate_active branch, got traces=%+v", traceStatus)
	}
	sawResolveAction := false
	for _, act := range resRun.ProposedActions {
		if act.Kind == brainstore.ActionKindResolveItems {
			sawResolveAction = true
		}
		if act.Kind == brainstore.ActionKindLitchiWorkspace {
			t.Fatalf("expected zero litchi_workspace proposed actions when n_workspace is inhibited")
		}
	}
	if !sawResolveAction {
		t.Fatalf("expected resolve_items action on resolved thread, got %+v", resRun.ProposedActions)
	}
}

func TestDryRunSkipsAgentSubprocessesByDefaultAndDefaultsWorkdirToTempDir(t *testing.T) {
	l1, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer l1.Close()

	bs, err := brainstore.New(l1)
	if err != nil {
		t.Fatalf("new brain store: %v", err)
	}

	tmpDir := t.TempDir()
	wsMgr := workspace.NewManager(filepath.Join(tmpDir, "brain"))
	if err := wsMgr.EnsureBootstrapped(); err != nil {
		t.Fatalf("bootstrap workspace: %v", err)
	}

	pwdLogPath := filepath.Join(tmpDir, "agent_pwd.log")
	fakeClaude := filepath.Join(tmpDir, "fake-claude")
	script := "#!/bin/sh\npwd >> " + pwdLogPath + "\n" +
		`echo '{"result":"{\"project_slug\":\"payments-api\",\"title\":\"Agent Plan\",\"prompt\":\"Agent Prompt\",\"actions\":[{\"kind\":\"slack_reply\",\"title\":\"Agent Reply\",\"payload\":{\"text\":\"Hi from fake CLI\"}}]}"}'` + "\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner := &agents.Runner{
		DisableHostPath: true,
		BinaryPaths: map[string]string{
			"claude": fakeClaude,
			"codex":  fakeClaude,
		},
		LookupSecret: func(key string) (string, bool) {
			if key == "CLAUDE_CODE_OAUTH_TOKEN" || key == "OPENAI_API_KEY" {
				return "fake-token", true
			}
			return "", false
		},
	}

	eng := NewEngine(EngineConfig{
		Workspace:   wsMgr,
		Store:       bs,
		AgentRunner: runner,
	})

	triageFlow, err := wsMgr.GetFlow("90-default-triage")
	if err != nil {
		t.Fatalf("get flow: %v", err)
	}

	now := time.Now().UTC()
	th := brainstore.IncomingThread{
		ID:             "th_sim_guard",
		Profile:        "T_1",
		WorkspaceName:  "Acme",
		ChannelID:      "C_ENG",
		ChannelName:    "eng",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734600000.000100",
		LastMessageTS:  "1734600000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
	}
	msgs := []brainstore.ThreadMessage{{
		ThreadID:     th.ID,
		ChannelID:    th.ChannelID,
		MessageTS:    th.ThreadTS,
		AuthorName:   "Alice",
		RenderedText: "Bug in payments-api: 500 error in production, please debug code.",
		MessageTime:  now,
	}}

	// 1. Default dry_run (RunAgents=false) must NOT spawn any CLI subprocesses!
	resDefault, err := eng.ExecuteFlow(context.Background(), RunInput{
		Flow:          *triageFlow,
		Thread:        th,
		Messages:      msgs,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
		RunAgents:     false,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow dry_run default: %v", err)
	}
	if len(resDefault.ProposedActions) == 0 {
		t.Fatalf("expected heuristic proposed actions in dry_run")
	}
	if _, statErr := os.Stat(pwdLogPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected 0 CLI subprocess invocations when Mode=dry_run and RunAgents=false")
	}

	// 2. When RunAgents=true (or live mode), CLI subprocess runs and defaults empty workdir to os.TempDir()!
	_, err = eng.ExecuteFlow(context.Background(), RunInput{
		Flow:          *triageFlow,
		Thread:        th,
		Messages:      msgs,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
		RunAgents:     true,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow dry_run RunAgents=true: %v", err)
	}
	pwdBytes, err := os.ReadFile(pwdLogPath)
	if err != nil || len(strings.TrimSpace(string(pwdBytes))) == 0 {
		t.Fatalf("expected CLI subprocess invocation when RunAgents=true, err=%v", err)
	}
	wantTmp, _ := filepath.EvalSymlinks(os.TempDir())
	for _, line := range strings.Split(strings.TrimSpace(string(pwdBytes)), "\n") {
		gotDir, _ := filepath.EvalSymlinks(strings.TrimSpace(line))
		if gotDir != wantTmp {
			t.Fatalf("expected empty agent workdir to default to os.TempDir() (%q), got %q", wantTmp, gotDir)
		}
	}
}
