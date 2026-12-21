package circuit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

func TestNodeTraceRichInputsOutputsGateEvaluationsAndOutboxDispatch(t *testing.T) {
	eng, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	triageFlow, err := wsMgr.GetFlow("90-default-triage")
	if err != nil {
		t.Fatalf("load 90-default-triage: %v", err)
	}

	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-payments",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734700000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734700000.000100",
				ThreadTS:     "1734700000.000100",
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RenderedText: "Urgent bug in payments-api: 500 timeout error in production, can we debug the code?",
				MessageTime:  time.Now().UTC(),
			},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	res, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          *triageFlow,
		Thread:        *upRes.Thread,
		Messages:      upRes.Messages,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow: %v", err)
	}

	// Reload from SQLite to confirm round-trip JSON persistence of Input & Output.
	persistedRun, err := bs.GetFlowRun(ctx, res.Run.ID)
	if err != nil {
		t.Fatalf("GetFlowRun: %v", err)
	}

	byType := make(map[string][]brainstore.NodeTrace)
	for _, tr := range persistedRun.NodeTraces {
		byType[tr.NodeType] = append(byType[tr.NodeType], tr)
	}

	// 1. Trigger Input/Output
	trg := byType[workspace.NodeTypeTrigger][0]
	if trg.Input["channel"] != "eng-payments" || trg.Input["author"] != "Alice" {
		t.Fatalf("unexpected trigger input: %+v", trg.Input)
	}
	if msgs, ok := trg.Input["messages"].([]any); !ok || len(msgs) != 1 {
		t.Fatalf("expected 1 message summary in trigger input, got %+v", trg.Input["messages"])
	}
	if trg.Output["matched"] != true || trg.Output["mentions_self"] != true {
		t.Fatalf("unexpected trigger output: %+v", trg.Output)
	}

	// 2. Context Input/Output
	ctxNode := byType[workspace.NodeTypeContext][0]
	if ctxNode.Input["thread_id"] != upRes.Thread.ID {
		t.Fatalf("unexpected context input: %+v", ctxNode.Input)
	}
	if md, _ := ctxNode.Output["context_markdown"].(string); md == "" {
		t.Fatalf("expected non-empty context_markdown in context output: %+v", ctxNode.Output)
	}
	if docs, ok := ctxNode.Output["docs"].([]any); !ok || len(docs) == 0 {
		t.Fatalf("expected doc summaries in context output: %+v", ctxNode.Output)
	}

	// 3. Classifier Input/Output
	cls := byType[workspace.NodeTypeClassifier][0]
	if cls.Input["context_included"] != true {
		t.Fatalf("expected context_included=true in classifier input: %+v", cls.Input)
	}
	if sigMap, ok := cls.Output["signals"].(map[string]any); !ok || len(sigMap) == 0 {
		t.Fatalf("expected signals map in classifier output: %+v", cls.Output)
	}

	// 4. Gate Input/Output (`evaluations` condition breakdown)
	for _, gt := range byType[workspace.NodeTypeGate] {
		if _, ok := gt.Input["signals"].(map[string]any); !ok {
			t.Fatalf("expected signals in gate input (%s): %+v", gt.NodeID, gt.Input)
		}
		evals, ok := gt.Output["evaluations"].([]any)
		if !ok || len(evals) == 0 {
			t.Fatalf("expected evaluations slice in gate output (%s): %+v", gt.NodeID, gt.Output)
		}
		firstEval, _ := evals[0].(map[string]any)
		if firstEval["signal"] == nil || firstEval["op"] == nil || firstEval["group"] == nil {
			t.Fatalf("unexpected gate evaluation shape: %+v", firstEval)
		}
	}

	// 5. Agent & LitchiWorkspace Drafts
	agt := byType[workspace.NodeTypeAgent][0]
	if drafts, ok := agt.Output["drafts"].([]any); !ok || len(drafts) == 0 {
		t.Fatalf("expected serialized drafts in agent output: %+v", agt.Output)
	}
	wks := byType[workspace.NodeTypeLitchiWorkspace][0]
	if draft, ok := wks.Output["draft"].(map[string]any); !ok || draft["kind"] != "litchi_workspace" {
		t.Fatalf("expected serialized draft in litchi_workspace output: %+v", wks.Output)
	}

	// 6. Outbox incoming_drafts & dispatched_actions persisted before InsertFlowRun
	outbox := byType[workspace.NodeTypeOutbox][0]
	incDrafts, ok := outbox.Input["incoming_drafts"].([]any)
	if !ok || len(incDrafts) == 0 {
		t.Fatalf("expected incoming_drafts in persisted outbox input: %+v", outbox.Input)
	}
	dispActions, ok := outbox.Output["dispatched_actions"].([]any)
	if !ok || len(dispActions) != len(res.ProposedActions) {
		t.Fatalf("expected %d dispatched_actions in persisted outbox output, got %+v", len(res.ProposedActions), outbox.Output)
	}

	// 7. Upstream-inhibited node records blocked_by_nodes in Input and status=inhibited in Output
	inhibitedRun, err := eng.ExecuteFlow(ctx, RunInput{
		Flow: *triageFlow,
		Thread: brainstore.IncomingThread{
			ID:            "th_noise",
			Profile:       "T_CAPIM",
			WorkspaceName: "Capim",
			ChannelID:     "C_RANDOM",
			ChannelName:   "random",
			ChannelKind:   "public_channel",
			MentionsSelf:  false,
			PreviewText:   "Bom dia pessoal, bora tomar um cafezinho?",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734700100.000100",
			AuthorName:   "Bob",
			RenderedText: "Bom dia pessoal, bora tomar um cafezinho?",
		}},
		Mode: brainstore.FlowRunModeDryRun,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow inhibited noise: %v", err)
	}
	sawBlockedTrace := false
	for _, tr := range inhibitedRun.Run.NodeTraces {
		if tr.NodeID == "n_workspace" {
			if tr.Status != brainstore.NodeStatusInhibited {
				t.Fatalf("expected n_workspace to be inhibited on noise message, got %s", tr.Status)
			}
			blocked := cfgStringSlice(tr.Input, "blocked_by_nodes")
			if len(blocked) == 0 {
				t.Fatalf("expected blocked_by_nodes in inhibited n_workspace input, got %+v", tr.Input)
			}
			if tr.Output["status"] != brainstore.NodeStatusInhibited {
				t.Fatalf("expected status=inhibited in inhibited n_workspace output, got %+v", tr.Output)
			}
			sawBlockedTrace = true
		}
	}
	if !sawBlockedTrace {
		t.Fatalf("expected to inspect n_workspace trace")
	}
}

