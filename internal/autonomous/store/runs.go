package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// AgentRun represents a Layer 2 headless autonomous agent execution attached to
// a Layer 1 Environment via environment_id.
type AgentRun struct {
	ID                    string             `json:"id"`
	EnvironmentID         string             `json:"environment_id"`
	ProjectID             string             `json:"project_id,omitempty"`
	AutomationID          string             `json:"automation_id,omitempty"`
	TriggerType           string             `json:"trigger_type"`
	TriggerRef            string             `json:"trigger_ref,omitempty"`
	Title                 string             `json:"title"`
	Prompt                string             `json:"prompt"`
	CLIAdapter            string             `json:"cli_adapter"`
	State                 autoproto.RunState `json:"state"`
	TakeoverActive        bool               `json:"takeover_active"`
	PendingHumanRequestID string             `json:"pending_human_request_id,omitempty"`
	PRURL                 string             `json:"pr_url,omitempty"`
	BudgetUSD             float64            `json:"budget_usd"`
	SpentUSD              float64            `json:"spent_usd"`
	OwnsEnvironment       bool               `json:"owns_environment"`
	StartedAt             *time.Time         `json:"started_at,omitempty"`
	FinishedAt            *time.Time         `json:"finished_at,omitempty"`
	CreatedAt             time.Time          `json:"created_at"`
}

// RunFilter filters ListRuns queries.
type RunFilter struct {
	EnvironmentID string
	ProjectID     string
	State         autoproto.RunState
}

// RunEvent represents a persisted timeline event for an AgentRun.
type RunEvent struct {
	ID        int64               `json:"id"`
	RunID     string              `json:"run_id"`
	Seq       int64               `json:"seq"`
	Type      autoproto.EventType `json:"type"`
	Payload   json.RawMessage     `json:"payload"`
	CreatedAt time.Time           `json:"created_at"`
}

// Artifact represents a saved screenshot, log, or report uploaded by an AgentRun.
type Artifact struct {
	ID            string    `json:"id"`
	RunID         string    `json:"run_id"`
	EnvironmentID string    `json:"environment_id,omitempty"`
	Name          string    `json:"name"`
	Kind          string    `json:"kind"`
	MimeType      string    `json:"mime_type"`
	StoragePath   string    `json:"-"`
	URL           string    `json:"url"`
	SizeBytes     int64     `json:"size_bytes"`
	CreatedAt     time.Time `json:"created_at"`
}

const runSelectCols = `
	id, environment_id, project_id, automation_id, trigger_type, trigger_ref,
	title, prompt, cli_adapter, state, takeover_active, pending_human_request_id,
	pr_url, budget_usd, spent_usd, owns_environment, started_at, finished_at, created_at
`

func scanAgentRun(scanner interface{ Scan(dest ...any) error }) (*AgentRun, error) {
	var r AgentRun
	var projID, autoID sql.NullString
	var stateStr string
	var takeoverInt, ownsInt int
	var startedAt, finishedAt sql.NullTime

	if err := scanner.Scan(
		&r.ID, &r.EnvironmentID, &projID, &autoID, &r.TriggerType, &r.TriggerRef,
		&r.Title, &r.Prompt, &r.CLIAdapter, &stateStr, &takeoverInt, &r.PendingHumanRequestID,
		&r.PRURL, &r.BudgetUSD, &r.SpentUSD, &ownsInt, &startedAt, &finishedAt, &r.CreatedAt,
	); err != nil {
		return nil, err
	}
	r.ProjectID = projID.String
	r.AutomationID = autoID.String
	r.State = autoproto.RunState(stateStr)
	r.TakeoverActive = takeoverInt != 0
	r.OwnsEnvironment = ownsInt != 0
	if startedAt.Valid {
		t := startedAt.Time
		r.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time
		r.FinishedAt = &t
	}
	return &r, nil
}

