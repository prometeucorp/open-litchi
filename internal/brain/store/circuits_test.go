package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestIdempotentMigrationAndBrainSettings(t *testing.T) {
	ctx := context.Background()
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })

	bs, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("first brainstore.New: %v", err)
	}

	// Default settings: LiveEnabled=false, JevBaseURL="https://api.typesafe.ai".
	def, err := bs.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings default: %v", err)
	}
	if def.LiveEnabled || def.JevBaseURL != "https://api.typesafe.ai" {
		t.Fatalf("unexpected default settings: %+v", def)
	}

	// Partial update: toggle LiveEnabled without modifying JevBaseURL.
	liveTrue := true
	s1, err := bs.UpdateSettings(ctx, brainstore.BrainSettingsPatch{LiveEnabled: &liveTrue})
	if err != nil {
		t.Fatalf("UpdateSettings live_enabled: %v", err)
	}
	if !s1.LiveEnabled || s1.JevBaseURL != "https://api.typesafe.ai" {
		t.Fatalf("unexpected settings after live toggle: %+v", s1)
	}

	// Partial update: change JevBaseURL (trailing slash stripped) without resetting LiveEnabled.
	customURL := " https://jev.internal.example.com/ "
	s2, err := bs.UpdateSettings(ctx, brainstore.BrainSettingsPatch{JevBaseURL: &customURL})
	if err != nil {
		t.Fatalf("UpdateSettings jev_base_url: %v", err)
	}
	if !s2.LiveEnabled || s2.JevBaseURL != "https://jev.internal.example.com" {
		t.Fatalf("unexpected settings after url patch: %+v", s2)
	}

	// Blank URL resets to default; re-running brainstore.New(base) is idempotent and preserves rows.
	emptyURL := "   "
	if _, err := bs.UpdateSettings(ctx, brainstore.BrainSettingsPatch{JevBaseURL: &emptyURL}); err != nil {
		t.Fatalf("UpdateSettings reset url: %v", err)
	}
	bs2, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("second idempotent brainstore.New: %v", err)
	}
	s3, err := bs2.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings after re-migrate: %v", err)
	}
	if !s3.LiveEnabled || s3.JevBaseURL != brainstore.DefaultJevBaseURL {
		t.Fatalf("unexpected settings after re-migrate: %+v", s3)
	}
}

func TestFlowRunsPersistenceAndLiveDedup(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	if _, err := bs.GetLatestFlowRunForThread(ctx, "th_1"); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty thread runs, got %v", err)
	}

	// 1. Insert a dry_run first: HasLiveFlowRun must remain false.
	t0 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	dry, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:      "th_1",
		MessageTS:     "1734123450.000100",
		FlowID:        "10-incidents",
		FlowName:      "Incidents",
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "calibration_replay",
		Status:        "completed",
		Signals:       map[string]any{"is_relevant": 0.91, "action_kind": "engineering"},
		NodeTraces: []brainstore.NodeTrace{
			{
				NodeID:     "n_jev",
				NodeType:   "classifier",
				Label:      "Jev System 1",
				Status:     brainstore.NodeStatusActivated,
				DurationMs: 38,
				Summary:    "91% relevant",
				Signals:    map[string]any{"is_relevant": 0.91},
			},
		},
		DurationMs: 42,
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("InsertFlowRun dry_run: %v", err)
	}
	if dry.ID == "" || len(dry.NodeTraces) != 1 || dry.Signals["action_kind"] != "engineering" {
		t.Fatalf("unexpected persisted dry FlowRun: %+v", dry)
	}

	hasLive, err := bs.HasLiveFlowRun(ctx, "th_1", "1734123450.000100")
	if err != nil {
		t.Fatalf("HasLiveFlowRun after dry_run: %v", err)
	}
	if hasLive {
		t.Fatalf("expected HasLiveFlowRun=false when only dry_run exists")
	}

	// 2. Insert a live run for the same (threadID, messageTS).
	live, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:      "th_1",
		MessageTS:     "1734123450.000100",
		FlowID:        "10-incidents",
		FlowName:      "Incidents",
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
		Status:        "completed",
		Signals:       map[string]any{"is_relevant": 0.95},
		DurationMs:    115,
		CreatedAt:     t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertFlowRun live: %v", err)
	}

	hasLive, err = bs.HasLiveFlowRun(ctx, "th_1", "1734123450.000100")
	if err != nil || !hasLive {
		t.Fatalf("expected HasLiveFlowRun=true after live run, got %v (err=%v)", hasLive, err)
	}
	hasNewerMsg, err := bs.HasLiveFlowRun(ctx, "th_1", "1734123999.000200")
	if err != nil || hasNewerMsg {
		t.Fatalf("expected HasLiveFlowRun=false for newer message_ts, got %v (err=%v)", hasNewerMsg, err)
	}

	latest, err := bs.GetLatestFlowRunForThread(ctx, "th_1")
	if err != nil {
		t.Fatalf("GetLatestFlowRunForThread: %v", err)
	}
	if latest.ID != live.ID {
		t.Fatalf("expected latest run %q, got %q", live.ID, latest.ID)
	}

	allRuns, err := bs.ListFlowRunsForThread(ctx, "th_1")
	if err != nil || len(allRuns) != 2 || allRuns[0].ID != live.ID || allRuns[1].ID != dry.ID {
		t.Fatalf("unexpected ListFlowRunsForThread result: %+v (err=%v)", allRuns, err)
	}
	limited, err := bs.ListFlowRunsForThread(ctx, "th_1", 1)
	if err != nil || len(limited) != 1 || limited[0].ID != live.ID {
		t.Fatalf("unexpected limited ListFlowRunsForThread: %+v (err=%v)", limited, err)
	}
}

