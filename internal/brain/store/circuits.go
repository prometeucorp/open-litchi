package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

const (
	// DefaultJevBaseURL is the default TypeSafe Jev System 1 API endpoint.
	DefaultJevBaseURL = "https://api.typesafe.ai"

	// DefaultActionClaimTTL is the maximum lease duration an ActionItem may remain in
	// "executing" before an operator retry or reject treats the claim as expired/interrupted.
	DefaultActionClaimTTL = 3 * time.Minute

	settingKeyLiveEnabled = "live_enabled"
	settingKeyJevBaseURL  = "jev_base_url"
)

var customActionClaimTTLs sync.Map // map[*Store]time.Duration

// SetActionClaimTTL configures a custom executing-claim lease TTL on s
// (resetting to DefaultActionClaimTTL when d <= 0).
func (s *Store) SetActionClaimTTL(d time.Duration) {
	if s == nil {
		return
	}
	if d <= 0 {
		customActionClaimTTLs.Delete(s)
		return
	}
	customActionClaimTTLs.Store(s, d)
}

// ActionClaimTTL returns the effective executing-claim lease TTL configured on s.
func (s *Store) ActionClaimTTL() time.Duration {
	return s.effectiveActionClaimTTL()
}

func (s *Store) effectiveActionClaimTTL() time.Duration {
	if s != nil {
		if v, ok := customActionClaimTTLs.Load(s); ok {
			if d, ok := v.(time.Duration); ok && d > 0 {
				return d
			}
		}
	}
	return DefaultActionClaimTTL
}

// FlowRun execution modes.
const (
	FlowRunModeLive   = "live"
	FlowRunModeDryRun = "dry_run"
)

// NodeTrace statuses.
const (
	NodeStatusActivated = "activated"
	NodeStatusInhibited = "inhibited"
	NodeStatusSkipped   = "skipped"
	NodeStatusError     = "error"
)

// ActionItem policies, statuses, and kinds.
const (
	ActionPolicyOversee = "oversee"
	ActionPolicyAuto    = "auto"

	ActionStatusPendingOversee = "pending_oversee"
	ActionStatusApproved       = "approved"
	ActionStatusExecuting      = "executing"
	ActionStatusExecuted       = "executed"
	ActionStatusWatching       = "watching"
	ActionStatusRejected       = "rejected"
	ActionStatusSuperseded     = "superseded"
	ActionStatusResolved       = "resolved"
	ActionStatusFailed         = "failed"

	ActionKindSlackReply      = "slack_reply"
	ActionKindSlackReaction   = "slack_reaction"
	ActionKindSlackOutreach   = "slack_outreach"
	ActionKindGitHubComment   = "github_comment"
	ActionKindMemoryFact      = "memory_fact"
	ActionKindLitchiWorkspace = "litchi_workspace"
	ActionKindOrganize        = "organize"
	ActionKindFollowupWatch   = "followup_watch"
	ActionKindResolveItems    = "resolve_items"
)

// ThreadBrainSummary status values.
const (
	BrainThreadStatusNone            = ""
	BrainThreadStatusPendingOversee  = "pending_oversee"
	BrainThreadStatusFailed          = "failed"
	BrainThreadStatusActiveWorkspace = "active_workspace"
	BrainThreadStatusWatching        = "watching"
	BrainThreadStatusResolved        = "resolved"
	BrainThreadStatusIgnored         = "ignored"
)

// ErrActionStateConflict indicates an atomic ActionItem state transition failed
// because the item is no longer in an eligible source status.
var ErrActionStateConflict = errors.New("action item state conflict")

// ---------------------------------------------------------------------------
// 1. brain_settings
// ---------------------------------------------------------------------------

// BrainSettings holds global runtime configuration for the Brain Circuit Engine.
type BrainSettings struct {
	LiveEnabled bool   `json:"live_enabled"`
	JevBaseURL  string `json:"jev_base_url"`
}

// BrainSettingsPatch specifies partial updates for UpdateSettings.
type BrainSettingsPatch struct {
	LiveEnabled *bool   `json:"live_enabled,omitempty"`
	JevBaseURL  *string `json:"jev_base_url,omitempty"`
}

// DefaultBrainSettings returns safe initial settings (LiveEnabled: false).
func DefaultBrainSettings() BrainSettings {
	return BrainSettings{
		LiveEnabled: false,
		JevBaseURL:  DefaultJevBaseURL,
	}
}

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func readSettingsFrom(ctx context.Context, q sqlQueryer) (BrainSettings, error) {
	out := DefaultBrainSettings()
	rows, err := q.QueryContext(
		ctx,
		`SELECT key, value_json FROM brain_settings WHERE key IN (?, ?)`,
		settingKeyLiveEnabled,
		settingKeyJevBaseURL,
	)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	for rows.Next() {
		var key, valJSON string
		if err := rows.Scan(&key, &valJSON); err != nil {
			return out, err
		}
		switch key {
		case settingKeyLiveEnabled:
			var b bool
			if err := json.Unmarshal([]byte(valJSON), &b); err == nil {
				out.LiveEnabled = b
			}
		case settingKeyJevBaseURL:
			var u string
			if err := json.Unmarshal([]byte(valJSON), &u); err == nil {
				u = strings.TrimRight(strings.TrimSpace(u), "/")
				if u != "" {
					out.JevBaseURL = u
				}
			}
		}
	}
	return out, rows.Err()
}

// GetSettings returns the global Brain runtime settings, applying safe defaults for unset keys.
func (s *Store) GetSettings(ctx context.Context) (BrainSettings, error) {
	return readSettingsFrom(ctx, s.base.DB())
}

// UpdateSettings atomically patches global Brain runtime settings and returns the resulting BrainSettings.
func (s *Store) UpdateSettings(ctx context.Context, patch BrainSettingsPatch) (BrainSettings, error) {
	var updated BrainSettings
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := readSettingsFrom(ctx, tx)
		if err != nil {
			return err
		}
		if patch.LiveEnabled != nil {
			cur.LiveEnabled = *patch.LiveEnabled
		}
		if patch.JevBaseURL != nil {
			u := strings.TrimRight(strings.TrimSpace(*patch.JevBaseURL), "/")
			if u == "" {
				u = DefaultJevBaseURL
			}
			cur.JevBaseURL = u
		}

		now := time.Now().UTC()
		liveJSON, _ := json.Marshal(cur.LiveEnabled)
		urlJSON, _ := json.Marshal(cur.JevBaseURL)

		upsertSQL := `
			INSERT INTO brain_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`
		if _, err := tx.ExecContext(ctx, upsertSQL, settingKeyLiveEnabled, string(liveJSON), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsertSQL, settingKeyJevBaseURL, string(urlJSON), now); err != nil {
			return err
		}
		updated = cur
		return nil
	})
	return updated, err
}

// ---------------------------------------------------------------------------
// 2. brain_flow_runs
// ---------------------------------------------------------------------------