func insertRunTx(ctx context.Context, tx *sql.Tx, run AgentRun) error {
	if strings.TrimSpace(run.EnvironmentID) == "" {
		return errors.New("environment_id is required")
	}
	if run.State == "" {
		run.State = autoproto.RunStateQueued
	}
	if !run.State.IsValid() {
		return fmt.Errorf("invalid run state %q", run.State)
	}
	if run.TriggerType == "" {
		run.TriggerType = "ui"
	}
	if run.CLIAdapter == "" {
		run.CLIAdapter = "claude-code"
	}

	var projID, autoID sql.NullString
	if run.ProjectID != "" {
		projID = sql.NullString{String: run.ProjectID, Valid: true}
	}
	if run.AutomationID != "" {
		autoID = sql.NullString{String: run.AutomationID, Valid: true}
	}

	ownsInt := 0
	if run.OwnsEnvironment {
		ownsInt = 1
	}
	takeoverInt := 0
	if run.TakeoverActive {
		takeoverInt = 1
	}

	_, err := tx.ExecContext(ctx, `
		INSERT INTO agent_runs (
			id, environment_id, project_id, automation_id, trigger_type, trigger_ref,
			title, prompt, cli_adapter, state, takeover_active, pending_human_request_id,
			pr_url, budget_usd, spent_usd, owns_environment, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		run.ID, run.EnvironmentID, projID, autoID, run.TriggerType, run.TriggerRef,
		run.Title, run.Prompt, run.CLIAdapter, string(run.State), takeoverInt, run.PendingHumanRequestID,
		run.PRURL, run.BudgetUSD, run.SpentUSD, ownsInt, run.StartedAt, run.FinishedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") && strings.Contains(err.Error(), "agent_runs.environment_id") {
			return fmt.Errorf("%w: active run already exists on environment %s", l1store.ErrEnvironmentLeased, run.EnvironmentID)
		}
		return err
	}
	return nil
}

// CreateRun inserts a new AgentRun row (relying on SQLite's partial unique index
// idx_agent_runs_one_active_per_env to prevent concurrent active runs per env).
func (s *Store) CreateRun(ctx context.Context, run AgentRun) error {
	return s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		return insertRunTx(ctx, tx, run)
	})
}

// CreateRunWithLease atomically acquires an exclusive "autonomous" lease on
// run.EnvironmentID and inserts the AgentRun row inside a single SQLite
// transaction, eliminating TOCTOU races between lease check and run creation.
func (s *Store) CreateRunWithLease(
	ctx context.Context,
	run AgentRun,
	leaseTTL time.Duration,
	forceAcquireLease bool,
) (*l1store.LeaseInfo, error) {
	var lease *l1store.LeaseInfo
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var lErr error
		lease, lErr = l1store.AcquireEnvironmentLeaseTx(
			ctx, tx,
			run.EnvironmentID,
			l1store.LeaseModeExclusive,
			l1store.LeaseOwnerAutonomous,
			run.ID,
			leaseTTL,
			forceAcquireLease,
		)
		if lErr != nil {
			return lErr
		}
		return insertRunTx(ctx, tx, run)
	})
	return lease, err
}

func (s *Store) GetRun(ctx context.Context, id string) (*AgentRun, error) {
	row := s.base.DB().QueryRowContext(ctx, `SELECT `+runSelectCols+` FROM agent_runs WHERE id = ?`, id)
	run, err := scanAgentRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return run, err
}

func (s *Store) ListRuns(ctx context.Context, filter RunFilter) ([]AgentRun, error) {
	var where []string
	var args []any

	if filter.EnvironmentID != "" {
		where = append(where, `environment_id = ?`)
		args = append(args, filter.EnvironmentID)
	}
	if filter.ProjectID != "" {
		where = append(where, `project_id = ?`)
		args = append(args, filter.ProjectID)
	}
	if filter.State != "" {
		where = append(where, `state = ?`)
		args = append(args, string(filter.State))
	}

	query := `SELECT ` + runSelectCols + ` FROM agent_runs`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AgentRun
	for rows.Next() {
		r, err := scanAgentRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	if out == nil {
		out = []AgentRun{}
	}
	return out, rows.Err()
}

func (s *Store) GetActiveRunByEnvironment(ctx context.Context, envID string) (*AgentRun, error) {
	row := s.base.DB().QueryRowContext(ctx, `
		SELECT `+runSelectCols+`
		FROM agent_runs
		WHERE environment_id = ?
		  AND state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying')
		ORDER BY created_at DESC
		LIMIT 1
	`, envID)
	run, err := scanAgentRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return run, err
}

// HasBlockingRunForHibernation reports whether envID has an active run
// (queued/provisioning/running/needs_human/verifying) or a non-terminal run
// with active human browser takeover. Used by L2's Hub.RegisterIdleVeto hook.
func (s *Store) HasBlockingRunForHibernation(ctx context.Context, envID string) (bool, error) {
	var count int
	err := s.base.DB().QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM agent_runs
		WHERE environment_id = ?
		  AND (
		      state IN ('queued', 'provisioning', 'running', 'needs_human', 'verifying')
		      OR (takeover_active = 1 AND state NOT IN ('completed', 'failed', 'cancelled'))
		  )
	`, envID).Scan(&count)
	return count > 0, err
}