func TestActionItemsLifecycleResolveAndThreadSummaries(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	due := time.Now().UTC().Add(4 * time.Hour).Truncate(time.Second)

	// Create a tracked Slack thread so PendingOverseeCount counts its open Oversee actions
	// (while ignoring dangling actions on non-existent threads).
	upRes, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_CAPIM",
		WorkspaceID:    "T_CAPIM",
		WorkspaceName:  "Capim",
		ChannelID:      "C_INC",
		ChannelName:    "incidents",
		ChannelKind:    brainstore.ChannelKindPublic,
		ThreadTS:       "1734123100.000100",
		IsActualThread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734123100.000100",
				ThreadTS:     "1734123100.000100",
				AuthorID:     "U_1",
				AuthorName:   "Rafael",
				RawText:      "Stripe 500 regression",
				RenderedText: "Stripe 500 regression",
			},
		},
	})
	if err != nil {
		t.Fatalf("UpsertThreadWithMessages th_pending: %v", err)
	}
	thPendingID := upRes.Thread.ID

	// Insert an orphaned pending action whose thread does not exist: must NOT inflate PendingOverseeCount.
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_orphaned_missing",
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Orphaned action",
	}); err != nil {
		t.Fatalf("InsertActionItem orphan: %v", err)
	}

	// Thread A: 2 pending_oversee items -> BrainStatus = "pending_oversee"
	a1, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:     thPendingID,
		FlowRunID:    "fr_1",
		SourceNodeID: "n_synth",
		Kind:         brainstore.ActionKindSlackReply,
		Policy:       brainstore.ActionPolicyOversee,
		Status:       brainstore.ActionStatusPendingOversee,
		Title:        "Reply in #incidents",
		Rationale:    "Acknowledge Stripe 500 regression",
		Confidence:   0.88,
		BlastRadius:  1.0,
		Payload:      map[string]any{"text": "boa, olhando agora", "reaction": "eyes"},
	})
	if err != nil {
		t.Fatalf("InsertActionItem a1: %v", err)
	}
	_, err = bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:     thPendingID,
		FlowRunID:    "fr_1",
		SourceNodeID: "n_workspace",
		Kind:         brainstore.ActionKindLitchiWorkspace,
		Policy:       brainstore.ActionPolicyOversee,
		Status:       brainstore.ActionStatusPendingOversee,
		Title:        "Launch payments-service workspace",
		Confidence:   0.92,
		BlastRadius:  1.0,
		Payload:      map[string]any{"project_slug": "payments-service", "prompt": "Fix nil pointer"},
	})
	if err != nil {
		t.Fatalf("InsertActionItem a2: %v", err)
	}

	// Thread B: linked 1:1 workspace with 0 pending oversee -> BrainStatus = "active_workspace"
	wsB, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      "th_workspace",
		ProjectID:     "proj_123",
		ProjectSlug:   "payments-service",
		EnvironmentID: "env_abc",
		LastRunID:     "run_001",
	})
	if err != nil {
		t.Fatalf("UpsertThreadWorkspace: %v", err)
	}
	if wsB.ProjectSlug != "payments-service" || wsB.EnvironmentID != "env_abc" {
		t.Fatalf("unexpected ThreadWorkspace: %+v", wsB)
	}
	// Follow-up upsert with blank ProjectID preserves ProjectID & ProjectSlug while updating LastRunID.
	wsB2, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      "th_workspace",
		EnvironmentID: "env_abc",
		LastRunID:     "run_002",
	})
	if err != nil {
		t.Fatalf("UpsertThreadWorkspace follow-up: %v", err)
	}
	if wsB2.ProjectID != "proj_123" || wsB2.ProjectSlug != "payments-service" || wsB2.LastRunID != "run_002" {
		t.Fatalf("expected preserved project metadata on follow-up upsert, got %+v", wsB2)
	}

	// Thread C: executed followup_watch + executed slack_reply -> BrainStatus = "watching", then "resolved" after ResolveOpenItemsForThread
	watchItem, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_watch",
		Kind:     brainstore.ActionKindFollowupWatch,
		Policy:   brainstore.ActionPolicyAuto,
		Status:   brainstore.ActionStatusExecuted,
		Title:    "Watch @pedro disk cleanup",
		DueAt:    &due,
		Payload:  map[string]any{"owner": "@pedro"},
	})
	if err != nil {
		t.Fatalf("InsertActionItem watch: %v", err)
	}
	if watchItem.DueAt == nil || !watchItem.DueAt.Equal(due) {
		t.Fatalf("expected roundtripped DueAt %v, got %v", due, watchItem.DueAt)
	}
	sentReply, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_watch",
		Kind:     brainstore.ActionKindSlackReply,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusExecuted,
		Title:    "Sent ack",
	})
	if err != nil {
		t.Fatalf("InsertActionItem sentReply: %v", err)
	}

	// Thread D: live flow run with 0 actions (inhibited by gate) -> BrainStatus = "ignored"
	if _, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:  "th_ignored",
		MessageTS: "1734123000.000100",
		FlowID:    "90-default-triage",
		Mode:      brainstore.FlowRunModeLive,
		Status:    "completed",
	}); err != nil {
		t.Fatalf("InsertFlowRun th_ignored: %v", err)
	}

	totalPending, err := bs.PendingOverseeCount(ctx)
	if err != nil || totalPending != 2 {
		t.Fatalf("expected PendingOverseeCount=2, got %d (err=%v)", totalPending, err)
	}

	summaries, err := bs.ThreadBrainSummaries(ctx, []string{
		"th_untouched",
		thPendingID,
		"th_workspace",
		"th_watch",
		"th_ignored",
	})
	if err != nil {
		t.Fatalf("ThreadBrainSummaries: %v", err)
	}
	if summaries["th_untouched"].BrainStatus != "" {
		t.Errorf("th_untouched status = %q, want empty", summaries["th_untouched"].BrainStatus)
	}
	if summaries[thPendingID].BrainStatus != "pending_oversee" || summaries[thPendingID].PendingOverseeCount != 2 {
		t.Errorf("th_pending summary = %+v", summaries[thPendingID])
	}
	if summaries["th_workspace"].BrainStatus != "active_workspace" ||
		summaries["th_workspace"].LinkedEnvironmentID != "env_abc" ||
		summaries["th_workspace"].LinkedProjectSlug != "payments-service" {
		t.Errorf("th_workspace summary = %+v", summaries["th_workspace"])
	}
	if summaries["th_watch"].BrainStatus != "watching" {
		t.Errorf("th_watch status = %q, want 'watching'", summaries["th_watch"].BrainStatus)
	}
	if summaries["th_ignored"].BrainStatus != "ignored" {
		t.Errorf("th_ignored status = %q, want 'ignored'", summaries["th_ignored"].BrainStatus)
	}

	// UpdateActionItem: approve & execute a1 with edited final_payload.
	a1.Status = brainstore.ActionStatusExecuted
	a1.FinalPayload = map[string]any{"text": "boa, já abri o patch aqui"}
	a1.Result = map[string]any{"slack_ts": "1734123555.000900"}
	updatedA1, err := bs.UpdateActionItem(ctx, *a1)
	if err != nil {
		t.Fatalf("UpdateActionItem: %v", err)
	}
	if updatedA1.Status != brainstore.ActionStatusExecuted ||
		updatedA1.FinalPayload["text"] != "boa, já abri o patch aqui" ||
		updatedA1.Result["slack_ts"] != "1734123555.000900" {
		t.Fatalf("unexpected updated ActionItem: %+v", updatedA1)
	}

	// ResolveOpenItemsForThread on th_watch closes the watch item while preserving executed slack_reply.
	resolvedN, err := bs.ResolveOpenItemsForThread(ctx, "th_watch", "Pedro confirmed disk cleanup finished")
	if err != nil || resolvedN != 1 {
		t.Fatalf("expected 1 item resolved on th_watch, got %d (err=%v)", resolvedN, err)
	}
	afterWatch, err := bs.GetActionItem(ctx, watchItem.ID)
	if err != nil || afterWatch.Status != brainstore.ActionStatusResolved || afterWatch.Result["resolved_reason"] != "Pedro confirmed disk cleanup finished" {
		t.Fatalf("unexpected watch item after resolve: %+v (err=%v)", afterWatch, err)
	}
	afterReply, err := bs.GetActionItem(ctx, sentReply.ID)
	if err != nil || afterReply.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("expected executed slack_reply untouched by ResolveOpenItemsForThread, got %+v", afterReply)
	}

	summariesAfter, err := bs.ThreadBrainSummaries(ctx, []string{"th_watch"})
	if err != nil || summariesAfter["th_watch"].BrainStatus != "resolved" {
		t.Fatalf("expected th_watch BrainStatus='resolved' after closing watch, got %+v (err=%v)", summariesAfter["th_watch"], err)
	}

	// Filter ListActionItems by status on thPendingID.
	pendingList, err := bs.ListActionItems(ctx, brainstore.ActionItemFilter{
		ThreadID: thPendingID,
		Status:   brainstore.ActionStatusPendingOversee,
	})
	if err != nil || len(pendingList) != 1 {
		t.Fatalf("expected 1 remaining pending_oversee item on thPendingID, got %d (err=%v)", len(pendingList), err)
	}
}