// NodeTrace captures execution telemetry for a single node during a circuit FlowRun.
type NodeTrace struct {
	NodeID     string         `json:"node_id"`
	NodeType   string         `json:"node_type"`
	Label      string         `json:"label"`
	Status     string         `json:"status"`
	DurationMs int64          `json:"duration_ms"`
	Summary    string         `json:"summary,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	Signals    map[string]any `json:"signals,omitempty"`
	Output     map[string]any `json:"output,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// FlowRunFilter constrains ListFlowRuns queries.
type FlowRunFilter struct {
	FlowID   string
	ThreadID string
	Mode     string
	Limit    int
}

// FlowRun records a live or dry-run circuit execution and its per-node EEG trace.
type FlowRun struct {
	ID            string         `json:"id"`
	ThreadID      string         `json:"thread_id"`
	MessageTS     string         `json:"message_ts"`
	FlowID        string         `json:"flow_id"`
	FlowName      string         `json:"flow_name"`
	Mode          string         `json:"mode"`
	TriggerSource string         `json:"trigger_source"`
	Status        string         `json:"status"`
	Signals       map[string]any `json:"signals"`
	NodeTraces    []NodeTrace    `json:"node_traces"`
	DurationMs    int64          `json:"duration_ms"`
	Error         string         `json:"error,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
}

const flowRunSelectCols = `
	id, thread_id, message_ts, flow_id, flow_name, mode, trigger_source,
	status, summary_json, node_traces_json, duration_ms, error, created_at
`

func scanFlowRun(scanner interface{ Scan(dest ...any) error }) (*FlowRun, error) {
	var r FlowRun
	var signalsJSON, tracesJSON string
	var createdRaw any
	if err := scanner.Scan(
		&r.ID,
		&r.ThreadID,
		&r.MessageTS,
		&r.FlowID,
		&r.FlowName,
		&r.Mode,
		&r.TriggerSource,
		&r.Status,
		&signalsJSON,
		&tracesJSON,
		&r.DurationMs,
		&r.Error,
		&createdRaw,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(signalsJSON) != "" {
		_ = json.Unmarshal([]byte(signalsJSON), &r.Signals)
	}
	if r.Signals == nil {
		r.Signals = map[string]any{}
	}
	if strings.TrimSpace(tracesJSON) != "" {
		_ = json.Unmarshal([]byte(tracesJSON), &r.NodeTraces)
	}
	if r.NodeTraces == nil {
		r.NodeTraces = []NodeTrace{}
	}
	r.CreatedAt = l1store.ParseSQLiteTime(createdRaw, time.Now().UTC())
	return &r, nil
}

// InsertFlowRun persists a live or dry-run FlowRun and returns the stored record.
func (s *Store) InsertFlowRun(ctx context.Context, run FlowRun) (*FlowRun, error) {
	run.ID = strings.TrimSpace(run.ID)
	if run.ID == "" {
		run.ID = newPrefixedID("fr")
	}
	run.ThreadID = strings.TrimSpace(run.ThreadID)
	run.MessageTS = strings.TrimSpace(run.MessageTS)
	run.FlowID = strings.TrimSpace(run.FlowID)
	run.FlowName = strings.TrimSpace(run.FlowName)
	run.Mode = strings.TrimSpace(run.Mode)
	if run.Mode == "" {
		run.Mode = FlowRunModeLive
	}
	run.TriggerSource = strings.TrimSpace(run.TriggerSource)
	if run.TriggerSource == "" {
		run.TriggerSource = "manual"
	}
	run.Status = strings.TrimSpace(run.Status)
	if run.Status == "" {
		run.Status = "completed"
	}
	if run.Signals == nil {
		run.Signals = map[string]any{}
	}
	if run.NodeTraces == nil {
		run.NodeTraces = []NodeTrace{}
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	} else {
		run.CreatedAt = run.CreatedAt.UTC()
	}

	signalsBytes, err := json.Marshal(run.Signals)
	if err != nil {
		return nil, fmt.Errorf("marshal flow run signals: %w", err)
	}
	tracesBytes, err := json.Marshal(run.NodeTraces)
	if err != nil {
		return nil, fmt.Errorf("marshal flow run node_traces: %w", err)
	}

	err = s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_flow_runs (
				id, thread_id, message_ts, flow_id, flow_name, mode, trigger_source,
				status, summary_json, node_traces_json, duration_ms, error, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			run.ID,
			run.ThreadID,
			run.MessageTS,
			run.FlowID,
			run.FlowName,
			run.Mode,
			run.TriggerSource,
			run.Status,
			string(signalsBytes),
			string(tracesBytes),
			run.DurationMs,
			run.Error,
			run.CreatedAt,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetFlowRun(ctx, run.ID)
}

// GetFlowRun fetches a single FlowRun by ID.
func (s *Store) GetFlowRun(ctx context.Context, id string) (*FlowRun, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+flowRunSelectCols+` FROM brain_flow_runs WHERE id = ?`,
		id,
	)
	run, err := scanFlowRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return run, err
}

// GetLatestFlowRunForThread returns the most recent FlowRun recorded for threadID,
// or store.ErrNotFound when no runs exist for the thread.
func (s *Store) GetLatestFlowRunForThread(ctx context.Context, threadID string) (*FlowRun, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+flowRunSelectCols+` FROM brain_flow_runs WHERE thread_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		threadID,
	)
	run, err := scanFlowRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return run, err
}

// ListFlowRuns returns FlowRuns matching filter ordered newest-first.
func (s *Store) ListFlowRuns(ctx context.Context, filter FlowRunFilter) ([]FlowRun, error) {
	var where []string
	var args []any

	if fid := strings.TrimSpace(filter.FlowID); fid != "" {
		where = append(where, "flow_id = ?")
		args = append(args, fid)
	}
	if tid := strings.TrimSpace(filter.ThreadID); tid != "" {
		where = append(where, "thread_id = ?")
		args = append(args, tid)
	}
	if mode := strings.TrimSpace(filter.Mode); mode != "" && !strings.EqualFold(mode, "all") {
		where = append(where, "mode = ?")
		args = append(args, mode)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 30
	} else if limit > 200 {
		limit = 200
	}

	query := `SELECT ` + flowRunSelectCols + ` FROM brain_flow_runs`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]FlowRun, 0)
	for rows.Next() {
		run, err := scanFlowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListFlowRunsForThread returns FlowRuns for threadID ordered newest-first.
// An optional positive limit may be supplied.
func (s *Store) ListFlowRunsForThread(ctx context.Context, threadID string, limit ...int) ([]FlowRun, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return []FlowRun{}, nil
	}
	maxRows := 100
	if len(limit) > 0 && limit[0] > 0 {
		maxRows = limit[0]
	}
	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT `+flowRunSelectCols+` FROM brain_flow_runs WHERE thread_id = ? ORDER BY created_at DESC, rowid DESC LIMIT ?`,
		threadID,
		maxRows,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]FlowRun, 0)
	for rows.Next() {
		run, err := scanFlowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *run)
	}
	return out, rows.Err()
}

// HasLiveFlowRun reports whether a FlowRun with mode == "live" has already been
// recorded for (threadID, messageTS).
func (s *Store) HasLiveFlowRun(ctx context.Context, threadID, messageTS string) (bool, error) {
	threadID = strings.TrimSpace(threadID)
	messageTS = strings.TrimSpace(messageTS)
	if threadID == "" {
		return false, nil
	}
	var one int
	err := s.base.DB().QueryRowContext(
		ctx,
		`SELECT 1 FROM brain_flow_runs WHERE thread_id = ? AND message_ts = ? AND mode = ? LIMIT 1`,
		threadID,
		messageTS,
		FlowRunModeLive,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// 3. brain_action_items
// ---------------------------------------------------------------------------

// ActionItem represents an Oversee or auto-dispatched cognitive action generated by a circuit.
type ActionItem struct {
	ID           string         `json:"id"`
	ThreadID     string         `json:"thread_id"`
	FlowRunID    string         `json:"flow_run_id"`
	SourceNodeID string         `json:"source_node_id"`
	Kind         string         `json:"kind"`
	Policy       string         `json:"policy"`
	Status       string         `json:"status"`
	Title        string         `json:"title"`
	Rationale    string         `json:"rationale"`
	Confidence   float64        `json:"confidence"`
	BlastRadius  float64        `json:"blast_radius"`
	Payload      map[string]any `json:"payload"`
	FinalPayload map[string]any `json:"final_payload,omitempty"`
	Result       map[string]any `json:"result,omitempty"`
	DueAt        *time.Time     `json:"due_at,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

// ActionItemFilter constrains ListActionItems queries.
type ActionItemFilter struct {
	ThreadID  string
	FlowRunID string
	Status    string
	Limit     int
}

// ThreadBrainSummary aggregates Oversee counters, cognitive status, and 1:1 Workspace linkage for a thread.
type ThreadBrainSummary struct {
	PendingOverseeCount int    `json:"pending_oversee_count"`
	FailedActionCount   int    `json:"failed_action_count,omitempty"`
	BrainStatus         string `json:"brain_status"`
	FallbackBrainStatus string `json:"-"`
	HasWorkspaceLink    bool   `json:"-"`
	LinkedProjectID     string `json:"linked_project_id,omitempty"`
	LinkedEnvironmentID string `json:"linked_environment_id,omitempty"`
	LinkedProjectSlug   string `json:"linked_project_slug,omitempty"`
	LinkedRunID         string `json:"linked_run_id,omitempty"`
}

const actionItemSelectCols = `
	id, thread_id, flow_run_id, source_node_id, kind, policy, status,
	title, rationale, confidence, blast_radius,
	payload_json, final_payload_json, result_json, due_at, created_at, updated_at
`

func scanActionItem(scanner interface{ Scan(dest ...any) error }) (*ActionItem, error) {
	var item ActionItem
	var payloadJSON, finalPayloadJSON, resultJSON string
	var dueRaw, createdRaw, updatedRaw any
	if err := scanner.Scan(
		&item.ID,
		&item.ThreadID,
		&item.FlowRunID,
		&item.SourceNodeID,
		&item.Kind,
		&item.Policy,
		&item.Status,
		&item.Title,
		&item.Rationale,
		&item.Confidence,
		&item.BlastRadius,
		&payloadJSON,
		&finalPayloadJSON,
		&resultJSON,
		&dueRaw,
		&createdRaw,
		&updatedRaw,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(payloadJSON) != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &item.Payload)
	}
	if item.Payload == nil {
		item.Payload = map[string]any{}
	}
	if strings.TrimSpace(finalPayloadJSON) != "" {
		var fp map[string]any
		if err := json.Unmarshal([]byte(finalPayloadJSON), &fp); err == nil && len(fp) > 0 {
			item.FinalPayload = fp
		}
	}
	if strings.TrimSpace(resultJSON) != "" {
		var res map[string]any
		if err := json.Unmarshal([]byte(resultJSON), &res); err == nil && len(res) > 0 {
			item.Result = res
		}
	}
	if dueRaw != nil {
		parsed := l1store.ParseSQLiteTime(dueRaw, time.Time{})
		if !parsed.IsZero() {
			item.DueAt = &parsed
		}
	}
	now := time.Now().UTC()
	item.CreatedAt = l1store.ParseSQLiteTime(createdRaw, now)
	item.UpdatedAt = l1store.ParseSQLiteTime(updatedRaw, item.CreatedAt)
	return &item, nil
}

