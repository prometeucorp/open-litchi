package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var ErrNotFound = errors.New("not found")

type Store struct {
	db          *sql.DB
	artifactDir string
	writeMu     sync.Mutex
}

type Node struct {
	ID              string                    `json:"id"`
	Name            string                    `json:"name"`
	Tags            []string                  `json:"tags"`
	Status          string                    `json:"status"`
	Capabilities    protocol.NodeCapabilities `json:"capabilities"`
	LastHeartbeatAt *time.Time                `json:"last_heartbeat_at,omitempty"`
	CreatedAt       time.Time                 `json:"created_at"`
}

type Project struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	RepoURL       string    `json:"repo_url"`
	DefaultBranch string    `json:"default_branch"`
	BlueprintYAML string    `json:"blueprint_yaml"`
	CreatedAt     time.Time `json:"created_at"`
}

type Session struct {
	ID                    string                `json:"id"`
	ProjectID             string                `json:"project_id,omitempty"`
	NodeID                string                `json:"node_id,omitempty"`
	SnapshotID            string                `json:"snapshot_id,omitempty"`
	TriggerType           string                `json:"trigger_type"`
	TriggerRef            string                `json:"trigger_ref,omitempty"`
	Title                 string                `json:"title"`
	Prompt                string                `json:"prompt"`
	RepoURL               string                `json:"repo_url"`
	DefaultBranch         string                `json:"default_branch"`
	BranchName            string                `json:"branch_name"`
	CLIAdapter            string                `json:"cli_adapter"`
	RuntimeType           string                `json:"runtime_type"`
	VCPU                  int                   `json:"vcpu"`
	MemoryMB              int                   `json:"memory_mb"`
	DiskGB                int                   `json:"disk_gb"`
	State                 protocol.SessionState `json:"state"`
	VMInstanceName        string                `json:"vm_instance_name"`
	TakeoverActive        bool                  `json:"takeover_active"`
	PendingHumanRequestID string                `json:"pending_human_request_id,omitempty"`
	BlueprintYAML         string                `json:"blueprint_yaml,omitempty"`
	Persistent            bool                  `json:"persistent"`
	PRURL                 string                `json:"pr_url,omitempty"`
	BudgetUSD             float64               `json:"budget_usd"`
	SpentUSD              float64               `json:"spent_usd"`
	IdleTimeoutSec        int                   `json:"idle_timeout_sec"`
	StartedAt             *time.Time            `json:"started_at,omitempty"`
	HibernatedAt          *time.Time            `json:"hibernated_at,omitempty"`
	FinishedAt            *time.Time            `json:"finished_at,omitempty"`
	CreatedAt             time.Time             `json:"created_at"`
}

type SessionEvent struct {
	ID        int64              `json:"id"`
	SessionID string             `json:"session_id"`
	Seq       int64              `json:"seq"`
	Type      protocol.EventType `json:"type"`
	Payload   json.RawMessage    `json:"payload"`
	CreatedAt time.Time          `json:"created_at"`
}

type Artifact struct {
	ID          string    `json:"id"`
	SessionID   string    `json:"session_id"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	MimeType    string    `json:"mime_type"`
	StoragePath string    `json:"-"`
	URL         string    `json:"url"`
	SizeBytes   int64     `json:"size_bytes"`
	CreatedAt   time.Time `json:"created_at"`
}

type Preview struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	Name      string    `json:"name"`
	VMPort    int       `json:"vm_port"`
	Path      string    `json:"path"`
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
}

func Open(dbPath, artifactDir string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	if artifactDir != "" {
		if err := os.MkdirAll(artifactDir, 0o755); err != nil {
			return nil, fmt.Errorf("create artifact dir: %w", err)
		}
	}

	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)", dbPath)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single connection keeps SQLite writes deterministic without SQLITE_BUSY races.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &Store{db: db, artifactDir: artifactDir}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) ArtifactDir() string {
	return s.artifactDir
}

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP);`); err != nil {
		return err
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var exists int
		if err := s.db.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, name).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		raw, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(raw)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s failed: %w", name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, name); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// --- Nodes ---