func TestCalibrationCasesCRUD(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	msgTime := time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC)
	created, err := bs.InsertCalibrationCase(ctx, brainstore.CalibrationCase{
		ThreadID:         "th_cold_pitch",
		MessageTS:        "1734435000.000100",
		FlowID:           "90-default-triage",
		ActionItemID:     "act_99",
		Verdict:          "rejected",
		ExpectedBehavior: "Ignore unsolicited vendor cold pitches completely",
		RuleAdded:        "Abordagens comerciais frias devem ter is_relevant < 0.20 e zero resposta.",
		MessagesSnapshot: []brainstore.ThreadMessage{
			{
				ThreadID:     "th_cold_pitch",
				Profile:      "T_CAPIM",
				ChannelID:    "D_EXT",
				MessageTS:    "1734435000.000100",
				AuthorID:     "U_VENDOR",
				AuthorName:   "Vendor Sales",
				RawText:      "Quick 15-min call to show our observability SaaS?",
				RenderedText: "Quick 15-min call to show our observability SaaS?",
				Reactions:    []brainstore.SlackReaction{{Name: "eyes", Count: 1}},
				MessageTime:  msgTime,
			},
		},
	})
	if err != nil {
		t.Fatalf("InsertCalibrationCase: %v", err)
	}
	if created.ID == "" || len(created.MessagesSnapshot) != 1 || created.MessagesSnapshot[0].AuthorName != "Vendor Sales" {
		t.Fatalf("unexpected CalibrationCase: %+v", created)
	}

	// Verify JSON serialization matches REST contract keys.
	rawBytes, err := json.Marshal(created)
	if err != nil {
		t.Fatalf("json.Marshal CalibrationCase: %v", err)
	}
	var asMap map[string]any
	if err := json.Unmarshal(rawBytes, &asMap); err != nil {
		t.Fatalf("json.Unmarshal CalibrationCase: %v", err)
	}
	for _, key := range []string{"id", "thread_id", "message_ts", "flow_id", "action_item_id", "verdict", "expected_behavior", "rule_added", "messages_snapshot", "created_at"} {
		if _, ok := asMap[key]; !ok {
			t.Errorf("CalibrationCase JSON missing expected field %q", key)
		}
	}

	cases, err := bs.ListCalibrationCases(ctx)
	if err != nil || len(cases) != 1 || cases[0].ID != created.ID {
		t.Fatalf("unexpected ListCalibrationCases: %+v (err=%v)", cases, err)
	}

	if err := bs.DeleteCalibrationCase(ctx, created.ID); err != nil {
		t.Fatalf("DeleteCalibrationCase: %v", err)
	}
	if err := bs.DeleteCalibrationCase(ctx, created.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second DeleteCalibrationCase, got %v", err)
	}
	if _, err := bs.GetCalibrationCase(ctx, created.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestNodeTraceInputListFlowRunsAndActionFlowRunFilter(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	// Empty query returns non-nil empty slice.
	emptyRuns, err := bs.ListFlowRuns(ctx, brainstore.FlowRunFilter{FlowID: "non-existent"})
	if err != nil {
		t.Fatalf("ListFlowRuns empty: %v", err)
	}
	if emptyRuns == nil || len(emptyRuns) != 0 {
		t.Fatalf("expected non-nil empty []FlowRun{}, got %#v", emptyRuns)
	}

	t0 := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	r1, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:      "th_inc_1",
		MessageTS:     "1734500001.000100",
		FlowID:        "10-incidents",
		FlowName:      "Incidents",
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate_custom",
		Status:        "completed",
		Signals:       map[string]any{"is_relevant": 0.94},
		NodeTraces: []brainstore.NodeTrace{
			{
				NodeID:     "n_gate",
				NodeType:   "gate",
				Label:      "Gate Relevante",
				Status:     brainstore.NodeStatusActivated,
				DurationMs: 2,
				Input: map[string]any{
					"channel": "#incidents",
					"signals": map[string]any{"is_relevant": 0.94},
				},
				Signals: map[string]any{"is_relevant": 0.94},
				Output:  map[string]any{"passed": true},
			},
		},
		DurationMs: 120,
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("InsertFlowRun r1: %v", err)
	}
	if len(r1.NodeTraces) != 1 || r1.NodeTraces[0].Input["channel"] != "#incidents" {
		t.Fatalf("expected NodeTrace.Input round-tripped, got %+v", r1.NodeTraces)
	}

	r2, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:      "th_inc_1",
		MessageTS:     "1734500002.000100",
		FlowID:        "10-incidents",
		FlowName:      "Incidents",
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
		Status:        "completed",
		CreatedAt:     t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertFlowRun r2: %v", err)
	}

	r3, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:      "th_triage_2",
		MessageTS:     "1734500003.000100",
		FlowID:        "90-default-triage",
		FlowName:      "Default Triage",
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: "ws",
		Status:        "completed",
		CreatedAt:     t0.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertFlowRun r3: %v", err)
	}

	// Filter ListFlowRuns by FlowID.
	incRuns, err := bs.ListFlowRuns(ctx, brainstore.FlowRunFilter{FlowID: "10-incidents"})
	if err != nil {
		t.Fatalf("ListFlowRuns by FlowID: %v", err)
	}
	if len(incRuns) != 2 || incRuns[0].ID != r2.ID || incRuns[1].ID != r1.ID {
		t.Fatalf("expected [r2, r1] for 10-incidents, got %+v", incRuns)
	}

	// Filter ListFlowRuns by FlowID + Mode.
	incDryRuns, err := bs.ListFlowRuns(ctx, brainstore.FlowRunFilter{
		FlowID: "10-incidents",
		Mode:   brainstore.FlowRunModeDryRun,
	})
	if err != nil {
		t.Fatalf("ListFlowRuns by FlowID+Mode: %v", err)
	}
	if len(incDryRuns) != 1 || incDryRuns[0].ID != r1.ID {
		t.Fatalf("expected [r1] for 10-incidents+dry_run, got %+v", incDryRuns)
	}

	// Filter ListFlowRuns by Mode + Limit across flows.
	liveRunsLimited, err := bs.ListFlowRuns(ctx, brainstore.FlowRunFilter{
		Mode:  brainstore.FlowRunModeLive,
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("ListFlowRuns by Mode+Limit: %v", err)
	}
	if len(liveRunsLimited) != 1 || liveRunsLimited[0].ID != r3.ID {
		t.Fatalf("expected newest live run [r3], got %+v", liveRunsLimited)
	}

	// ActionItems filtered by FlowRunID.
	actR2, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  "th_inc_1",
		FlowRunID: r2.ID,
		Kind:      brainstore.ActionKindSlackReply,
		Title:     "Reply from r2",
	})
	if err != nil {
		t.Fatalf("InsertActionItem r2: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  "th_triage_2",
		FlowRunID: r3.ID,
		Kind:      brainstore.ActionKindMemoryFact,
		Title:     "Fact from r3",
	}); err != nil {
		t.Fatalf("InsertActionItem r3: %v", err)
	}

	r2Actions, err := bs.ListActionItems(ctx, brainstore.ActionItemFilter{FlowRunID: r2.ID})
	if err != nil {
		t.Fatalf("ListActionItems by FlowRunID: %v", err)
	}
	if len(r2Actions) != 1 || r2Actions[0].ID != actR2.ID {
		t.Fatalf("expected only actR2 for FlowRunID=%q, got %+v", r2.ID, r2Actions)
	}
}