// InsertActionItem creates a new ActionItem in brain_action_items and returns the persisted record.
func (s *Store) InsertActionItem(ctx context.Context, item ActionItem) (*ActionItem, error) {
	item.ID = strings.TrimSpace(item.ID)
	if item.ID == "" {
		item.ID = newPrefixedID("act")
	}
	item.ThreadID = strings.TrimSpace(item.ThreadID)
	item.FlowRunID = strings.TrimSpace(item.FlowRunID)
	item.SourceNodeID = strings.TrimSpace(item.SourceNodeID)
	item.Kind = strings.TrimSpace(item.Kind)
	if item.Kind == "" {
		return nil, errors.New("action item kind is required")
	}
	item.Policy = strings.TrimSpace(item.Policy)
	if item.Policy == "" {
		item.Policy = ActionPolicyOversee
	}
	item.Status = strings.TrimSpace(item.Status)
	if item.Status == "" {
		item.Status = ActionStatusPendingOversee
	}
	if item.Payload == nil {
		item.Payload = map[string]any{}
	}
	now := time.Now().UTC()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	} else {
		item.CreatedAt = item.CreatedAt.UTC()
	}
	if item.UpdatedAt.IsZero() {
		item.UpdatedAt = item.CreatedAt
	} else {
		item.UpdatedAt = item.UpdatedAt.UTC()
	}

	payloadStr, err := marshalOptionalMap(item.Payload, true)
	if err != nil {
		return nil, fmt.Errorf("marshal action payload: %w", err)
	}
	finalPayloadStr, err := marshalOptionalMap(item.FinalPayload, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action final_payload: %w", err)
	}
	resultStr, err := marshalOptionalMap(item.Result, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action result: %w", err)
	}
	var dueArg any
	if item.DueAt != nil && !item.DueAt.IsZero() {
		dueArg = item.DueAt.UTC()
	}

	err = s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_action_items (
				id, thread_id, flow_run_id, source_node_id, kind, policy, status,
				title, rationale, confidence, blast_radius,
				payload_json, final_payload_json, result_json, due_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			item.ID,
			item.ThreadID,
			item.FlowRunID,
			item.SourceNodeID,
			item.Kind,
			item.Policy,
			item.Status,
			item.Title,
			item.Rationale,
			item.Confidence,
			item.BlastRadius,
			payloadStr,
			finalPayloadStr,
			resultStr,
			dueArg,
			item.CreatedAt,
			item.UpdatedAt,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetActionItem(ctx, item.ID)
}

// GetActionItem loads a single ActionItem by ID, returning store.ErrNotFound if absent.
func (s *Store) GetActionItem(ctx context.Context, id string) (*ActionItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
		id,
	)
	item, err := scanActionItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return item, err
}

// UpdateActionItem updates an existing ActionItem and returns the refreshed record.
func (s *Store) UpdateActionItem(ctx context.Context, item ActionItem) (*ActionItem, error) {
	item.ID = strings.TrimSpace(item.ID)
	if item.ID == "" {
		return nil, l1store.ErrNotFound
	}
	if item.Payload == nil {
		item.Payload = map[string]any{}
	}
	payloadStr, err := marshalOptionalMap(item.Payload, true)
	if err != nil {
		return nil, fmt.Errorf("marshal action payload: %w", err)
	}
	finalPayloadStr, err := marshalOptionalMap(item.FinalPayload, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action final_payload: %w", err)
	}
	resultStr, err := marshalOptionalMap(item.Result, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action result: %w", err)
	}
	var dueArg any
	if item.DueAt != nil && !item.DueAt.IsZero() {
		dueArg = item.DueAt.UTC()
	}
	now := time.Now().UTC()

	var rowsAffected int64
	err = s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(ctx, `
			UPDATE brain_action_items
			SET thread_id = CASE WHEN ? != '' THEN ? ELSE thread_id END,
				flow_run_id = CASE WHEN ? != '' THEN ? ELSE flow_run_id END,
				source_node_id = CASE WHEN ? != '' THEN ? ELSE source_node_id END,
				kind = CASE WHEN ? != '' THEN ? ELSE kind END,
				policy = CASE WHEN ? != '' THEN ? ELSE policy END,
				status = CASE WHEN ? != '' THEN ? ELSE status END,
				title = ?,
				rationale = ?,
				confidence = ?,
				blast_radius = ?,
				payload_json = ?,
				final_payload_json = ?,
				result_json = ?,
				due_at = ?,
				updated_at = ?
			WHERE id = ?
		`,
			strings.TrimSpace(item.ThreadID), strings.TrimSpace(item.ThreadID),
			strings.TrimSpace(item.FlowRunID), strings.TrimSpace(item.FlowRunID),
			strings.TrimSpace(item.SourceNodeID), strings.TrimSpace(item.SourceNodeID),
			strings.TrimSpace(item.Kind), strings.TrimSpace(item.Kind),
			strings.TrimSpace(item.Policy), strings.TrimSpace(item.Policy),
			strings.TrimSpace(item.Status), strings.TrimSpace(item.Status),
			item.Title,
			item.Rationale,
			item.Confidence,
			item.BlastRadius,
			payloadStr,
			finalPayloadStr,
			resultStr,
			dueArg,
			now,
			item.ID,
		)
		if execErr != nil {
			return execErr
		}
		rowsAffected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if rowsAffected == 0 {
		return nil, l1store.ErrNotFound
	}
	return s.GetActionItem(ctx, item.ID)
}

// RecoverInterruptedActions transitions any in-flight "executing" ActionItems left over
// from an interrupted process or canceled request into "failed", merging an error and
// interrupted=true marker into result_json, and returns the count of recovered rows.
func (s *Store) RecoverInterruptedActions(ctx context.Context, reason string) (int, error) {
	errMsg := strings.TrimSpace(reason)
	if errMsg == "" {
		errMsg = "action execution interrupted"
	}

	var recovered int
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(
			ctx,
			`SELECT id, result_json FROM brain_action_items WHERE status = ?`,
			ActionStatusExecuting,
		)
		if err != nil {
			return err
		}

		type targetRow struct {
			id         string
			resultJSON string
		}
		var targets []targetRow
		for rows.Next() {
			var tr targetRow
			if err := rows.Scan(&tr.id, &tr.resultJSON); err != nil {
				_ = rows.Close()
				return err
			}
			targets = append(targets, tr)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		now := time.Now().UTC()
		for _, tr := range targets {
			resMap := map[string]any{}
			if strings.TrimSpace(tr.resultJSON) != "" {
				_ = json.Unmarshal([]byte(tr.resultJSON), &resMap)
			}
			if resMap == nil {
				resMap = map[string]any{}
			}
			resMap["error"] = errMsg
			resMap["interrupted"] = true
			resMap["interrupted_at"] = now.Format(time.RFC3339)
			resBytes, mErr := json.Marshal(resMap)
			if mErr != nil {
				return mErr
			}

			res, execErr := tx.ExecContext(
				ctx,
				`UPDATE brain_action_items SET status = ?, result_json = ?, updated_at = ? WHERE id = ? AND status = ?`,
				ActionStatusFailed,
				string(resBytes),
				now,
				tr.id,
				ActionStatusExecuting,
			)
			if execErr != nil {
				return execErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				recovered += int(n)
			}
		}
		return nil
	})
	return recovered, err
}

