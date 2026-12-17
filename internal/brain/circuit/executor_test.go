package circuit

import (
	"context"
	"testing"
	"time"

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
