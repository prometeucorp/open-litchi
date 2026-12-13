package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

var (
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("conflict")
	ErrEnvironmentLeased   = errors.New("environment is leased")
	ErrSlugInvalid         = errors.New("invalid slug")
	ErrDuplicateSlug       = errors.New("slug already in use")
	ErrDuplicateExternalID = errors.New("external_id already in use")
)

// Store is the Layer 1 SQLite repository managing the single database
// connection, transactional migrations, write serialization, and all core
// Environment Hub entities (Nodes, Enrollments, Projects, Snapshots, Secrets,
// Environments, Previews, EnvironmentEvents).
type Store struct {
	db      *sql.DB
	dbPath  string
	writeMu sync.Mutex
}

// Node represents a self-hosted (Incus/Mock) or cloud (Fly/Sprites) compute node.
type Node struct {
	ID                       string                    `json:"id"`
	Name                     string                    `json:"name"`
	Tags                     []string                  `json:"tags"`
	Status                   string                    `json:"status"`
	Provider                 string                    `json:"provider"`                    // "incus" | "mock" | "fly" | "sprites"
	ProviderKind             string                    `json:"provider_kind"`               // "self_hosted" | "cloud"
	ConnectionMode           string                    `json:"connection_mode"`             // "tunnel" | "direct"
	Region                   string                    `json:"region,omitempty"`
	ProviderConfigCiphertext []byte                    `json:"-"`
	ProviderConfigNonce      []byte                    `json:"-"`
	Capabilities             protocol.NodeCapabilities `json:"capabilities"`
	LastHeartbeatAt          *time.Time                `json:"last_heartbeat_at,omitempty"`
	CreatedAt                time.Time                 `json:"created_at"`
}

// ProjectRepo describes a repository configured on a multi-repo (or single-repo) Project.
type ProjectRepo struct {
	Name            string   `json:"name"`
	URL             string   `json:"url"`
	DefaultBranch   string   `json:"default_branch"`
	Ref             string   `json:"ref,omitempty"`
	Path            string   `json:"path,omitempty"`
	Primary         bool     `json:"primary,omitempty"`
	Depth           int      `json:"depth,omitempty"`
	ProtectBranches []string `json:"protect_branches,omitempty"`
}

// Project holds a single- or multi-repo workspace blueprint and Golden Snapshot target.
type Project struct {
	ID                    string        `json:"id"`
	Name                  string        `json:"name"`
	Slug                  string        `json:"slug,omitempty"`
	RepoURL               string        `json:"repo_url,omitempty"`
	DefaultBranch         string        `json:"default_branch,omitempty"`
	Repos                 []ProjectRepo `json:"repos"`
	BlueprintYAML         string        `json:"blueprint_yaml"`
	BlueprintHash         string        `json:"blueprint_hash,omitempty"`
	DefaultIdleTimeoutSec int           `json:"default_idle_timeout_sec"`
	CreatedAt             time.Time     `json:"created_at"`
	UpdatedAt             *time.Time    `json:"updated_at,omitempty"`
}

// EffectiveRepos returns the project's canonical repo list, synthesizing a
// single-repo entry from legacy RepoURL/DefaultBranch if Repos is empty.
func (p Project) EffectiveRepos() []ProjectRepo {
	if len(p.Repos) > 0 {
		out := make([]ProjectRepo, len(p.Repos))
		copy(out, p.Repos)
		return out
	}
	if strings.TrimSpace(p.RepoURL) == "" {
		return []ProjectRepo{}
	}
	branch := strings.TrimSpace(p.DefaultBranch)
	if branch == "" {
		branch = "main"
	}
	return []ProjectRepo{
		{
			Name:          "workspace",
			URL:           strings.TrimSpace(p.RepoURL),
			DefaultBranch: branch,
			Path:          "/workspace",
			Primary:       true,
		},
	}
}

// Open initializes the SQLite database at dbPath, enables foreign keys and WAL
// mode, backs up pre-v2 databases to <dbPath>.v0.2.0.bak before running
// 004_v2_environments.sql, and applies all embedded migrations transactionally.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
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

	s := &Store{db: db, dbPath: dbPath}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for Layer 2 repositories (internal/autonomous/store)
// sharing the same SQLite database file.
func (s *Store) DB() *sql.DB {
	return s.db
}