// ClaimActionForExecution atomically transitions an ActionItem from one of eligibleStatuses
// (defaulting to pending_oversee and failed, plus expired "executing" claims older than
// ActionClaimTTL) into "executing".
// Returns (currentItem, ErrActionStateConflict) when the item exists in an ineligible status,
// or (nil, store.ErrNotFound) when the item does not exist.
func (s *Store) ClaimActionForExecution(ctx context.Context, id string, eligibleStatuses ...string) (*ActionItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}

	allowed := make([]string, 0, len(eligibleStatuses))
	for _, st := range eligibleStatuses {
		if trimmed := strings.TrimSpace(st); trimmed != "" {
			allowed = append(allowed, trimmed)
		}
	}
	if len(allowed) == 0 {
		allowed = []string{ActionStatusPendingOversee, ActionStatusFailed}
	}
	ttl := s.effectiveActionClaimTTL()

	var claimed *ActionItem
	var conflictCur *ActionItem
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cur, sErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if errors.Is(sErr, sql.ErrNoRows) {
			return l1store.ErrNotFound
		}
		if sErr != nil {
			return sErr
		}

		now := time.Now().UTC()
		isAllowed := false
		for _, a := range allowed {
			if cur.Status == a {
				isAllowed = true
				break
			}
		}
		if !isAllowed && cur.Status == ActionStatusExecuting && !cur.UpdatedAt.IsZero() && now.Sub(cur.UpdatedAt) >= ttl {
			isAllowed = true
		}
		if !isAllowed {
			conflictCur = cur
			return ErrActionStateConflict
		}

		// Guarantee strictly monotonic updated_at so CAS lease tokens always advance on re-claim.
		if !cur.UpdatedAt.IsZero() && !now.After(cur.UpdatedAt) {
			now = cur.UpdatedAt.Add(time.Nanosecond)
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE brain_action_items SET status = ?, updated_at = ? WHERE id = ? AND status = ?`,
			ActionStatusExecuting,
			now,
			id,
			cur.Status,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			conflictCur = cur
			return ErrActionStateConflict
		}

		updated, uErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if uErr != nil {
			return uErr
		}
		claimed = updated
		return nil
	})
	if errors.Is(err, ErrActionStateConflict) {
		return conflictCur, ErrActionStateConflict
	}
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// FinalizeActionExecution atomically saves the terminal state ("executed", "failed", "watching", etc.)
// of an ActionItem that is currently in "executing" and matches expectedUpdatedAt (when non-zero).
// If another worker/request already recovered, rejected, or re-claimed the item, it returns
// (currentItem, ErrActionStateConflict) without overwriting the newer state.
func (s *Store) FinalizeActionExecution(ctx context.Context, item ActionItem, expectedUpdatedAt time.Time) (*ActionItem, error) {
	id := strings.TrimSpace(item.ID)
	if id == "" {
		return nil, l1store.ErrNotFound
	}

	nextStatus := strings.TrimSpace(item.Status)
	if nextStatus == "" {
		nextStatus = ActionStatusExecuted
	}
	finalPayloadStr, err := marshalOptionalMap(item.FinalPayload, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action final_payload: %w", err)
	}
	resultStr, err := marshalOptionalMap(item.Result, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action result: %w", err)
	}
	var dueArg any
	if item.DueAt != nil && !item.DueAt.IsZero() {
		dueArg = item.DueAt.UTC()
	}

	var finalized *ActionItem
	var conflictCur *ActionItem
	err = s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cur, sErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if errors.Is(sErr, sql.ErrNoRows) {
			return l1store.ErrNotFound
		}
		if sErr != nil {
			return sErr
		}

		if cur.Status != ActionStatusExecuting {
			conflictCur = cur
			return ErrActionStateConflict
		}
		if !expectedUpdatedAt.IsZero() && !cur.UpdatedAt.Equal(expectedUpdatedAt) {
			conflictCur = cur
			return ErrActionStateConflict
		}

		now := time.Now().UTC()
		if !cur.UpdatedAt.IsZero() && !now.After(cur.UpdatedAt) {
			now = cur.UpdatedAt.Add(time.Nanosecond)
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE brain_action_items
			 SET status = ?, final_payload_json = ?, result_json = ?, due_at = ?, updated_at = ?
			 WHERE id = ? AND status = ?`,
			nextStatus,
			finalPayloadStr,
			resultStr,
			dueArg,
			now,
			id,
			ActionStatusExecuting,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			conflictCur = cur
			return ErrActionStateConflict
		}

		updated, uErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if uErr != nil {
			return uErr
		}
		finalized = updated
		return nil
	})
	if errors.Is(err, ErrActionStateConflict) {
		return conflictCur, ErrActionStateConflict
	}
	if err != nil {
		return nil, err
	}
	return finalized, nil
}

// RejectActionOptions configures optional metadata recorded when rejecting or dismissing an ActionItem.
type RejectActionOptions struct {
	Reason      string
	DismissOnly bool
	RuleSaved   bool
}

// RejectActionItemAtomic atomically transitions an ActionItem from pending_oversee, failed,
// or an expired "executing" lease (>= ActionClaimTTL) into "rejected", merging rejected_reason
// into result_json. Returns (currentItem, ErrActionStateConflict) if the item is in any other status.
func (s *Store) RejectActionItemAtomic(ctx context.Context, id, reason string) (*ActionItem, error) {
	return s.RejectActionItemWithOptions(ctx, id, RejectActionOptions{Reason: reason})
}

