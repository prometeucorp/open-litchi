package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

// --- M2/M3 Entities ---

type Snapshot struct {
	ID                string     `json:"id"`
	ProjectID         string     `json:"project_id"`
	NodeID            string     `json:"node_id"`
	IncusSnapshotName string     `json:"incus_snapshot_name"`
	BaseCommitSHA     string     `json:"base_commit_sha,omitempty"`
	Status            string     `json:"status"` // "building" | "ready" | "failed"
	SizeBytes         int64      `json:"size_bytes"`
	ErrorMessage      string     `json:"error_message,omitempty"`
	BuiltAt           *time.Time `json:"built_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

type Secret struct {
	ID         string    `json:"id"`
	Scope      string    `json:"scope"` // "global" | "project"
	ProjectID  string    `json:"project_id,omitempty"`
	Key        string    `json:"key"`
	Ciphertext []byte    `json:"-"`
	Nonce      []byte    `json:"-"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type Automation struct {
	ID             string          `json:"id"`
	ProjectID      string          `json:"project_id,omitempty"`
	Name           string          `json:"name"`
	Kind           string          `json:"kind"` // "cron" | "github_issue" | "github_pr_comment" | "webhook"
	Config         json.RawMessage `json:"config"`
	PromptTemplate string          `json:"prompt_template"`
	CLIAdapter     string          `json:"cli_adapter,omitempty"`
	RuntimeType    string          `json:"runtime_type,omitempty"`
	Persistent     bool            `json:"persistent"`
	Enabled        bool            `json:"enabled"`
	LastRunAt      *time.Time      `json:"last_run_at,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

type NotificationChannel struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	Kind             string    `json:"kind"` // "telegram" | "discord" | "slack" | "webhook"
	ConfigCiphertext []byte    `json:"-"`
	ConfigNonce      []byte    `json:"-"`
	Events           []string  `json:"events"`
	Enabled          bool      `json:"enabled"`
	CreatedAt        time.Time `json:"created_at"`
}

// --- Project updates ---

func (s *Store) UpdateProject(ctx context.Context, p Project) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if p.DefaultBranch == "" {
		p.DefaultBranch = "main"
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE projects
		SET name = ?, repo_url = ?, default_branch = ?, blueprint_yaml = ?
		WHERE id = ?
	`, p.Name, p.RepoURL, p.DefaultBranch, p.BlueprintYAML, p.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Session M2/M3 helpers ---

func (s *Store) UpdateSessionInstanceName(ctx context.Context, id, instanceName string) error {
	if instanceName == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET vm_instance_name = ? WHERE id = ? AND vm_instance_name = ''`, instanceName, id)
	return err
}

func (s *Store) UpdateSessionPRURL(ctx context.Context, id, prURL string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET pr_url = ? WHERE id = ?`, prURL, id)
	return err
}

func (s *Store) AddSessionSpentUSD(ctx context.Context, id string, delta float64) (float64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET spent_usd = spent_usd + ? WHERE id = ?`, delta, id); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	var spent float64
	if err := tx.QueryRowContext(ctx, `SELECT spent_usd FROM sessions WHERE id = ?`, id).Scan(&spent); err != nil {
		_ = tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return spent, nil
}

func (s *Store) FindSessionByPRURL(ctx context.Context, prURL string) (*Session, error) {
	clean := strings.TrimRight(strings.TrimSpace(prURL), "/")
	if clean == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT `+sessionSelectCols+`
		FROM sessions
		WHERE rtrim(pr_url, '/') = ?
		ORDER BY created_at DESC
		LIMIT 1
	`, clean)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sess, err
}

func (s *Store) FindReusablePersistentSession(ctx context.Context, triggerRef string) (*Session, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+sessionSelectCols+`
		FROM sessions
		WHERE persistent = 1
		  AND trigger_ref = ?
		  AND state NOT IN ('destroyed', 'completed', 'failed')
		ORDER BY created_at DESC
		LIMIT 1
	`, triggerRef)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sess, err
}

