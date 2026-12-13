package e2e

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	_ "modernc.org/sqlite"
)

// TestLiveV020ToV2UpgradeE2E seeds a genuine on-disk Open Litchi v0.2.0 SQLite
// database (migrations 001..003) populated with nodes, projects, snapshots,
// sessions (including orphan snapshot refs, empty snapshot_id, and colliding
// non-UUID IDs), session_events, previews, secrets, automations, notifications,
// and an on-disk PNG artifact, then boots the v2 Hub + Autonomous Server over it
// and verifies backup integrity, foreign_key_check cleanliness, and live v2 HTTP APIs.
func TestLiveV020ToV2UpgradeE2E(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "litchi.db")
	artifactDir := filepath.Join(dataDir, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		t.Fatalf("mkdir artifactDir: %v", err)
	}

	// Write a genuine minimal 1x1 PNG file on disk referenced by legacy artifacts row.
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
	artFilePath := filepath.Join(artifactDir, "art-legacy-1_shot.png")
	if err := os.WriteFile(artFilePath, pngBytes, 0o644); err != nil {
		t.Fatalf("write legacy PNG artifact: %v", err)
	}

	// 1. Seed a genuine v0.2.0 database applying ONLY 001..003 migrations.
	rawDB, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath))
	if err != nil {
		t.Fatalf("open raw v0.2.0 db: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	migrationsDir := filepath.Join("..", "store", "migrations")
	for _, mig := range []string{"001_initial.sql", "002_m2_m3.sql", "003_node_enrollment.sql"} {
		sqlBytes, rErr := os.ReadFile(filepath.Join(migrationsDir, mig))
		if rErr != nil {
			t.Fatalf("read migration %s: %v", mig, rErr)
		}
		if _, eErr := rawDB.Exec(string(sqlBytes)); eErr != nil {
			t.Fatalf("exec migration %s: %v", mig, eErr)
		}
		if _, eErr := rawDB.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, mig); eErr != nil {
			t.Fatalf("record migration %s: %v", mig, eErr)
		}
	}

	seedSQL := `
		INSERT INTO nodes (id, name, tags_json, status, capabilities_json)
		VALUES ('node-dell', 'Dell Lab', '["homelab"]', 'online', '{"driver":"incus","cpu_cores":8}');
		INSERT INTO nodes (id, name, tags_json, status, capabilities_json)
		VALUES ('node-mock', 'Mac Local', '["dev"]', 'online', '{"driver":"mock","cpu_cores":4}');

		INSERT INTO projects (id, name, repo_url, default_branch, blueprint_yaml)
		VALUES ('proj-legacy-1', 'Legacy Smoke App', 'https://github.com/org/smoke.git', 'main', 'version: 1');

		INSERT INTO snapshots (id, project_id, node_id, incus_snapshot_name, base_commit_sha, status, size_bytes)
		VALUES ('snap-ready-1', 'proj-legacy-1', 'node-dell', 'litchi-tpl-smoke/snap-1', 'deadbeef1234', 'ready', 99999);

		INSERT INTO secrets (id, scope, project_id, key, ciphertext, nonce)
		VALUES ('sec-1', 'global', '', 'GITHUB_TOKEN', X'010203', X'040506');

		INSERT INTO automations (id, project_id, name, kind, config_json, prompt_template, persistent, enabled)
		VALUES ('auto-1', 'proj-legacy-1', 'Nightly CI', 'cron', '{"schedule":"0 3 * * *"}', 'Run nightly checks', 1, 1);

		INSERT INTO notification_channels (id, name, kind, config_ciphertext, config_nonce, events_json, enabled)
		VALUES ('notif-1', 'Ops Webhook', 'webhook', X'AABB', X'CCDD', '["needs_human"]', 1);

		-- Case 1: Active running session with colliding non-UUID prefix + valid snapshot + preview + events + artifact
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, trigger_type, trigger_ref, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, state,
			vm_instance_name, persistent, budget_usd, spent_usd, idle_timeout_sec
		) VALUES (
			'SHARED_PREFIX_UPPER_1', 'proj-legacy-1', 'node-dell', 'snap-ready-1', 'cron', 'automation:auto-1',
			'Fix checkout', 'Fix checkout bug', 'https://github.com/org/smoke.git', 'main', 'litchi/fix1',
			'claude-code', 'vm', 'running', 'litchi-vm-1', 1, 10.0, 1.5, 1800
		);

		-- Case 2: Second active session with SAME 12-char prefix & empty snapshot_id ('')
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'SHARED_PREFIX_UPPER_2', 'proj-legacy-1', 'node-dell', '',
			'Add tests', 'Add unit tests', 'https://github.com/org/smoke.git', 'main', 'litchi/fix2',
			'codex', 'vm', 'needs_human', 'litchi-vm-2'
		);

		-- Case 3: Hibernated session with ORPHANED snapshot_id pointing to deleted snapshot
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'sess-hib-orphan', 'proj-legacy-1', 'node-mock', 'snap-deleted-999',
			'Hibernated task', 'Check UI', 'https://github.com/org/smoke.git', 'main', 'litchi/hib1',
			'antigravity', 'vm', 'hibernated', 'litchi-vm-3'
		);

		-- Case 4: Destroyed session with PR URL
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, title, prompt,
			cli_adapter, runtime_type, state, vm_instance_name, pr_url
		) VALUES (
			'sess-dest-pr', 'proj-legacy-1', 'node-dell', '',
			'Merged PR', 'Ship feature', 'claude-code', 'vm', 'destroyed', '', 'https://github.com/org/smoke/pull/9'
		);

		-- Case 5: Failed session with NO vm_instance_name
		INSERT INTO sessions (
			id, title, prompt, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'sess-failed-novm', 'Failed boot', 'Boot failed', 'claude-code', 'vm', 'failed', ''
		);

		-- Case 6: Completed session WITH vm_instance_name -> env hibernated, run completed
		INSERT INTO sessions (
			id, project_id, node_id, title, prompt, cli_adapter, runtime_type, state, vm_instance_name
		) VALUES (
			'sess-done-vm', 'proj-legacy-1', 'node-dell', 'Done task', 'All done', 'claude-code', 'vm', 'completed', 'litchi-vm-6'
		);

		INSERT INTO previews (id, session_id, name, vm_port, active)
		VALUES ('prev-legacy-1', 'SHARED_PREFIX_UPPER_1', 'web', 3000, 1);

		INSERT INTO session_events (session_id, seq, type, payload_json)
		VALUES ('SHARED_PREFIX_UPPER_1', 1, 'assistant_message', '{"text":"Migrated event #1"}');
		INSERT INTO session_events (session_id, seq, type, payload_json)
		VALUES ('SHARED_PREFIX_UPPER_1', 2, 'state_change', '{"state":"running"}');
	`
	if _, err := rawDB.Exec(seedSQL); err != nil {
		t.Fatalf("seed v0.2.0 db: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO artifacts (id, session_id, name, kind, mime_type, storage_path, size_bytes)
		 VALUES ('art-legacy-1', 'SHARED_PREFIX_UPPER_1', 'shot.png', 'screenshot', 'image/png', ?, ?)`,
		artFilePath, len(pngBytes),
	); err != nil {
		t.Fatalf("seed legacy artifact row: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v0.2.0 db: %v", err)
	}

	// 2. Boot v2 Store + Hub + Autonomous Server directly against the v0.2.0 DB!
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("v2 store.Open upgrade failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 2a. Verify pre-migration backup file exists with mode 0600 and original sessions intact.
	bakPath := dbPath + ".v0.2.0.bak"
	bakInfo, err := os.Stat(bakPath)
	if err != nil {
		t.Fatalf("expected backup %s: %v", bakPath, err)
	}
	if bakInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected backup mode 0600, got %o", bakInfo.Mode().Perm())
	}
	bakDB, err := sql.Open("sqlite", bakPath)
	if err != nil {
		t.Fatalf("open backup sqlite: %v", err)
	}
	var bakSessCount int
	if err := bakDB.QueryRow(`SELECT COUNT(1) FROM sessions`).Scan(&bakSessCount); err != nil || bakSessCount != 6 {
		t.Fatalf("backup sessions count = (%d, %v), want 6", bakSessCount, err)
	}
	_ = bakDB.Close()

	// 2b. Verify PRAGMA foreign_key_check reports ZERO violations.
	fkRows, err := st.DB().Query(`PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	if fkRows.Next() {
		var tbl, parent string
		var rowid, fkid int64
		_ = fkRows.Scan(&tbl, &rowid, &parent, &fkid)
		fkRows.Close()
		t.Fatalf("PRAGMA foreign_key_check violation: table=%s rowid=%d parent=%s fkid=%d", tbl, rowid, parent, fkid)
	}
	fkRows.Close()

	// 3. Boot full v2 HTTP stack (Hub + Autonomous Server).
	authToken := "upgrade-e2e-token"
	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           dataDir,
		NodeToken:         "upgrade-node-token",
		AuthToken:         authToken,
		MasterKey:         "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PreviewDomain:     "preview.litchi.test",
		PreviewScheme:     "https",
		AutonomousEnabled: true,
		IdleSweepInterval: -1,
	})
	t.Cleanup(func() { _ = h.Close() })

	if _, err := autoserver.Attach(h, autoserver.Config{
		ArtifactDir:  artifactDir,
		CronInterval: -1,
	}); err != nil {
		t.Fatalf("autoserver.Attach on upgraded DB: %v", err)
	}

	ts := httptest.NewServer(h.Handler())
	t.Cleanup(ts.Close)
	client := &http.Client{Timeout: 10 * time.Second}

	// 4. Verify v2 HTTP endpoints serve ALL migrated data cleanly.
	// 4a. Legacy /api/v1/sessions returns 404.
	legacyResp, _ := apiDo(t, client, http.MethodGet, ts.URL+"/api/v1/sessions", authToken, nil)
	if legacyResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on legacy /api/v1/sessions, got %d", legacyResp.StatusCode)
	}

	// 4b. GET /api/v1/environments?include_destroyed=true -> 6 migrated environments with collision-proof slugs.
	envs := apiJSON[[]hub.EnvironmentResponse](t, client, http.MethodGet,
		ts.URL+"/api/v1/environments?include_destroyed=true", authToken, nil, http.StatusOK)
	if len(envs) != 6 {
		t.Fatalf("expected 6 migrated environments, got %d", len(envs))
	}
	seenSlugs := make(map[string]bool)
	for _, e := range envs {
		if e.State != protocol.EnvStateDestroyed {
			if err := store.ValidateEnvSlug(e.Slug); err != nil {
				t.Fatalf("migrated env %q has invalid slug %q: %v", e.ID, e.Slug, err)
			}
			if seenSlugs[e.Slug] {
				t.Fatalf("duplicate migrated slug %q", e.Slug)
			}
			seenSlugs[e.Slug] = true
		} else if e.Slug != "" {
			t.Fatalf("destroyed migrated env %q should have empty slug, got %q", e.ID, e.Slug)
		}
	}

	// 4c. GET /api/v1/environments/{id} serves migrated preview, lease, and orphan snapshot guard.
	env1 := apiJSON[hub.EnvironmentDetailResponse](t, client, http.MethodGet,
		ts.URL+"/api/v1/environments/"+url.PathEscape("SHARED_PREFIX_UPPER_1"), authToken, nil, http.StatusOK)
	if env1.Environment.SnapshotID != "snap-ready-1" ||
		env1.Environment.Lease.Mode != store.LeaseModeExclusive ||
		env1.Environment.Lease.OwnerType != store.LeaseOwnerAutonomous ||
		len(env1.Previews) != 1 || env1.Previews[0].VMPort != 3000 {
		t.Fatalf("unexpected migrated env 1 detail: %+v", env1)
	}

	envOrphan := apiJSON[hub.EnvironmentDetailResponse](t, client, http.MethodGet,
		ts.URL+"/api/v1/environments/sess-hib-orphan", authToken, nil, http.StatusOK)
	if envOrphan.Environment.State != protocol.EnvStateHibernated || envOrphan.Environment.SnapshotID != "" {
		t.Fatalf("unexpected migrated orphan-snapshot env: %+v", envOrphan.Environment)
	}

	// 4d. GET /api/v1/runs + /api/v1/runs/{id} + /events + /artifacts/{id} (exact PNG bytes).
	runs := apiJSON[[]autostore.AgentRun](t, client, http.MethodGet, ts.URL+"/api/v1/runs", authToken, nil, http.StatusOK)
	if len(runs) != 6 {
		t.Fatalf("expected 6 migrated runs, got %d", len(runs))
	}

	run1 := apiJSON[autoserver.RunDetailResponse](t, client, http.MethodGet,
		ts.URL+"/api/v1/runs/"+url.PathEscape("SHARED_PREFIX_UPPER_1"), authToken, nil, http.StatusOK)
	if run1.Run.Title != "Fix checkout" || run1.Run.BudgetUSD != 10.0 || run1.Run.SpentUSD != 1.5 || len(run1.Artifacts) != 1 {
		t.Fatalf("unexpected migrated run 1 detail: %+v", run1)
	}

	runEvents := apiJSON[[]autostore.RunEvent](t, client, http.MethodGet,
		ts.URL+"/api/v1/runs/"+url.PathEscape("SHARED_PREFIX_UPPER_1")+"/events", authToken, nil, http.StatusOK)
	if len(runEvents) != 2 || runEvents[0].Seq != 1 || runEvents[1].Seq != 2 {
		t.Fatalf("unexpected migrated run events: %+v", runEvents)
	}

	artResp, artBody := apiDo(t, client, http.MethodGet, ts.URL+"/api/v1/artifacts/art-legacy-1", authToken, nil)
	if artResp.StatusCode != http.StatusOK {
		t.Fatalf("GET migrated artifact status = %d, want 200; body=%s", artResp.StatusCode, string(artBody))
	}
	if !bytes.Equal(artBody, pngBytes) {
		t.Fatalf("migrated PNG artifact bytes mismatch: got %d bytes, want %d bytes", len(artBody), len(pngBytes))
	}

	// 4e. Verify migrated projects, nodes, automations, notifications, and secrets endpoints.
	projs := apiJSON[[]hub.ProjectResponse](t, client, http.MethodGet, ts.URL+"/api/v1/projects", authToken, nil, http.StatusOK)
	if len(projs) != 1 || projs[0].ID != "proj-legacy-1" || len(projs[0].Repos) != 1 {
		t.Fatalf("unexpected migrated projects: %+v", projs)
	}
	nodes := apiJSON[[]store.Node](t, client, http.MethodGet, ts.URL+"/api/v1/nodes", authToken, nil, http.StatusOK)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 migrated nodes, got %d", len(nodes))
	}
	autos := apiJSON[[]map[string]any](t, client, http.MethodGet, ts.URL+"/api/v1/automations", authToken, nil, http.StatusOK)
	if len(autos) != 1 {
		t.Fatalf("expected 1 migrated automation, got %d", len(autos))
	}
	notifs := apiJSON[[]map[string]any](t, client, http.MethodGet, ts.URL+"/api/v1/notifications", authToken, nil, http.StatusOK)
	if len(notifs) != 1 {
		t.Fatalf("expected 1 migrated notification channel, got %d", len(notifs))
	}
	secrets := apiJSON[[]map[string]any](t, client, http.MethodGet, ts.URL+"/api/v1/secrets", authToken, nil, http.StatusOK)
	if len(secrets) != 1 {
		t.Fatalf("expected 1 migrated secret, got %d", len(secrets))
	}
}
