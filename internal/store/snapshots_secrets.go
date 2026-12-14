package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Snapshot represents a pre-warmed Golden Snapshot for a Project on a Node/Driver.
type Snapshot struct {
	ID                string            `json:"id"`
	ProjectID         string            `json:"project_id"`
	NodeID            string            `json:"node_id"`
	Driver            string            `json:"driver"`
	DriverSnapshotRef string            `json:"driver_snapshot_ref"`
	IncusSnapshotName string            `json:"incus_snapshot_name,omitempty"`
	BlueprintHash     string            `json:"blueprint_hash,omitempty"`
	BaseCommitSHA     string            `json:"base_commit_sha,omitempty"`
	RepoCommits       map[string]string `json:"repo_commits,omitempty"`
	Status            string            `json:"status"` // "building" | "ready" | "failed"
	SizeBytes         int64             `json:"size_bytes"`
	ErrorMessage      string            `json:"error_message,omitempty"`
	BuiltAt           *time.Time        `json:"built_at,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
}

// Secret stores an AES-256-GCM encrypted global or project-scoped runtime env secret.
type Secret struct {
	ID         string    `json:"id"`
	Scope      string    `json:"scope"` // "global" | "project"
	ProjectID  string    `json:"project_id,omitempty"`
	Key        string    `json:"key"`
	Ciphertext []byte    `json:"-"`
	Nonce      []byte    `json:"-"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// --- Snapshots ---

const snapshotSelectCols = `
	id, project_id, node_id, driver, driver_snapshot_ref, incus_snapshot_name,
	blueprint_hash, base_commit_sha, repo_commits_json, status, size_bytes,
	error_message, built_at, created_at
`

func scanSnapshot(scanner interface{ Scan(dest ...any) error }) (*Snapshot, error) {
	var sn Snapshot
	var commitsStr string
	var builtAt sql.NullTime
	if err := scanner.Scan(
		&sn.ID, &sn.ProjectID, &sn.NodeID, &sn.Driver, &sn.DriverSnapshotRef,
		&sn.IncusSnapshotName, &sn.BlueprintHash, &sn.BaseCommitSHA, &commitsStr,
		&sn.Status, &sn.SizeBytes, &sn.ErrorMessage, &builtAt, &sn.CreatedAt,
	); err != nil {
		return nil, err
	}
	if sn.Driver == "" {
		sn.Driver = "incus"
	}
	if sn.DriverSnapshotRef == "" {
		sn.DriverSnapshotRef = sn.IncusSnapshotName
	}
	if sn.IncusSnapshotName == "" {
		sn.IncusSnapshotName = sn.DriverSnapshotRef
	}
	if strings.TrimSpace(commitsStr) != "" && commitsStr != "{}" {
		_ = json.Unmarshal([]byte(commitsStr), &sn.RepoCommits)
	}
	if builtAt.Valid {
		t := builtAt.Time
		sn.BuiltAt = &t
	}
	return &sn, nil
}

func (s *Store) CreateSnapshot(ctx context.Context, snap Snapshot) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if snap.Status == "" {
		snap.Status = "building"
	}
	if snap.Driver == "" {
		snap.Driver = "incus"
	}
	ref := strings.TrimSpace(snap.DriverSnapshotRef)
	if ref == "" {
		ref = strings.TrimSpace(snap.IncusSnapshotName)
	}
	incusName := strings.TrimSpace(snap.IncusSnapshotName)
	if incusName == "" && snap.Driver == "incus" {
		incusName = ref
	}
	commitsB := []byte("{}")
	if len(snap.RepoCommits) > 0 {
		commitsB, _ = json.Marshal(snap.RepoCommits)
	}

	var builtAt any
	if snap.BuiltAt != nil && !snap.BuiltAt.IsZero() {
		builtAt = snap.BuiltAt.UTC().Format(time.RFC3339Nano)
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO snapshots (
			id, project_id, node_id, driver, driver_snapshot_ref, incus_snapshot_name,
			blueprint_hash, base_commit_sha, repo_commits_json, status, size_bytes, error_message, built_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, snap.ID, snap.ProjectID, snap.NodeID, snap.Driver, ref, incusName,
		snap.BlueprintHash, snap.BaseCommitSHA, string(commitsB), snap.Status,
		snap.SizeBytes, snap.ErrorMessage, builtAt)
	return err
}

func (s *Store) UpdateSnapshotStatus(
	ctx context.Context,
	id, status, snapshotRef, baseSHA string,
	repoCommits map[string]string,
	sizeBytes int64,
	errMsg string,
) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var builtAt any
	if status == "ready" {
		builtAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	commitsStr := ""
	if len(repoCommits) > 0 {
		b, _ := json.Marshal(repoCommits)
		commitsStr = string(b)
	}

	_, err := s.db.ExecContext(ctx, `
		UPDATE snapshots
		SET status = ?,
		    driver_snapshot_ref = CASE WHEN ? != '' THEN ? ELSE driver_snapshot_ref END,
		    incus_snapshot_name = CASE WHEN ? != '' THEN ? ELSE incus_snapshot_name END,
		    base_commit_sha = CASE WHEN ? != '' THEN ? ELSE base_commit_sha END,
		    repo_commits_json = CASE WHEN ? != '' THEN ? ELSE repo_commits_json END,
		    size_bytes = CASE WHEN ? > 0 THEN ? ELSE size_bytes END,
		    error_message = ?,
		    built_at = COALESCE(?, built_at)
		WHERE id = ?
	`, status, snapshotRef, snapshotRef, snapshotRef, snapshotRef, baseSHA, baseSHA,
		commitsStr, commitsStr, sizeBytes, sizeBytes, errMsg, builtAt, id)
	return err
}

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
		WHERE project_id = ? AND status = 'ready' AND (driver_snapshot_ref != '' OR incus_snapshot_name != '')
		ORDER BY substr(replace(COALESCE(built_at, created_at), 'T', ' '), 1, 19) DESC, COALESCE(built_at, created_at) DESC, rowid DESC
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
		WHERE project_id = ? AND node_id = ? AND status = 'ready' AND (driver_snapshot_ref != '' OR incus_snapshot_name != '')
		ORDER BY substr(replace(COALESCE(built_at, created_at), 'T', ' '), 1, 19) DESC, COALESCE(built_at, created_at) DESC, rowid DESC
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
	res, err := s.db.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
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

// ListSecretsForEnv returns all global secrets followed by project-scoped
// secrets for projectID so project values cleanly override global ones.
func (s *Store) ListSecretsForEnv(ctx context.Context, projectID string) ([]Secret, error) {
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