func TestDisconnectedProducersAndDisconnectedFromTriggerAreBlocked(t *testing.T) {
	eng, _, bs, bridge := newTestCircuitEnv(t)
	ctx := context.Background()

	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-payments",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734701000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734701000.000100",
			ThreadTS:     "1734701000.000100",
			AuthorID:     "U_ALICE",
			AuthorName:   "Alice",
			RenderedText: "Bug in payments-api: 500 error in prod, please debug!",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// Flow has:
	// - n_trigger -> n_connected_ws (0 outgoing edges! execution_policy="auto")
	// - n_trigger -> n_connected_agent (0 outgoing edges!)
	// - n_trigger -> n_outbox (default_policy="auto")
	// - n_orphan_ws (0 incoming edges! wired -> n_outbox, execution_policy="auto")
	// Neither disconnected-from-outbox producers NOR disconnected-from-trigger producers may dispatch actions!
	flow := workspace.FlowSpec{
		ID:         "disconnected-guard-test",
		Name:       "Disconnected Guard Test",
		Enabled:    true,
		Priority:   10,
		Nodes: []workspace.NodeSpec{
			{
				ID:    "n_trigger",
				Type:  workspace.NodeTypeTrigger,
				Label: "Trigger",
			},
			{
				ID:    "n_connected_ws",
				Type:  workspace.NodeTypeLitchiWorkspace,
				Label: "Workspace Without Outbox Edge",
				Config: map[string]any{
					"project_slug":     "payments-api",
					"execution_policy": "auto",
				},
			},
			{
				ID:    "n_connected_agent",
				Type:  workspace.NodeTypeAgent,
				Label: "Agent Without Outbox Edge",
				Config: map[string]any{
					"agent_id": "slack-twin",
				},
			},
			{
				ID:    "n_orphan_ws",
				Type:  workspace.NodeTypeLitchiWorkspace,
				Label: "Orphan Workspace Without Trigger",
				Config: map[string]any{
					"project_slug":     "payments-api",
					"execution_policy": "auto",
				},
			},
			{
				ID:    "n_outbox",
				Type:  workspace.NodeTypeOutbox,
				Label: "Outbox",
				Config: map[string]any{
					"default_policy": "auto",
				},
			},
		},
		Edges: []workspace.EdgeSpec{
			{From: "n_trigger", To: "n_connected_ws"},
			{From: "n_trigger", To: "n_connected_agent"},
			{From: "n_trigger", To: "n_outbox"},
			{From: "n_orphan_ws", To: "n_outbox"},
		},
	}

	res, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *upRes.Thread,
		Messages:      upRes.Messages,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "manual",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow: %v", err)
	}
	if len(res.ProposedActions) != 0 {
		t.Fatalf("expected 0 proposed actions for producers without trigger->...->outbox path, got %+v", res.ProposedActions)
	}
	if len(res.PersistedItems) != 0 {
		t.Fatalf("expected 0 persisted items for disconnected producers, got %+v", res.PersistedItems)
	}
	bridge.mu.Lock()
	launchCount := len(bridge.launches)
	bridge.mu.Unlock()
	if launchCount != 0 {
		t.Fatalf("expected 0 workspace launches for disconnected producers, got %d", launchCount)
	}

	sawOrphanInhibited := false
	for _, tr := range res.Run.NodeTraces {
		if tr.NodeID == "n_orphan_ws" {
			sawOrphanInhibited = true
			if tr.Status != brainstore.NodeStatusInhibited {
				t.Fatalf("expected orphan node disconnected from trigger to be inhibited, got %s", tr.Status)
			}
			if tr.Summary != "Disconnected from trigger" {
				t.Fatalf("expected 'Disconnected from trigger' summary, got %q", tr.Summary)
			}
		}
	}
	if !sawOrphanInhibited {
		t.Fatalf("expected trace for n_orphan_ws")
	}
}

