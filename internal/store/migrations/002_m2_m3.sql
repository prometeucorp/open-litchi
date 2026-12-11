ALTER TABLE sessions ADD COLUMN snapshot_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN trigger_type TEXT NOT NULL DEFAULT 'ui';
ALTER TABLE sessions ADD COLUMN trigger_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN persistent INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN pr_url TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN budget_usd REAL NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN spent_usd REAL NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN hibernated_at DATETIME;
ALTER TABLE sessions ADD COLUMN idle_timeout_sec INTEGER NOT NULL DEFAULT 1800;

CREATE TABLE IF NOT EXISTS snapshots (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    incus_snapshot_name TEXT NOT NULL DEFAULT '',
    base_commit_sha TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'building',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    built_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_snapshots_project_node ON snapshots(project_id, node_id);

CREATE TABLE IF NOT EXISTS secrets (
    id TEXT PRIMARY KEY,
    scope TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    key TEXT NOT NULL,
    ciphertext BLOB NOT NULL,
    nonce BLOB NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(scope, project_id, key)
);

CREATE INDEX IF NOT EXISTS idx_secrets_scope_project ON secrets(scope, project_id);

CREATE TABLE IF NOT EXISTS automations (
    id TEXT PRIMARY KEY,
    project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    kind TEXT NOT NULL,
    config_json TEXT NOT NULL DEFAULT '{}',
    prompt_template TEXT NOT NULL,
    cli_adapter TEXT NOT NULL DEFAULT '',
    runtime_type TEXT NOT NULL DEFAULT '',
    persistent INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_run_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_automations_kind_enabled ON automations(kind, enabled);

CREATE TABLE IF NOT EXISTS notification_channels (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    kind TEXT NOT NULL,
    config_ciphertext BLOB NOT NULL,
    config_nonce BLOB NOT NULL,
    events_json TEXT NOT NULL DEFAULT '[]',
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
