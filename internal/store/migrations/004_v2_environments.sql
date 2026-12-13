-- Open Litchi v2 Migration: Promote first-class L1 `environments`, multi-repo
-- `projects` & `snapshots`, and segregate L2 `agent_runs` / `run_events` / `artifacts`.
-- Designed to execute safely inside a transaction with PRAGMA foreign_keys = ON.

-- 1. Extend L1 `nodes` for self-hosted + elastic cloud drivers.
ALTER TABLE nodes ADD COLUMN provider TEXT NOT NULL DEFAULT 'incus';
ALTER TABLE nodes ADD COLUMN provider_kind TEXT NOT NULL DEFAULT 'self_hosted';
ALTER TABLE nodes ADD COLUMN connection_mode TEXT NOT NULL DEFAULT 'tunnel';
ALTER TABLE nodes ADD COLUMN region TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN provider_config_ciphertext BLOB;
ALTER TABLE nodes ADD COLUMN provider_config_nonce BLOB;

UPDATE nodes
SET provider = json_extract(capabilities_json, '$.driver')
WHERE json_valid(capabilities_json)
  AND COALESCE(json_extract(capabilities_json, '$.driver'), '') != '';

-- 2. Extend L1 `projects` for multi-repo blueprints & CLI/Orca slug lookup.
ALTER TABLE projects ADD COLUMN slug TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN repos_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE projects ADD COLUMN blueprint_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN default_idle_timeout_sec INTEGER NOT NULL DEFAULT 1800;
ALTER TABLE projects ADD COLUMN updated_at DATETIME;

CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_slug
    ON projects(slug) WHERE slug != '';

UPDATE projects
SET repos_json = json_array(
    json_object(
        'name', 'workspace',
        'url', repo_url,
        'default_branch', CASE WHEN default_branch != '' THEN default_branch ELSE 'main' END,
        'path', '/workspace',
        'primary', json('true')
    )
)
WHERE repo_url != '' AND (repos_json = '' OR repos_json = '[]');

-- 3. Extend L1 `snapshots` for driver-agnostic refs, blueprint hash & multi-repo SHAs.
ALTER TABLE snapshots ADD COLUMN driver TEXT NOT NULL DEFAULT 'incus';
ALTER TABLE snapshots ADD COLUMN driver_snapshot_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN blueprint_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN repo_commits_json TEXT NOT NULL DEFAULT '{}';

UPDATE snapshots
SET driver_snapshot_ref = incus_snapshot_name
WHERE driver_snapshot_ref = '' AND incus_snapshot_name != '';

UPDATE snapshots
SET driver = COALESCE((SELECT n.provider FROM nodes n WHERE n.id = snapshots.node_id), 'incus')
WHERE driver = 'incus';