func TestClaimAndRejectActionItemAtomic(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	if _, err := bs.ClaimActionForExecution(ctx, "missing_id"); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on missing claim, got %v", err)
	}
	if _, err := bs.RejectActionItemAtomic(ctx, "missing_id", "nope"); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on missing reject, got %v", err)
	}

	item, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_claim",
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Draft reply",
		Payload:  map[string]any{"text": "olhando"},
	})
	if err != nil {
		t.Fatalf("InsertActionItem: %v", err)
	}

	// 1. First claim transitions pending_oversee -> executing.
	claimed, err := bs.ClaimActionForExecution(ctx, item.ID)
	if err != nil {
		t.Fatalf("ClaimActionForExecution: %v", err)
	}
	if claimed.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected status executing, got %q", claimed.Status)
	}

	// 2. Concurrent/duplicate claim or reject while executing returns ErrActionStateConflict + current state.
	cur, err := bs.ClaimActionForExecution(ctx, item.ID)
	if !errors.Is(err, brainstore.ErrActionStateConflict) || cur == nil || cur.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected ErrActionStateConflict with executing item, got item=%+v err=%v", cur, err)
	}
	curRej, err := bs.RejectActionItemAtomic(ctx, item.ID, "too late")
	if !errors.Is(err, brainstore.ErrActionStateConflict) || curRej == nil || curRej.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected ErrActionStateConflict rejecting executing item, got item=%+v err=%v", curRej, err)
	}

	// 3. Transition to failed (simulating effector failure), then verify retry claim succeeds AND atomic reject from failed succeeds.
	claimed.Status = brainstore.ActionStatusFailed
	claimed.Result = map[string]any{"error": "slack timeout"}
	if _, err := bs.UpdateActionItem(ctx, *claimed); err != nil {
		t.Fatalf("UpdateActionItem failed: %v", err)
	}

	retried, err := bs.ClaimActionForExecution(ctx, item.ID)
	if err != nil || retried.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected retry claim from failed -> executing, got %+v err=%v", retried, err)
	}

	// Mark failed again, then reject atomically.
	retried.Status = brainstore.ActionStatusFailed
	if _, err := bs.UpdateActionItem(ctx, *retried); err != nil {
		t.Fatalf("UpdateActionItem failed 2: %v", err)
	}
	rejected, err := bs.RejectActionItemAtomic(ctx, item.ID, "No longer needed")
	if err != nil {
		t.Fatalf("RejectActionItemAtomic from failed: %v", err)
	}
	if rejected.Status != brainstore.ActionStatusRejected ||
		rejected.Result["rejected_reason"] != "No longer needed" ||
		rejected.Result["error"] != "slack timeout" {
		t.Fatalf("unexpected rejected item: %+v", rejected)
	}

	// 4. Rejecting an already-rejected item fails with ErrActionStateConflict.
	if cur2, err := bs.RejectActionItemAtomic(ctx, item.ID, "again"); !errors.Is(err, brainstore.ErrActionStateConflict) || cur2 == nil || cur2.Status != brainstore.ActionStatusRejected {
		t.Fatalf("expected ErrActionStateConflict on double reject, got item=%+v err=%v", cur2, err)
	}
}