// ListIdleSessionsForHibernation returns non-persistent sessions in ready_for_review
// without active takeover whose latest activity (most recent event by seq, or
// created_at/started_at if none) exceeds idle_timeout_sec.
func (s *Store) ListIdleSessionsForHibernation(ctx context.Context, now time.Time) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+sessionSelectCols+`,
			COALESCE((SELECT e.created_at FROM session_events e WHERE e.session_id = sessions.id ORDER BY e.seq DESC LIMIT 1), sessions.created_at) AS last_activity
		FROM sessions
		WHERE persistent = 0
		  AND takeover_active = 0
		  AND state = 'ready_for_review'
		  AND idle_timeout_sec > 0
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Session
	for rows.Next() {
		var sess Session
		var projID, nodeID sql.NullString
		var stateStr string
		var takeoverInt, persistentInt int
		var startedAt, hibernatedAt, finishedAt sql.NullTime
		var lastActivityRaw any
		if err := rows.Scan(
			&sess.ID, &projID, &nodeID, &sess.SnapshotID, &sess.TriggerType, &sess.TriggerRef,
			&sess.Title, &sess.Prompt, &sess.RepoURL, &sess.DefaultBranch,
			&sess.BranchName, &sess.CLIAdapter, &sess.RuntimeType, &sess.VCPU, &sess.MemoryMB, &sess.DiskGB,
			&stateStr, &sess.VMInstanceName, &takeoverInt, &sess.PendingHumanRequestID, &sess.BlueprintYAML,
			&persistentInt, &sess.PRURL, &sess.BudgetUSD, &sess.SpentUSD, &sess.IdleTimeoutSec,
			&startedAt, &hibernatedAt, &finishedAt, &sess.CreatedAt, &lastActivityRaw,
		); err != nil {
			return nil, err
		}
		sess.ProjectID = projID.String
		sess.NodeID = nodeID.String
		sess.State = protocol.SessionState(stateStr)
		sess.TakeoverActive = takeoverInt != 0
		sess.Persistent = persistentInt != 0
		if startedAt.Valid {
			t := startedAt.Time
			sess.StartedAt = &t
		}
		if hibernatedAt.Valid {
			t := hibernatedAt.Time
			sess.HibernatedAt = &t
		}
		if finishedAt.Valid {
			t := finishedAt.Time
			sess.FinishedAt = &t
		}

		lastAct := sess.CreatedAt.UTC()
		if sess.StartedAt != nil && sess.StartedAt.UTC().After(lastAct) {
			lastAct = sess.StartedAt.UTC()
		}
		if parsed := parseSQLiteTime(lastActivityRaw, lastAct).UTC(); parsed.After(lastAct) {
			lastAct = parsed
		}
		if now.UTC().Sub(lastAct) >= time.Duration(sess.IdleTimeoutSec)*time.Second {
			out = append(out, sess)
		}
	}
	if out == nil {
		out = []Session{}
	}
	return out, rows.Err()
}

// --- Snapshots ---

func (s *Store) CreateSnapshot(ctx context.Context, snap Snapshot) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if snap.Status == "" {
		snap.Status = "building"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO snapshots (id, project_id, node_id, incus_snapshot_name, base_commit_sha, status, size_bytes, error_message, built_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, snap.ID, snap.ProjectID, snap.NodeID, snap.IncusSnapshotName, snap.BaseCommitSHA, snap.Status, snap.SizeBytes, snap.ErrorMessage, snap.BuiltAt)
	return err
}

func (s *Store) UpdateSnapshotStatus(ctx context.Context, id, status, incusName, baseSHA string, sizeBytes int64, errMsg string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var builtAt any
	if status == "ready" {
		builtAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE snapshots
		SET status = ?,
		    incus_snapshot_name = CASE WHEN ? != '' THEN ? ELSE incus_snapshot_name END,
		    base_commit_sha = CASE WHEN ? != '' THEN ? ELSE base_commit_sha END,
		    size_bytes = CASE WHEN ? > 0 THEN ? ELSE size_bytes END,
		    error_message = ?,
		    built_at = COALESCE(?, built_at)
		WHERE id = ?
	`, status, incusName, incusName, baseSHA, baseSHA, sizeBytes, sizeBytes, errMsg, builtAt, id)
	return err
}

func scanSnapshot(scanner interface{ Scan(dest ...any) error }) (*Snapshot, error) {
	var sn Snapshot
	var builtAt sql.NullTime
	if err := scanner.Scan(
		&sn.ID, &sn.ProjectID, &sn.NodeID, &sn.IncusSnapshotName,
		&sn.BaseCommitSHA, &sn.Status, &sn.SizeBytes, &sn.ErrorMessage,
		&builtAt, &sn.CreatedAt,
	); err != nil {
		return nil, err
	}
	if builtAt.Valid {
		t := builtAt.Time
		sn.BuiltAt = &t
	}
	return &sn, nil
}

const snapshotSelectCols = `id, project_id, node_id, incus_snapshot_name, base_commit_sha, status, size_bytes, error_message, built_at, created_at`

func (s *Store) GetSnapshot(ctx context.Context, id string) (*Snapshot, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+snapshotSelectCols+` FROM snapshots WHERE id = ?`, id)
	sn, err := scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sn, err
}