-- 4. Create L1 first-class `environments` table (zero prompt / cli_adapter / budget fields).
CREATE TABLE IF NOT EXISTS environments (
    id TEXT PRIMARY KEY,
    project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
    node_id TEXT REFERENCES nodes(id) ON DELETE SET NULL,
    snapshot_id TEXT REFERENCES snapshots(id) ON DELETE SET NULL,
    external_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '',
    slug TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL DEFAULT 'incus',
    runtime_type TEXT NOT NULL DEFAULT 'vm',
    vcpu INTEGER NOT NULL DEFAULT 2,
    memory_mb INTEGER NOT NULL DEFAULT 4096,
    disk_gb INTEGER NOT NULL DEFAULT 25,
    vm_instance_name TEXT NOT NULL DEFAULT '',
    driver_state_json TEXT NOT NULL DEFAULT '{}',
    repos_json TEXT NOT NULL DEFAULT '[]',
    blueprint_yaml TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'creating',
    error_message TEXT NOT NULL DEFAULT '',
    persistent INTEGER NOT NULL DEFAULT 0,
    idle_timeout_sec INTEGER NOT NULL DEFAULT 1800,
    public_previews INTEGER NOT NULL DEFAULT 0,
    ssh_enabled INTEGER NOT NULL DEFAULT 1,
    ssh_user TEXT NOT NULL DEFAULT 'litchi',
    ssh_port INTEGER NOT NULL DEFAULT 22,
    ssh_pubkey_fingerprint TEXT NOT NULL DEFAULT '',
    ssh_host_public_key TEXT NOT NULL DEFAULT '',
    lease_owner_type TEXT NOT NULL DEFAULT '',
    lease_owner_id TEXT NOT NULL DEFAULT '',
    lease_mode TEXT NOT NULL DEFAULT 'none',
    lease_acquired_at DATETIME,
    lease_expires_at DATETIME,
    last_activity_at DATETIME,
    started_at DATETIME,
    hibernated_at DATETIME,
    destroyed_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_environments_external_id
    ON environments(external_id) WHERE external_id != '' AND state != 'destroyed';
CREATE UNIQUE INDEX IF NOT EXISTS idx_environments_slug
    ON environments(slug) WHERE slug != '' AND state != 'destroyed';
CREATE INDEX IF NOT EXISTS idx_environments_project ON environments(project_id);
CREATE INDEX IF NOT EXISTS idx_environments_node_state ON environments(node_id, state);
CREATE INDEX IF NOT EXISTS idx_environments_state ON environments(state);

-- 5. Create L1 `environment_previews` and `environment_events`.
CREATE TABLE IF NOT EXISTS environment_previews (
    id TEXT PRIMARY KEY,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    vm_port INTEGER NOT NULL,
    protocol TEXT NOT NULL DEFAULT 'http',
    ready_url TEXT NOT NULL DEFAULT '',
    healthy INTEGER NOT NULL DEFAULT 1,
    active INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(environment_id, vm_port)
);

CREATE INDEX IF NOT EXISTS idx_env_previews_env ON environment_previews(environment_id);

CREATE TABLE IF NOT EXISTS environment_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    type TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(environment_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_env_events_env_seq ON environment_events(environment_id, seq);

-- 6. Create L2 `agent_runs`, `run_events`, and re-parented `artifacts_v2`.
CREATE TABLE IF NOT EXISTS agent_runs (
    id TEXT PRIMARY KEY,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
    automation_id TEXT REFERENCES automations(id) ON DELETE SET NULL,
    trigger_type TEXT NOT NULL DEFAULT 'ui',
    trigger_ref TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    prompt TEXT NOT NULL,
    cli_adapter TEXT NOT NULL DEFAULT 'claude-code',
    state TEXT NOT NULL DEFAULT 'queued',
    takeover_active INTEGER NOT NULL DEFAULT 0,
    pending_human_request_id TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    budget_usd REAL NOT NULL DEFAULT 0,
    spent_usd REAL NOT NULL DEFAULT 0,
    owns_environment INTEGER NOT NULL DEFAULT 1,
    started_at DATETIME,
    finished_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_runs_one_active_per_env
    ON agent_runs(environment_id)
    WHERE state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying');
CREATE INDEX IF NOT EXISTS idx_agent_runs_env ON agent_runs(environment_id);
CREATE INDEX IF NOT EXISTS idx_agent_runs_state ON agent_runs(state);
CREATE INDEX IF NOT EXISTS idx_agent_runs_pr_url ON agent_runs(pr_url) WHERE pr_url != '';
CREATE INDEX IF NOT EXISTS idx_agent_runs_trigger_ref ON agent_runs(trigger_ref) WHERE trigger_ref != '';

CREATE TABLE IF NOT EXISTS run_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    type TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(run_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_run_events_run_seq ON run_events(run_id, seq);

CREATE TABLE IF NOT EXISTS artifacts_v2 (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
    environment_id TEXT REFERENCES environments(id) ON DELETE SET NULL,
    name TEXT NOT NULL,
    kind TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    storage_path TEXT NOT NULL,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

ALTER TABLE automations ADD COLUMN environment_id TEXT REFERENCES environments(id) ON DELETE SET NULL;

-- 7. Non-destructive backfill: legacy `sessions` -> `environments` (1:1 ID preservation).
--    Uses collision-proof DNS-safe slugs ('env-' || rowid || '-' || substr(lower(hex(CAST(id AS BLOB))), 1, 8))
--    and orphan-safe FK guards for snapshot_id (which had DEFAULT '' with no FK in 002_m2_m3.sql),
--    project_id, and node_id.
INSERT INTO environments (
    id, project_id, node_id, snapshot_id, external_id, name, slug,
    provider, runtime_type, vcpu, memory_mb, disk_gb, vm_instance_name,
    driver_state_json, repos_json, blueprint_yaml, state, error_message,
    persistent, idle_timeout_sec, public_previews,
    ssh_enabled, ssh_user, ssh_port, ssh_pubkey_fingerprint, ssh_host_public_key,
    lease_owner_type, lease_owner_id, lease_mode, lease_acquired_at, lease_expires_at,
    last_activity_at, started_at, hibernated_at, destroyed_at, created_at, updated_at
)
SELECT
    s.id,
    CASE WHEN s.project_id IS NOT NULL AND s.project_id != '' AND EXISTS (SELECT 1 FROM projects p WHERE p.id = s.project_id)
         THEN s.project_id ELSE NULL END,
    CASE WHEN s.node_id IS NOT NULL AND s.node_id != '' AND EXISTS (SELECT 1 FROM nodes n WHERE n.id = s.node_id)
         THEN s.node_id ELSE NULL END,
    CASE WHEN s.snapshot_id != '' AND EXISTS (SELECT 1 FROM snapshots sn WHERE sn.id = s.snapshot_id)
         THEN s.snapshot_id ELSE NULL END,
    '',
    CASE WHEN s.title != '' THEN s.title ELSE 'env-' || s.rowid END,
    CASE
        WHEN s.state = 'destroyed' OR (s.state IN ('completed', 'failed') AND s.vm_instance_name = '')
        THEN ''
        ELSE 'env-' || s.rowid || '-' || substr(lower(hex(CAST(s.id AS BLOB))), 1, 8)
    END,
    COALESCE((SELECT n.provider FROM nodes n WHERE n.id = s.node_id), 'incus'),
    CASE WHEN s.runtime_type != '' THEN s.runtime_type ELSE 'vm' END,
    s.vcpu,
    s.memory_mb,
    s.disk_gb,
    s.vm_instance_name,
    '{}',
    CASE
        WHEN s.repo_url != '' THEN json_array(json_object(
            'name', 'workspace',
            'url', s.repo_url,
            'branch', CASE WHEN s.branch_name != '' THEN s.branch_name WHEN s.default_branch != '' THEN s.default_branch ELSE 'main' END,
            'default_branch', CASE WHEN s.default_branch != '' THEN s.default_branch ELSE 'main' END,
            'path', '/workspace',
            'primary', json('true')
        ))
        ELSE '[]'
    END,
    s.blueprint_yaml,
    CASE s.state
        WHEN 'queued' THEN 'creating'
        WHEN 'provisioning' THEN 'creating'
        WHEN 'running' THEN 'running'
        WHEN 'needs_human' THEN 'running'
        WHEN 'verifying' THEN 'running'
        WHEN 'ready_for_review' THEN 'running'
        WHEN 'hibernated' THEN 'hibernated'
        WHEN 'destroyed' THEN 'destroyed'
        WHEN 'completed' THEN CASE WHEN s.vm_instance_name != '' THEN 'hibernated' ELSE 'destroyed' END
        WHEN 'failed' THEN CASE WHEN s.vm_instance_name != '' THEN 'hibernated' ELSE 'destroyed' END
        ELSE 'error'
    END,
    '',
    s.persistent,
    s.idle_timeout_sec,
    0,
    1,
    'litchi',
    22,
    '',
    '',
    CASE WHEN s.state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying') THEN 'autonomous' ELSE '' END,
    CASE WHEN s.state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying') THEN s.id ELSE '' END,
    CASE WHEN s.state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying') THEN 'exclusive' ELSE 'none' END,
    CASE WHEN s.state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying') THEN COALESCE(s.started_at, s.created_at) ELSE NULL END,
    NULL,
    COALESCE((SELECT MAX(e.created_at) FROM session_events e WHERE e.session_id = s.id), s.started_at, s.created_at),
    s.started_at,
    s.hibernated_at,
    CASE
        WHEN s.state = 'destroyed' OR (s.state IN ('completed', 'failed') AND s.vm_instance_name = '')
        THEN COALESCE(s.finished_at, CURRENT_TIMESTAMP)
        ELSE NULL
    END,
    s.created_at,
    COALESCE(s.finished_at, s.hibernated_at, s.started_at, s.created_at)
FROM sessions s;

-- 8. Non-destructive backfill: legacy `sessions` -> L2 `agent_runs`.
INSERT INTO agent_runs (
    id, environment_id, project_id, automation_id, trigger_type, trigger_ref,
    title, prompt, cli_adapter, state, takeover_active, pending_human_request_id,
    pr_url, budget_usd, spent_usd, owns_environment, started_at, finished_at, created_at
)
SELECT
    s.id,
    s.id,
    CASE WHEN s.project_id IS NOT NULL AND s.project_id != '' AND EXISTS (SELECT 1 FROM projects p WHERE p.id = s.project_id)
         THEN s.project_id ELSE NULL END,
    CASE WHEN s.trigger_ref LIKE 'automation:%' AND EXISTS (SELECT 1 FROM automations a WHERE a.id = substr(s.trigger_ref, 12))
         THEN substr(s.trigger_ref, 12) ELSE NULL END,
    s.trigger_type,
    s.trigger_ref,
    s.title,
    s.prompt,
    s.cli_adapter,
    CASE s.state
        WHEN 'hibernated' THEN 'ready_for_review'
        WHEN 'destroyed' THEN CASE WHEN s.pr_url != '' THEN 'completed' ELSE 'cancelled' END
        WHEN 'queued' THEN 'queued'
        WHEN 'provisioning' THEN 'provisioning'
        WHEN 'running' THEN 'running'
        WHEN 'needs_human' THEN 'needs_human'
        WHEN 'verifying' THEN 'verifying'
        WHEN 'ready_for_review' THEN 'ready_for_review'
        WHEN 'completed' THEN 'completed'
        WHEN 'failed' THEN 'failed'
        ELSE 'failed'
    END,
    s.takeover_active,
    s.pending_human_request_id,
    s.pr_url,
    s.budget_usd,
    s.spent_usd,
    1,
    s.started_at,
    s.finished_at,
    s.created_at
FROM sessions s;

-- 9. Copy child tables BEFORE dropping any legacy tables.
INSERT INTO environment_previews (id, environment_id, name, vm_port, protocol, ready_url, healthy, active, created_at)
SELECT p.id, p.session_id, p.name, p.vm_port, 'http', '', 1, p.active, p.created_at
FROM previews p
WHERE EXISTS (SELECT 1 FROM environments e WHERE e.id = p.session_id);

INSERT INTO run_events (id, run_id, seq, type, payload_json, created_at)
SELECT e.id, e.session_id, e.seq, e.type, e.payload_json, e.created_at
FROM session_events e
WHERE EXISTS (SELECT 1 FROM agent_runs r WHERE r.id = e.session_id);

INSERT INTO artifacts_v2 (id, run_id, environment_id, name, kind, mime_type, storage_path, size_bytes, created_at)
SELECT a.id, a.session_id, a.session_id, a.name, a.kind, a.mime_type, a.storage_path, a.size_bytes, a.created_at
FROM artifacts a
WHERE EXISTS (SELECT 1 FROM agent_runs r WHERE r.id = a.session_id);

-- 10. Drop legacy child tables FIRST, then `sessions` (zero FK dependents remain), then promote `artifacts_v2`.
DROP TABLE IF EXISTS previews;
DROP TABLE IF EXISTS session_events;
DROP TABLE IF EXISTS artifacts;
DROP TABLE IF EXISTS sessions;

ALTER TABLE artifacts_v2 RENAME TO artifacts;

CREATE INDEX IF NOT EXISTS idx_artifacts_run ON artifacts(run_id);
CREATE INDEX IF NOT EXISTS idx_artifacts_env ON artifacts(environment_id);