func TestOverseeThreadPaginationAndFailedActionVisibility(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	mkThread := func(chID, ts, text string) string {
		res, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
			Profile:        "T_CAPIM",
			WorkspaceID:    "T_CAPIM",
			WorkspaceName:  "Capim",
			ChannelID:      chID,
			ChannelName:    chID,
			ChannelKind:    brainstore.ChannelKindPublic,
			ThreadTS:       ts,
			IsActualThread: true,
			Messages: []brainstore.ThreadMessage{
				{
					MessageTS:    ts,
					ThreadTS:     ts,
					AuthorID:     "U_1",
					AuthorName:   "Alice",
					RawText:      text,
					RenderedText: text,
				},
			},
		})
		if err != nil {
			t.Fatalf("UpsertThreadWithMessages(%s): %v", ts, err)
		}
		return res.Thread.ID
	}

	// Oldest thread has a failed action; middle thread has pending_oversee; 3 newer threads have no oversee items.
	thFailed := mkThread("C_1", "1734600100.000100", "Old failed thread")
	thPending := mkThread("C_2", "1734600200.000100", "Middle pending thread")
	thNoise1 := mkThread("C_3", "1734600300.000100", "Newer noise 1")
	_ = mkThread("C_4", "1734600400.000100", "Newer noise 2")
	_ = mkThread("C_5", "1734600500.000100", "Newest noise 3")

	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  thFailed,
		Kind:      brainstore.ActionKindSlackReply,
		Status:    brainstore.ActionStatusFailed,
		Title:     "Failed reply",
		Result:    map[string]any{"error": "network error"},
		CreatedAt: time.Now().UTC().Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("InsertActionItem failed: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  thFailed,
		Kind:      brainstore.ActionKindMemoryFact,
		Status:    brainstore.ActionStatusExecuted,
		Title:     "Newer executed fact",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertActionItem executed: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: thPending,
		Kind:     brainstore.ActionKindLitchiWorkspace,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Pending workspace",
	}); err != nil {
		t.Fatalf("InsertActionItem pending: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: thNoise1,
		Kind:     brainstore.ActionKindSlackReaction,
		Status:   brainstore.ActionStatusExecuted,
		Title:    "Already executed",
	}); err != nil {
		t.Fatalf("InsertActionItem noise executed: %v", err)
	}

	// Pre-pagination Kind="oversee" with Limit=1 must skip the 3 newer non-oversee threads
	// and paginate through [thPending] -> [thFailed].
	page1, err := bs.ListThreadsCursor(ctx, brainstore.ThreadFilter{
		Kind:  "oversee",
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("ListThreadsCursor page1: %v", err)
	}
	if len(page1.Threads) != 1 || page1.Threads[0].ID != thPending || !page1.HasMore || page1.NextCursor == "" {
		t.Fatalf("unexpected oversee page1: %+v", page1)
	}

	page2, err := bs.ListThreadsCursor(ctx, brainstore.ThreadFilter{
		Kind:   "oversee",
		Limit:  1,
		Cursor: page1.NextCursor,
	})
	if err != nil {
		t.Fatalf("ListThreadsCursor page2: %v", err)
	}
	if len(page2.Threads) != 1 || page2.Threads[0].ID != thFailed || page2.HasMore {
		t.Fatalf("unexpected oversee page2: %+v", page2)
	}

	// Verify ThreadBrainSummaries reports BrainStatus="failed" and FailedActionCount=1 when pendingOversee==0 && failedCount>0.
	sums, err := bs.ThreadBrainSummaries(ctx, []string{thFailed, thPending})
	if err != nil {
		t.Fatalf("ThreadBrainSummaries: %v", err)
	}
	if sums[thFailed].BrainStatus != brainstore.BrainThreadStatusFailed || sums[thFailed].FailedActionCount != 1 || sums[thFailed].PendingOverseeCount != 0 {
		t.Fatalf("expected thFailed summary status='failed' failed_action_count=1, got %+v", sums[thFailed])
	}
	if sums[thPending].BrainStatus != brainstore.BrainThreadStatusPendingOversee || sums[thPending].PendingOverseeCount != 1 {
		t.Fatalf("expected thPending summary status='pending_oversee', got %+v", sums[thPending])
	}

	// Verify ListActionItems orders failed items ahead of executed items even if executed item is newer.
	failedThreadActs, err := bs.ListActionItems(ctx, brainstore.ActionItemFilter{ThreadID: thFailed})
	if err != nil || len(failedThreadActs) != 2 || failedThreadActs[0].Status != brainstore.ActionStatusFailed {
		t.Fatalf("expected failed action ordered first in ListActionItems, got %+v (err=%v)", failedThreadActs, err)
	}
}