// RejectActionItemWithOptions atomically transitions an ActionItem from pending_oversee, failed,
// or an expired "executing" lease (>= ActionClaimTTL) into "rejected", recording reason and optional
// dismiss/calibration flags in result_json.
func (s *Store) RejectActionItemWithOptions(ctx context.Context, id string, opts RejectActionOptions) (*ActionItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	reason := strings.TrimSpace(opts.Reason)
	ttl := s.effectiveActionClaimTTL()

	var rejected *ActionItem
	var conflictCur *ActionItem
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cur, sErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if errors.Is(sErr, sql.ErrNoRows) {
			return l1store.ErrNotFound
		}
		if sErr != nil {
			return sErr
		}

		now := time.Now().UTC()
		isExpiredExecuting := cur.Status == ActionStatusExecuting && !cur.UpdatedAt.IsZero() && now.Sub(cur.UpdatedAt) >= ttl
		if cur.Status != ActionStatusPendingOversee && cur.Status != ActionStatusFailed && !isExpiredExecuting {
			conflictCur = cur
			return ErrActionStateConflict
		}
		if !cur.UpdatedAt.IsZero() && !now.After(cur.UpdatedAt) {
			now = cur.UpdatedAt.Add(time.Nanosecond)
		}

		resMap := make(map[string]any, len(cur.Result)+4)
		for k, v := range cur.Result {
			resMap[k] = v
		}
		resMap["rejected_reason"] = reason
		resMap["rejected_at"] = now.Format(time.RFC3339)
		if opts.DismissOnly {
			resMap["dismissed"] = true
		}
		if opts.RuleSaved {
			resMap["rule_saved"] = true
		}
		resStr, mErr := marshalOptionalMap(resMap, false)
		if mErr != nil {
			return fmt.Errorf("marshal rejected action result: %w", mErr)
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE brain_action_items SET status = ?, result_json = ?, updated_at = ? WHERE id = ? AND status = ?`,
			ActionStatusRejected,
			resStr,
			now,
			id,
			cur.Status,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			conflictCur = cur
			return ErrActionStateConflict
		}

		updated, uErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if uErr != nil {
			return uErr
		}
		rejected = updated
		return nil
	})
	if errors.Is(err, ErrActionStateConflict) {
		return conflictCur, ErrActionStateConflict
	}
	if err != nil {
		return nil, err
	}
	return rejected, nil
}

// MarkActionRuleSaved records rule_saved=true in result_json for an existing ActionItem
// after its calibration rule has been persisted to calibration_rules.md.
func (s *Store) MarkActionRuleSaved(ctx context.Context, id string) (*ActionItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	var updated *ActionItem
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cur, sErr := scanActionItem(tx.QueryRowContext(
			ctx,
			`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE id = ?`,
			id,
		))
		if errors.Is(sErr, sql.ErrNoRows) {
			return l1store.ErrNotFound
		}
		if sErr != nil {
			return sErr
		}
		now := time.Now().UTC()
		if !cur.UpdatedAt.IsZero() && !now.After(cur.UpdatedAt) {
			now = cur.UpdatedAt.Add(time.Nanosecond)
		}
		resMap := make(map[string]any, len(cur.Result)+1)
		for k, v := range cur.Result {
			resMap[k] = v
		}
		resMap["rule_saved"] = true
		resStr, mErr := marshalOptionalMap(resMap, false)
		if mErr != nil {
			return fmt.Errorf("marshal action result: %w", mErr)
		}
		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE brain_action_items SET result_json = ?, updated_at = ? WHERE id = ?`,
			resStr,
			now,
			id,
		); execErr != nil {
			return execErr
		}
		cur.Result = resMap
		cur.UpdatedAt = now
		updated = cur
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// ReplacePendingActionsOptions configures atomic replacement of pending_oversee ActionItems
// for a thread when a live FlowRun completes.
type ReplacePendingActionsOptions struct {
	ThreadID          string
	FlowRunID         string
	SupersedePrior    bool
	SupersedeReason   string
	AnalyzedMessageTS string
}

// ReplacePendingActionsForThread atomically supersedes prior pending_oversee items on opts.ThreadID
// and inserts newItems inside a single write transaction so cancellations or insert failures never
// drop existing pending work. If a newer operator (is_self) message was persisted after
// opts.AnalyzedMessageTS while the flow was running, stale slack_reply/slack_reaction drafts are
// omitted atomically inside the same transaction.
func (s *Store) ReplacePendingActionsForThread(
	ctx context.Context,
	opts ReplacePendingActionsOptions,
	newItems []ActionItem,
) (persisted []ActionItem, superseded []ActionItem, err error) {
	threadID := strings.TrimSpace(opts.ThreadID)
	flowRunID := strings.TrimSpace(opts.FlowRunID)
	reason := strings.TrimSpace(opts.SupersedeReason)
	analyzedTS := strings.TrimSpace(opts.AnalyzedMessageTS)

	err = s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// 1. Check whether a newer operator (is_self) message committed while the flow ran.
		skipStaleReplies := false
		if threadID != "" {
			msgRows, mErr := tx.QueryContext(
				ctx,
				`SELECT message_ts, is_self FROM brain_slack_messages WHERE thread_id = ?`,
				threadID,
			)
			if mErr != nil {
				return mErr
			}
			var newestTS string
			var newestIsSelf bool
			hasMsg := false
			for msgRows.Next() {
				var ts string
				var isSelfInt int
				if sErr := msgRows.Scan(&ts, &isSelfInt); sErr != nil {
					_ = msgRows.Close()
					return sErr
				}
				if !hasMsg || CompareSlackTS(ts, newestTS) > 0 {
					newestTS = ts
					newestIsSelf = isSelfInt != 0
					hasMsg = true
				}
			}
			if rErr := msgRows.Err(); rErr != nil {
				_ = msgRows.Close()
				return rErr
			}
			_ = msgRows.Close()

			if hasMsg && newestIsSelf && (analyzedTS == "" || CompareSlackTS(newestTS, analyzedTS) > 0) {
				skipStaleReplies = true
			}
		}

		// 2. Supersede prior pending_oversee items on threadID (within this same transaction).
		if opts.SupersedePrior && threadID != "" {
			sup, sErr := supersedePendingActionsTx(ctx, tx, threadID, flowRunID, nil, reason)
			if sErr != nil {
				return sErr
			}
			superseded = sup
		}

		// 3. Insert surviving replacement items in this same transaction.
		persisted = make([]ActionItem, 0, len(newItems))
		for _, item := range newItems {
			if skipStaleReplies && (item.Kind == ActionKindSlackReply || item.Kind == ActionKindSlackReaction || item.Kind == ActionKindGitHubComment) {
				continue
			}
			saved, iErr := insertActionItemTx(ctx, tx, item)
			if iErr != nil {
				return iErr
			}
			persisted = append(persisted, *saved)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return persisted, superseded, nil
}

func insertActionItemTx(ctx context.Context, tx *sql.Tx, item ActionItem) (*ActionItem, error) {
	item.ID = strings.TrimSpace(item.ID)
	if item.ID == "" {
		item.ID = newPrefixedID("act")
	}
	item.ThreadID = strings.TrimSpace(item.ThreadID)
	item.FlowRunID = strings.TrimSpace(item.FlowRunID)
	item.SourceNodeID = strings.TrimSpace(item.SourceNodeID)
	item.Kind = strings.TrimSpace(item.Kind)
	if item.Kind == "" {
		return nil, errors.New("action item kind is required")
	}
	item.Policy = strings.TrimSpace(item.Policy)
	if item.Policy == "" {
		item.Policy = ActionPolicyOversee
	}
	item.Status = strings.TrimSpace(item.Status)
	if item.Status == "" {
		item.Status = ActionStatusPendingOversee
	}
	if item.Payload == nil {
		item.Payload = map[string]any{}
	}
	now := time.Now().UTC()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	} else {
		item.CreatedAt = item.CreatedAt.UTC()
	}
	if item.UpdatedAt.IsZero() {
		item.UpdatedAt = item.CreatedAt
	} else {
		item.UpdatedAt = item.UpdatedAt.UTC()
	}

	payloadStr, err := marshalOptionalMap(item.Payload, true)
	if err != nil {
		return nil, fmt.Errorf("marshal action payload: %w", err)
	}
	finalPayloadStr, err := marshalOptionalMap(item.FinalPayload, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action final_payload: %w", err)
	}
	resultStr, err := marshalOptionalMap(item.Result, false)
	if err != nil {
		return nil, fmt.Errorf("marshal action result: %w", err)
	}
	var dueArg any
	if item.DueAt != nil && !item.DueAt.IsZero() {
		dueArg = item.DueAt.UTC()
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO brain_action_items (
			id, thread_id, flow_run_id, source_node_id, kind, policy, status,
			title, rationale, confidence, blast_radius,
			payload_json, final_payload_json, result_json, due_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		item.ID,
		item.ThreadID,
		item.FlowRunID,
		item.SourceNodeID,
		item.Kind,
		item.Policy,
		item.Status,
		item.Title,
		item.Rationale,
		item.Confidence,
		item.BlastRadius,
		payloadStr,
		finalPayloadStr,
		resultStr,
		dueArg,
		item.CreatedAt,
		item.UpdatedAt,
	); err != nil {
		return nil, err
	}
	cp := item
	return &cp, nil
}

func supersedePendingActionsTx(
	ctx context.Context,
	tx *sql.Tx,
	threadID string,
	excludeFlowRunID string,
	kinds []string,
	reason string,
) ([]ActionItem, error) {
	var cleanKinds []string
	for _, k := range kinds {
		if tk := strings.TrimSpace(k); tk != "" {
			cleanKinds = append(cleanKinds, tk)
		}
	}

	where := []string{"thread_id = ?", "status = ?"}
	args := []any{threadID, ActionStatusPendingOversee}
	if excludeFlowRunID != "" {
		where = append(where, "flow_run_id != ?")
		args = append(args, excludeFlowRunID)
	}
	if len(cleanKinds) > 0 {
		ph := make([]string, len(cleanKinds))
		for i, k := range cleanKinds {
			ph[i] = "?"
			args = append(args, k)
		}
		where = append(where, "kind IN ("+strings.Join(ph, ",")+")")
	}

	rows, qErr := tx.QueryContext(
		ctx,
		`SELECT `+actionItemSelectCols+` FROM brain_action_items WHERE `+strings.Join(where, " AND "),
		args...,
	)
	if qErr != nil {
		return nil, qErr
	}
	var targets []ActionItem
	for rows.Next() {
		it, sErr := scanActionItem(rows)
		if sErr != nil {
			_ = rows.Close()
			return nil, sErr
		}
		targets = append(targets, *it)
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, rErr
	}
	_ = rows.Close()

	if len(targets) == 0 {
		return nil, nil
	}

	now := time.Now().UTC()
	updatedItems := make([]ActionItem, 0, len(targets))
	for _, cur := range targets {
		ts := now
		if !cur.UpdatedAt.IsZero() && !ts.After(cur.UpdatedAt) {
			ts = cur.UpdatedAt.Add(time.Nanosecond)
		}
		resMap := make(map[string]any, len(cur.Result)+2)
		for k, v := range cur.Result {
			resMap[k] = v
		}
		if reason != "" {
			resMap["superseded_reason"] = reason
		}
		resMap["superseded_at"] = ts.Format(time.RFC3339)
		resStr, mErr := marshalOptionalMap(resMap, false)
		if mErr != nil {
			return nil, fmt.Errorf("marshal superseded action result: %w", mErr)
		}
		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE brain_action_items SET status = ?, result_json = ?, updated_at = ? WHERE id = ? AND status = ?`,
			ActionStatusSuperseded,
			resStr,
			ts,
			cur.ID,
			ActionStatusPendingOversee,
		); execErr != nil {
			return nil, execErr
		}
		cur.Status = ActionStatusSuperseded
		cur.Result = resMap
		cur.UpdatedAt = ts
		updatedItems = append(updatedItems, cur)
	}
	return updatedItems, nil
}

// SupersedePendingActionsForThread atomically transitions matching pending_oversee ActionItems
// on threadID into "superseded" so newer flow runs or operator replies do not pile up stale drafts.
// If excludeFlowRunID is non-empty, items created by that flow run are preserved.
// If kinds is non-empty, only items matching one of those kinds are superseded.
func (s *Store) SupersedePendingActionsForThread(
	ctx context.Context,
	threadID string,
	excludeFlowRunID string,
	kinds []string,
	reason string,
) ([]ActionItem, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, nil
	}
	excludeFlowRunID = strings.TrimSpace(excludeFlowRunID)
	reason = strings.TrimSpace(reason)

	var updatedItems []ActionItem
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		items, sErr := supersedePendingActionsTx(ctx, tx, threadID, excludeFlowRunID, kinds, reason)
		if sErr != nil {
			return sErr
		}
		updatedItems = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updatedItems, nil
}

// ListActionItems returns ActionItems matching f, prioritizing pending_oversee items
// and ordering newest-first.
func (s *Store) ListActionItems(ctx context.Context, f ActionItemFilter) ([]ActionItem, error) {
	var where []string
	var args []any

	if tid := strings.TrimSpace(f.ThreadID); tid != "" {
		where = append(where, "thread_id = ?")
		args = append(args, tid)
	}
	if frid := strings.TrimSpace(f.FlowRunID); frid != "" {
		where = append(where, "flow_run_id = ?")
		args = append(args, frid)
	}
	if st := strings.TrimSpace(f.Status); st != "" && !strings.EqualFold(st, "all") {
		if strings.Contains(st, ",") {
			parts := strings.Split(st, ",")
			var clean []string
			for _, p := range parts {
				if tp := strings.TrimSpace(p); tp != "" {
					clean = append(clean, tp)
				}
			}
			if len(clean) > 0 {
				placeholders := make([]string, len(clean))
				for i, c := range clean {
					placeholders[i] = "?"
					args = append(args, c)
				}
				where = append(where, "status IN ("+strings.Join(placeholders, ",")+")")
			}
		} else {
			where = append(where, "status = ?")
			args = append(args, st)
		}
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 200
	} else if limit > 1000 {
		limit = 1000
	}

	query := `SELECT ` + actionItemSelectCols + ` FROM brain_action_items`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY CASE WHEN status IN ('pending_oversee', 'failed') THEN 0 ELSE 1 END ASC, created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ActionItem, 0)
	for rows.Next() {
		item, err := scanActionItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

// PendingOverseeCount returns the total number of action items awaiting operator Oversee
// on active (non-orphaned) threads.
func (s *Store) PendingOverseeCount(ctx context.Context) (int, error) {
	var count int
	err := s.base.DB().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM brain_action_items
		 WHERE status = ?
		   AND (thread_id = '' OR EXISTS (SELECT 1 FROM brain_slack_threads t WHERE t.id = brain_action_items.thread_id))`,
		ActionStatusPendingOversee,
	).Scan(&count)
	return count, err
}

// ResolveOpenItemsForThread marks any open (pending_oversee, watching, or active followup_watch)
// ActionItems on threadID as "resolved", recording reason in result_json, and returns the resolved count.
func (s *Store) ResolveOpenItemsForThread(ctx context.Context, threadID, reason string) (int, error) {
	return s.ResolveOpenItemsForThreadExcludingRun(ctx, threadID, "", reason)
}

// ResolveOpenItemsForThreadExcludingRun marks any open (pending_oversee, watching, or active
// followup_watch) ActionItems on threadID as "resolved" while preserving items belonging to
// excludeFlowRunID (when non-empty), so a resolve_items action does not sweep fresh sibling
// drafts emitted in the same flow run.
func (s *Store) ResolveOpenItemsForThreadExcludingRun(ctx context.Context, threadID, excludeFlowRunID, reason string) (int, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return 0, nil
	}
	excludeFlowRunID = strings.TrimSpace(excludeFlowRunID)
	reason = strings.TrimSpace(reason)

	var resolvedCount int
	err := s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		query := `
			SELECT id, result_json
			FROM brain_action_items
			WHERE thread_id = ?
			  AND (
				status IN (?, ?)
				OR (kind = ? AND status = ?)
			  )
		`
		args := []any{
			threadID,
			ActionStatusPendingOversee,
			ActionStatusWatching,
			ActionKindFollowupWatch,
			ActionStatusExecuted,
		}
		if excludeFlowRunID != "" {
			query += ` AND flow_run_id != ?`
			args = append(args, excludeFlowRunID)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}

		type targetRow struct {
			id         string
			resultJSON string
		}
		var targets []targetRow
		for rows.Next() {
			var tr targetRow
			if err := rows.Scan(&tr.id, &tr.resultJSON); err != nil {
				_ = rows.Close()
				return err
			}
			targets = append(targets, tr)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		now := time.Now().UTC()
		for _, tr := range targets {
			resMap := map[string]any{}
			if strings.TrimSpace(tr.resultJSON) != "" {
				_ = json.Unmarshal([]byte(tr.resultJSON), &resMap)
			}
			if resMap == nil {
				resMap = map[string]any{}
			}
			if reason != "" {
				resMap["resolved_reason"] = reason
			}
			resMap["resolved_at"] = now.Format(time.RFC3339)
			resBytes, _ := json.Marshal(resMap)

			if _, err := tx.ExecContext(ctx, `
				UPDATE brain_action_items
				SET status = ?, result_json = ?, updated_at = ?
				WHERE id = ?
			`, ActionStatusResolved, string(resBytes), now, tr.id); err != nil {
				return err
			}
			resolvedCount++
		}
		return nil
	})
	return resolvedCount, err
}