// WithWriteLock executes fn under the store's write mutex so L1 and L2 writes
// serialize cleanly across the single SQLite connection.
func (s *Store) WithWriteLock(fn func() error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return fn()
}

// WithWriteTx runs fn inside a serialized SQLite transaction, rolling back on
// any error and committing on nil error.
func (s *Store) WithWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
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

	// Record whether this is an upgrade of an existing pre-v2 database so we create
	// a safe <dbPath>.v0.2.0.bak snapshot right before applying 004_v2_environments.sql.
	hadInitialBeforeRun := s.isMigrationApplied("001_initial.sql")

	for _, name := range names {
		if s.isMigrationApplied(name) {
			continue
		}
		if name == "004_v2_environments.sql" && hadInitialBeforeRun && s.dbPath != "" && s.dbPath != ":memory:" {
			if err := s.backupBeforeV2Migration(); err != nil {
				return fmt.Errorf("pre-v2 backup failed: %w", err)
			}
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

func (s *Store) isMigrationApplied(version string) bool {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

func (s *Store) backupBeforeV2Migration() error {
	// Flush WAL pages into the main DB file before copying so the backup is self-contained.
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)

	backupPath := s.dbPath + ".v0.2.0.bak"
	src, err := os.Open(s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(filepath.Dir(backupPath), ".litchi-bak-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, backupPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(backupPath, 0o600)
	return nil
}

// ValidateEnvSlug enforces RFC 1035 DNS-label safety (lowercase ASCII letters,
// digits, interior hyphens, max 57 chars) so "<slug>-<65535>" is always <= 63 chars.
func ValidateEnvSlug(slug string) error {
	if len(slug) == 0 || len(slug) > 57 {
		return fmt.Errorf("%w: slug must be 1..57 characters", ErrSlugInvalid)
	}
	if slug[0] == '-' || slug[len(slug)-1] == '-' {
		return fmt.Errorf("%w: slug must not start or end with '-'", ErrSlugInvalid)
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return fmt.Errorf("%w: slug must contain only [a-z0-9-]", ErrSlugInvalid)
		}
	}
	return nil
}

// SanitizeSlug derives a DNS-safe lowercase slug bounded by maxLen (capped at 57).
func SanitizeSlug(raw string, maxLen int) string {
	if maxLen <= 0 || maxLen > 57 {
		maxLen = 57
	}
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > maxLen {
		out = strings.TrimRight(out[:maxLen], "-")
	}
	return out
}

// --- Nodes ---

const nodeSelectCols = `
	id, name, tags_json, status, provider, provider_kind, connection_mode, region,
	provider_config_ciphertext, provider_config_nonce, capabilities_json,
	last_heartbeat_at, created_at
`

func scanNode(scanner interface{ Scan(dest ...any) error }) (*Node, error) {
	var n Node
	var tagsStr, capsStr string
	var hb sql.NullTime
	if err := scanner.Scan(
		&n.ID, &n.Name, &tagsStr, &n.Status, &n.Provider, &n.ProviderKind,
		&n.ConnectionMode, &n.Region, &n.ProviderConfigCiphertext, &n.ProviderConfigNonce,
		&capsStr, &hb, &n.CreatedAt,
	); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(tagsStr), &n.Tags)
	if n.Tags == nil {
		n.Tags = []string{}
	}
	_ = json.Unmarshal([]byte(capsStr), &n.Capabilities)
	if n.Provider == "" {
		if n.Capabilities.Provider != "" {
			n.Provider = n.Capabilities.Provider
		} else if n.Capabilities.Driver != "" {
			n.Provider = n.Capabilities.Driver
		} else {
			n.Provider = "incus"
		}
	}
	if n.ProviderKind == "" {
		if n.Capabilities.ProviderKind != "" {
			n.ProviderKind = n.Capabilities.ProviderKind
		} else {
			n.ProviderKind = "self_hosted"
		}
	}
	if n.ConnectionMode == "" {
		n.ConnectionMode = "tunnel"
	}
	if hb.Valid {
		t := hb.Time
		n.LastHeartbeatAt = &t
	}
	return &n, nil
}

func (s *Store) UpsertNode(ctx context.Context, n Node) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if n.Tags == nil {
		n.Tags = []string{}
	}
	provider := strings.TrimSpace(n.Provider)
	if provider == "" {
		provider = strings.TrimSpace(n.Capabilities.Provider)
	}
	if provider == "" {
		provider = strings.TrimSpace(n.Capabilities.Driver)
	}
	if provider == "" {
		provider = "incus"
	}
	providerKind := strings.TrimSpace(n.ProviderKind)
	if providerKind == "" {
		providerKind = strings.TrimSpace(n.Capabilities.ProviderKind)
	}
	if providerKind == "" {
		providerKind = "self_hosted"
	}
	connMode := strings.TrimSpace(n.ConnectionMode)
	if connMode == "" {
		connMode = "tunnel"
	}
	region := strings.TrimSpace(n.Region)
	if region == "" {
		region = strings.TrimSpace(n.Capabilities.Region)
	}

	tagsB, _ := json.Marshal(n.Tags)
	capB, _ := json.Marshal(n.Capabilities)
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO nodes (
			id, name, tags_json, status, provider, provider_kind, connection_mode, region,
			provider_config_ciphertext, provider_config_nonce, capabilities_json, last_heartbeat_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			tags_json = excluded.tags_json,
			status = excluded.status,
			provider = excluded.provider,
			provider_kind = excluded.provider_kind,
			connection_mode = excluded.connection_mode,
			region = CASE WHEN excluded.region != '' THEN excluded.region ELSE nodes.region END,
			provider_config_ciphertext = COALESCE(excluded.provider_config_ciphertext, nodes.provider_config_ciphertext),
			provider_config_nonce = COALESCE(excluded.provider_config_nonce, nodes.provider_config_nonce),
			capabilities_json = excluded.capabilities_json,
			last_heartbeat_at = excluded.last_heartbeat_at
	`, n.ID, n.Name, string(tagsB), n.Status, provider, providerKind, connMode, region,
		n.ProviderConfigCiphertext, n.ProviderConfigNonce, string(capB), now)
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
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET status = 'offline' WHERE connection_mode = 'tunnel'`)
	return err
}

func (s *Store) GetNode(ctx context.Context, nodeID string) (*Node, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID)
	n, err := scanNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return n, err
}

