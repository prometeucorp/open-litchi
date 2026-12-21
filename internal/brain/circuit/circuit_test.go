package circuit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type mockWorkspaceBridge struct {
	mu           sync.Mutex
	projects     []ProjectSummary
	launches     []WorkspaceLaunchInput
	destroyedIDs []string
	statuses     map[string]WorkspaceLiveStatus
}

func (b *mockWorkspaceBridge) DestroyWorkspace(_ context.Context, environmentID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.TrimSpace(environmentID) != "" {
		b.destroyedIDs = append(b.destroyedIDs, strings.TrimSpace(environmentID))
	}
	return nil
}

func (b *mockWorkspaceBridge) ListProjects(_ context.Context) ([]ProjectSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]ProjectSummary(nil), b.projects...), nil
}

func (b *mockWorkspaceBridge) InspectWorkspaces(_ context.Context, links []WorkspaceLinkRef) (map[string]WorkspaceLiveStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]WorkspaceLiveStatus, len(links))
	for _, l := range links {
		if st, ok := b.statuses[l.ThreadID]; ok {
			out[l.ThreadID] = st
			continue
		}
		out[l.ThreadID] = WorkspaceLiveStatus{
			ThreadID:         l.ThreadID,
			ProjectID:        firstNonEmpty(l.ProjectID, "proj_1"),
			ProjectSlug:      firstNonEmpty(l.ProjectSlug, "payments-api"),
			EnvironmentID:    l.EnvironmentID,
			EnvironmentState: "running",
			RunID:            l.RunID,
			RunState:         "running",
			Phase:            "running",
			IsActive:         true,
			IsWorking:        true,
		}
	}
	return out, nil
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
	for _, line := range strings.Split(strings.TrimSpace(string(pwdBytes)), "\n") {
		base := filepath.Base(strings.TrimSpace(line))
		if !strings.HasPrefix(base, "litchi-brain-agent-cwd-") {
			t.Fatalf("expected isolated ephemeral agent workdir prefix litchi-brain-agent-cwd-*, got %q", strings.TrimSpace(line))
		}
	}
}