func TestAgentOutputModeReplyOnlyAndFallbackDryRunTraceMetadata(t *testing.T) {
	eng, _, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-payments",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734702000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734702000.000100",
			ThreadTS:     "1734702000.000100",
			AuthorID:     "U_ALICE",
			AuthorName:   "Alice",
			RenderedText: "Resolvido! Decidimos usar lock idempotente em prod, amanhã mando o relatório final. Consegue confirmar?",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// 1. Verify parseSynthesizedActions drops non-slack_reply actions in reply_only mode (both array & shorthand).
	rawMulti := `{"actions":[
		{"kind":"slack_reply","title":"Reply","payload":{"text":"Confirmado!"}},
		{"kind":"memory_fact","title":"Fact","payload":{"fact":"Idempotent lock"}},
		{"kind":"slack_reaction","title":"React","payload":{"emoji":"white_check_mark"}},
		{"kind":"resolve_items","title":"Resolve","payload":{"reason":"Done"}}
	]}`
	parsed, err := parseSynthesizedActions("n_agent", rawMulti, nil, *upRes.Thread, upRes.Messages, "reply_only")
	if err != nil {
		t.Fatalf("parseSynthesizedActions reply_only: %v", err)
	}
	if len(parsed) != 1 || parsed[0].Kind != brainstore.ActionKindSlackReply {
		t.Fatalf("expected strictly 1 slack_reply in reply_only mode, got %+v", parsed)
	}

	rawShorthandNoReply := `{"reaction":"eyes","memory_fact":"Secret fact","followup_note":"Tomorrow","resolve_items":true}`
	parsedEmpty, err := parseSynthesizedActions("n_agent", rawShorthandNoReply, nil, *upRes.Thread, upRes.Messages, "reply_only")
	if err != nil {
		t.Fatalf("parseSynthesizedActions shorthand reply_only: %v", err)
	}
	if len(parsedEmpty) != 0 {
		t.Fatalf("expected 0 non-reply actions from shorthand envelope in reply_only mode, got %+v", parsedEmpty)
	}

	// 2. Verify ExecuteFlow with output_mode="reply_only" in fast dry_run emits ONLY slack_reply (plus workspace from ws node)
	//    and records output_mode="reply_only", fallback_only=true, and the fast dry-run summary note.
	flow := workspace.FlowSpec{
		ID:         "reply-only-test",
		Name:       "Reply Only Test",
		Enabled:    true,
		Priority:   10,
		Nodes: []workspace.NodeSpec{
			{ID: "n_trigger", Type: workspace.NodeTypeTrigger, Label: "Trigger"},
			{
				ID:    "n_cls",
				Type:  workspace.NodeTypeClassifier,
				Label: "Classifier",
				Config: map[string]any{
					"provider": "agent_fallback",
					"questions": map[string]any{
						"needs_engage":       map[string]any{"prompt": "Engage?", "type": "boolean"},
						"extract_knowledge":  map[string]any{"prompt": "Fact?", "type": "boolean"},
						"needs_followup":     map[string]any{"prompt": "Followup?", "type": "boolean"},
						"resolves_open_item": map[string]any{"prompt": "Resolves?", "type": "boolean"},
					},
				},
			},
			{
				ID:    "n_agent",
				Type:  workspace.NodeTypeAgent,
				Label: "Reply Only Agent",
				Config: map[string]any{
					"agent_id":    "slack-twin",
					"output_mode": "reply_only",
				},
			},
			{
				ID:    "n_ws",
				Type:  workspace.NodeTypeLitchiWorkspace,
				Label: "Workspace",
				Config: map[string]any{
					"project_slug": "payments-api",
				},
			},
			{
				ID:     "n_outbox",
				Type:   workspace.NodeTypeOutbox,
				Label:  "Outbox",
				Config: map[string]any{"default_policy": "oversee"},
			},
		},
		Edges: []workspace.EdgeSpec{
			{From: "n_trigger", To: "n_cls"},
			{From: "n_cls", To: "n_agent"},
			{From: "n_cls", To: "n_ws"},
			{From: "n_agent", To: "n_outbox"},
			{From: "n_ws", To: "n_outbox"},
		},
	}

	simRes, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *upRes.Thread,
		Messages:      upRes.Messages,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
		RunAgents:     false,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow reply_only dry_run: %v", err)
	}
	for _, act := range simRes.ProposedActions {
		if act.SourceNodeID == "n_agent" && act.Kind != brainstore.ActionKindSlackReply {
			t.Fatalf("expected reply_only agent node to emit ONLY slack_reply, got %s (%+v)", act.Kind, act)
		}
	}

	sawClsTrace := false
	sawAgentTrace := false
	sawWSTrace := false
	for _, tr := range simRes.Run.NodeTraces {
		switch tr.NodeID {
		case "n_cls":
			sawClsTrace = true
			if tr.Output["fallback_only"] != true {
				t.Fatalf("expected fallback_only=true on agent_fallback classifier in fast dry-run, got %+v", tr.Output)
			}
		case "n_agent":
			sawAgentTrace = true
			if tr.Input["output_mode"] != "reply_only" || tr.Output["output_mode"] != "reply_only" {
				t.Fatalf("expected output_mode=reply_only in trace input & output, got in=%+v out=%+v", tr.Input, tr.Output)
			}
			if tr.Output["fallback_only"] != true {
				t.Fatalf("expected fallback_only=true in fast dry-run agent trace, got %+v", tr.Output)
			}
			if !strings.Contains(tr.Summary, "saved agent skipped in fast dry-run; enable run_agents to test") {
				t.Fatalf("expected fast dry-run summary note on agent trace, got %q", tr.Summary)
			}
		case "n_ws":
			sawWSTrace = true
			if tr.Output["fallback_only"] != true {
				t.Fatalf("expected fallback_only=true in fast dry-run workspace trace, got %+v", tr.Output)
			}
			if !strings.Contains(tr.Summary, "saved agent skipped in fast dry-run; enable run_agents to test") {
				t.Fatalf("expected fast dry-run summary note on workspace trace, got %q", tr.Summary)
			}
		}
	}
	if !sawClsTrace || !sawAgentTrace || !sawWSTrace {
		t.Fatalf("missing classifier, agent, or workspace trace (cls=%v agent=%v ws=%v)", sawClsTrace, sawAgentTrace, sawWSTrace)
	}
}