// ThreadBrainSummaries computes per-thread cognitive status, pending Oversee counts,
// and 1:1 Open Litchi Workspace links for the given threadIDs.
func (s *Store) ThreadBrainSummaries(ctx context.Context, threadIDs []string) (map[string]ThreadBrainSummary, error) {
	out := make(map[string]ThreadBrainSummary, len(threadIDs))
	if len(threadIDs) == 0 {
		return out, nil
	}

	uniqueIDs := make([]string, 0, len(threadIDs))
	for _, raw := range threadIDs {
		tid := strings.TrimSpace(raw)
		if tid == "" {
			continue
		}
		if _, exists := out[tid]; !exists {
			out[tid] = ThreadBrainSummary{}
			uniqueIDs = append(uniqueIDs, tid)
		}
	}
	if len(uniqueIDs) == 0 {
		return out, nil
	}

	type threadFlags struct {
		pendingOversee       int
		failedCount          int
		hasActiveWorkspace   bool
		hasWorkspaceRow      bool
		hasWatching          bool
		hasResolvedOrHandled bool
		hasLiveRun           bool
		linkedProjectID      string
		linkedEnvID          string
		linkedProjectSlug    string
		linkedRunID          string
	}
	flagsByThread := make(map[string]*threadFlags, len(uniqueIDs))
	for _, tid := range uniqueIDs {
		flagsByThread[tid] = &threadFlags{}
	}

	const batchSize = 250
	for start := 0; start < len(uniqueIDs); start += batchSize {
		end := start + batchSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		chunk := uniqueIDs[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		inClause := strings.Join(placeholders, ",")

		// 1. Linked 1:1 Thread Workspaces.
		wsRows, err := s.base.DB().QueryContext(
			ctx,
			`SELECT thread_id, project_id, project_slug, environment_id, last_run_id FROM brain_thread_workspaces WHERE thread_id IN (`+inClause+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for wsRows.Next() {
			var tid, projID, slug, envID, lastRunID string
			if err := wsRows.Scan(&tid, &projID, &slug, &envID, &lastRunID); err != nil {
				_ = wsRows.Close()
				return nil, err
			}
			if fl := flagsByThread[tid]; fl != nil {
				fl.hasWorkspaceRow = true
				fl.linkedProjectID = strings.TrimSpace(projID)
				fl.linkedEnvID = strings.TrimSpace(envID)
				fl.linkedProjectSlug = strings.TrimSpace(slug)
				fl.linkedRunID = strings.TrimSpace(lastRunID)
				if fl.linkedEnvID != "" || fl.linkedRunID != "" {
					fl.hasActiveWorkspace = true
				}
			}
		}
		if err := wsRows.Err(); err != nil {
			_ = wsRows.Close()
			return nil, err
		}
		_ = wsRows.Close()

		// 2. Action items per thread.
		actRows, err := s.base.DB().QueryContext(
			ctx,
			`SELECT thread_id, kind, status FROM brain_action_items WHERE thread_id IN (`+inClause+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for actRows.Next() {
			var tid, kind, status string
			if err := actRows.Scan(&tid, &kind, &status); err != nil {
				_ = actRows.Close()
				return nil, err
			}
			fl := flagsByThread[tid]
			if fl == nil {
				continue
			}
			switch status {
			case ActionStatusPendingOversee:
				fl.pendingOversee++
			case ActionStatusFailed:
				fl.failedCount++
			case ActionStatusWatching:
				fl.hasWatching = true
			case ActionStatusApproved, ActionStatusExecuting:
				if kind == ActionKindLitchiWorkspace {
					fl.hasActiveWorkspace = true
				} else {
					fl.hasResolvedOrHandled = true
				}
			case ActionStatusExecuted:
				if kind == ActionKindLitchiWorkspace {
					fl.hasActiveWorkspace = true
				} else if kind == ActionKindFollowupWatch {
					fl.hasWatching = true
				} else {
					fl.hasResolvedOrHandled = true
				}
			case ActionStatusResolved:
				fl.hasResolvedOrHandled = true
			}
		}
		if err := actRows.Err(); err != nil {
			_ = actRows.Close()
			return nil, err
		}
		_ = actRows.Close()

		// 3. Live flow runs per thread.
		liveArgs := make([]any, 0, len(args)+1)
		liveArgs = append(liveArgs, FlowRunModeLive)
		liveArgs = append(liveArgs, args...)
		runRows, err := s.base.DB().QueryContext(
			ctx,
			`SELECT DISTINCT thread_id FROM brain_flow_runs WHERE mode = ? AND thread_id IN (`+inClause+`)`,
			liveArgs...,
		)
		if err != nil {
			return nil, err
		}
		for runRows.Next() {
			var tid string
			if err := runRows.Scan(&tid); err != nil {
				_ = runRows.Close()
				return nil, err
			}
			if fl := flagsByThread[tid]; fl != nil {
				fl.hasLiveRun = true
			}
		}
		if err := runRows.Err(); err != nil {
			_ = runRows.Close()
			return nil, err
		}
		_ = runRows.Close()
	}

	for tid, fl := range flagsByThread {
		status := BrainThreadStatusNone
		switch {
		case fl.pendingOversee > 0:
			status = BrainThreadStatusPendingOversee
		case fl.failedCount > 0:
			status = BrainThreadStatusFailed
		case fl.hasActiveWorkspace:
			status = BrainThreadStatusActiveWorkspace
		case fl.hasWatching:
			status = BrainThreadStatusWatching
		case fl.hasResolvedOrHandled:
			status = BrainThreadStatusResolved
		case fl.hasLiveRun:
			status = BrainThreadStatusIgnored
		}
		fallback := BrainThreadStatusNone
		switch {
		case fl.pendingOversee > 0:
			fallback = BrainThreadStatusPendingOversee
		case fl.failedCount > 0:
			fallback = BrainThreadStatusFailed
		case fl.hasWatching:
			fallback = BrainThreadStatusWatching
		case fl.hasResolvedOrHandled:
			fallback = BrainThreadStatusResolved
		}
		out[tid] = ThreadBrainSummary{
			PendingOverseeCount: fl.pendingOversee,
			FailedActionCount:   fl.failedCount,
			BrainStatus:         status,
			FallbackBrainStatus: fallback,
			HasWorkspaceLink:    fl.hasWorkspaceRow,
			LinkedProjectID:     fl.linkedProjectID,
			LinkedEnvironmentID: fl.linkedEnvID,
			LinkedProjectSlug:   fl.linkedProjectSlug,
			LinkedRunID:         fl.linkedRunID,
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 4. brain_thread_workspaces
// ---------------------------------------------------------------------------

// ThreadWorkspace binds a Slack thread 1:1 to an Open Litchi Environment and its latest AgentRun.
type ThreadWorkspace struct {
	ThreadID      string    `json:"thread_id"`
	ProjectID     string    `json:"project_id"`
	ProjectSlug   string    `json:"project_slug"`
	EnvironmentID string    `json:"environment_id"`
	LastRunID     string    `json:"last_run_id"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

const threadWorkspaceSelectCols = `
	thread_id, project_id, project_slug, environment_id, last_run_id, created_at, updated_at
`

func scanThreadWorkspace(scanner interface{ Scan(dest ...any) error }) (*ThreadWorkspace, error) {
	var ws ThreadWorkspace
	var createdRaw, updatedRaw any
	if err := scanner.Scan(
		&ws.ThreadID,
		&ws.ProjectID,
		&ws.ProjectSlug,
		&ws.EnvironmentID,
		&ws.LastRunID,
		&createdRaw,
		&updatedRaw,
	); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	ws.CreatedAt = l1store.ParseSQLiteTime(createdRaw, now)
	ws.UpdatedAt = l1store.ParseSQLiteTime(updatedRaw, ws.CreatedAt)
	return &ws, nil
}

// GetThreadWorkspace returns the 1:1 Open Litchi workspace bound to threadID,
// or store.ErrNotFound when none exists.
func (s *Store) GetThreadWorkspace(ctx context.Context, threadID string) (*ThreadWorkspace, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+threadWorkspaceSelectCols+` FROM brain_thread_workspaces WHERE thread_id = ?`,
		threadID,
	)
	ws, err := scanThreadWorkspace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return ws, err
}

// UpsertThreadWorkspace creates or updates the 1:1 Open Litchi workspace binding for ws.ThreadID.
func (s *Store) UpsertThreadWorkspace(ctx context.Context, ws ThreadWorkspace) (*ThreadWorkspace, error) {
	ws.ThreadID = strings.TrimSpace(ws.ThreadID)
	if ws.ThreadID == "" {
		return nil, errors.New("thread_id is required")
	}
	ws.ProjectID = strings.TrimSpace(ws.ProjectID)
	ws.ProjectSlug = strings.TrimSpace(ws.ProjectSlug)
	ws.EnvironmentID = strings.TrimSpace(ws.EnvironmentID)
	ws.LastRunID = strings.TrimSpace(ws.LastRunID)

	now := time.Now().UTC()
	createdAt := ws.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	} else {
		createdAt = createdAt.UTC()
	}

	err := s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_thread_workspaces (
				thread_id, project_id, project_slug, environment_id, last_run_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(thread_id) DO UPDATE SET
				project_id = CASE WHEN excluded.project_id != '' THEN excluded.project_id ELSE brain_thread_workspaces.project_id END,
				project_slug = CASE WHEN excluded.project_slug != '' THEN excluded.project_slug ELSE brain_thread_workspaces.project_slug END,
				environment_id = CASE WHEN excluded.environment_id != '' THEN excluded.environment_id ELSE brain_thread_workspaces.environment_id END,
				last_run_id = CASE WHEN excluded.last_run_id != '' THEN excluded.last_run_id ELSE brain_thread_workspaces.last_run_id END,
				updated_at = excluded.updated_at
		`,
			ws.ThreadID,
			ws.ProjectID,
			ws.ProjectSlug,
			ws.EnvironmentID,
			ws.LastRunID,
			createdAt,
			now,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetThreadWorkspace(ctx, ws.ThreadID)
}

// DeleteThreadWorkspace removes the 1:1 Open Litchi workspace binding for threadID idempotently.
func (s *Store) DeleteThreadWorkspace(ctx context.Context, threadID string) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	return s.base.WithWriteLock(func() error {
		_, err := s.base.DB().ExecContext(
			ctx,
			`DELETE FROM brain_thread_workspaces WHERE thread_id = ?`,
			threadID,
		)
		return err
	})
}

// ListThreadWorkspaces returns all 1:1 thread workspace bindings whose parent thread
// currently exists in brain_slack_threads, ordered newest-updated first.
func (s *Store) ListThreadWorkspaces(ctx context.Context) ([]ThreadWorkspace, error) {
	return s.ListThreadWorkspacesByScope(ctx, "", "")
}

// ListThreadWorkspacesByScope returns 1:1 thread workspace bindings for active threads,
// optionally constrained by thread profile and/or source ("slack" | "github").
func (s *Store) ListThreadWorkspacesByScope(ctx context.Context, profile, source string) ([]ThreadWorkspace, error) {
	var clauses []string
	var args []any

	src := strings.ToLower(strings.TrimSpace(source))
	if src != "" && src != "all" {
		clauses = append(clauses, "t.source = ?")
		args = append(args, src)
	}
	prof := strings.TrimSpace(profile)
	if strings.HasPrefix(strings.ToLower(prof), "source:") {
		sub := strings.ToLower(strings.TrimSpace(prof[len("source:"):]))
		if sub == ThreadSourceSlack || sub == ThreadSourceGitHub {
			clauses = append(clauses, "t.source = ?")
			args = append(args, sub)
		}
	} else if prof != "" && prof != "all" {
		clauses = append(clauses, "t.profile = ?")
		args = append(args, prof)
	}

	query := `
		SELECT w.thread_id, w.project_id, w.project_slug, w.environment_id, w.last_run_id, w.created_at, w.updated_at
		FROM brain_thread_workspaces w
		JOIN brain_slack_threads t ON t.id = w.thread_id
	`
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY w.updated_at DESC, w.thread_id ASC`

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ThreadWorkspace, 0)
	for rows.Next() {
		ws, err := scanThreadWorkspace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ws)
	}
	return out, rows.Err()
}

// FindThreadWorkspacesByEnvOrRun returns all 1:1 thread workspace bindings matching
// envID (when non-empty) or runID (when non-empty).
func (s *Store) FindThreadWorkspacesByEnvOrRun(ctx context.Context, envID, runID string) ([]ThreadWorkspace, error) {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	if envID == "" && runID == "" {
		return []ThreadWorkspace{}, nil
	}
	var clauses []string
	var args []any
	if envID != "" {
		clauses = append(clauses, "w.environment_id = ?")
		args = append(args, envID)
	}
	if runID != "" {
		clauses = append(clauses, "w.last_run_id = ?")
		args = append(args, runID)
	}

	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT w.thread_id, w.project_id, w.project_slug, w.environment_id, w.last_run_id, w.created_at, w.updated_at
		 FROM brain_thread_workspaces w
		 JOIN brain_slack_threads t ON t.id = w.thread_id
		 WHERE `+strings.Join(clauses, " OR ")+`
		 ORDER BY w.updated_at DESC, w.thread_id ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ThreadWorkspace, 0)
	for rows.Next() {
		ws, err := scanThreadWorkspace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ws)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// 5. brain_calibration_cases
// ---------------------------------------------------------------------------

// CalibrationCase stores a snapshot of an Oversee edit, rejection, or manual calibration note
// for regression replay in the Circuit Canvas.
type CalibrationCase struct {
	ID               string          `json:"id"`
	ThreadID         string          `json:"thread_id"`
	MessageTS        string          `json:"message_ts"`
	FlowID           string          `json:"flow_id"`
	ActionItemID     string          `json:"action_item_id"`
	Verdict          string          `json:"verdict"`
	ExpectedBehavior string          `json:"expected_behavior"`
	RuleAdded        string          `json:"rule_added"`
	MessagesSnapshot []ThreadMessage `json:"messages_snapshot"`
	CreatedAt        time.Time       `json:"created_at"`
}

const calibrationCaseSelectCols = `
	id, thread_id, message_ts, flow_id, action_item_id,
	verdict, expected_behavior, rule_added, messages_snapshot_json, created_at
`

func scanCalibrationCase(scanner interface{ Scan(dest ...any) error }) (*CalibrationCase, error) {
	var c CalibrationCase
	var snapshotJSON string
	var createdRaw any
	if err := scanner.Scan(
		&c.ID,
		&c.ThreadID,
		&c.MessageTS,
		&c.FlowID,
		&c.ActionItemID,
		&c.Verdict,
		&c.ExpectedBehavior,
		&c.RuleAdded,
		&snapshotJSON,
		&createdRaw,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(snapshotJSON) != "" {
		_ = json.Unmarshal([]byte(snapshotJSON), &c.MessagesSnapshot)
	}
	if c.MessagesSnapshot == nil {
		c.MessagesSnapshot = []ThreadMessage{}
	}
	c.CreatedAt = l1store.ParseSQLiteTime(createdRaw, time.Now().UTC())
	return &c, nil
}

// InsertCalibrationCase persists a CalibrationCase and returns the stored record.
func (s *Store) InsertCalibrationCase(ctx context.Context, c CalibrationCase) (*CalibrationCase, error) {
	c.ID = strings.TrimSpace(c.ID)
	if c.ID == "" {
		c.ID = newPrefixedID("cal")
	}
	c.ThreadID = strings.TrimSpace(c.ThreadID)
	c.MessageTS = strings.TrimSpace(c.MessageTS)
	c.FlowID = strings.TrimSpace(c.FlowID)
	c.ActionItemID = strings.TrimSpace(c.ActionItemID)
	c.Verdict = strings.TrimSpace(c.Verdict)
	if c.Verdict == "" {
		c.Verdict = "manual_note"
	}
	if c.MessagesSnapshot == nil {
		c.MessagesSnapshot = []ThreadMessage{}
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	} else {
		c.CreatedAt = c.CreatedAt.UTC()
	}

	snapBytes, err := json.Marshal(c.MessagesSnapshot)
	if err != nil {
		return nil, fmt.Errorf("marshal calibration messages_snapshot: %w", err)
	}

	err = s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_calibration_cases (
				id, thread_id, message_ts, flow_id, action_item_id,
				verdict, expected_behavior, rule_added, messages_snapshot_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			c.ID,
			c.ThreadID,
			c.MessageTS,
			c.FlowID,
			c.ActionItemID,
			c.Verdict,
			c.ExpectedBehavior,
			c.RuleAdded,
			string(snapBytes),
			c.CreatedAt,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetCalibrationCase(ctx, c.ID)
}

// GetCalibrationCase fetches a single CalibrationCase by ID, returning store.ErrNotFound if absent.
func (s *Store) GetCalibrationCase(ctx context.Context, id string) (*CalibrationCase, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+calibrationCaseSelectCols+` FROM brain_calibration_cases WHERE id = ?`,
		id,
	)
	c, err := scanCalibrationCase(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return c, err
}

// ListCalibrationCases returns saved CalibrationCases ordered newest-first.
// An optional positive limit may be supplied.
func (s *Store) ListCalibrationCases(ctx context.Context, limit ...int) ([]CalibrationCase, error) {
	maxRows := 200
	if len(limit) > 0 && limit[0] > 0 {
		maxRows = limit[0]
	}
	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT `+calibrationCaseSelectCols+` FROM brain_calibration_cases ORDER BY created_at DESC, rowid DESC LIMIT ?`,
		maxRows,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]CalibrationCase, 0)
	for rows.Next() {
		c, err := scanCalibrationCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// DeleteCalibrationCase deletes a CalibrationCase by ID, returning store.ErrNotFound if absent.
func (s *Store) DeleteCalibrationCase(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return l1store.ErrNotFound
	}
	var affected int64
	err := s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(
			ctx,
			`DELETE FROM brain_calibration_cases WHERE id = ?`,
			id,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return l1store.ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Internal Helpers
// ---------------------------------------------------------------------------

func newPrefixedID(prefix string) string {
	raw := strings.ReplaceAll(uuid.NewString(), "-", "")
	if len(raw) > 16 {
		raw = raw[:16]
	}
	return prefix + "_" + raw
}

func marshalOptionalMap(m map[string]any, emptyAsObject bool) (string, error) {
	if len(m) == 0 {
		if emptyAsObject {
			return "{}", nil
		}
		return "", nil
	}
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
