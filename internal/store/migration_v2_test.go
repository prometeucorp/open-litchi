package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

// TestLiveV020ToV2Migration verifies non-destructive upgrade of a realistic
// populated v0.2.0 SQLite database (migrations 001..003) into v2 (004_v2_environments.sql),
// including pre-migration litchi.db.v0.2.0.bak backup, collision-proof DNS slugs,
// orphan snapshot_id FK safety, PRAGMA foreign_key_check, and idempotent re-open.
func TestLiveV020ToV2Migration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "litchi.db")

	// 1. Seed a genuine v0.2.0 SQLite DB (applying ONLY 001..003).
	rawDB, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath))
	if err != nil {
		t.Fatalf("open raw v0.2.0 db: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, mig := range []string{"001_initial.sql", "002_m2_m3.sql", "003_node_enrollment.sql"} {
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + mig)
		if err != nil {
			t.Fatalf("read %s: %v", mig, err)
		}
		if _, err := rawDB.Exec(string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", mig, err)
		}
		if _, err := rawDB.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, mig); err != nil {
			t.Fatalf("record %s: %v", mig, err)
		}
	}

	// Populate realistic v0.2.0 rows including edge cases:
	// - non-UUID legacy session IDs with identical 12-char prefixes and invalid DNS chars
	// - empty snapshot_id ('') AND orphaned/deleted snapshot_id ('snap-deleted-999')
	// - active, hibernated, destroyed, failed-without-vm, completed-with-vm sessions
	// - previews, session_events, artifacts, automations, notification_channels
	seedSQL := `
		INSERT INTO nodes (id, name, tags_json, status, capabilities_json)
		VALUES ('node-dell', 'Dell Lab', '["homelab"]', 'online', '{"driver":"incus","cpu_cores":8}');
		INSERT INTO nodes (id, name, tags_json, status, capabilities_json)
		VALUES ('node-mock', 'Mac Local', '["dev"]', 'online', '{"driver":"mock","cpu_cores":4}');

		INSERT INTO projects (id, name, repo_url, default_branch, blueprint_yaml)
		VALUES ('proj-1', 'Smoke App', 'https://github.com/org/smoke.git', 'main', 'version: 1');

		INSERT INTO snapshots (id, project_id, node_id, incus_snapshot_name, base_commit_sha, status, size_bytes)
		VALUES ('snap-ready-1', 'proj-1', 'node-dell', 'litchi-tpl-smoke/snap-1', 'deadbeef', 'ready', 99999);

		INSERT INTO secrets (id, scope, project_id, key, ciphertext, nonce)
		VALUES ('sec-1', 'global', '', 'GITHUB_TOKEN', X'0102', X'0304');

		INSERT INTO automations (id, project_id, name, kind, config_json, prompt_template, persistent, enabled)
		VALUES ('auto-1', 'proj-1', 'Nightly', 'cron', '{"schedule":"0 3 * * *"}', 'Run tests', 1, 1);

		INSERT INTO notification_channels (id, name, kind, config_ciphertext, config_nonce, events_json, enabled)
		VALUES ('notif-1', 'Slack', 'slack', X'AABB', X'CCDD', '["needs_human"]', 1);

		-- Case 1: Active running session with non-UUID ID, valid snapshot, automation trigger_ref
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, trigger_type, trigger_ref, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, state,
			vm_instance_name, persistent, budget_usd, spent_usd, idle_timeout_sec
		) VALUES (
			'SHARED_PREFIX/UPPER!1', 'proj-1', 'node-dell', 'snap-ready-1', 'cron', 'automation:auto-1',
			'Fix checkout', 'Fix checkout bug', 'https://github.com/org/smoke.git', 'main', 'litchi/fix1',
			'claude-code', 'vm', 'running', 'litchi-vm-1', 1, 10.0, 1.5, 1800
		);

		-- Case 2: Second active session with SAME 12-char prefix & empty snapshot_id ('')
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'SHARED_PREFIX/UPPER!2', 'proj-1', 'node-dell', '',
			'Add tests', 'Add unit tests', 'https://github.com/org/smoke.git', 'main', 'litchi/fix2',
			'codex', 'vm', 'needs_human', 'litchi-vm-2'
		);

		-- Case 3: Hibernated session with ORPHANED snapshot_id pointing to deleted snapshot
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'sess-hib-orphan', 'proj-1', 'node-mock', 'snap-deleted-999',
			'Hibernated task', 'Check UI', 'https://github.com/org/smoke.git', 'main', 'litchi/hib1',
			'antigravity', 'vm', 'hibernated', 'litchi-vm-3'
		);

		-- Case 4: Destroyed session with PR URL -> env destroyed, run completed
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, title, prompt,
			cli_adapter, runtime_type, state, vm_instance_name, pr_url
		) VALUES (
			'sess-dest-pr', 'proj-1', 'node-dell', '',
			'Merged PR', 'Ship feature', 'claude-code', 'vm', 'destroyed', '', 'https://github.com/org/smoke/pull/9'
		);

		-- Case 5: Failed session with NO vm_instance_name -> env destroyed, empty slug, run failed
		INSERT INTO sessions (
			id, title, prompt, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'sess-failed-novm', 'Failed boot', 'Boot failed', 'claude-code', 'vm', 'failed', ''
		);

		-- Case 6: Completed session WITH vm_instance_name -> env hibernated, run completed
		INSERT INTO sessions (
			id, project_id, node_id, title, prompt, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'sess-done-vm', 'proj-1', 'node-dell', 'Done task', 'All done', 'claude-code', 'vm', 'completed', 'litchi-vm-6'
		);

		INSERT INTO previews (id, session_id, name, vm_port, active)
		VALUES ('prev-1', 'SHARED_PREFIX/UPPER!1', 'web', 3000, 1);

		INSERT INTO session_events (session_id, seq, type, payload_json)
		VALUES ('SHARED_PREFIX/UPPER!1', 1, 'progress', '{"phase":"working"}');

		INSERT INTO artifacts (id, session_id, name, kind, mime_type, storage_path, size_bytes)
		VALUES ('art-1', 'SHARED_PREFIX/UPPER!1', 'shot.png', 'screenshot', 'image/png', '/data/artifacts/SHARED_PREFIX/UPPER!1/art-1_shot.png', 4096);
	`
	if _, err := rawDB.Exec(seedSQL); err != nil {
		t.Fatalf("seed v0.2.0 db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v0.2.0 db: %v", err)
	}

	// 2. Open with v2 Store -> triggers backup + 004_v2_environments.sql.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("v2 Open migration failed: %v", err)
	}
	defer st.Close()

	// 3. Verify pre-migration backup exists with 0600 permissions and intact legacy `sessions`.
	bakPath := dbPath + ".v0.2.0.bak"
	bakInfo, err := os.Stat(bakPath)
	if err != nil {
		t.Fatalf("expected backup file %s: %v", bakPath, err)
	}
	if bakInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected backup mode 0600, got %o", bakInfo.Mode().Perm())
	}
	bakDB, err := sql.Open("sqlite", bakPath)
	if err != nil {
		t.Fatalf("open backup db: %v", err)
	}
	var bakSessCount int
	if err := bakDB.QueryRow(`SELECT COUNT(1) FROM sessions`).Scan(&bakSessCount); err != nil || bakSessCount != 6 {
		t.Fatalf("backup sessions count = (%d, %v), want 6", bakSessCount, err)
	}
	_ = bakDB.Close()

	// 4. Verify PRAGMA foreign_key_check reports ZERO violations!
	fkRows, err := st.DB().Query(`PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer fkRows.Close()
	if fkRows.Next() {
		var tbl, parent string
		var rowid, fkid int64
		_ = fkRows.Scan(&tbl, &rowid, &parent, &fkid)
		t.Fatalf("foreign_key_check violation: table=%s rowid=%d parent=%s fkid=%d", tbl, rowid, parent, fkid)
	}

	// 5. Verify legacy tables dropped cleanly.
	for _, legacy := range []string{"sessions", "session_events", "previews"} {
		var cnt int
		if err := st.DB().QueryRow(`SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name=?`, legacy).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("expected legacy table %q to be dropped, cnt=%d err=%v", legacy, cnt, err)
		}
	}

	ctx := context.Background()

	// 6. Verify nodes, projects, snapshots backfills.
	nMock, err := st.GetNode(ctx, "node-mock")
	if err != nil || nMock.Provider != "mock" {
		t.Fatalf("node-mock provider backfill: err=%v node=%+v", err, nMock)
	}
	proj, err := st.GetProject(ctx, "proj-1")
	if err != nil || len(proj.Repos) != 1 || proj.Repos[0].URL != "https://github.com/org/smoke.git" {
		t.Fatalf("project repos_json backfill: err=%v proj=%+v", err, proj)
	}
	snap, err := st.GetSnapshot(ctx, "snap-ready-1")
	if err != nil || snap.DriverSnapshotRef != "litchi-tpl-smoke/snap-1" {
		t.Fatalf("snapshot driver_snapshot_ref backfill: err=%v snap=%+v", err, snap)
	}

	// 7. Verify all 6 migrated environments, collision-proof RFC-1035 slugs, orphan guards, and leases.
	envs, err := st.ListEnvironments(ctx, EnvironmentFilter{IncludeDestroyed: true})
	if err != nil || len(envs) != 6 {
		t.Fatalf("expected 6 migrated environments, got err=%v len=%d", err, len(envs))
	}
	seenSlugs := make(map[string]bool)
	for _, e := range envs {
		if e.State != protocol.EnvStateDestroyed {
			if err := ValidateEnvSlug(e.Slug); err != nil {
				t.Fatalf("migrated env %q has invalid DNS slug %q: %v", e.ID, e.Slug, err)
			}
			if seenSlugs[e.Slug] {
				t.Fatalf("duplicate migrated slug %q", e.Slug)
			}
			seenSlugs[e.Slug] = true
		} else if e.Slug != "" {
			t.Fatalf("destroyed migrated env %q should have empty slug, got %q", e.ID, e.Slug)
		}
	}

	e1, err := st.GetEnvironment(ctx, "SHARED_PREFIX/UPPER!1")
	if err != nil || e1.State != protocol.EnvStateRunning || e1.SnapshotID != "snap-ready-1" ||
		e1.Lease.Mode != LeaseModeExclusive || e1.Lease.OwnerType != LeaseOwnerAutonomous || e1.Lease.OwnerID != "SHARED_PREFIX/UPPER!1" ||
		len(e1.Repos) != 1 || e1.Repos[0].Branch != "litchi/fix1" {
		t.Fatalf("unexpected migrated env 1: err=%v env=%+v", err, e1)
	}

	eHib, err := st.GetEnvironment(ctx, "sess-hib-orphan")
	if err != nil || eHib.State != protocol.EnvStateHibernated || eHib.SnapshotID != "" || eHib.Provider != "mock" {
		t.Fatalf("unexpected migrated hibernated orphan env: err=%v env=%+v", err, eHib)
	}

	eDone, err := st.GetEnvironment(ctx, "sess-done-vm")
	if err != nil || eDone.State != protocol.EnvStateHibernated {
		t.Fatalf("unexpected migrated completed-with-vm env: err=%v env=%+v", err, eDone)
	}

	eFail, err := st.GetEnvironment(ctx, "sess-failed-novm")
	if err != nil || eFail.State != protocol.EnvStateDestroyed {
		t.Fatalf("unexpected migrated failed-without-vm env: err=%v env=%+v", err, eFail)
	}

	// 8. Verify migrated previews, agent_runs, run_events, artifacts.
	prevs, err := st.ListEnvironmentPreviews(ctx, "SHARED_PREFIX/UPPER!1")
	if err != nil || len(prevs) != 1 || prevs[0].VMPort != 3000 {
		t.Fatalf("migrated previews: err=%v prevs=%+v", err, prevs)
	}

	var runCount, runEvCount, artCount int
	_ = st.DB().QueryRow(`SELECT COUNT(1) FROM agent_runs`).Scan(&runCount)
	_ = st.DB().QueryRow(`SELECT COUNT(1) FROM run_events`).Scan(&runEvCount)
	_ = st.DB().QueryRow(`SELECT COUNT(1) FROM artifacts`).Scan(&artCount)
	if runCount != 6 || runEvCount != 1 || artCount != 1 {
		t.Fatalf("unexpected L2 migrated counts: runs=%d events=%d artifacts=%d", runCount, runEvCount, artCount)
	}

	var autoID, hibRunState, destRunState, artPath string
	_ = st.DB().QueryRow(`SELECT COALESCE(automation_id, '') FROM agent_runs WHERE id = 'SHARED_PREFIX/UPPER!1'`).Scan(&autoID)
	_ = st.DB().QueryRow(`SELECT state FROM agent_runs WHERE id = 'sess-hib-orphan'`).Scan(&hibRunState)
	_ = st.DB().QueryRow(`SELECT state FROM agent_runs WHERE id = 'sess-dest-pr'`).Scan(&destRunState)
	_ = st.DB().QueryRow(`SELECT storage_path FROM artifacts WHERE id = 'art-1'`).Scan(&artPath)
	if autoID != "auto-1" || hibRunState != "ready_for_review" || destRunState != "completed" ||
		artPath != "/data/artifacts/SHARED_PREFIX/UPPER!1/art-1_shot.png" {
		t.Fatalf("unexpected L2 field backfills: autoID=%q hibState=%q destState=%q artPath=%q", autoID, hibRunState, destRunState, artPath)
	}

	// 9. Verify idempotent re-open succeeds cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("close after migration: %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open migrated DB: %v", err)
	}
	_ = st2.Close()
}