type slowFirstLaunchBridge struct {
	mu          sync.Mutex
	newLaunches int
	reuses      int
}

func (b *slowFirstLaunchBridge) ListProjects(_ context.Context) ([]ProjectSummary, error) {
	return []ProjectSummary{{ID: "proj_1", Slug: "payments-api", Name: "Payments API"}}, nil
}

func (b *slowFirstLaunchBridge) InspectWorkspaces(_ context.Context, links []WorkspaceLinkRef) (map[string]WorkspaceLiveStatus, error) {
	out := make(map[string]WorkspaceLiveStatus, len(links))
	for _, l := range links {
		out[l.ThreadID] = WorkspaceLiveStatus{
			ThreadID:      l.ThreadID,
			ProjectID:     firstNonEmpty(l.ProjectID, "proj_1"),
			ProjectSlug:   firstNonEmpty(l.ProjectSlug, "payments-api"),
			EnvironmentID: l.EnvironmentID,
			RunID:         l.RunID,
			Phase:         "running",
			IsActive:      true,
			IsWorking:     true,
		}
	}
	return out, nil
}

func (b *slowFirstLaunchBridge) DestroyWorkspace(_ context.Context, _ string) error {
	return nil
}

func (b *slowFirstLaunchBridge) LaunchWorkspace(_ context.Context, in WorkspaceLaunchInput) (*WorkspaceLaunchResult, error) {
	// Simulate latency before returning so an unserialized concurrent caller would also read nil ThreadWorkspace!
	time.Sleep(35 * time.Millisecond)
	b.mu.Lock()
	defer b.mu.Unlock()
	if in.ReuseWorkspace && in.ExistingEnvironmentID != "" {
		b.reuses++
		return &WorkspaceLaunchResult{
			ProjectID:     "proj_1",
			ProjectSlug:   "payments-api",
			EnvironmentID: in.ExistingEnvironmentID,
			RunID:         firstNonEmpty(in.ExistingRunID, "run_1"),
			Reused:        true,
			Mode:          "followup_message",
		}, nil
	}
	b.newLaunches++
	return &WorkspaceLaunchResult{
		ProjectID:     "proj_1",
		ProjectSlug:   "payments-api",
		EnvironmentID: "env_serial_1",
		RunID:         "run_serial_1",
		Reused:        false,
		Mode:          "new_run",
	}, nil
}

func TestConcurrentThreadWorkspaceExecutionSerializesAndReusesOneToOne(t *testing.T) {
	_, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	slowBridge := &slowFirstLaunchBridge{}
	eng := NewEngine(EngineConfig{
		Workspace:       wsMgr,
		Store:           bs,
		WorkspaceBridge: slowBridge,
	})

	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-payments",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734703000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734703000.000100",
			ThreadTS:     "1734703000.000100",
			AuthorID:     "U_ALICE",
			AuthorName:   "Alice",
			RenderedText: "Concurrent workspace launch test",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = eng.ExecuteActionItem(ctx, brainstore.ActionItem{
				ThreadID: upRes.Thread.ID,
				Kind:     brainstore.ActionKindLitchiWorkspace,
				Title:    "Concurrent workspace task",
				Payload: map[string]any{
					"project_slug":           "payments-api",
					"prompt":                 "Investigate concurrent task",
					"reuse_thread_workspace": true,
				},
			}, nil)
		}()
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("worker %d ExecuteActionItem failed: %v", i, e)
		}
	}
	slowBridge.mu.Lock()
	gotNew := slowBridge.newLaunches
	gotReuses := slowBridge.reuses
	slowBridge.mu.Unlock()
	if gotNew != 1 || gotReuses != 1 {
		t.Fatalf("expected serialized 1:1 workspace creation (1 new launch + 1 reuse), got new=%d reuses=%d", gotNew, gotReuses)
	}
}

type blockingCancelBridge struct {
	entered chan struct{}
}

func (b *blockingCancelBridge) ListProjects(_ context.Context) ([]ProjectSummary, error) {
	return []ProjectSummary{{ID: "proj_1", Slug: "payments-api", Name: "Payments API"}}, nil
}

func (b *blockingCancelBridge) InspectWorkspaces(_ context.Context, _ []WorkspaceLinkRef) (map[string]WorkspaceLiveStatus, error) {
	return map[string]WorkspaceLiveStatus{}, nil
}

func (b *blockingCancelBridge) DestroyWorkspace(_ context.Context, _ string) error {
	return nil
}