func TestClearThreadsAndDMMergeActionCleanup(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	// 1. DM merge test: create two unthreaded DM fragments far apart, attach action/run/workspace to secondary,
	// then bridge them within MatchDMWindow and verify migration to primary.
	dm1, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_A",
		ChannelID:      "D_MERGE",
		ChannelKind:    brainstore.ChannelKindDM,
		ThreadTS:       "1734700100.000100",
		IsActualThread: false,
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734700100.000100", AuthorID: "U_1", RawText: "First DM", RenderedText: "First DM"},
		},
	})
	if err != nil {
		t.Fatalf("dm1 upsert: %v", err)
	}
	dm2, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_A",
		ChannelID:      "D_MERGE",
		ChannelKind:    brainstore.ChannelKindDM,
		ThreadTS:       "1734700500.000100",
		IsActualThread: false,
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734700500.000100", AuthorID: "U_1", RawText: "Later DM fragment", RenderedText: "Later DM fragment"},
		},
	})
	if err != nil {
		t.Fatalf("dm2 upsert: %v", err)
	}
	if dm1.Thread.ID == dm2.Thread.ID {
		t.Fatalf("expected distinct initial DM fragments before backfill merge")
	}

	dmAct, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: dm2.Thread.ID,
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "DM reply on secondary fragment",
	})
	if err != nil {
		t.Fatalf("InsertActionItem dm2: %v", err)
	}
	dmRun, err := bs.InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:  dm2.Thread.ID,
		MessageTS: "1734700500.000100",
		FlowID:    "90-default-triage",
		Mode:      brainstore.FlowRunModeLive,
	})
	if err != nil {
		t.Fatalf("InsertFlowRun dm2: %v", err)
	}
	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      dm2.Thread.ID,
		ProjectSlug:   "open-litchi",
		EnvironmentID: "env_dm2",
		LastRunID:     "run_dm2",
	}); err != nil {
		t.Fatalf("UpsertThreadWorkspace dm2: %v", err)
	}

	// Backfill bridges both DM fragments under MatchDMWindow.
	merged, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_A",
		ChannelID:      "D_MERGE",
		ChannelKind:    brainstore.ChannelKindDM,
		ThreadTS:       "1734700300.000100",
		IsActualThread: false,
		MatchDMWindow:  30 * time.Minute,
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734700100.000100", AuthorID: "U_1", RawText: "First DM", RenderedText: "First DM"},
			{MessageTS: "1734700300.000100", AuthorID: "U_1", RawText: "Bridging DM", RenderedText: "Bridging DM"},
			{MessageTS: "1734700500.000100", AuthorID: "U_1", RawText: "Later DM fragment", RenderedText: "Later DM fragment"},
		},
	})
	if err != nil {
		t.Fatalf("merged DM upsert: %v", err)
	}
	survivingID := merged.Thread.ID

	migratedAct, err := bs.GetActionItem(ctx, dmAct.ID)
	if err != nil || migratedAct.ThreadID != survivingID {
		t.Fatalf("expected action migrated to surviving DM %q, got %+v (err=%v)", survivingID, migratedAct, err)
	}
	migratedRun, err := bs.GetFlowRun(ctx, dmRun.ID)
	if err != nil || migratedRun.ThreadID != survivingID {
		t.Fatalf("expected flow run migrated to surviving DM %q, got %+v (err=%v)", survivingID, migratedRun, err)
	}
	migratedWS, err := bs.GetThreadWorkspace(ctx, survivingID)
	if err != nil || migratedWS.EnvironmentID != "env_dm2" {
		t.Fatalf("expected workspace migrated to surviving DM %q, got %+v (err=%v)", survivingID, migratedWS, err)
	}

	// 2. Add a second profile T_B thread + pending action, plus a dangling action, then test scoped & global ClearThreads.
	thB, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "T_B",
		ChannelID:      "C_B",
		ChannelKind:    brainstore.ChannelKindPublic,
		ThreadTS:       "1734700900.000100",
		IsActualThread: true,
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1734700900.000100", ThreadTS: "1734700900.000100", AuthorID: "U_2", RawText: "Profile B", RenderedText: "Profile B"},
		},
	})
	if err != nil {
		t.Fatalf("thB upsert: %v", err)
	}
	if _, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: thB.Thread.ID,
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Reply B",
	}); err != nil {
		t.Fatalf("InsertActionItem thB: %v", err)
	}
	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      thB.Thread.ID,
		ProjectSlug:   "proj-b",
		EnvironmentID: "env_b",
	}); err != nil {
		t.Fatalf("UpsertThreadWorkspace thB: %v", err)
	}
	danglingAct, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "thr_deleted_earlier",
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Dangling",
	})
	if err != nil {
		t.Fatalf("InsertActionItem dangling: %v", err)
	}

	// Before clear: PendingOverseeCount counts T_A + T_B (= 2), excluding danglingAct.
	if cnt, err := bs.PendingOverseeCount(ctx); err != nil || cnt != 2 {
		t.Fatalf("expected PendingOverseeCount=2 before clear, got %d (err=%v)", cnt, err)
	}

	// Scoped ClearThreads("T_A") removes T_A threads, actions, workspaces, AND dangling actions, preserving T_B.
	if err := bs.ClearThreads(ctx, "T_A"); err != nil {
		t.Fatalf("ClearThreads(T_A): %v", err)
	}
	if _, err := bs.GetActionItem(ctx, dmAct.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected T_A action deleted by ClearThreads(T_A), got %v", err)
	}
	if _, err := bs.GetActionItem(ctx, danglingAct.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected dangling action cleaned up by ClearThreads(T_A), got %v", err)
	}
	if _, err := bs.GetThreadWorkspace(ctx, survivingID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected T_A workspace deleted by ClearThreads(T_A), got %v", err)
	}
	if cnt, err := bs.PendingOverseeCount(ctx); err != nil || cnt != 1 {
		t.Fatalf("expected PendingOverseeCount=1 (T_B) after ClearThreads(T_A), got %d (err=%v)", cnt, err)
	}

	// Global ClearThreads("") deletes remaining T_B threads, actions, and workspaces.
	if err := bs.ClearThreads(ctx, ""); err != nil {
		t.Fatalf("ClearThreads(all): %v", err)
	}
	if cnt, err := bs.PendingOverseeCount(ctx); err != nil || cnt != 0 {
		t.Fatalf("expected PendingOverseeCount=0 after global ClearThreads, got %d (err=%v)", cnt, err)
	}
	if _, err := bs.GetThreadWorkspace(ctx, thB.Thread.ID); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected T_B workspace deleted by global ClearThreads, got %v", err)
	}
}