func (s *Store) ListSnapshotsByProject(ctx context.Context, projectID string) ([]Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+snapshotSelectCols+` FROM snapshots WHERE project_id = ? ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sn)
	}
	if out == nil {
		out = []Snapshot{}
	}
	return out, rows.Err()
}

func (s *Store) ListReadySnapshotsByProject(ctx context.Context, projectID string) ([]Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+snapshotSelectCols+`
		FROM snapshots
		WHERE project_id = ? AND status = 'ready' AND incus_snapshot_name != ''
		ORDER BY COALESCE(built_at, created_at) DESC
	`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sn)
	}
	if out == nil {
		out = []Snapshot{}
	}
	return out, rows.Err()
}

func (s *Store) FindReadySnapshot(ctx context.Context, projectID, nodeID string) (*Snapshot, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+snapshotSelectCols+`
		FROM snapshots
		WHERE project_id = ? AND node_id = ? AND status = 'ready' AND incus_snapshot_name != ''
		ORDER BY COALESCE(built_at, created_at) DESC
		LIMIT 1
	`, projectID, nodeID)
	sn, err := scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sn, err
}

func (s *Store) DeleteSnapshot(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id)
	return err
}

// --- Secrets ---

func (s *Store) UpsertSecret(ctx context.Context, sec Secret) (*Secret, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO secrets (id, scope, project_id, key, ciphertext, nonce, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope, project_id, key) DO UPDATE SET
			ciphertext = excluded.ciphertext,
			nonce = excluded.nonce,
			updated_at = excluded.updated_at
	`, sec.ID, sec.Scope, sec.ProjectID, sec.Key, sec.Ciphertext, sec.Nonce, now)
	if err != nil {
		return nil, err
	}

	var stored Secret
	err = s.db.QueryRowContext(ctx, `
		SELECT id, scope, project_id, key, ciphertext, nonce, updated_at
		FROM secrets
		WHERE scope = ? AND project_id = ? AND key = ?
	`, sec.Scope, sec.ProjectID, sec.Key).Scan(
		&stored.ID, &stored.Scope, &stored.ProjectID, &stored.Key,
		&stored.Ciphertext, &stored.Nonce, &stored.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &stored, nil
}

func (s *Store) ListSecrets(ctx context.Context) ([]Secret, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, scope, project_id, key, ciphertext, nonce, updated_at
		FROM secrets
		ORDER BY scope ASC, project_id ASC, key ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Secret
	for rows.Next() {
		var sec Secret
		if err := rows.Scan(&sec.ID, &sec.Scope, &sec.ProjectID, &sec.Key, &sec.Ciphertext, &sec.Nonce, &sec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, sec)
	}
	if out == nil {
		out = []Secret{}
	}
	return out, rows.Err()
}

// ListSecretsForSession returns all global secrets followed by project-scoped
// secrets for projectID so project values cleanly override global ones.
func (s *Store) ListSecretsForSession(ctx context.Context, projectID string) ([]Secret, error) {
	var rows *sql.Rows
	var err error
	if projectID == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, scope, project_id, key, ciphertext, nonce, updated_at
			FROM secrets
			WHERE scope = 'global'
			ORDER BY key ASC
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, scope, project_id, key, ciphertext, nonce, updated_at
			FROM secrets
			WHERE scope = 'global' OR (scope = 'project' AND project_id = ?)
			ORDER BY CASE WHEN scope = 'global' THEN 0 ELSE 1 END ASC, key ASC
		`, projectID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Secret
	for rows.Next() {
		var sec Secret
		if err := rows.Scan(&sec.ID, &sec.Scope, &sec.ProjectID, &sec.Key, &sec.Ciphertext, &sec.Nonce, &sec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, sec)
	}
	if out == nil {
		out = []Secret{}
	}
	return out, rows.Err()
}

func (s *Store) DeleteSecret(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Automations ---

func (s *Store) CreateAutomation(ctx context.Context, a Automation) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var projID sql.NullString
	if a.ProjectID != "" {
		projID = sql.NullString{String: a.ProjectID, Valid: true}
	}
	cfg := a.Config
	if len(cfg) == 0 {
		cfg = json.RawMessage("{}")
	}
	persInt := 0
	if a.Persistent {
		persInt = 1
	}
	enInt := 0
	if a.Enabled {
		enInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO automations (id, project_id, name, kind, config_json, prompt_template, cli_adapter, runtime_type, persistent, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, a.ID, projID, a.Name, a.Kind, string(cfg), a.PromptTemplate, a.CLIAdapter, a.RuntimeType, persInt, enInt)
	return err
}

func scanAutomation(scanner interface{ Scan(dest ...any) error }) (*Automation, error) {
	var a Automation
	var projID sql.NullString
	var cfgStr string
	var persInt, enInt int
	var lastRun sql.NullTime
	if err := scanner.Scan(
		&a.ID, &projID, &a.Name, &a.Kind, &cfgStr, &a.PromptTemplate,
		&a.CLIAdapter, &a.RuntimeType, &persInt, &enInt, &lastRun, &a.CreatedAt,
	); err != nil {
		return nil, err
	}
	a.ProjectID = projID.String
	a.Config = json.RawMessage(cfgStr)
	a.Persistent = persInt != 0
	a.Enabled = enInt != 0
	if lastRun.Valid {
		t := lastRun.Time
		a.LastRunAt = &t
	}
	return &a, nil
}

const automationSelectCols = `id, project_id, name, kind, config_json, prompt_template, cli_adapter, runtime_type, persistent, enabled, last_run_at, created_at`

func (s *Store) GetAutomation(ctx context.Context, id string) (*Automation, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+automationSelectCols+` FROM automations WHERE id = ?`, id)
	a, err := scanAutomation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func (s *Store) ListAutomations(ctx context.Context) ([]Automation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+automationSelectCols+` FROM automations ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Automation
	for rows.Next() {
		a, err := scanAutomation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	if out == nil {
		out = []Automation{}
	}
	return out, rows.Err()
}

func (s *Store) UpdateAutomation(ctx context.Context, a Automation) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var projID sql.NullString
	if a.ProjectID != "" {
		projID = sql.NullString{String: a.ProjectID, Valid: true}
	}
	cfg := a.Config
	if len(cfg) == 0 {
		cfg = json.RawMessage("{}")
	}
	persInt := 0
	if a.Persistent {
		persInt = 1
	}
	enInt := 0
	if a.Enabled {
		enInt = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE automations
		SET project_id = ?, name = ?, kind = ?, config_json = ?, prompt_template = ?,
		    cli_adapter = ?, runtime_type = ?, persistent = ?, enabled = ?
		WHERE id = ?
	`, projID, a.Name, a.Kind, string(cfg), a.PromptTemplate, a.CLIAdapter, a.RuntimeType, persInt, enInt, a.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateAutomationLastRun(ctx context.Context, id string, runAt time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE automations SET last_run_at = ? WHERE id = ?`, runAt.UTC(), id)
	return err
}