func (s *Store) UpsertNode(ctx context.Context, n Node) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tagsB, _ := json.Marshal(n.Tags)
	capB, _ := json.Marshal(n.Capabilities)
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO nodes (id, name, tags_json, status, capabilities_json, last_heartbeat_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			tags_json = excluded.tags_json,
			status = excluded.status,
			capabilities_json = excluded.capabilities_json,
			last_heartbeat_at = excluded.last_heartbeat_at
	`, n.ID, n.Name, string(tagsB), n.Status, string(capB), now)
	return err
}

func (s *Store) UpdateNodeHeartbeat(ctx context.Context, nodeID string, caps protocol.NodeCapabilities) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	capB, _ := json.Marshal(caps)
	_, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET status = 'online', capabilities_json = ?, last_heartbeat_at = ?
		WHERE id = ?
	`, string(capB), time.Now().UTC(), nodeID)
	return err
}

func (s *Store) MarkNodeOffline(ctx context.Context, nodeID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET status = 'offline' WHERE id = ?`, nodeID)
	return err
}

func (s *Store) MarkAllNodesOffline(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET status = 'offline'`)
	return err
}

func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, tags_json, status, capabilities_json, last_heartbeat_at, created_at FROM nodes ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Node
	for rows.Next() {
		var n Node
		var tagsStr, capsStr string
		var hb sql.NullTime
		if err := rows.Scan(&n.ID, &n.Name, &tagsStr, &n.Status, &capsStr, &hb, &n.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tagsStr), &n.Tags)
		if n.Tags == nil {
			n.Tags = []string{}
		}
		_ = json.Unmarshal([]byte(capsStr), &n.Capabilities)
		if hb.Valid {
			t := hb.Time
			n.LastHeartbeatAt = &t
		}
		out = append(out, n)
	}
	if out == nil {
		out = []Node{}
	}
	return out, rows.Err()
}

// --- Projects ---

func (s *Store) CreateProject(ctx context.Context, p Project) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if p.DefaultBranch == "" {
		p.DefaultBranch = "main"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO projects (id, name, repo_url, default_branch, blueprint_yaml)
		VALUES (?, ?, ?, ?, ?)
	`, p.ID, p.Name, p.RepoURL, p.DefaultBranch, p.BlueprintYAML)
	return err
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, repo_url, default_branch, blueprint_yaml, created_at FROM projects ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.RepoURL, &p.DefaultBranch, &p.BlueprintYAML, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if out == nil {
		out = []Project{}
	}
	return out, rows.Err()
}

func (s *Store) GetProject(ctx context.Context, id string) (*Project, error) {
	var p Project
	err := s.db.QueryRowContext(ctx, `SELECT id, name, repo_url, default_branch, blueprint_yaml, created_at FROM projects WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.RepoURL, &p.DefaultBranch, &p.BlueprintYAML, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// --- Sessions ---

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var projID, nodeID sql.NullString
	if sess.ProjectID != "" {
		projID = sql.NullString{String: sess.ProjectID, Valid: true}
	}
	if sess.NodeID != "" {
		nodeID = sql.NullString{String: sess.NodeID, Valid: true}
	}
	triggerType := sess.TriggerType
	if triggerType == "" {
		triggerType = "ui"
	}
	idleTimeout := sess.IdleTimeoutSec
	if idleTimeout <= 0 {
		idleTimeout = 1800
	}
	persistentInt := 0
	if sess.Persistent {
		persistentInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (
			id, project_id, node_id, snapshot_id, trigger_type, trigger_ref, title, prompt,
			repo_url, default_branch, branch_name, cli_adapter, runtime_type, vcpu, memory_mb,
			disk_gb, state, vm_instance_name, blueprint_yaml, persistent, pr_url, budget_usd,
			spent_usd, idle_timeout_sec
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, sess.ID, projID, nodeID, sess.SnapshotID, triggerType, sess.TriggerRef, sess.Title, sess.Prompt,
		sess.RepoURL, sess.DefaultBranch, sess.BranchName, sess.CLIAdapter, sess.RuntimeType, sess.VCPU,
		sess.MemoryMB, sess.DiskGB, string(sess.State), sess.VMInstanceName, sess.BlueprintYAML,
		persistentInt, sess.PRURL, sess.BudgetUSD, sess.SpentUSD, idleTimeout)
	return err
}

func scanSession(scanner interface {
	Scan(dest ...any) error
}) (*Session, error) {
	var sess Session
	var projID, nodeID sql.NullString
	var stateStr string
	var takeoverInt, persistentInt int
	var startedAt, hibernatedAt, finishedAt sql.NullTime
	err := scanner.Scan(
		&sess.ID, &projID, &nodeID, &sess.SnapshotID, &sess.TriggerType, &sess.TriggerRef,
		&sess.Title, &sess.Prompt, &sess.RepoURL, &sess.DefaultBranch,
		&sess.BranchName, &sess.CLIAdapter, &sess.RuntimeType, &sess.VCPU, &sess.MemoryMB, &sess.DiskGB,
		&stateStr, &sess.VMInstanceName, &takeoverInt, &sess.PendingHumanRequestID, &sess.BlueprintYAML,
		&persistentInt, &sess.PRURL, &sess.BudgetUSD, &sess.SpentUSD, &sess.IdleTimeoutSec,
		&startedAt, &hibernatedAt, &finishedAt, &sess.CreatedAt,
	)
	if err != nil {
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
	return &sess, nil
}

const sessionSelectCols = `
	id, project_id, node_id, snapshot_id, trigger_type, trigger_ref, title, prompt,
	repo_url, default_branch, branch_name, cli_adapter, runtime_type, vcpu, memory_mb,
	disk_gb, state, vm_instance_name, takeover_active, pending_human_request_id, blueprint_yaml,
	persistent, pr_url, budget_usd, spent_usd, idle_timeout_sec, started_at, hibernated_at,
	finished_at, created_at
`

func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sessionSelectCols+` FROM sessions WHERE id = ?`, id)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sess, err
}