func TestActionClaimTTLExpiryRecoveryAndFinalizeCAS(t *testing.T) {
	ctx := context.Background()
	bs := openTestBrainStore(t)

	if bs.ActionClaimTTL() != brainstore.DefaultActionClaimTTL {
		t.Fatalf("expected default TTL %v, got %v", brainstore.DefaultActionClaimTTL, bs.ActionClaimTTL())
	}
	bs.SetActionClaimTTL(40 * time.Millisecond)
	t.Cleanup(func() { bs.SetActionClaimTTL(0) })

	// 1. RecoverInterruptedActions sweeps only "executing" rows into "failed" with error + interrupted=true.
	stuckExec, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_rec",
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusExecuting,
		Title:    "Stuck executing on crash",
		Result:   map[string]any{"prior": "meta"},
	})
	if err != nil {
		t.Fatalf("InsertActionItem stuckExec: %v", err)
	}
	untouchedPending, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_rec",
		Kind:     brainstore.ActionKindMemoryFact,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Still pending",
	})
	if err != nil {
		t.Fatalf("InsertActionItem untouchedPending: %v", err)
	}

	recoveredN, err := bs.RecoverInterruptedActions(ctx, "")
	if err != nil || recoveredN != 1 {
		t.Fatalf("expected 1 recovered action, got %d (err=%v)", recoveredN, err)
	}
	afterRec, err := bs.GetActionItem(ctx, stuckExec.ID)
	if err != nil {
		t.Fatalf("GetActionItem stuckExec: %v", err)
	}
	if afterRec.Status != brainstore.ActionStatusFailed ||
		afterRec.Result["error"] != "action execution interrupted" ||
		afterRec.Result["interrupted"] != true ||
		afterRec.Result["prior"] != "meta" {
		t.Fatalf("unexpected recovered item: %+v", afterRec)
	}
	stillPending, err := bs.GetActionItem(ctx, untouchedPending.ID)
	if err != nil || stillPending.Status != brainstore.ActionStatusPendingOversee {
		t.Fatalf("expected pending item untouched by RecoverInterruptedActions, got %+v", stillPending)
	}

	// 2. Claim an action, confirm fresh in-flight executing claim rejects re-claim & reject before TTL,
	// then after ActionClaimTTL confirm re-claim succeeds and FinalizeActionExecution CAS blocks the stale writer.
	claim1, err := bs.ClaimActionForExecution(ctx, untouchedPending.ID)
	if err != nil || claim1.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("ClaimActionForExecution claim1: %+v (err=%v)", claim1, err)
	}

	// Fresh claim (< 40ms) blocks both concurrent claim and reject.
	if cur, cErr := bs.ClaimActionForExecution(ctx, untouchedPending.ID); !errors.Is(cErr, brainstore.ErrActionStateConflict) || cur == nil || cur.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected fresh executing conflict on claim, got cur=%+v err=%v", cur, cErr)
	}
	if cur, rErr := bs.RejectActionItemAtomic(ctx, untouchedPending.ID, "cancel"); !errors.Is(rErr, brainstore.ErrActionStateConflict) || cur == nil || cur.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected fresh executing conflict on reject, got cur=%+v err=%v", cur, rErr)
	}

	// Wait past ActionClaimTTL so claim1's lease expires.
	time.Sleep(55 * time.Millisecond)

	claim2, err := bs.ClaimActionForExecution(ctx, untouchedPending.ID)
	if err != nil || claim2.Status != brainstore.ActionStatusExecuting {
		t.Fatalf("expected expired executing claim to be re-claimed, got %+v (err=%v)", claim2, err)
	}
	if claim2.UpdatedAt.Equal(claim1.UpdatedAt) {
		t.Fatalf("expected re-claim UpdatedAt to advance beyond claim1 (%v)", claim1.UpdatedAt)
	}

	// Stale writer #1 attempts FinalizeActionExecution with claim1.UpdatedAt -> must fail with ErrActionStateConflict!
	staleSave := *claim1
	staleSave.Status = brainstore.ActionStatusExecuted
	staleSave.Result = map[string]any{"writer": "stale_1"}
	if cur, fErr := bs.FinalizeActionExecution(ctx, staleSave, claim1.UpdatedAt); !errors.Is(fErr, brainstore.ErrActionStateConflict) || cur == nil || !cur.UpdatedAt.Equal(claim2.UpdatedAt) {
		t.Fatalf("expected CAS conflict for stale writer #1, got cur=%+v err=%v", cur, fErr)
	}

	// Active writer #2 finalizes cleanly with claim2.UpdatedAt.
	due := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	validSave := *claim2
	validSave.Status = brainstore.ActionStatusExecuted
	validSave.FinalPayload = map[string]any{"fact": "edited fact"}
	validSave.Result = map[string]any{"writer": "active_2"}
	validSave.DueAt = &due
	finalized, err := bs.FinalizeActionExecution(ctx, validSave, claim2.UpdatedAt)
	if err != nil {
		t.Fatalf("FinalizeActionExecution active writer: %v", err)
	}
	if finalized.Status != brainstore.ActionStatusExecuted ||
		finalized.Result["writer"] != "active_2" ||
		finalized.FinalPayload["fact"] != "edited fact" ||
		finalized.DueAt == nil || !finalized.DueAt.Equal(due) {
		t.Fatalf("unexpected finalized item: %+v", finalized)
	}

	// 3. Expired executing lease can also be rejected atomically via RejectActionItemAtomic,
	// and a late FinalizeActionExecution after rejection fails with ErrActionStateConflict.
	itemToReject, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: "th_rec",
		Kind:     brainstore.ActionKindSlackReaction,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Reaction to expire & reject",
	})
	if err != nil {
		t.Fatalf("InsertActionItem itemToReject: %v", err)
	}
	claimRej, err := bs.ClaimActionForExecution(ctx, itemToReject.ID)
	if err != nil {
		t.Fatalf("ClaimActionForExecution itemToReject: %v", err)
	}
	time.Sleep(55 * time.Millisecond)

	rejectedExpired, err := bs.RejectActionItemAtomic(ctx, itemToReject.ID, "Stuck request discarded")
	if err != nil || rejectedExpired.Status != brainstore.ActionStatusRejected || rejectedExpired.Result["rejected_reason"] != "Stuck request discarded" {
		t.Fatalf("expected expired executing item rejected cleanly, got %+v (err=%v)", rejectedExpired, err)
	}

	lateSave := *claimRej
	lateSave.Status = brainstore.ActionStatusExecuted
	if cur, fErr := bs.FinalizeActionExecution(ctx, lateSave, claimRej.UpdatedAt); !errors.Is(fErr, brainstore.ErrActionStateConflict) || cur == nil || cur.Status != brainstore.ActionStatusRejected {
		t.Fatalf("expected late FinalizeActionExecution after reject to fail with ErrActionStateConflict, got cur=%+v err=%v", cur, fErr)
	}

	if _, err := bs.FinalizeActionExecution(ctx, brainstore.ActionItem{ID: "missing"}, time.Time{}); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing FinalizeActionExecution, got %v", err)
	}
}

func TestSupersedePendingActionsAndDismissOptions(t *testing.T) {
	ctx := context.Background()
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })
	bs, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("brainstore.New: %v", err)
	}

	up, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_SUP",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735000000.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735000000.000100", AuthorName: "Mariana", RenderedText: "Prorrogou?"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	tid := up.Thread.ID

	oldReply, _ := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  tid,
		FlowRunID: "fr_1",
		Kind:      brainstore.ActionKindSlackReply,
		Status:    brainstore.ActionStatusPendingOversee,
		Title:     "Old reply",
	})
	oldMem, _ := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  tid,
		FlowRunID: "fr_1",
		Kind:      brainstore.ActionKindMemoryFact,
		Status:    brainstore.ActionStatusPendingOversee,
		Title:     "Old memory",
	})
	newReply, _ := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  tid,
		FlowRunID: "fr_2",
		Kind:      brainstore.ActionKindSlackReply,
		Status:    brainstore.ActionStatusPendingOversee,
		Title:     "New reply",
	})
	executedItem, _ := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  tid,
		FlowRunID: "fr_0",
		Kind:      brainstore.ActionKindSlackReply,
		Status:    brainstore.ActionStatusExecuted,
		Title:     "Already executed",
	})

	// 1. Supersede only slack_reply from runs != fr_2.
	sup1, err := bs.SupersedePendingActionsForThread(ctx, tid, "fr_2", []string{brainstore.ActionKindSlackReply}, "Newer run")
	if err != nil {
		t.Fatalf("SupersedePendingActionsForThread(kinds): %v", err)
	}
	if len(sup1) != 1 || sup1[0].ID != oldReply.ID || sup1[0].Status != brainstore.ActionStatusSuperseded {
		t.Fatalf("expected only oldReply superseded, got %+v", sup1)
	}
	if got, _ := bs.GetActionItem(ctx, oldMem.ID); got.Status != brainstore.ActionStatusPendingOversee {
		t.Fatalf("expected oldMem still pending_oversee, got %s", got.Status)
	}
	if got, _ := bs.GetActionItem(ctx, newReply.ID); got.Status != brainstore.ActionStatusPendingOversee {
		t.Fatalf("expected newReply preserved (excluded flow run), got %s", got.Status)
	}
	if got, _ := bs.GetActionItem(ctx, executedItem.ID); got.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("expected executedItem untouched, got %s", got.Status)
	}

	// 2. Dismiss newReply with DismissOnly=true -> records dismissed=true, rule_saved absent.
	dismissed, err := bs.RejectActionItemWithOptions(ctx, newReply.ID, brainstore.RejectActionOptions{
		Reason:      "Dismissed",
		DismissOnly: true,
	})
	if err != nil {
		t.Fatalf("RejectActionItemWithOptions(dismiss): %v", err)
	}
	if dismissed.Status != brainstore.ActionStatusRejected || dismissed.Result["dismissed"] != true {
		t.Fatalf("expected dismissed=true on rejected action, got %+v", dismissed)
	}
	if _, hasRule := dismissed.Result["rule_saved"]; hasRule {
		t.Fatalf("expected no rule_saved flag on dismiss-only action, got %+v", dismissed.Result)
	}

	// 3. Supersede all remaining pending items (oldMem).
	sup2, err := bs.SupersedePendingActionsForThread(ctx, tid, "", nil, "Sweep")
	if err != nil {
		t.Fatalf("SupersedePendingActionsForThread(all): %v", err)
	}
	if len(sup2) != 1 || sup2[0].ID != oldMem.ID {
		t.Fatalf("expected oldMem superseded, got %+v", sup2)
	}
	if pending, _ := bs.PendingOverseeCount(ctx); pending != 0 {
		t.Fatalf("expected pending count 0, got %d", pending)
	}
}