func (b *blockingCancelBridge) LaunchWorkspace(ctx context.Context, _ WorkspaceLaunchInput) (*WorkspaceLaunchResult, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestExecuteActionItemPersistsFailedOnContextCancelAndHonorsFinalizeCAS(t *testing.T) {
	_, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	blkBridge := &blockingCancelBridge{entered: make(chan struct{}, 1)}
	eng := NewEngine(EngineConfig{
		Workspace:       wsMgr,
		Store:           bs,
		WorkspaceBridge: blkBridge,
	})

	inserted, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		Kind:   brainstore.ActionKindLitchiWorkspace,
		Policy: brainstore.ActionPolicyOversee,
		Status: brainstore.ActionStatusPendingOversee,
		Title:  "Canceled workspace launch",
		Payload: map[string]any{
			"project_slug": "payments-api",
			"prompt":       "Investigate cancellation",
		},
	})
	if err != nil {
		t.Fatalf("insert action item: %v", err)
	}

	claimed, err := bs.ClaimActionForExecution(ctx, inserted.ID)
	if err != nil {
		t.Fatalf("claim action: %v", err)
	}

	execCtx, execCancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	var retItem *brainstore.ActionItem
	var retErr error
	go func() {
		defer close(doneCh)
		retItem, _, retErr = eng.ExecuteActionItem(execCtx, *claimed, nil)
	}()

	<-blkBridge.entered
	execCancel()
	<-doneCh

	if !errors.Is(retErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", retErr)
	}
	if retItem == nil || retItem.Status != brainstore.ActionStatusFailed {
		t.Fatalf("expected returned item status=failed on canceled context, got %+v", retItem)
	}
	reloaded, err := bs.GetActionItem(ctx, inserted.ID)
	if err != nil {
		t.Fatalf("reload action item: %v", err)
	}
	if reloaded.Status != brainstore.ActionStatusFailed {
		t.Fatalf("expected persisted SQLite row status=failed (not stuck in executing), got %s", reloaded.Status)
	}

	// Verify CAS guard: if a stale claim expires and is rejected while an old writer finishes,
	// FinalizeActionExecution refuses to clobber the newer rejected state.
	bs.SetActionClaimTTL(20 * time.Millisecond)
	claimed2, err := bs.ClaimActionForExecution(ctx, inserted.ID)
	if err != nil {
		t.Fatalf("re-claim action: %v", err)
	}
	time.Sleep(35 * time.Millisecond)
	if _, rErr := bs.RejectActionItemAtomic(ctx, inserted.ID, "Operator rejected expired claim"); rErr != nil {
		t.Fatalf("reject expired claim: %v", rErr)
	}
	staleSaved, _, staleErr := eng.ExecuteActionItem(ctx, brainstore.ActionItem{
		ID:        claimed2.ID,
		Kind:      brainstore.ActionKindOrganize,
		Status:    brainstore.ActionStatusExecuting,
		UpdatedAt: claimed2.UpdatedAt,
		Title:     "Stale organize",
		Payload:   map[string]any{"summary": "Should not overwrite rejected"},
	}, nil)
	if !errors.Is(staleErr, brainstore.ErrActionStateConflict) {
		t.Fatalf("expected ErrActionStateConflict from stale writer, got %v", staleErr)
	}
	if staleSaved == nil || staleSaved.Status != brainstore.ActionStatusRejected {
		t.Fatalf("expected stale writer to preserve rejected status, got %+v", staleSaved)
	}
}

type slowSuccessBridge struct {
	delay time.Duration
}

func (b *slowSuccessBridge) ListProjects(_ context.Context) ([]ProjectSummary, error) {
	return []ProjectSummary{{ID: "proj_1", Slug: "payments-api", Name: "Payments API"}}, nil
}

func (b *slowSuccessBridge) InspectWorkspaces(_ context.Context, links []WorkspaceLinkRef) (map[string]WorkspaceLiveStatus, error) {
	out := make(map[string]WorkspaceLiveStatus, len(links))
	for _, l := range links {
		out[l.ThreadID] = WorkspaceLiveStatus{
			ThreadID:      l.ThreadID,
			ProjectID:     firstNonEmpty(l.ProjectID, "proj_1"),
			ProjectSlug:   firstNonEmpty(l.ProjectSlug, "payments-api"),
			EnvironmentID: l.EnvironmentID,
			RunID:         l.RunID,
			Phase:         "running",
			IsActive:      true,
			IsWorking:     true,
		}
	}
	return out, nil
}

func (b *slowSuccessBridge) DestroyWorkspace(_ context.Context, _ string) error {
	return nil
}

func (b *slowSuccessBridge) LaunchWorkspace(ctx context.Context, _ WorkspaceLaunchInput) (*WorkspaceLaunchResult, error) {
	select {
	case <-time.After(b.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &WorkspaceLaunchResult{
		ProjectID:     "proj_1",
		ProjectSlug:   "payments-api",
		EnvironmentID: "env_slow_ok",
		RunID:         "run_slow_ok",
		Reused:        false,
		Mode:          "new_run",
	}, nil
}

func TestSlowEffectorApprovalUsesFreshPostCallPersistenceContext(t *testing.T) {
	_, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_ENG",
		ChannelName:    "eng-payments",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734709000.000100",
		IsActualThread: true,
		MentionsSelf:   true,
		MarkHydrated:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734709000.000100",
			ThreadTS:     "1734709000.000100",
			AuthorID:     "U_ALICE",
			AuthorName:   "Alice",
			RenderedText: "Slow workspace launch test",
			MessageTime:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// Configure persistTimeout (30ms) MUCH shorter than the external LaunchWorkspace duration (80ms).
	// Previously, a single pre-created persistCtx expired before LaunchWorkspace returned and lost the result!
	eng := NewEngine(EngineConfig{
		Workspace:       wsMgr,
		Store:           bs,
		WorkspaceBridge: &slowSuccessBridge{delay: 80 * time.Millisecond},
	})
	eng.persistTimeout = 30 * time.Millisecond

	inserted, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: upRes.Thread.ID,
		Kind:     brainstore.ActionKindLitchiWorkspace,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Slow workspace approval",
		Payload: map[string]any{
			"project_slug": "payments-api",
			"prompt":       "Take > persistTimeout to launch",
		},
	})
	if err != nil {
		t.Fatalf("insert action item: %v", err)
	}

	claimed, err := bs.ClaimActionForExecution(ctx, inserted.ID)
	if err != nil {
		t.Fatalf("claim action: %v", err)
	}

	saved, ws, execErr := eng.ExecuteActionItem(ctx, *claimed, nil)
	if execErr != nil {
		t.Fatalf("ExecuteActionItem failed after slow effector: %v", execErr)
	}
	if saved == nil || saved.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("expected persisted status=executed after slow effector, got %+v", saved)
	}
	if ws == nil || ws.EnvironmentID != "env_slow_ok" {
		t.Fatalf("expected UpsertThreadWorkspace to succeed with fresh persistence context, got %+v", ws)
	}
	reloaded, err := bs.GetActionItem(ctx, inserted.ID)
	if err != nil || reloaded.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("expected SQLite row status=executed, got err=%v item=%+v", err, reloaded)
	}
}

