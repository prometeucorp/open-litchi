package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestStoreM2M3Entities(t *testing.T) {
	st, err := Open(":memory:", t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	if err := st.UpsertNode(ctx, Node{ID: "node-1", Name: "dell", Status: "online"}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}
	if err := st.CreateProject(ctx, Project{
		ID:            "proj-1",
		Name:          "example-app",
		RepoURL:       "https://github.com/org/example-app.git",
		DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// UpdateProject
	if err := st.UpdateProject(ctx, Project{
		ID:            "proj-1",
		Name:          "example-backend",
		RepoURL:       "https://github.com/org/example-app.git",
		DefaultBranch: "main",
		BlueprintYAML: "version: 1\nname: example-app\n",
	}); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}
	proj, err := st.GetProject(ctx, "proj-1")
	if err != nil || proj.Name != "example-backend" {
		t.Fatalf("GetProject after update: %v %+v", err, proj)
	}

	// Snapshots
	if err := st.CreateSnapshot(ctx, Snapshot{
		ID:        "snap-1",
		ProjectID: "proj-1",
		NodeID:    "node-1",
		Status:    "building",
	}); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if err := st.UpdateSnapshotStatus(ctx, "snap-1", "ready", "litchi-tpl-proj-1/snap-1", "abc1234", 512000, ""); err != nil {
		t.Fatalf("UpdateSnapshotStatus: %v", err)
	}
	readySnap, err := st.FindReadySnapshot(ctx, "proj-1", "node-1")
	if err != nil || readySnap.IncusSnapshotName != "litchi-tpl-proj-1/snap-1" || readySnap.BuiltAt == nil {
		t.Fatalf("FindReadySnapshot: %v %+v", err, readySnap)
	}
	allReady, err := st.ListReadySnapshotsByProject(ctx, "proj-1")
	if err != nil || len(allReady) != 1 {
		t.Fatalf("ListReadySnapshotsByProject: %v %+v", err, allReady)
	}

	// Sessions with M2/M3 fields
	if err := st.CreateSession(ctx, Session{
		ID:             "sess-m2",
		ProjectID:      "proj-1",
		NodeID:         "node-1",
		SnapshotID:     "snap-1",
		TriggerType:    "cron",
		TriggerRef:     "automation:auto-1",
		Title:          "Nightly deps",
		Prompt:         "Update deps",
		RepoURL:        proj.RepoURL,
		DefaultBranch:  "main",
		BranchName:     "litchi/sess-m2",
		CLIAdapter:     "codex",
		RuntimeType:    "vm",
		VCPU:           2,
		MemoryMB:       4096,
		DiskGB:         25,
		State:          protocol.StateQueued,
		Persistent:     true,
		BudgetUSD:      5.0,
		IdleTimeoutSec: 60,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if err := st.UpdateSessionState(ctx, "sess-m2", protocol.StateHibernated, "", "litchi-sess-m2"); err != nil {
		t.Fatalf("UpdateSessionState hibernated: %v", err)
	}
	if err := st.UpdateSessionPRURL(ctx, "sess-m2", "https://github.com/org/example-app/pull/42"); err != nil {
		t.Fatalf("UpdateSessionPRURL: %v", err)
	}
	spent, err := st.AddSessionSpentUSD(ctx, "sess-m2", 1.25)
	if err != nil || spent != 1.25 {
		t.Fatalf("AddSessionSpentUSD: %v %f", err, spent)
	}

	sess, err := st.GetSession(ctx, "sess-m2")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.SnapshotID != "snap-1" || !sess.Persistent || sess.HibernatedAt == nil || sess.PRURL != "https://github.com/org/example-app/pull/42" || sess.SpentUSD != 1.25 {
		t.Fatalf("unexpected M2/M3 session: %+v", sess)
	}

	byPR, err := st.FindSessionByPRURL(ctx, "https://github.com/org/example-app/pull/42/")
	if err != nil || byPR.ID != "sess-m2" {
		t.Fatalf("FindSessionByPRURL: %v %+v", err, byPR)
	}
	reusable, err := st.FindReusablePersistentSession(ctx, "automation:auto-1")
	if err != nil || reusable.ID != "sess-m2" {
		t.Fatalf("FindReusablePersistentSession: %v %+v", err, reusable)
	}

	// Non-persistent idle session detection
	if err := st.CreateSession(ctx, Session{
		ID:             "sess-idle",
		ProjectID:      "proj-1",
		NodeID:         "node-1",
		Prompt:         "Idle check",
		CLIAdapter:     "claude-code",
		RuntimeType:    "vm",
		VCPU:           2,
		MemoryMB:       4096,
		DiskGB:         25,
		State:          protocol.StateReadyForReview,
		Persistent:     false,
		IdleTimeoutSec: 5,
	}); err != nil {
		t.Fatalf("CreateSession idle: %v", err)
	}
	idleList, err := st.ListIdleSessionsForHibernation(ctx, time.Now().UTC().Add(10*time.Second))
	if err != nil || len(idleList) != 1 || idleList[0].ID != "sess-idle" {
		t.Fatalf("ListIdleSessionsForHibernation: %v %+v", err, idleList)
	}

	// Secrets (global + project override ordering)
	if _, err := st.UpsertSecret(ctx, Secret{
		ID: "sec-1", Scope: "global", Key: "API_KEY", Ciphertext: []byte("ct1"), Nonce: []byte("n1"),
	}); err != nil {
		t.Fatalf("UpsertSecret global: %v", err)
	}
	if _, err := st.UpsertSecret(ctx, Secret{
		ID: "sec-2", Scope: "project", ProjectID: "proj-1", Key: "API_KEY", Ciphertext: []byte("ct2"), Nonce: []byte("n2"),
	}); err != nil {
		t.Fatalf("UpsertSecret project: %v", err)
	}
	secList, err := st.ListSecretsForSession(ctx, "proj-1")
	if err != nil || len(secList) != 2 || secList[0].Scope != "global" || secList[1].Scope != "project" {
		t.Fatalf("ListSecretsForSession ordering: %v %+v", err, secList)
	}
	if err := st.DeleteSecret(ctx, "sec-1"); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}

	// Automations
	if err := st.CreateAutomation(ctx, Automation{
		ID:             "auto-1",
		ProjectID:      "proj-1",
		Name:           "Nightly",
		Kind:           "cron",
		Config:         json.RawMessage(`{"schedule":"0 3 * * *"}`),
		PromptTemplate: "Run tests",
		Persistent:     true,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	if err := st.UpdateAutomationLastRun(ctx, "auto-1", time.Now().UTC()); err != nil {
		t.Fatalf("UpdateAutomationLastRun: %v", err)
	}
	auto, err := st.GetAutomation(ctx, "auto-1")
	if err != nil || !auto.Persistent || !auto.Enabled || auto.LastRunAt == nil {
		t.Fatalf("GetAutomation: %v %+v", err, auto)
	}

	// Notification channels
	if err := st.CreateNotificationChannel(ctx, NotificationChannel{
		ID:               "notif-1",
		Name:             "Ops Webhook",
		Kind:             "webhook",
		ConfigCiphertext: []byte("enc"),
		ConfigNonce:      []byte("nonce"),
		Events:           []string{"needs_human", "failed"},
		Enabled:          true,
	}); err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	chList, err := st.ListNotificationChannels(ctx)
	if err != nil || len(chList) != 1 || len(chList[0].Events) != 2 {
		t.Fatalf("ListNotificationChannels: %v %+v", err, chList)
	}
	if err := st.DeleteNotificationChannel(ctx, "notif-1"); err != nil {
		t.Fatalf("DeleteNotificationChannel: %v", err)
	}
	if err := st.DeleteSnapshot(ctx, "snap-1"); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
}

func TestParseSQLiteTime(t *testing.T) {
	fallback := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	want := time.Date(2026, 12, 11, 2, 8, 59, 489248378, time.UTC)
	wantSec := time.Date(2026, 12, 11, 2, 8, 59, 0, time.UTC)

	cases := []struct {
		name string
		raw  any
		want time.Time
	}{
		{
			name: "go time.Time.String() UTC",
			raw:  "2026-12-11 02:08:59.489248378 +0000 UTC",
			want: want,
		},
		{
			name: "go time.Time.String() with positive monotonic suffix",
			raw:  "2026-12-11 02:08:59.489248378 +0000 UTC m=+123.456789",
			want: want,
		},
		{
			name: "go time.Time.String() with negative monotonic suffix and whitespace",
			raw:  "  2026-12-11 02:08:59.489248378 +0000 UTC m=-0.042  ",
			want: want,
		},
		{
			name: "go time.Time.String() whole seconds UTC",
			raw:  "2026-12-11 02:08:59 +0000 UTC",
			want: wantSec,
		},
		{
			name: "numeric offset without zone name",
			raw:  "2026-12-11 02:08:59.489248378 +0000",
			want: want,
		},
		{
			name: "numeric offset whole seconds without zone name",
			raw:  "2026-12-11 02:08:59 +0000",
			want: wantSec,
		},
		{
			name: "RFC3339Nano",
			raw:  "2026-12-11T02:08:59.489248378Z",
			want: want,
		},
		{
			name: "SQLite naive timestamp",
			raw:  "2026-12-11 02:08:59",
			want: wantSec,
		},
		{
			name: "bytes slice",
			raw:  []byte("2026-12-11 02:08:59.489248378 +0000 UTC m=+9.876"),
			want: want,
		},
		{
			name: "time.Time value",
			raw:  want,
			want: want,
		},
		{
			name: "invalid string uses fallback",
			raw:  "not-a-timestamp",
			want: fallback,
		},
		{
			name: "nil uses fallback",
			raw:  nil,
			want: fallback,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSQLiteTime(tc.raw, fallback)
			if !got.Equal(tc.want) {
				t.Fatalf("parseSQLiteTime(%v) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestListIdleSessionsForHibernationGoTimeEventsAndTakeover(t *testing.T) {
	st, err := Open(":memory:", t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	if err := st.UpsertNode(ctx, Node{ID: "node-1", Name: "dell", Status: "online"}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	const sessID = "sess-old-with-fresh-event"
	if err := st.CreateSession(ctx, Session{
		ID:             sessID,
		NodeID:         "node-1",
		Prompt:         "Verify Go time.Time event parsing",
		CLIAdapter:     "claude-code",
		RuntimeType:    "vm",
		VCPU:           2,
		MemoryMB:       4096,
		DiskGB:         25,
		State:          protocol.StateReadyForReview,
		Persistent:     false,
		IdleTimeoutSec: 1800,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Backdate created_at to 2 hours in the past (older than 30-min idle_timeout_sec=1800).
	twoHoursAgo := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET created_at = ? WHERE id = ?`, twoHoursAgo, sessID); err != nil {
		t.Fatalf("backdate sessions.created_at: %v", err)
	}

	// Without any recent event, the 2-hour-old session is idle right now.
	idleBeforeEvent, err := st.ListIdleSessionsForHibernation(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("ListIdleSessionsForHibernation (before event): %v", err)
	}
	if len(idleBeforeEvent) != 1 || idleBeforeEvent[0].ID != sessID {
		t.Fatalf("expected session idle before fresh event, got %+v", idleBeforeEvent)
	}

	// Insert a fresh event via AppendEvent (which writes modernc.org/sqlite Go time.Time format).
	if _, err := st.AppendEvent(ctx, sessID, protocol.EventStateChange, json.RawMessage(`{"state":"ready_for_review","reason":"resumed"}`)); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// Immediately after the fresh event, session MUST NOT be considered idle.
	now := time.Now().UTC()
	idleNow, err := st.ListIdleSessionsForHibernation(ctx, now)
	if err != nil {
		t.Fatalf("ListIdleSessionsForHibernation (now): %v", err)
	}
	if len(idleNow) != 0 {
		t.Fatalf("expected session NOT idle immediately after AppendEvent, got %+v", idleNow)
	}

	// 31 minutes later (> 1800s), session MUST be returned as idle.
	future := now.Add(31 * time.Minute)
	idleLater, err := st.ListIdleSessionsForHibernation(ctx, future)
	if err != nil {
		t.Fatalf("ListIdleSessionsForHibernation (+31m): %v", err)
	}
	if len(idleLater) != 1 || idleLater[0].ID != sessID {
		t.Fatalf("expected session idle after 31 minutes, got %+v", idleLater)
	}

	// Active Browser Takeover (takeover_active = 1) MUST prevent hibernation even after 31 minutes.
	if err := st.UpdateSessionTakeover(ctx, sessID, true); err != nil {
		t.Fatalf("UpdateSessionTakeover(true): %v", err)
	}
	idleWithTakeover, err := st.ListIdleSessionsForHibernation(ctx, future)
	if err != nil {
		t.Fatalf("ListIdleSessionsForHibernation (takeover_active=1): %v", err)
	}
	if len(idleWithTakeover) != 0 {
		t.Fatalf("expected takeover_active=1 session NOT returned as idle, got %+v", idleWithTakeover)
	}
}