func TestGitHubStarterFlowSynthesisCommentExecutionAndBranchWorkspaceBridge(t *testing.T) {
	eng, wsMgr, bs, bridge := newTestCircuitEnv(t)
	ctx := context.Background()

	// Add a second project so we can prove exact owner/repo (+15 score) beats a first project
	// even when the first project's name appears in the PR comment text!
	bridge.mu.Lock()
	bridge.projects = []ProjectSummary{
		{
			ID:            "proj_1",
			Slug:          "payments-api",
			Name:          "Payments API",
			RepoURL:       "https://github.com/acme/payments-api.git",
			DefaultBranch: "main",
			RepoURLs:      []string{"https://github.com/acme/payments-api.git"},
		},
		{
			ID:            "proj_2",
			Slug:          "checkout-worker",
			Name:          "Checkout Worker",
			RepoURL:       "https://github.com/acme/checkout-worker.git",
			DefaultBranch: "main",
			RepoURLs:      []string{"https://github.com/acme/checkout-worker.git"},
		},
	}
	bridge.mu.Unlock()

	var postedPaths []string
	var postedBodies []string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		postedPaths = append(postedPaths, r.Method+" "+r.URL.Path)
		postedBodies = append(postedBodies, body.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         98765,
			"body":       body.Body,
			"html_url":   "https://github.com/acme/checkout-worker/pull/55#issuecomment-98765",
			"created_at": time.Now().UTC().Format(time.RFC3339),
			"user": map[string]any{
				"login": "octocat",
			},
		})
	}))
	defer ghSrv.Close()

	_, err := bs.UpsertGitHubAccountConfig(ctx, brainstore.GitHubAccountConfig{
		Profile:    "github:octocat",
		Login:      "octocat",
		APIBase:    ghSrv.URL,
		AuthSource: "vault",
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("upsert github account config: %v", err)
	}

	eng.githubClient = braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     ghSrv.Client(),
		DefaultAPIBase: ghSrv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "gh_fake_token_12345", true
			}
			return "", false
		},
	})

	// Verify 35-github-prs matches GitHub PRs while 10-incidents and 90-default-triage reject them.
	ghFlow, err := wsMgr.GetFlow("35-github-prs")
	if err != nil {
		t.Fatalf("load 35-github-prs starter flow: %v", err)
	}
	incFlow, _ := wsMgr.GetFlow("10-incidents")
	slackFlow, _ := wsMgr.GetFlow("90-default-triage")

	prPermalink := "https://github.com/acme/checkout-worker/pull/55"
	upPR, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:octocat",
		WorkspaceID:    "github:octocat",
		WorkspaceName:  "GitHub (@octocat)",
		ChannelID:      "acme/checkout-worker",
		ChannelName:    "acme/checkout-worker#55",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:55",
		IsActualThread: true,
		MentionsSelf:   true,
		Permalink:      prPermalink,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "acme/checkout-worker",
			SubjectType:    "PullRequest",
			Number:         55,
			Title:          "Fix retry backoff in checkout worker",
			State:          "open",
			AuthorLogin:    "octocat",
			IsAuthoredByMe: true,
			HeadBranch:     "feat/checkout-backoff",
			BaseBranch:     "main",
			HeadSHA:        "deadbeef1234",
			CIStatus:       "failure",
			ReviewDecision: "CHANGES_REQUESTED",
			Reason:         "author",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1735100000.000000001",
			ThreadTS:     "pr:55",
			AuthorID:     "reviewer1",
			AuthorName:   "Reviewer",
			Source:       "gh_review_changes_requested",
			RenderedText: "CI unit test failed with 500 error when calling payments-api client; please fix the retry bug and add a test?",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed GitHub PR thread: %v", err)
	}

	if ok, _ := MatchesFlowTrigger(*incFlow, *upPR.Thread, upPR.Messages); ok {
		t.Fatalf("expected 10-incidents Slack flow NOT to match github_pr thread")
	}
	if ok, _ := MatchesFlowTrigger(*slackFlow, *upPR.Thread, upPR.Messages); ok {
		t.Fatalf("expected 90-default-triage Slack flow NOT to match github_pr thread")
	}
	if ok, reason := MatchesFlowTrigger(*ghFlow, *upPR.Thread, upPR.Messages); !ok {
		t.Fatalf("expected 35-github-prs flow to match github_pr thread, got: %s", reason)
	}

	liveRes, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          *ghFlow,
		Thread:        *upPR.Thread,
		Messages:      upPR.Messages,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "gh_poll",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow 35-github-prs live: %v", err)
	}

	var commentItem, wsItem *brainstore.ActionItem
	for i := range liveRes.PersistedItems {
		it := liveRes.PersistedItems[i]
		switch it.Kind {
		case brainstore.ActionKindSlackReply, brainstore.ActionKindSlackReaction, brainstore.ActionKindSlackOutreach:
			t.Fatalf("GitHub PR flow must NEVER synthesize Slack action %q: %+v", it.Kind, it)
		case brainstore.ActionKindGitHubComment:
			cp := it
			commentItem = &cp
		case brainstore.ActionKindLitchiWorkspace:
			cp := it
			wsItem = &cp
		}
	}
	if commentItem == nil {
		t.Fatalf("expected github_comment action synthesized on PR review/CI failure, got %+v", liveRes.PersistedItems)
	}
	if wsItem == nil {
		t.Fatalf("expected litchi_workspace action synthesized on PR CI failure, got %+v", liveRes.PersistedItems)
	}

	// Verify +15 exact owner/repo score picked checkout-worker despite "payments-api" appearing in message text!
	if wsItem.Payload["project_slug"] != "checkout-worker" {
		t.Fatalf("expected project_slug=checkout-worker via +15 repo match, got %v", wsItem.Payload["project_slug"])
	}
	if wsItem.Payload["repo_url"] != "https://github.com/acme/checkout-worker.git" {
		t.Fatalf("unexpected repo_url: %v", wsItem.Payload["repo_url"])
	}
	if wsItem.Payload["branch"] != "feat/checkout-backoff" {
		t.Fatalf("unexpected branch: %v", wsItem.Payload["branch"])
	}
	if wsItem.Payload["pr_url"] != prPermalink {
		t.Fatalf("unexpected pr_url: %v", wsItem.Payload["pr_url"])
	}
	promptStr, _ := wsItem.Payload["prompt"].(string)
	if !strings.Contains(promptStr, "feat/checkout-backoff") || !strings.Contains(promptStr, "Commit and push") {
		t.Fatalf("expected surgical PR branch fix prompt, got:\n%s", promptStr)
	}

	// Execute litchi_workspace action -> verify RepoURL, Branch, and PRURL forwarded to WorkspaceBridge!
	execWS, _, wErr := eng.ExecuteActionItem(ctx, *wsItem, nil)
	if wErr != nil || execWS.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("ExecuteActionItem litchi_workspace failed: err=%v item=%+v", wErr, execWS)
	}
	bridge.mu.Lock()
	if len(bridge.launches) != 1 {
		bridge.mu.Unlock()
		t.Fatalf("expected 1 workspace launch, got %d", len(bridge.launches))
	}
	launched := bridge.launches[0]
	bridge.mu.Unlock()
	if launched.RepoURL != "https://github.com/acme/checkout-worker.git" ||
		launched.Branch != "feat/checkout-backoff" ||
		launched.PRURL != prPermalink {
		t.Fatalf("expected RepoURL/Branch/PRURL forwarded to bridge, got %+v", launched)
	}

	// Execute github_comment action -> posts to mock GitHub API & persists self comment in thread messages!
	execComment, _, cErr := eng.ExecuteActionItem(ctx, *commentItem, map[string]any{
		"text": "Fixed the retry backoff and added a regression test on `feat/checkout-backoff`.",
	})
	if cErr != nil || execComment.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("ExecuteActionItem github_comment failed: err=%v item=%+v", cErr, execComment)
	}
	if len(postedPaths) != 1 || postedPaths[0] != "POST /repos/acme/checkout-worker/issues/55/comments" {
		t.Fatalf("unexpected GitHub API calls: %v", postedPaths)
	}
	if execComment.Result["repo"] != "acme/checkout-worker" || cfgInt64(execComment.Result, "comment_id", 0) != 98765 {
		t.Fatalf("unexpected github_comment result: %+v", execComment.Result)
	}
	_, updatedMsgs, gErr := bs.GetThreadDetail(ctx, upPR.Thread.ID)
	if gErr != nil || len(updatedMsgs) != 2 {
		t.Fatalf("expected self comment persisted into thread messages, err=%v count=%d", gErr, len(updatedMsgs))
	}
	lastMsg := updatedMsgs[len(updatedMsgs)-1]
	if !lastMsg.IsSelf || lastMsg.Source != "brain_oversee" || lastMsg.AuthorName != "octocat" {
		t.Fatalf("unexpected persisted self GitHub comment message: %+v", lastMsg)
	}

	// Verify inline review comment reply endpoint is used when in_reply_to_comment_id > 0.
	inlineReply, _, irErr := eng.ExecuteActionItem(ctx, brainstore.ActionItem{
		ThreadID: upPR.Thread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Title:    "Inline reply",
		Payload: map[string]any{
			"text":                   "Done in commit abc123.",
			"in_reply_to_comment_id": int64(4455),
		},
	}, nil)
	if irErr != nil || inlineReply.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("inline github_comment reply failed: err=%v item=%+v", irErr, inlineReply)
	}
	if len(postedPaths) != 2 || postedPaths[1] != "POST /repos/acme/checkout-worker/pulls/55/comments/4455/replies" {
		t.Fatalf("expected inline pull comment reply path, got %v", postedPaths)
	}

	// Standalone github_branch (number == 0) CI failure must synthesize litchi_workspace (without pr_url)
	// and MUST NOT emit github_comment or slack_reaction!
	upBranch, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:        brainstore.ThreadSourceGitHub,
		Profile:       "github:octocat",
		WorkspaceName: "GitHub (@octocat)",
		ChannelID:     "acme/checkout-worker",
		ChannelName:   "acme/checkout-worker@feat/new-branch",
		ChannelKind:   brainstore.ChannelKindGitHubBranch,
		ThreadTS:      "branch:feat/new-branch",
		Permalink:     "https://github.com/acme/checkout-worker/tree/feat/new-branch",
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "acme/checkout-worker",
			SubjectType:    "Branch",
			Number:         0,
			Title:          "feat/new-branch",
			State:          "active",
			IsAuthoredByMe: true,
			HeadBranch:     "feat/new-branch",
			BaseBranch:     "main",
			CIStatus:       "failure",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1735100500.000000001",
			ThreadTS:     "branch:feat/new-branch",
			AuthorName:   "github-actions[bot]",
			IsBot:        true,
			Source:       "gh_ci_failure",
			RenderedText: "CI failure on branch feat/new-branch: go test build error in worker.go",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed github_branch thread: %v", err)
	}

	branchSim, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          *ghFlow,
		Thread:        *upBranch.Thread,
		Messages:      upBranch.Messages,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow github_branch dry_run: %v", err)
	}
	sawBranchWS := false
	for _, act := range branchSim.ProposedActions {
		if act.Kind == brainstore.ActionKindGitHubComment || act.Kind == brainstore.ActionKindSlackReaction || act.Kind == brainstore.ActionKindSlackReply {
			t.Fatalf("expected zero github_comment / slack actions on number=0 branch thread, got %+v", act)
		}
		if act.Kind == brainstore.ActionKindLitchiWorkspace {
			sawBranchWS = true
			if act.Payload["branch"] != "feat/new-branch" || act.Payload["pr_url"] != nil {
				t.Fatalf("expected branch=feat/new-branch and nil pr_url on branch workspace draft, got %+v", act.Payload)
			}
		}
	}
	if !sawBranchWS {
		t.Fatalf("expected litchi_workspace proposed action on branch CI failure, got %+v", branchSim.ProposedActions)
	}

	// Also verify parseSynthesizedActions drops github_comment when number == 0 on github_branch.
	dropped, pErr := parseSynthesizedActions(
		"n_synth",
		`{"actions":[{"kind":"pr_comment","payload":{"text":"Should be omitted when number=0"}}]}`,
		nil,
		*upBranch.Thread,
		upBranch.Messages,
		"structured_actions",
	)
	if pErr != nil || len(dropped) != 0 {
		t.Fatalf("expected github_comment dropped when branch has number=0, err=%v drafts=%+v", pErr, dropped)
	}
}