func TestFallbackNoRawMemoryFactAndRespectsSelfLastMessage(t *testing.T) {
	th := brainstore.IncomingThread{
		ID:          "th_fb",
		ChannelID:   "C_OPS",
		ChannelName: "bmp-warroom-ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735000000.000100",
	}
	signals := map[string]any{
		"is_relevant":       0.90,
		"extract_knowledge": 0.92,
		"needs_engage":      0.85,
		"engage_mode":       "ack_and_work",
		"confidence":        0.85,
	}

	// 1. Even with high extract_knowledge, fallback MUST NOT copy raw Slack questions into memory_fact.
	msgsOther := []brainstore.ThreadMessage{
		{
			MessageTS:    "1735000000.000100",
			AuthorName:   "Mariana Machado",
			IsSelf:       false,
			RenderedText: "prorrogou para 15 dias será?",
		},
	}
	draftsOther := fallbackSynthesizeActions("n_synth", signals, th, msgsOther, "structured_actions")
	for _, d := range draftsOther {
		if d.Kind == brainstore.ActionKindMemoryFact {
			t.Fatalf("expected heuristic fallback NOT to emit raw memory_fact, got %+v", d)
		}
	}

	// 2. When the operator (IsSelf=true) sent the latest message, fallback MUST NOT emit slack_reply or slack_reaction.
	msgsSelf := append(msgsOther, brainstore.ThreadMessage{
		MessageTS:    "1735000060.000200",
		AuthorName:   "Gustavo",
		IsSelf:       true,
		RenderedText: "Vou perguntar no grupo",
	})
	draftsSelf := fallbackSynthesizeActions("n_synth", signals, th, msgsSelf, "structured_actions")
	for _, d := range draftsSelf {
		if d.Kind == brainstore.ActionKindSlackReply || d.Kind == brainstore.ActionKindSlackReaction || d.Kind == brainstore.ActionKindMemoryFact {
			t.Fatalf("expected no reply/reaction/memory_fact when latest message is self, got %+v", d)
		}
	}
	replyOnlySelf := fallbackSynthesizeActions("n_synth", signals, th, msgsSelf, "reply_only")
	if len(replyOnlySelf) != 0 {
		t.Fatalf("expected 0 drafts in reply_only when latest message is self, got %+v", replyOnlySelf)
	}
}

func TestLiveFlowSupersedesPriorPendingActionsAndRespectsEmptyAgentOutput(t *testing.T) {
	eng, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	up, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:      "T_SUP",
		ChannelID:    "C_OPS",
		ChannelName:  "bmp-warroom-ops",
		ChannelKind:  "public_channel",
		ThreadTS:     "1735000100.000100",
		MentionsSelf: true,
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735000100.000100", AuthorName: "Mariana", RenderedText: "@Gustavo pode olhar esse erro?"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	flow := workspace.FlowSpec{
		ID:      "sup-test",
		Name:    "Supersede Test",
		Enabled: true,
		Nodes: []workspace.NodeSpec{
			{ID: "n_tr", Type: workspace.NodeTypeTrigger, Config: map[string]any{}},
			{ID: "n_cls", Type: workspace.NodeTypeClassifier, Config: map[string]any{
				"provider": "heuristic",
				"questions": map[string]any{
					"needs_engage": map[string]any{"type": "noul", "instructions": "Needs reply?"},
					"engage_mode":  map[string]any{"type": "choice", "instructions": "Mode", "criteria": map[string]any{"direct_reply": "Reply"}},
				},
			}},
			{ID: "n_ag", Type: workspace.NodeTypeAgent, Config: map[string]any{
				"agent_id":    "slack-twin",
				"output_mode": "structured_actions",
			}},
			{ID: "n_out", Type: workspace.NodeTypeOutbox, Config: map[string]any{
				"default_policy": "oversee",
			}},
		},
		Edges: []workspace.EdgeSpec{
			{ID: "e1", From: "n_tr", To: "n_cls"},
			{ID: "e2", From: "n_cls", To: "n_ag"},
			{ID: "e3", From: "n_ag", To: "n_out"},
		},
	}

	run1, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *up.Thread,
		Messages:      up.Messages,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
	})
	if err != nil || len(run1.PersistedItems) == 0 {
		t.Fatalf("run1 failed or empty: err=%v items=%+v", err, run1)
	}

	// Second message arrives -> run 2 MUST supersede run 1's pending_oversee items so only run 2's items remain pending!
	msgs2 := append(up.Messages, brainstore.ThreadMessage{
		MessageTS:    "1735000160.000200",
		ThreadTS:     up.Thread.ThreadTS,
		AuthorName:   "Mariana",
		RenderedText: "Consegue ver agora?",
	})
	run2, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *up.Thread,
		Messages:      msgs2,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
	})
	if err != nil {
		t.Fatalf("run2 failed: %v", err)
	}
	if len(run2.SupersededItems) != len(run1.PersistedItems) {
		t.Fatalf("expected run2 to supersede %d items from run1, got %d", len(run1.PersistedItems), len(run2.SupersededItems))
	}
	pendingCount, _ := bs.PendingOverseeCount(ctx)
	if pendingCount != len(run2.PersistedItems) {
		t.Fatalf("expected pending count=%d (only run2), got %d", len(run2.PersistedItems), pendingCount)
	}

	// Verify explicit empty {"actions": []} from a real agent is honored (does NOT fall back to heuristic)!
	fakeScript := filepath.Join(t.TempDir(), "fake-codex")
	scriptBody := "#!/bin/sh\n" +
		"echo '{\"actions\":[]}'\n"
	if wErr := os.WriteFile(fakeScript, []byte(scriptBody), 0o755); wErr != nil {
		t.Fatalf("write fake codex: %v", wErr)
	}
	runner := agents.NewRunner()
	runner.DisableHostPath = true
	runner.BinaryPaths = map[string]string{agents.HarnessCodex: fakeScript}

	engWithAgent := NewEngine(EngineConfig{
		Workspace:   wsMgr,
		Store:       bs,
		AgentRunner: runner,
	})
	run3, err := engWithAgent.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *up.Thread,
		Messages:      msgs2,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
	})
	if err != nil {
		t.Fatalf("run3 failed: %v", err)
	}
	if len(run3.PersistedItems) != 0 {
		t.Fatalf("expected explicit empty agent output {\"actions\":[]} to persist 0 actions (no fallback), got %+v", run3.PersistedItems)
	}
	if len(run3.SupersededItems) != len(run2.PersistedItems) {
		t.Fatalf("expected run3 to supersede run2's stale items, got %+v", run3.SupersededItems)
	}
	if p, _ := bs.PendingOverseeCount(ctx); p != 0 {
		t.Fatalf("expected 0 pending items after empty agent run3, got %d", p)
	}
}

