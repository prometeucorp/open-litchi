package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestAutonomousStoreRunsLeasesEventsArtifactsAndM3(t *testing.T) {
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open L1 store: %v", err)
	}
	defer base.Close()

	artDir := t.TempDir()
	st, err := New(base, artDir)
	if err != nil {
		t.Fatalf("autonomous store.New: %v", err)
	}

	ctx := context.Background()

	// Seed L1 Node, Project, Environment (held by shared client lease)
	if err := base.UpsertNode(ctx, l1store.Node{ID: "node-1", Name: "dell", Status: "online"}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}
	if err := base.CreateProject(ctx, l1store.Project{
		ID: "proj-1", Name: "demo", RepoURL: "https://github.com/org/demo.git",
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := base.CreateEnvironment(ctx, l1store.Environment{
		ID:         "env-1",
		ProjectID:  "proj-1",
		NodeID:     "node-1",
		Slug:       "demo-env",
		State:      l1proto.EnvStateRunning,
		Persistent: true,
	}); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}
	if _, err := base.AcquireEnvironmentLease(ctx, "env-1", l1store.LeaseModeShared, l1store.LeaseOwnerClient, "client-1", 10*time.Minute, false); err != nil {
		t.Fatalf("AcquireEnvironmentLease client: %v", err)
	}

	// 1. CreateRunWithLease WITHOUT force fails cleanly AND does not insert an orphaned run row.
	if _, err := st.CreateRunWithLease(ctx, AgentRun{
		ID:              "run-1",
		EnvironmentID:   "env-1",
		ProjectID:       "proj-1",
		Title:           "Fix bug",
		Prompt:          "Fix the bug",
		CLIAdapter:      "claude-code",
		State:           autoproto.RunStateQueued,
		OwnsEnvironment: false,
	}, 10*time.Minute, false); !errors.Is(err, l1store.ErrEnvironmentLeased) {
		t.Fatalf("expected ErrEnvironmentLeased against client lease, got %v", err)
	}
	if _, err := st.GetRun(ctx, "run-1"); !errors.Is(err, l1store.ErrNotFound) {
		t.Fatalf("expected failed CreateRunWithLease to rollback insert, got %v", err)
	}

	// 2. CreateRunWithLease WITH force=true atomically acquires exclusive lease & inserts run.
	lease, err := st.CreateRunWithLease(ctx, AgentRun{
		ID:              "run-1",
		EnvironmentID:   "env-1",
		ProjectID:       "proj-1",
		TriggerType:     "cron",
		TriggerRef:      "automation:auto-1",
		Title:           "Fix bug",
		Prompt:          "Fix the bug",
		CLIAdapter:      "claude-code",
		State:           autoproto.RunStateRunning,
		BudgetUSD:       5.0,
		OwnsEnvironment: false,
	}, 10*time.Minute, true)
	if err != nil || lease.Mode != l1store.LeaseModeExclusive || lease.OwnerID != "run-1" {
		t.Fatalf("CreateRunWithLease force: err=%v lease=%+v", err, lease)
	}

	// 3. Partial unique index idx_agent_runs_one_active_per_env rejects a second active run
	//    on the same environment EVEN IF CreateRun bypasses lease checks.
	if err := st.CreateRun(ctx, AgentRun{
		ID:            "run-2-concurrent",
		EnvironmentID: "env-1",
		Prompt:        "Concurrent conflict",
		State:         autoproto.RunStateQueued,
	}); !errors.Is(err, l1store.ErrEnvironmentLeased) {
		t.Fatalf("expected partial unique index to block concurrent active run, got %v", err)
	}

	// 4. Hibernation veto while running, then while ready_for_review + takeover_active=true.
	blocking, err := st.HasBlockingRunForHibernation(ctx, "env-1")
	if err != nil || !blocking {
		t.Fatalf("expected running run to block hibernation: blocking=%v err=%v", blocking, err)
	}
	if err := st.UpdateRunState(ctx, "run-1", autoproto.RunStateReadyForReview, ""); err != nil {
		t.Fatalf("UpdateRunState ready_for_review: %v", err)
	}
	blocking, err = st.HasBlockingRunForHibernation(ctx, "env-1")
	if err != nil || blocking {
		t.Fatalf("expected ready_for_review without takeover NOT to block hibernation: blocking=%v err=%v", blocking, err)
	}
	if err := st.UpdateRunTakeover(ctx, "run-1", true); err != nil {
		t.Fatalf("UpdateRunTakeover: %v", err)
	}
	blocking, err = st.HasBlockingRunForHibernation(ctx, "env-1")
	if err != nil || !blocking {
		t.Fatalf("expected takeover_active=true to block hibernation: blocking=%v err=%v", blocking, err)
	}

	// 5. Once run-1 is ready_for_review (not in active set), a second sequential run on env-1 succeeds!
	if err := st.UpdateRunTakeover(ctx, "run-1", false); err != nil {
		t.Fatalf("UpdateRunTakeover false: %v", err)
	}
	if err := base.ReleaseEnvironmentLease(ctx, "env-1", "run-1", "", ""); err != nil {
		t.Fatalf("ReleaseEnvironmentLease: %v", err)
	}
	if _, err := st.CreateRunWithLease(ctx, AgentRun{
		ID:            "run-2-sequential",
		EnvironmentID: "env-1",
		Prompt:        "Second sequential run",
		State:         autoproto.RunStateQueued,
	}, 10*time.Minute, false); err != nil {
		t.Fatalf("expected second sequential run after run-1 ready_for_review to succeed, got %v", err)
	}

	// 6. Spend accounting, PR URL lookup, reusable persistent run lookup.
	spent, err := st.AddRunSpentUSD(ctx, "run-1", 1.75)
	if err != nil || spent != 1.75 {
		t.Fatalf("AddRunSpentUSD: err=%v spent=%f", err, spent)
	}
	if err := st.UpdateRunPRURL(ctx, "run-1", "https://github.com/org/demo/pull/7"); err != nil {
		t.Fatalf("UpdateRunPRURL: %v", err)
	}
	byPR, err := st.FindRunByPRURL(ctx, "https://github.com/org/demo/pull/7/")
	if err != nil || byPR.ID != "run-1" {
		t.Fatalf("FindRunByPRURL: err=%v run=%+v", err, byPR)
	}
	reusable, err := st.FindReusablePersistentRun(ctx, "automation:auto-1")
	if err != nil || reusable.ID != "run-1" {
		t.Fatalf("FindReusablePersistentRun: err=%v run=%+v", err, reusable)
	}

	// 7. Run events & Artifacts (stored in L2 artifactDir).
	ev1, err := st.AppendRunEvent(ctx, "run-1", autoproto.EventProgress, json.RawMessage(`{"phase":"plan"}`))
	if err != nil || ev1.Seq != 1 {
		t.Fatalf("AppendRunEvent 1: err=%v ev=%+v", err, ev1)
	}
	ev2, err := st.AppendRunEvent(ctx, "run-1", autoproto.EventAssistantMessage, json.RawMessage(`{"text":"done"}`))
	if err != nil || ev2.Seq != 2 {
		t.Fatalf("AppendRunEvent 2: err=%v ev=%+v", err, ev2)
	}
	evs, err := st.ListRunEvents(ctx, "run-1", 1)
	if err != nil || len(evs) != 1 || evs[0].Seq != 2 {
		t.Fatalf("ListRunEvents: err=%v evs=%+v", err, evs)
	}

	art, err := st.SaveArtifact(ctx, Artifact{
		ID:            "art-1",
		RunID:         "run-1",
		EnvironmentID: "env-1",
		Name:          "screen.png",
		Kind:          "screenshot",
		MimeType:      "image/png",
	}, []byte("fakepng"))
	if err != nil {
		t.Fatalf("SaveArtifact: %v", err)
	}
	raw, err := os.ReadFile(art.StoragePath)
	if err != nil || string(raw) != "fakepng" {
		t.Fatalf("artifact content mismatch: err=%v got=%q", err, string(raw))
	}
	arts, err := st.ListArtifacts(ctx, "run-1")
	if err != nil || len(arts) != 1 || arts[0].URL != "/api/v1/artifacts/art-1" {
		t.Fatalf("ListArtifacts: err=%v arts=%+v", err, arts)
	}

	// 8. Automations & Notification Channels
	if err := st.CreateAutomation(ctx, Automation{
		ID:             "auto-1",
		ProjectID:      "proj-1",
		EnvironmentID:  "env-1",
		Name:           "Nightly Check",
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
	if err != nil || auto.EnvironmentID != "env-1" || auto.LastRunAt == nil {
		t.Fatalf("GetAutomation: err=%v auto=%+v", err, auto)
	}

	if err := st.CreateNotificationChannel(ctx, NotificationChannel{
		ID:               "notif-1",
		Name:             "Ops",
		Kind:             "webhook",
		ConfigCiphertext: []byte("enc"),
		ConfigNonce:      []byte("nonce"),
		Events:           []string{"needs_human", "failed"},
		Enabled:          true,
	}); err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	chs, err := st.ListNotificationChannels(ctx)
	if err != nil || len(chs) != 1 || len(chs[0].Events) != 2 {
		t.Fatalf("ListNotificationChannels: err=%v chs=%+v", err, chs)
	}
	if err := st.DeleteNotificationChannel(ctx, "notif-1"); err != nil {
		t.Fatalf("DeleteNotificationChannel: %v", err)
	}
	if err := st.DeleteAutomation(ctx, "auto-1"); err != nil {
		t.Fatalf("DeleteAutomation: %v", err)
	}
}