func TestUnregisteredRepoMultiProjectAndForkPRWorkspaceLaunch(t *testing.T) {
	eng, wsMgr, bs, bridge := newTestCircuitEnv(t)
	ctx := context.Background()

	// Register TWO projects so we can verify:
	// 1. An unregistered GitHub repo (even mentioning "payments" in its PR text!) NEVER falls back to projects[0] ("payments-api").
	// 2. A Slack thread with an explicit unregistered GitHub repo URL NEVER falls back to projects[0].
	// 3. A generic Slack thread with NO repo hint and >1 projects returns ProjectSlug == "" (only defaulting when len(projects) == 1).
	// 4. A Fork PR on a registered repo resolves ProjectSlug AND forwards FetchRef, HeadRepoURL, and HeadSHA.
	twoProjects := []ProjectSummary{
		{
			ID:      "proj_1",
			Slug:    "payments-api",
			Name:    "Payments API",
			RepoURL: "https://github.com/acme/payments-api.git",
		},
		{
			ID:      "proj_2",
			Slug:    "checkout-worker",
			Name:    "Checkout Worker",
			RepoURL: "https://github.com/acme/checkout-worker.git",
		},
	}
	bridge.mu.Lock()
	bridge.projects = twoProjects
	bridge.mu.Unlock()

	ghFlow, err := wsMgr.GetFlow("35-github-prs")
	if err != nil {
		t.Fatalf("load 35-github-prs: %v", err)
	}

	// Case 1: Unregistered GitHub PR whose title/body mentions "payments" -> must NOT pick payments-api!
	unregPR, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:octocat",
		ChannelID:      "otherorg/unregistered-repo",
		ChannelName:    "otherorg/unregistered-repo#88",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:88",
		IsActualThread: true,
		Permalink:      "https://github.com/otherorg/unregistered-repo/pull/88",
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:     "otherorg/unregistered-repo",
			SubjectType:      "PullRequest",
			Number:           88,
			Title:            "Fix payments retry timeout",
			State:            "open",
			HeadBranch:       "fix/timeout",
			BaseBranch:       "main",
			HeadSHA:          "sha88unreg",
			HeadRepoFullName: "otherorg/unregistered-repo",
			HeadRepoCloneURL: "https://github.com/otherorg/unregistered-repo.git",
			CIStatus:         "failure",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1735200000.000000001",
			ThreadTS:     "pr:88",
			AuthorName:   "GitHub CI",
			IsBot:        true,
			Source:       "gh_ci_failure",
			RenderedText: "CI test failure in payments retry handler: 500 error",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed unregistered PR: %v", err)
	}

	if slug := ResolveProjectSlugForThread(twoProjects, *unregPR.Thread, unregPR.Messages); slug != "" {
		t.Fatalf("expected ResolveProjectSlugForThread=\"\" for unregistered GitHub repo, got %q", slug)
	}

	unregRun, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:     *ghFlow,
		Thread:   *unregPR.Thread,
		Messages: unregPR.Messages,
		Mode:     brainstore.FlowRunModeLive,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow unregistered PR: %v", err)
	}
	var unregWSItem *brainstore.ActionItem
	for i := range unregRun.PersistedItems {
		if unregRun.PersistedItems[i].Kind == brainstore.ActionKindLitchiWorkspace {
			cp := unregRun.PersistedItems[i]
			unregWSItem = &cp
		}
	}
	if unregWSItem == nil {
		t.Fatalf("expected litchi_workspace action on unregistered PR CI failure")
	}
	if unregWSItem.Payload["project_slug"] != "" {
		t.Fatalf("expected empty project_slug on unregistered repo draft, got %q", unregWSItem.Payload["project_slug"])
	}
	if _, _, err := eng.ExecuteActionItem(ctx, *unregWSItem, nil); err != nil {
		t.Fatalf("ExecuteActionItem unregistered workspace: %v", err)
	}
	bridge.mu.Lock()
	gotUnregLaunch := bridge.launches[len(bridge.launches)-1]
	bridge.mu.Unlock()
	if gotUnregLaunch.ProjectSlug != "" ||
		gotUnregLaunch.RepoURL != "https://github.com/otherorg/unregistered-repo.git" ||
		gotUnregLaunch.FetchRef != "refs/pull/88/head" ||
		gotUnregLaunch.HeadRepoURL != "https://github.com/otherorg/unregistered-repo.git" ||
		gotUnregLaunch.HeadSHA != "sha88unreg" {
		t.Fatalf("unexpected launch input for unregistered PR: %+v", gotUnregLaunch)
	}

	// Case 2: Slack thread referencing an explicit unregistered repo URL -> ProjectSlug="" and RepoURL populated!
	slackExplicitRepo := brainstore.IncomingThread{
		ID:          "thr_slack_unreg",
		Source:      brainstore.ThreadSourceSlack,
		Profile:     "T1",
		ChannelID:   "C1",
		ChannelName: "incidents",
		ChannelKind: "public_channel",
	}
	slackExplicitMsgs := []brainstore.ThreadMessage{{
		MessageTS:    "1735200100.000100",
		AuthorName:   "Alice",
		RenderedText: "Can we patch https://github.com/externalorg/custom-cli/issues/14 right away?",
	}}
	if slug := ResolveProjectSlugForThread(twoProjects, slackExplicitRepo, slackExplicitMsgs); slug != "" {
		t.Fatalf("expected empty slug for Slack thread targeting unregistered repo URL, got %q", slug)
	}

	// Case 3: Generic Slack thread with NO repo hint -> "" when len(projects)==2, projects[0].Slug when len(projects)==1!
	genericSlack := brainstore.IncomingThread{
		ID:          "thr_slack_generic",
		Source:      brainstore.ThreadSourceSlack,
		Profile:     "T1",
		ChannelID:   "C2",
		ChannelName: "general",
		ChannelKind: "public_channel",
	}
	genericMsgs := []brainstore.ThreadMessage{{
		MessageTS:    "1735200200.000100",
		AuthorName:   "Bob",
		RenderedText: "Seeing a weird memory spike on staging container",
	}}
	if slug := ResolveProjectSlugForThread(twoProjects, genericSlack, genericMsgs); slug != "" {
		t.Fatalf("expected empty slug on generic Slack thread when 2 projects exist, got %q", slug)
	}
	if slug := ResolveProjectSlugForThread(twoProjects[:1], genericSlack, genericMsgs); slug != "payments-api" {
		t.Fatalf("expected single registered project to default to payments-api, got %q", slug)
	}

	// Case 4: Fork PR against registered acme/checkout-worker from forkuser/checkout-worker!
	forkPR, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:octocat",
		ChannelID:      "acme/checkout-worker",
		ChannelName:    "acme/checkout-worker#91",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:91",
		IsActualThread: true,
		Permalink:      "https://github.com/acme/checkout-worker/pull/91",
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:     "acme/checkout-worker",
			SubjectType:      "PullRequest",
			Number:           91,
			Title:            "Fix nil map panic from fork",
			State:            "open",
			HeadBranch:       "fix/fork-nil-map",
			BaseBranch:       "main",
			HeadSHA:          "forksha9191",
			HeadRepoFullName: "forkuser/checkout-worker",
			HeadRepoCloneURL: "https://github.com/forkuser/checkout-worker.git",
			IsFork:           true,
			CIStatus:         "failure",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1735200300.000000001",
			ThreadTS:     "pr:91",
			AuthorName:   "GitHub CI",
			IsBot:        true,
			Source:       "gh_ci_failure",
			RenderedText: "CI unit test failed with panic in worker.go",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed fork PR: %v", err)
	}
	forkRun, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:     *ghFlow,
		Thread:   *forkPR.Thread,
		Messages: forkPR.Messages,
		Mode:     brainstore.FlowRunModeLive,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow fork PR: %v", err)
	}
	var forkWSItem *brainstore.ActionItem
	for i := range forkRun.PersistedItems {
		if forkRun.PersistedItems[i].Kind == brainstore.ActionKindLitchiWorkspace {
			cp := forkRun.PersistedItems[i]
			forkWSItem = &cp
		}
	}
	if forkWSItem == nil {
		t.Fatalf("expected litchi_workspace action on fork PR")
	}
	if _, _, err := eng.ExecuteActionItem(ctx, *forkWSItem, nil); err != nil {
		t.Fatalf("ExecuteActionItem fork PR workspace: %v", err)
	}
	bridge.mu.Lock()
	gotForkLaunch := bridge.launches[len(bridge.launches)-1]
	bridge.mu.Unlock()
	if gotForkLaunch.ProjectSlug != "checkout-worker" ||
		gotForkLaunch.RepoURL != "https://github.com/acme/checkout-worker.git" ||
		gotForkLaunch.Branch != "fix/fork-nil-map" ||
		gotForkLaunch.FetchRef != "refs/pull/91/head" ||
		gotForkLaunch.HeadRepoURL != "https://github.com/forkuser/checkout-worker.git" ||
		gotForkLaunch.HeadSHA != "forksha9191" {
		t.Fatalf("expected fork head repo + refs/pull/91/head forwarded to bridge, got %+v", gotForkLaunch)
	}
}