func TestDedupePreservesDistinctReactionTimestampsAndMatchesOutboxTrace(t *testing.T) {
	_, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	up, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_DED",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735002000.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735002000.000100", AuthorName: "Mariana", RenderedText: "Msg 1"},
			{MessageTS: "1735002060.000200", ThreadTS: "1735002000.000100", AuthorName: "Mariana", RenderedText: "Msg 2"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// Fake agent returns 2 duplicate slack_reply drafts + 2 distinct-timestamp eyes reactions + 1 duplicate eyes reaction.
	fakeScript := filepath.Join(t.TempDir(), "fake-codex-dedupe")
	scriptBody := "#!/bin/sh\n" +
		`cat <<'EOF'
{"actions":[
  {"kind":"slack_reply","title":"Reply 1","confidence":0.70,"payload":{"text":"First draft"}},
  {"kind":"slack_reply","title":"Reply 2","confidence":0.92,"payload":{"text":"Better draft"}},
  {"kind":"slack_reaction","title":"React msg 1","payload":{"emoji":"eyes","channel_id":"C_OPS","timestamp":"1735002000.000100"}},
  {"kind":"slack_reaction","title":"React msg 2","payload":{"emoji":"eyes","channel_id":"C_OPS","timestamp":"1735002060.000200"}},
  {"kind":"slack_reaction","title":"Dup react msg 1","payload":{"emoji":"eyes","channel_id":"C_OPS","timestamp":"1735002000.000100"}}
]}
EOF
`
	if wErr := os.WriteFile(fakeScript, []byte(scriptBody), 0o755); wErr != nil {
		t.Fatalf("write fake codex: %v", wErr)
	}
	runner := agents.NewRunner()
	runner.DisableHostPath = true
	runner.BinaryPaths = map[string]string{agents.HarnessCodex: fakeScript}

	eng := NewEngine(EngineConfig{
		Workspace:   wsMgr,
		Store:       bs,
		AgentRunner: runner,
	})

	flow := workspace.FlowSpec{
		ID:      "dedupe-trace-test",
		Name:    "Dedupe Trace Test",
		Enabled: true,
		Nodes: []workspace.NodeSpec{
			{ID: "n_tr", Type: workspace.NodeTypeTrigger, Config: map[string]any{}},
			{ID: "n_ag", Type: workspace.NodeTypeAgent, Config: map[string]any{"agent_id": "slack-twin"}},
			{ID: "n_out", Type: workspace.NodeTypeOutbox, Config: map[string]any{"default_policy": "oversee"}},
		},
		Edges: []workspace.EdgeSpec{
			{ID: "e1", From: "n_tr", To: "n_ag"},
			{ID: "e2", From: "n_ag", To: "n_out"},
		},
	}

	res, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *up.Thread,
		Messages:      up.Messages,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
		RunAgents:     true,
	})
	if err != nil {
		t.Fatalf("ExecuteFlow dry_run: %v", err)
	}

	// Expect 1 surviving slack_reply ("Better draft") + 2 distinct-timestamp slack_reaction = 3 total!
	if len(res.ProposedActions) != 3 {
		t.Fatalf("expected 3 deduplicated proposed actions (1 reply + 2 distinct-ts reactions), got %d: %+v", len(res.ProposedActions), res.ProposedActions)
	}
	var replyCount, reactionCount int
	for _, a := range res.ProposedActions {
		switch a.Kind {
		case brainstore.ActionKindSlackReply:
			replyCount++
			if a.Payload["text"] != "Better draft" {
				t.Fatalf("expected highest-confidence reply to survive, got %v", a.Payload["text"])
			}
		case brainstore.ActionKindSlackReaction:
			reactionCount++
		}
	}
	if replyCount != 1 || reactionCount != 2 {
		t.Fatalf("expected 1 reply and 2 reactions, got replies=%d reactions=%d", replyCount, reactionCount)
	}

	// Verify saved outbox trace dispatched_actions matches surviving drafts (3, NOT 5)!
	var outboxTrace *brainstore.NodeTrace
	for i := range res.Run.NodeTraces {
		if res.Run.NodeTraces[i].NodeID == "n_out" {
			outboxTrace = &res.Run.NodeTraces[i]
			break
		}
	}
	if outboxTrace == nil {
		t.Fatalf("missing n_out trace")
	}
	dispatched, ok := outboxTrace.Output["dispatched_actions"].([]any)
	if !ok {
		t.Fatalf("expected []any dispatched_actions, got %T", outboxTrace.Output["dispatched_actions"])
	}
	if len(dispatched) != len(res.ProposedActions) {
		t.Fatalf("expected outbox dispatched_actions (%d) to match surviving ProposedActions (%d)", len(dispatched), len(res.ProposedActions))
	}
}

