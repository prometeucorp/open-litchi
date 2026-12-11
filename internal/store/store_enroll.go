package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	ErrEnrollmentInvalid = errors.New("invalid enrollment token")
	ErrEnrollmentExpired = errors.New("enrollment token expired")
	ErrEnrollmentUsed    = errors.New("enrollment token already used")
)

type NodeEnrollment struct {
	ID            string     `json:"id"`
	TokenHash     string     `json:"-"`
	NodeName      string     `json:"node_name,omitempty"`
	Tags          []string   `json:"tags"`
	ServerHTTPURL string     `json:"server_http_url,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at"`
	UsedAt        *time.Time `json:"used_at,omitempty"`
	UsedByNodeID  string     `json:"used_by_node_id,omitempty"`
}

type NodeCredential struct {
	NodeID    string     `json:"node_id"`
	NodeName  string     `json:"node_name"`
	TokenHash string     `json:"-"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// SanitizeNodeID produces a safe lowercase identifier suitable for node IDs.
func SanitizeNodeID(raw string) string {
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
	if len(out) > 48 {
		out = strings.TrimRight(out[:48], "-")
	}
	return out
}

func (s *Store) CreateNodeEnrollment(ctx context.Context, e *NodeEnrollment) error {
	if e == nil {
		return errors.New("enrollment is nil")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	} else {
		e.CreatedAt = e.CreatedAt.UTC()
	}
	e.ExpiresAt = e.ExpiresAt.UTC()

	tags := e.Tags
	if tags == nil {
		tags = []string{}
	}
	tagsB, _ := json.Marshal(tags)

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO node_enrollments (
			id, token_hash, node_name, tags_json, server_http_url, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
	`, e.ID, e.TokenHash, e.NodeName, string(tagsB), e.ServerHTTPURL, e.CreatedAt, e.ExpiresAt)
	return err
}

const enrollmentSelectCols = `id, token_hash, node_name, tags_json, server_http_url, created_at, expires_at, used_at, used_by_node_id`

func scanNodeEnrollment(scanner interface{ Scan(dest ...any) error }) (*NodeEnrollment, error) {
	var e NodeEnrollment
	var tagsStr string
	var usedAt sql.NullTime
	var usedBy sql.NullString
	if err := scanner.Scan(
		&e.ID, &e.TokenHash, &e.NodeName, &tagsStr, &e.ServerHTTPURL,
		&e.CreatedAt, &e.ExpiresAt, &usedAt, &usedBy,
	); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(tagsStr), &e.Tags)
	if e.Tags == nil {
		e.Tags = []string{}
	}
	if usedAt.Valid {
		t := usedAt.Time.UTC()
		e.UsedAt = &t
	}
	e.UsedByNodeID = usedBy.String
	e.CreatedAt = e.CreatedAt.UTC()
	e.ExpiresAt = e.ExpiresAt.UTC()
	return &e, nil
}

func (s *Store) GetNodeEnrollment(ctx context.Context, id string) (*NodeEnrollment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+enrollmentSelectCols+` FROM node_enrollments WHERE id = ?`, id)
	e, err := scanNodeEnrollment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return e, err
}

func (s *Store) ListNodeEnrollments(ctx context.Context) ([]NodeEnrollment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+enrollmentSelectCols+`
		FROM node_enrollments
		ORDER BY created_at DESC
		LIMIT 50
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []NodeEnrollment
	for rows.Next() {
		e, err := scanNodeEnrollment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	if out == nil {
		out = []NodeEnrollment{}
	}
	return out, rows.Err()
}

// ConsumeNodeEnrollment atomically validates and marks a single-use enrollment
// token as consumed. If nodeID is empty, it derives a sanitized ID from the
// enrollment's configured node_name first, falling back to nodeName.
func (s *Store) ConsumeNodeEnrollment(ctx context.Context, tokenHash, nodeID, nodeName string, now time.Time) (*NodeEnrollment, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return nil, ErrEnrollmentInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}

	row := tx.QueryRowContext(ctx, `SELECT `+enrollmentSelectCols+` FROM node_enrollments WHERE token_hash = ?`, tokenHash)
	e, err := scanNodeEnrollment(row)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, ErrEnrollmentInvalid
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}

	if e.UsedAt != nil {
		_ = tx.Rollback()
		return nil, ErrEnrollmentUsed
	}
	if !now.Before(e.ExpiresAt.UTC()) {
		_ = tx.Rollback()
		return nil, ErrEnrollmentExpired
	}

	finalNodeID := strings.TrimSpace(nodeID)
	if finalNodeID == "" {
		candidate := strings.TrimSpace(e.NodeName)
		if candidate == "" {
			candidate = strings.TrimSpace(nodeName)
		}
		finalNodeID = SanitizeNodeID(candidate)
		if finalNodeID == "" {
			short := strings.TrimPrefix(e.ID, "enr_")
			if len(short) > 8 {
				short = short[:8]
			}
			finalNodeID = "node-" + SanitizeNodeID(short)
			if finalNodeID == "node-" {
				finalNodeID = "node"
			}
		}
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE node_enrollments
		SET used_at = ?, used_by_node_id = ?
		WHERE id = ? AND used_at IS NULL
	`, now, finalNodeID, e.ID)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		_ = tx.Rollback()
		return nil, ErrEnrollmentUsed
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	usedAt := now
	e.UsedAt = &usedAt
	e.UsedByNodeID = finalNodeID
	return e, nil
}

func (s *Store) UpsertNodeCredential(ctx context.Context, nodeID, nodeName, tokenHash string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO node_credentials (node_id, node_name, token_hash, created_at, revoked_at)
		VALUES (?, ?, ?, ?, NULL)
		ON CONFLICT(node_id) DO UPDATE SET
			node_name = excluded.node_name,
			token_hash = excluded.token_hash,
			created_at = excluded.created_at,
			revoked_at = NULL
	`, nodeID, nodeName, tokenHash, now)
	return err
}

func (s *Store) ValidateNodeCredential(ctx context.Context, tokenHash string) (string, bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return "", false, nil
	}
	var nodeID string
	err := s.db.QueryRowContext(ctx, `
		SELECT node_id
		FROM node_credentials
		WHERE token_hash = ? AND revoked_at IS NULL
	`, tokenHash).Scan(&nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return nodeID, true, nil
}

func (s *Store) RevokeNodeCredential(ctx context.Context, nodeID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.db.ExecContext(ctx, `
		UPDATE node_credentials
		SET revoked_at = ?
		WHERE node_id = ? AND revoked_at IS NULL
	`, time.Now().UTC(), nodeID)
	return err
}

func (s *Store) GetNode(ctx context.Context, nodeID string) (*Node, error) {
	var n Node
	var tagsStr, capsStr string
	var hb sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, tags_json, status, capabilities_json, last_heartbeat_at, created_at
		FROM nodes
		WHERE id = ?
	`, nodeID).Scan(&n.ID, &n.Name, &tagsStr, &n.Status, &capsStr, &hb, &n.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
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
	return &n, nil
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

func (s *Store) CountActiveSessionsByNode(ctx context.Context, nodeID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM sessions
		WHERE node_id = ?
		  AND state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying')
	`, nodeID).Scan(&count)
	return count, err
}