func (s *Store) DeleteAutomation(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM automations WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Notification Channels ---

func (s *Store) CreateNotificationChannel(ctx context.Context, ch NotificationChannel) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	events := ch.Events
	if events == nil {
		events = []string{}
	}
	evJSON, _ := json.Marshal(events)
	enInt := 0
	if ch.Enabled {
		enInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO notification_channels (id, name, kind, config_ciphertext, config_nonce, events_json, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, ch.ID, ch.Name, ch.Kind, ch.ConfigCiphertext, ch.ConfigNonce, string(evJSON), enInt)
	return err
}

func scanNotificationChannel(scanner interface{ Scan(dest ...any) error }) (*NotificationChannel, error) {
	var ch NotificationChannel
	var evStr string
	var enInt int
	if err := scanner.Scan(
		&ch.ID, &ch.Name, &ch.Kind, &ch.ConfigCiphertext, &ch.ConfigNonce, &evStr, &enInt, &ch.CreatedAt,
	); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(evStr), &ch.Events)
	if ch.Events == nil {
		ch.Events = []string{}
	}
	ch.Enabled = enInt != 0
	return &ch, nil
}

const notifSelectCols = `id, name, kind, config_ciphertext, config_nonce, events_json, enabled, created_at`

func (s *Store) GetNotificationChannel(ctx context.Context, id string) (*NotificationChannel, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+notifSelectCols+` FROM notification_channels WHERE id = ?`, id)
	ch, err := scanNotificationChannel(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return ch, err
}

func (s *Store) ListNotificationChannels(ctx context.Context) ([]NotificationChannel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+notifSelectCols+` FROM notification_channels ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []NotificationChannel
	for rows.Next() {
		ch, err := scanNotificationChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	if out == nil {
		out = []NotificationChannel{}
	}
	return out, rows.Err()
}

func (s *Store) DeleteNotificationChannel(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM notification_channels WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func parseSQLiteTime(raw any, fallback time.Time) time.Time {
	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return fallback
		}
		return v
	case string:
		s := strings.TrimSpace(v)
		if idx := strings.Index(s, " m=+"); idx >= 0 {
			s = strings.TrimSpace(s[:idx])
		} else if idx := strings.Index(s, " m=-"); idx >= 0 {
			s = strings.TrimSpace(s[:idx])
		}
		if s == "" {
			return fallback
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05.999999999 -0700 MST",
			"2006-01-02 15:04:05 -0700 MST",
			"2006-01-02 15:04:05.999999999 -0700",
			"2006-01-02 15:04:05 -0700",
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05-07:00",
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t
			}
		}
	case []byte:
		return parseSQLiteTime(string(v), fallback)
	}
	return fallback
}