func TestWorkflowGitHubCommentDeduplicatesWithHydration(t *testing.T) {
	eng, _, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()
	baseT := time.Date(2026, 11, 10, 14, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		issueComments  []map[string]any
		reviewComments []map[string]any
	)

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "login": "octocat", "name": "Mona Octocat"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/payments-api/pulls/12":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":     12,
				"title":      "Deduplicate workflow comments",
				"state":      "open",
				"html_url":   "https://github.com/acme/payments-api/pull/12",
				"user":       map[string]any{"login": "octocat"},
				"created_at": baseT.Format(time.RFC3339),
				"updated_at": baseT.Add(5 * time.Minute).Format(time.RFC3339),
				"head":       map[string]any{"ref": "fix/dedup", "sha": "abc1234"},
				"base":       map[string]any{"ref": "main", "sha": "0000000"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/payments-api/issues/12/comments":
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			created := map[string]any{
				"id":         7001,
				"body":       body.Body,
				"html_url":   "https://github.com/acme/payments-api/pull/12#issuecomment-7001",
				"user":       map[string]any{"login": "octocat", "name": "Mona Octocat"},
				"created_at": baseT.Add(2 * time.Minute).Format(time.RFC3339),
				"updated_at": baseT.Add(2 * time.Minute).Format(time.RFC3339),
			}
			mu.Lock()
			issueComments = append(issueComments, created)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(created)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/payments-api/pulls/12/comments/500/replies":
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			created := map[string]any{
				"id":         8001,
				"path":       "internal/retry.go",
				"line":       27,
				"body":       body.Body,
				"html_url":   "https://github.com/acme/payments-api/pull/12#discussion_r8001",
				"user":       map[string]any{"login": "octocat", "name": "Mona Octocat"},
				"created_at": baseT.Add(3 * time.Minute).Format(time.RFC3339),
				"updated_at": baseT.Add(3 * time.Minute).Format(time.RFC3339),
			}
			mu.Lock()
			reviewComments = append(reviewComments, created)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(created)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/payments-api/issues/12/comments":
			mu.Lock()
			cp := append([]map[string]any(nil), issueComments...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/payments-api/pulls/12/comments":
			mu.Lock()
			cp := append([]map[string]any(nil), reviewComments...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/payments-api/pulls/12/reviews":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_runs": []any{}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/status"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "", "statuses": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghSrv.Close()

	ghCli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     ghSrv.Client(),
		DefaultAPIBase: ghSrv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})
	eng.githubClient = ghCli

	_, _ = bs.UpsertGitHubAccountConfig(ctx, brainstore.GitHubAccountConfig{
		Profile:    "github:octocat",
		Login:      "octocat",
		APIBase:    ghSrv.URL,
		AuthSource: "vault",
		Enabled:    true,
	})

	ghMgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{Store: bs, Client: ghCli})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer ghMgr.Close()

	seeded, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:octocat",
		ChannelID:      "acme/payments-api",
		ChannelName:    "payments-api#12",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:12",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "acme/payments-api",
			SubjectType:  "PullRequest",
			Number:       12,
			State:        "open",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    brainstore.FormatGitHubEventTS(baseT, "gh:pr:acme/payments-api#12:opened"),
			ThreadTS:     "pr:12",
			AuthorID:     "octocat",
			IsSelf:       true,
			RenderedText: "[PR #12 · fix/dedup → main] Deduplicate workflow comments",
			Source:       "gh_pr_opened",
			MessageTime:  baseT,
		}},
	})
	if err != nil {
		t.Fatalf("seed PR #12: %v", err)
	}

	// Execute top-level github_comment action AND inline reply github_comment action.
	if _, _, err := eng.ExecuteActionItem(ctx, brainstore.ActionItem{
		ThreadID: seeded.Thread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Payload:  map[string]any{"text": "Top-level workflow reply"},
	}, nil); err != nil {
		t.Fatalf("top-level github_comment: %v", err)
	}
	if _, _, err := eng.ExecuteActionItem(ctx, brainstore.ActionItem{
		ThreadID: seeded.Thread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Payload: map[string]any{
			"text":                   "Inline workflow reply",
			"in_reply_to_comment_id": int64(500),
		},
	}, nil); err != nil {
		t.Fatalf("inline github_comment: %v", err)
	}

	_, beforeHydrate, _ := bs.GetThreadDetail(ctx, seeded.Thread.ID)
	if len(beforeHydrate) != 3 {
		t.Fatalf("expected 3 messages before hydration (opened + 2 workflow comments), got %d", len(beforeHydrate))
	}

	// Refresh via HydrateThreadEx -> MUST deduplicate in-place with ZERO duplicate messages!
	hydRes, err := ghMgr.HydrateThreadEx(ctx, seeded.Thread.ID)
	if err != nil {
		t.Fatalf("HydrateThreadEx: %v", err)
	}
	if len(hydRes.Messages) != 3 {
		t.Fatalf("expected 3 deduplicated messages after HydrateThreadEx (zero duplicates!), got %d: %+v",
			len(hydRes.Messages), hydRes.Messages)
	}
}