func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *n)
	}
	if out == nil {
		out = []Node{}
	}
	return out, rows.Err()
}

func (s *Store) DeleteNode(ctx context.Context, nodeID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, nodeID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Projects ---

const projectSelectCols = `
	id, name, slug, repo_url, default_branch, repos_json, blueprint_yaml,
	blueprint_hash, default_idle_timeout_sec, created_at, updated_at
`

func normalizeProjectForSave(p *Project) error {
	p.Name = strings.TrimSpace(p.Name)
	p.Slug = strings.TrimSpace(p.Slug)
	if p.Slug != "" {
		if err := ValidateEnvSlug(p.Slug); err != nil {
			return err
		}
	}
	if len(p.Repos) > 0 {
		for i := range p.Repos {
			p.Repos[i].Name = strings.TrimSpace(p.Repos[i].Name)
			p.Repos[i].URL = strings.TrimSpace(p.Repos[i].URL)
			p.Repos[i].DefaultBranch = strings.TrimSpace(p.Repos[i].DefaultBranch)
			if p.Repos[i].DefaultBranch == "" {
				p.Repos[i].DefaultBranch = "main"
			}
		}
		// Keep legacy single-repo columns synced with the primary/first repo.
		primary := p.Repos[0]
		for _, r := range p.Repos {
			if r.Primary {
				primary = r
				break
			}
		}
		if strings.TrimSpace(p.RepoURL) == "" {
			p.RepoURL = primary.URL
		}
		if strings.TrimSpace(p.DefaultBranch) == "" {
			p.DefaultBranch = primary.DefaultBranch
		}
	} else if strings.TrimSpace(p.RepoURL) != "" {
		if strings.TrimSpace(p.DefaultBranch) == "" {
			p.DefaultBranch = "main"
		}
		p.Repos = p.EffectiveRepos()
	} else {
		p.Repos = []ProjectRepo{}
	}
	if strings.TrimSpace(p.DefaultBranch) == "" {
		p.DefaultBranch = "main"
	}
	if p.DefaultIdleTimeoutSec < 0 {
		p.DefaultIdleTimeoutSec = 0
	}
	return nil
}

func scanProject(scanner interface{ Scan(dest ...any) error }) (*Project, error) {
	var p Project
	var reposStr string
	var updatedAt sql.NullTime
	if err := scanner.Scan(
		&p.ID, &p.Name, &p.Slug, &p.RepoURL, &p.DefaultBranch, &reposStr,
		&p.BlueprintYAML, &p.BlueprintHash, &p.DefaultIdleTimeoutSec,
		&p.CreatedAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(reposStr) != "" {
		_ = json.Unmarshal([]byte(reposStr), &p.Repos)
	}
	if len(p.Repos) == 0 && strings.TrimSpace(p.RepoURL) != "" {
		p.Repos = p.EffectiveRepos()
	}
	if p.Repos == nil {
		p.Repos = []ProjectRepo{}
	}
	if updatedAt.Valid {
		t := updatedAt.Time
		p.UpdatedAt = &t
	}
	return &p, nil
}

func (s *Store) CreateProject(ctx context.Context, p Project) error {
	if err := normalizeProjectForSave(&p); err != nil {
		return err
	}
	if p.DefaultIdleTimeoutSec == 0 {
		p.DefaultIdleTimeoutSec = 1800
	}
	reposB, _ := json.Marshal(p.Repos)
	now := time.Now().UTC()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO projects (
			id, name, slug, repo_url, default_branch, repos_json,
			blueprint_yaml, blueprint_hash, default_idle_timeout_sec, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ID, p.Name, p.Slug, p.RepoURL, p.DefaultBranch, string(reposB),
		p.BlueprintYAML, p.BlueprintHash, p.DefaultIdleTimeoutSec, now)
	return mapSQLiteUniqueErr(err)
}

func (s *Store) UpdateProject(ctx context.Context, p Project) error {
	if err := normalizeProjectForSave(&p); err != nil {
		return err
	}
	reposB, _ := json.Marshal(p.Repos)
	now := time.Now().UTC()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `
		UPDATE projects
		SET name = ?, slug = ?, repo_url = ?, default_branch = ?, repos_json = ?,
		    blueprint_yaml = ?, blueprint_hash = ?, default_idle_timeout_sec = ?, updated_at = ?
		WHERE id = ?
	`, p.Name, p.Slug, p.RepoURL, p.DefaultBranch, string(reposB),
		p.BlueprintYAML, p.BlueprintHash, p.DefaultIdleTimeoutSec, now, p.ID)
	if err != nil {
		return mapSQLiteUniqueErr(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectSelectCols+` FROM projects ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if out == nil {
		out = []Project{}
	}
	return out, rows.Err()
}

func (s *Store) GetProject(ctx context.Context, id string) (*Project, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+projectSelectCols+` FROM projects WHERE id = ?`, id)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

func (s *Store) GetProjectBySlug(ctx context.Context, slug string) (*Project, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+projectSelectCols+` FROM projects WHERE slug = ?`, slug)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

func (s *Store) GetProjectByIDOrSlug(ctx context.Context, idOrSlug string) (*Project, error) {
	idOrSlug = strings.TrimSpace(idOrSlug)
	if idOrSlug == "" {
		return nil, ErrNotFound
	}
	p, err := s.GetProject(ctx, idOrSlug)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return p, err
	}
	return s.GetProjectBySlug(ctx, idOrSlug)
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ParseSQLiteTime parses timestamps read back from modernc.org/sqlite,
// including Go time.Time.String() formats with monotonic clock suffixes.
func ParseSQLiteTime(raw any, fallback time.Time) time.Time {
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
		return ParseSQLiteTime(string(v), fallback)
	}
	return fallback
}

func mapSQLiteUniqueErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") {
		switch {
		case strings.Contains(msg, "environments.slug"), strings.Contains(msg, "projects.slug"), strings.Contains(msg, "idx_environments_slug"), strings.Contains(msg, "idx_projects_slug"):
			return fmt.Errorf("%w: %v", ErrDuplicateSlug, err)
		case strings.Contains(msg, "environments.external_id"), strings.Contains(msg, "idx_environments_external_id"):
			return fmt.Errorf("%w: %v", ErrDuplicateExternalID, err)
		default:
			return fmt.Errorf("%w: %v", ErrConflict, err)
		}
	}
	return err
}