func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionSelectCols+` FROM sessions ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sess)
	}
	if out == nil {
		out = []Session{}
	}
	return out, rows.Err()
}

func (s *Store) UpdateSessionState(ctx context.Context, id string, state protocol.SessionState, pendingHumanID string, instanceName string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	query := `UPDATE sessions SET state = ?, pending_human_request_id = ?`
	args := []any{string(state), pendingHumanID}

	if instanceName != "" {
		query += `, vm_instance_name = ?`
		args = append(args, instanceName)
	}
	switch state {
	case protocol.StateRunning, protocol.StateReadyForReview, protocol.StateNeedsHuman, protocol.StateVerifying:
		query += `, started_at = COALESCE(started_at, ?), hibernated_at = NULL, finished_at = NULL`
		args = append(args, now)
	case protocol.StateHibernated:
		query += `, hibernated_at = ?`
		args = append(args, now)
	case protocol.StateCompleted, protocol.StateFailed, protocol.StateDestroyed:
		query += `, finished_at = ?`
		args = append(args, now)
	}
	query += ` WHERE id = ?`
	args = append(args, id)

	_, err := s.db.ExecContext(ctx, query, args...)
	return err
}

func (s *Store) UpdateSessionTakeover(ctx context.Context, id string, active bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	val := 0
	if active {
		val = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET takeover_active = ? WHERE id = ?`, val, id)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// --- Session Events ---

func (s *Store) AppendEvent(ctx context.Context, sessionID string, evType protocol.EventType, payload json.RawMessage) (*SessionEvent, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM session_events WHERE session_id = ?`, sessionID).Scan(&maxSeq); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	nextSeq := maxSeq + 1
	now := time.Now().UTC()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO session_events (session_id, seq, type, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, sessionID, nextSeq, string(evType), string(payload), now)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &SessionEvent{
		ID:        id,
		SessionID: sessionID,
		Seq:       nextSeq,
		Type:      evType,
		Payload:   payload,
		CreatedAt: now,
	}, nil
}

func (s *Store) ListEvents(ctx context.Context, sessionID string, afterSeq int64) ([]SessionEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, seq, type, payload_json, created_at
		FROM session_events
		WHERE session_id = ? AND seq > ?
		ORDER BY seq ASC
	`, sessionID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SessionEvent
	for rows.Next() {
		var ev SessionEvent
		var typeStr, payloadStr string
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.Seq, &typeStr, &payloadStr, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Type = protocol.EventType(typeStr)
		ev.Payload = json.RawMessage(payloadStr)
		out = append(out, ev)
	}
	if out == nil {
		out = []SessionEvent{}
	}
	return out, rows.Err()
}

