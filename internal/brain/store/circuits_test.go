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

	// Thread A: 2 pending_oversee items -> BrainStatus = "pending_oversee"
	a1, err := bs.InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID:     "th_pending",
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
		ThreadID:     "th_pending",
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
		"th_pending",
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
	if summaries["th_pending"].BrainStatus != "pending_oversee" || summaries["th_pending"].PendingOverseeCount != 2 {
		t.Errorf("th_pending summary = %+v", summaries["th_pending"])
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

	// Filter ListActionItems by status.
	pendingList, err := bs.ListActionItems(ctx, brainstore.ActionItemFilter{Status: brainstore.ActionStatusPendingOversee})
	if err != nil || len(pendingList) != 1 {
		t.Fatalf("expected 1 remaining pending_oversee item, got %d (err=%v)", len(pendingList), err)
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