func TestAutoResolveItemsDoesNotCloseSiblingDraftsInSameRun(t *testing.T) {
	_, wsMgr, bs, _ := newTestCircuitEnv(t)
	ctx := context.Background()

	up, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_RES",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735003000.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735003000.000100", AuthorName: "Mariana", RenderedText: "Resolvido, contratos prorrogados!"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// Seed an active followup_watch from an earlier run that SHOULD be resolved.
	priorWatch, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  up.Thread.ID,
		FlowRunID: "fr_earlier",
		Kind:      brainstore.ActionKindFollowupWatch,
		Policy:    brainstore.ActionPolicyAuto,
		Status:    brainstore.ActionStatusExecuted,
		Title:     "Prior active watch",
	})
	if err != nil {
		t.Fatalf("insert prior watch: %v", err)
	}

	// Agent emits high-confidence resolve_items (auto-executed) + lower-confidence memory_fact (pending_oversee).
	fakeScript := filepath.Join(t.TempDir(), "fake-codex-resolve")
	scriptBody := "#!/bin/sh\n" +
		`cat <<'EOF'
{"actions":[
  {"kind":"resolve_items","title":"Close open items","confidence":0.98,"blast_radius":0.0,"payload":{"reason":"Issue resolved"}},
  {"kind":"memory_fact","title":"Save decision","confidence":0.70,"blast_radius":0.2,"payload":{"fact":"BMP disbursement date extended to 15 days"}}
]}
EOF
`
	if wErr := os.WriteFile(fakeScript, []byte(scriptBody), 0o755); wErr != nil {
		t.Fatalf("write fake codex: %v", wErr)
	}
	runner := agents.NewRunner()
	runner.DisableHostPath = true
	runner.BinaryPaths = map[string]string{agents.HarnessCodex: fakeScript}

	eng := NewEngine(EngineConfig{
		Workspace:   wsMgr,
		Store:       bs,
		AgentRunner: runner,
	})

	flow := workspace.FlowSpec{
		ID:      "auto-resolve-test",
		Name:    "Auto Resolve Test",
		Enabled: true,
		Nodes: []workspace.NodeSpec{
			{ID: "n_tr", Type: workspace.NodeTypeTrigger, Config: map[string]any{}},
			{ID: "n_ag", Type: workspace.NodeTypeAgent, Config: map[string]any{"agent_id": "slack-twin"}},
			{ID: "n_out", Type: workspace.NodeTypeOutbox, Config: map[string]any{
				"default_policy": "by_confidence",
				"auto_rule": map[string]any{
					"min_confidence":   0.90,
					"max_blast_radius": 0.5,
				},
			}},
		},
		Edges: []workspace.EdgeSpec{
			{ID: "e1", From: "n_tr", To: "n_ag"},
			{ID: "e2", From: "n_ag", To: "n_out"},
		},
	}

	res, err := eng.ExecuteFlow(ctx, RunInput{
		Flow:          flow,
		Thread:        *up.Thread,
		Messages:      up.Messages,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
	})
	if err != nil {
		t.Fatalf("ExecuteFlow live: %v", err)
	}
	if len(res.PersistedItems) != 2 {
		t.Fatalf("expected 2 persisted items, got %+v", res.PersistedItems)
	}

	// Prior watch MUST be resolved.
	reloadedWatch, err := bs.GetActionItem(ctx, priorWatch.ID)
	if err != nil || reloadedWatch.Status != brainstore.ActionStatusResolved {
		t.Fatalf("expected prior watch resolved, got err=%v item=%+v", err, reloadedWatch)
	}

	// Sibling memory_fact from the SAME run MUST remain pending_oversee (NOT closed by resolve_items)!
	var memID string
	for _, it := range res.PersistedItems {
		if it.Kind == brainstore.ActionKindMemoryFact {
			memID = it.ID
		}
	}
	if memID == "" {
		t.Fatalf("expected memory_fact in persisted items, got %+v", res.PersistedItems)
	}
	reloadedMem, err := bs.GetActionItem(ctx, memID)
	if err != nil || reloadedMem.Status != brainstore.ActionStatusPendingOversee {
		t.Fatalf("expected same-run memory_fact to stay pending_oversee, got err=%v item=%+v", err, reloadedMem)
	}
}