// --- Artifacts ---

func (s *Store) SaveArtifact(ctx context.Context, art Artifact, data []byte) (*Artifact, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.artifactDir == "" {
		return nil, errors.New("artifact directory not configured")
	}
	sessDir := filepath.Join(s.artifactDir, art.SessionID)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		return nil, err
	}
	safeName := filepath.Base(art.Name)
	if safeName == "." || safeName == "/" || safeName == "" {
		safeName = art.ID
	}
	destPath := filepath.Join(sessDir, fmt.Sprintf("%s_%s", art.ID, safeName))
	if err := os.WriteFile(destPath, data, 0o644); err != nil {
		return nil, err
	}

	art.StoragePath = destPath
	art.SizeBytes = int64(len(data))
	art.URL = "/api/v1/artifacts/" + art.ID
	art.CreatedAt = time.Now().UTC()

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO artifacts (id, session_id, name, kind, mime_type, storage_path, size_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, art.ID, art.SessionID, art.Name, art.Kind, art.MimeType, art.StoragePath, art.SizeBytes, art.CreatedAt)
	if err != nil {
		_ = os.Remove(destPath)
		return nil, err
	}
	return &art, nil
}

func (s *Store) GetArtifact(ctx context.Context, id string) (*Artifact, error) {
	var a Artifact
	err := s.db.QueryRowContext(ctx, `
		SELECT id, session_id, name, kind, mime_type, storage_path, size_bytes, created_at
		FROM artifacts WHERE id = ?
	`, id).Scan(&a.ID, &a.SessionID, &a.Name, &a.Kind, &a.MimeType, &a.StoragePath, &a.SizeBytes, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.URL = "/api/v1/artifacts/" + a.ID
	return &a, nil
}

func (s *Store) ListArtifacts(ctx context.Context, sessionID string) ([]Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, name, kind, mime_type, storage_path, size_bytes, created_at
		FROM artifacts WHERE session_id = ? ORDER BY created_at ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Artifact
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.SessionID, &a.Name, &a.Kind, &a.MimeType, &a.StoragePath, &a.SizeBytes, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.URL = "/api/v1/artifacts/" + a.ID
		out = append(out, a)
	}
	if out == nil {
		out = []Artifact{}
	}
	return out, rows.Err()
}

// --- Previews ---

func (s *Store) UpsertPreview(ctx context.Context, p Preview) (*Preview, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	p.Path = fmt.Sprintf("/preview/%s/%d/", p.SessionID, p.VMPort)
	p.Active = true
	p.CreatedAt = time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO previews (id, session_id, name, vm_port, active, created_at)
		VALUES (?, ?, ?, ?, 1, ?)
		ON CONFLICT(session_id, vm_port) DO UPDATE SET
			name = excluded.name,
			active = 1
	`, p.ID, p.SessionID, p.Name, p.VMPort, p.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) ListPreviews(ctx context.Context, sessionID string) ([]Preview, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, name, vm_port, active, created_at
		FROM previews WHERE session_id = ? ORDER BY vm_port ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Preview
	for rows.Next() {
		var p Preview
		var active int
		if err := rows.Scan(&p.ID, &p.SessionID, &p.Name, &p.VMPort, &active, &p.CreatedAt); err != nil {
			return nil, err
		}
		p.Active = active != 0
		p.Path = fmt.Sprintf("/preview/%s/%d/", p.SessionID, p.VMPort)
		out = append(out, p)
	}
	if out == nil {
		out = []Preview{}
	}
	return out, rows.Err()
}