func (s *Store) UpdateRunState(ctx context.Context, id string, state autoproto.RunState, pendingHumanID string) error {
	if !state.IsValid() {
		return fmt.Errorf("invalid run state %q", state)
	}
	return s.base.WithWriteLock(func() error {
		now := time.Now().UTC()
		query := `UPDATE agent_runs SET state = ?, pending_human_request_id = ?`
		args := []any{string(state), pendingHumanID}

		switch state {
		case autoproto.RunStateRunning, autoproto.RunStateReadyForReview, autoproto.RunStateNeedsHuman, autoproto.RunStateVerifying:
			query += `, started_at = COALESCE(started_at, ?), finished_at = NULL`
			args = append(args, now)
		case autoproto.RunStateCompleted, autoproto.RunStateFailed, autoproto.RunStateCancelled:
			query += `, finished_at = ?`
			args = append(args, now)
		}
		query += ` WHERE id = ?`
		args = append(args, id)

		res, err := s.base.DB().ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}

func (s *Store) UpdateRunTakeover(ctx context.Context, id string, active bool) error {
	val := 0
	if active {
		val = 1
	}
	return s.base.WithWriteLock(func() error {
		res, err := s.base.DB().ExecContext(ctx, `UPDATE agent_runs SET takeover_active = ? WHERE id = ?`, val, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}

// ClearAllRunTakeovers resets takeover_active = 0 for every run where it is
// currently non-zero. Used during startup recovery when zero VNC WebSocket
// sessions are connected.
func (s *Store) ClearAllRunTakeovers(ctx context.Context) (int64, error) {
	var affected int64
	err := s.base.WithWriteLock(func() error {
		res, e := s.base.DB().ExecContext(ctx, `UPDATE agent_runs SET takeover_active = 0 WHERE takeover_active != 0`)
		if e != nil {
			return e
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

// ClearEnvironmentRunTakeovers finds all runs for envID with takeover_active != 0
// (regardless of state, including ready_for_review), clears takeover_active = 0,
// and returns the updated AgentRun rows.
func (s *Store) ClearEnvironmentRunTakeovers(ctx context.Context, envID string) ([]*AgentRun, error) {
	envID = strings.TrimSpace(envID)
	if envID == "" {
		return nil, nil
	}
	var cleared []*AgentRun
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, qErr := tx.QueryContext(ctx, `
			SELECT id
			FROM agent_runs
			WHERE environment_id = ? AND takeover_active != 0
			ORDER BY created_at DESC
		`, envID)
		if qErr != nil {
			return qErr
		}
		var ids []string
		for rows.Next() {
			var id string
			if sErr := rows.Scan(&id); sErr != nil {
				_ = rows.Close()
				return sErr
			}
			ids = append(ids, id)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()
		if len(ids) == 0 {
			return nil
		}

		if _, uErr := tx.ExecContext(ctx, `
			UPDATE agent_runs
			SET takeover_active = 0
			WHERE environment_id = ? AND takeover_active != 0
		`, envID); uErr != nil {
			return uErr
		}

		cleared = make([]*AgentRun, 0, len(ids))
		for _, id := range ids {
			row := tx.QueryRowContext(ctx, `SELECT `+runSelectCols+` FROM agent_runs WHERE id = ?`, id)
			r, sErr := scanAgentRun(row)
			if sErr != nil {
				return sErr
			}
			cleared = append(cleared, r)
		}
		return nil
	})
	return cleared, err
}

func (s *Store) UpdateRunPRURL(ctx context.Context, id, prURL string) error {
	return s.base.WithWriteLock(func() error {
		res, err := s.base.DB().ExecContext(ctx, `UPDATE agent_runs SET pr_url = ? WHERE id = ?`, prURL, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}

func (s *Store) AddRunSpentUSD(ctx context.Context, id string, delta float64) (float64, error) {
	var spent float64
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_runs SET spent_usd = spent_usd + ? WHERE id = ?`, delta, id); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT spent_usd FROM agent_runs WHERE id = ?`, id).Scan(&spent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return l1store.ErrNotFound
			}
			return err
		}
		return nil
	})
	return spent, err
}

func (s *Store) FindRunByPRURL(ctx context.Context, prURL string) (*AgentRun, error) {
	clean := strings.TrimRight(strings.TrimSpace(prURL), "/")
	if clean == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(ctx, `
		SELECT `+runSelectCols+`
		FROM agent_runs
		WHERE rtrim(pr_url, '/') = ?
		ORDER BY created_at DESC
		LIMIT 1
	`, clean)
	run, err := scanAgentRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return run, err
}

// FindReusablePersistentRun returns the most recent non-terminal AgentRun
// backed by a non-destroyed persistent environment for triggerRef.
func (s *Store) FindReusablePersistentRun(ctx context.Context, triggerRef string) (*AgentRun, error) {
	row := s.base.DB().QueryRowContext(ctx, `
		SELECT r.id, r.environment_id, r.project_id, r.automation_id, r.trigger_type, r.trigger_ref,
		       r.title, r.prompt, r.cli_adapter, r.state, r.takeover_active, r.pending_human_request_id,
		       r.pr_url, r.budget_usd, r.spent_usd, r.owns_environment, r.started_at, r.finished_at, r.created_at
		FROM agent_runs r
		JOIN environments e ON e.id = r.environment_id
		WHERE e.persistent = 1
		  AND e.state != 'destroyed'
		  AND r.trigger_ref = ?
		  AND r.state NOT IN ('completed', 'failed', 'cancelled')
		ORDER BY r.created_at DESC
		LIMIT 1
	`, triggerRef)
	run, err := scanAgentRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return run, err
}

func (s *Store) DeleteRun(ctx context.Context, id string) error {
	return s.base.WithWriteLock(func() error {
		res, err := s.base.DB().ExecContext(ctx, `DELETE FROM agent_runs WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return l1store.ErrNotFound
		}
		return nil
	})
}

// --- Run Events ---

func (s *Store) AppendRunEvent(ctx context.Context, runID string, evType autoproto.EventType, payload json.RawMessage) (*RunEvent, error) {
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}

	var out *RunEvent
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var maxSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM run_events WHERE run_id = ?`, runID).Scan(&maxSeq); err != nil {
			return err
		}
		nextSeq := maxSeq + 1
		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO run_events (run_id, seq, type, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, runID, nextSeq, string(evType), string(payload), now)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		out = &RunEvent{
			ID:        id,
			RunID:     runID,
			Seq:       nextSeq,
			Type:      evType,
			Payload:   payload,
			CreatedAt: now,
		}
		return nil
	})
	return out, err
}

func (s *Store) ListRunEvents(ctx context.Context, runID string, afterSeq int64) ([]RunEvent, error) {
	rows, err := s.base.DB().QueryContext(ctx, `
		SELECT id, run_id, seq, type, payload_json, created_at
		FROM run_events
		WHERE run_id = ? AND seq > ?
		ORDER BY seq ASC
	`, runID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RunEvent
	for rows.Next() {
		var ev RunEvent
		var typeStr, payloadStr string
		if err := rows.Scan(&ev.ID, &ev.RunID, &ev.Seq, &typeStr, &payloadStr, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Type = autoproto.EventType(typeStr)
		ev.Payload = json.RawMessage(payloadStr)
		out = append(out, ev)
	}
	if out == nil {
		out = []RunEvent{}
	}
	return out, rows.Err()
}

// --- Artifacts (L2-owned on-disk storage + SQLite index) ---

func (s *Store) SaveArtifact(ctx context.Context, art Artifact, data []byte) (*Artifact, error) {
	if s.artifactDir == "" {
		return nil, errors.New("artifact directory not configured")
	}

	var saved *Artifact
	err := s.base.WithWriteLock(func() error {
		runDir := filepath.Join(s.artifactDir, art.RunID)
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			return err
		}
		safeName := filepath.Base(art.Name)
		if safeName == "." || safeName == "/" || safeName == "" {
			safeName = art.ID
		}
		destPath := filepath.Join(runDir, fmt.Sprintf("%s_%s", art.ID, safeName))
		if err := os.WriteFile(destPath, data, 0o644); err != nil {
			return err
		}

		art.StoragePath = destPath
		art.SizeBytes = int64(len(data))
		art.URL = "/api/v1/artifacts/" + art.ID
		art.CreatedAt = time.Now().UTC()

		var envID sql.NullString
		if art.EnvironmentID != "" {
			envID = sql.NullString{String: art.EnvironmentID, Valid: true}
		}

		_, err := s.base.DB().ExecContext(ctx, `
			INSERT INTO artifacts (id, run_id, environment_id, name, kind, mime_type, storage_path, size_bytes, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, art.ID, art.RunID, envID, art.Name, art.Kind, art.MimeType, art.StoragePath, art.SizeBytes, art.CreatedAt)
		if err != nil {
			_ = os.Remove(destPath)
			return err
		}
		cp := art
		saved = &cp
		return nil
	})
	return saved, err
}

func (s *Store) GetArtifact(ctx context.Context, id string) (*Artifact, error) {
	var a Artifact
	var envID sql.NullString
	err := s.base.DB().QueryRowContext(ctx, `
		SELECT id, run_id, environment_id, name, kind, mime_type, storage_path, size_bytes, created_at
		FROM artifacts WHERE id = ?
	`, id).Scan(&a.ID, &a.RunID, &envID, &a.Name, &a.Kind, &a.MimeType, &a.StoragePath, &a.SizeBytes, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.EnvironmentID = envID.String
	a.URL = "/api/v1/artifacts/" + a.ID
	return &a, nil
}

func (s *Store) ListArtifacts(ctx context.Context, runID string) ([]Artifact, error) {
	rows, err := s.base.DB().QueryContext(ctx, `
		SELECT id, run_id, environment_id, name, kind, mime_type, storage_path, size_bytes, created_at
		FROM artifacts WHERE run_id = ? ORDER BY created_at ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Artifact
	for rows.Next() {
		var a Artifact
		var envID sql.NullString
		if err := rows.Scan(&a.ID, &a.RunID, &envID, &a.Name, &a.Kind, &a.MimeType, &a.StoragePath, &a.SizeBytes, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.EnvironmentID = envID.String
		a.URL = "/api/v1/artifacts/" + a.ID
		out = append(out, a)
	}
	if out == nil {
		out = []Artifact{}
	}
	return out, rows.Err()
}