func TestReplacePendingActionsAtomicityAndConcurrentSelfReply(t *testing.T) {
	ctx := context.Background()
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })
	bs, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("brainstore.New: %v", err)
	}

	up, err := bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_ATOM",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735001000.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735001000.000100", AuthorName: "Mariana", IsSelf: false, RenderedText: "Pode ver?"},
		},
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}
	tid := up.Thread.ID

	orig, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:  tid,
		FlowRunID: "fr_orig",
		Kind:      brainstore.ActionKindSlackReply,
		Status:    brainstore.ActionStatusPendingOversee,
		Title:     "Original pending reply",
		Payload:   map[string]any{"text": "Olhando"},
	})
	if err != nil {
		t.Fatalf("insert orig: %v", err)
	}

	// 1. Atomic rollback: if inserting any replacement item fails (empty Kind),
	//    the transaction MUST roll back so orig stays pending_oversee (never lost).
	_, _, rErr := bs.ReplacePendingActionsForThread(ctx, brainstore.ReplacePendingActionsOptions{
		ThreadID:          tid,
		FlowRunID:         "fr_fail",
		SupersedePrior:    true,
		SupersedeReason:   "Newer run",
		AnalyzedMessageTS: "1735001000.000100",
	}, []brainstore.ActionItem{
		{
			ThreadID:  tid,
			FlowRunID: "fr_fail",
			Kind:      brainstore.ActionKindSlackReply,
			Status:    brainstore.ActionStatusPendingOversee,
			Title:     "Valid first item",
		},
		{
			ThreadID:  tid,
			FlowRunID: "fr_fail",
			Kind:      "", // invalid -> forces tx error after first insert
			Status:    brainstore.ActionStatusPendingOversee,
			Title:     "Broken second item",
		},
	})
	if rErr == nil {
		t.Fatalf("expected error from invalid replacement item")
	}
	reloadedOrig, _ := bs.GetActionItem(ctx, orig.ID)
	if reloadedOrig.Status != brainstore.ActionStatusPendingOversee {
		t.Fatalf("expected orig to remain pending_oversee after rolled-back replacement, got %s", reloadedOrig.Status)
	}
	if pending, _ := bs.PendingOverseeCount(ctx); pending != 1 {
		t.Fatalf("expected exactly 1 pending item after rollback, got %d", pending)
	}

	// 2. Concurrent operator reply race: operator sends is_self=true AFTER analyzedTS ("1735001000.000100").
	//    ReplacePendingActionsForThread MUST supersede orig and refuse to insert stale slack_reply/slack_reaction,
	//    while still persisting non-reply items (e.g. followup_watch).
	_, err = bs.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:     "T_ATOM",
		ChannelID:   "C_OPS",
		ChannelName: "ops",
		ChannelKind: "public_channel",
		ThreadTS:    "1735001000.000100",
		Messages: []brainstore.ThreadMessage{
			{MessageTS: "1735001050.000200", ThreadTS: "1735001000.000100", AuthorName: "Gustavo", IsSelf: true, RenderedText: "Já respondi aqui"},
		},
	})
	if err != nil {
		t.Fatalf("upsert self reply: %v", err)
	}

	persisted, superseded, err := bs.ReplacePendingActionsForThread(ctx, brainstore.ReplacePendingActionsOptions{
		ThreadID:          tid,
		FlowRunID:         "fr_stale",
		SupersedePrior:    true,
		SupersedeReason:   "Newer run",
		AnalyzedMessageTS: "1735001000.000100",
	}, []brainstore.ActionItem{
		{
			ThreadID:  tid,
			FlowRunID: "fr_stale",
			Kind:      brainstore.ActionKindSlackReply,
			Status:    brainstore.ActionStatusPendingOversee,
			Title:     "Stale reply",
		},
		{
			ThreadID:  tid,
			FlowRunID: "fr_stale",
			Kind:      brainstore.ActionKindSlackReaction,
			Status:    brainstore.ActionStatusPendingOversee,
			Title:     "Stale reaction",
		},
		{
			ThreadID:  tid,
			FlowRunID: "fr_stale",
			Kind:      brainstore.ActionKindFollowupWatch,
			Status:    brainstore.ActionStatusPendingOversee,
			Title:     "Keep watch",
		},
	})
	if err != nil {
		t.Fatalf("ReplacePendingActionsForThread concurrent self reply: %v", err)
	}
	if len(superseded) != 1 || superseded[0].ID != orig.ID {
		t.Fatalf("expected orig superseded, got %+v", superseded)
	}
	if len(persisted) != 1 || persisted[0].Kind != brainstore.ActionKindFollowupWatch {
		t.Fatalf("expected stale slack_reply/slack_reaction omitted and only followup_watch persisted, got %+v", persisted)
	}
}


