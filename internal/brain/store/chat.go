package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// ChatSession statuses.
const (
	ChatSessionStatusIdle    = "idle"
	ChatSessionStatusRunning = "running"
	ChatSessionStatusError   = "error"
)

// ChatMessage roles.
const (
	ChatRoleUser      = "user"
	ChatRoleAssistant = "assistant"
)

// WorkspaceMutation kinds & actions.
const (
	MutationKindAgent   = "agent"
	MutationKindContext = "context"

	MutationActionCreated = "created"
	MutationActionUpdated = "updated"
)

// ChatToolCall statuses.
const (
	ToolCallStatusRunning   = "running"
	ToolCallStatusCompleted = "completed"
	ToolCallStatusError     = "error"
)

// DraftDiff summarizes visual canvas changes applied by workflow_apply_draft.
type DraftDiff struct {
	AddedNodeIDs   []string `json:"added_node_ids"`
	UpdatedNodeIDs []string `json:"updated_node_ids"`
	RemovedNodeIDs []string `json:"removed_node_ids"`
	AddedEdgeIDs   []string `json:"added_edge_ids"`
	RemovedEdgeIDs []string `json:"removed_edge_ids"`
	Summary        string   `json:"summary"`
}

// Normalize ensures all slice fields on d are non-nil for clean JSON array serialization.
func (d *DraftDiff) Normalize() {
	if d == nil {
		return
	}
	if d.AddedNodeIDs == nil {
		d.AddedNodeIDs = []string{}
	}
	if d.UpdatedNodeIDs == nil {
		d.UpdatedNodeIDs = []string{}
	}
	if d.RemovedNodeIDs == nil {
		d.RemovedNodeIDs = []string{}
	}
	if d.AddedEdgeIDs == nil {
		d.AddedEdgeIDs = []string{}
	}
	if d.RemovedEdgeIDs == nil {
		d.RemovedEdgeIDs = []string{}
	}
}

// HasChanges reports whether d records at least one added, updated, or removed node or edge.
func (d DraftDiff) HasChanges() bool {
	return len(d.AddedNodeIDs) > 0 ||
		len(d.UpdatedNodeIDs) > 0 ||
		len(d.RemovedNodeIDs) > 0 ||
		len(d.AddedEdgeIDs) > 0 ||
		len(d.RemovedEdgeIDs) > 0
}

// WorkspaceMutation records a reversible disk edit to <brain-dir>/agents/*.yaml
// or <brain-dir>/context/*.md made during an assistant turn.
type WorkspaceMutation struct {
	Kind            string                `json:"kind"` // "agent" | "context"
	TargetID        string                `json:"target_id"`
	Action          string                `json:"action"` // "created" | "updated"
	Summary         string                `json:"summary,omitempty"`
	PreviousContent string                `json:"previous_content,omitempty"`
	ResultContent   *string               `json:"result_content,omitempty"`
	Reverted        bool                  `json:"reverted,omitempty"`
	Agent           *workspace.AgentSpec  `json:"agent,omitempty"`
	ContextDoc      *workspace.ContextDoc `json:"context_doc,omitempty"`
}

// ChatToolCall records a single MCP or direct tool invocation within an assistant turn.
type ChatToolCall struct {
	ID       string `json:"id"`
	CallID   string `json:"call_id"`
	Name     string `json:"name"`
	ToolName string `json:"tool_name"`
	Status   string `json:"status"` // "running" | "completed" | "error"
	Input    any    `json:"input,omitempty"`
	Output   any    `json:"output,omitempty"`
	IsError  bool   `json:"is_error,omitempty"`
}

// Normalize fills matching ID/CallID, Name/ToolName, and default Status fields.
func (tc *ChatToolCall) Normalize() {
	if tc == nil {
		return
	}
	tc.ID = strings.TrimSpace(tc.ID)
	tc.CallID = strings.TrimSpace(tc.CallID)
	if tc.ID == "" && tc.CallID != "" {
		tc.ID = tc.CallID
	} else if tc.CallID == "" && tc.ID != "" {
		tc.CallID = tc.ID
	}
	tc.Name = strings.TrimSpace(tc.Name)
	tc.ToolName = strings.TrimSpace(tc.ToolName)
	if tc.Name == "" && tc.ToolName != "" {
		tc.Name = tc.ToolName
	} else if tc.ToolName == "" && tc.Name != "" {
		tc.ToolName = tc.Name
	}
	tc.Status = strings.TrimSpace(tc.Status)
	if tc.Status == "" {
		if tc.IsError {
			tc.Status = ToolCallStatusError
		} else {
			tc.Status = ToolCallStatusCompleted
		}
	}
}

// ChatSession represents a persistent multi-turn Workflow Copilot conversation.
type ChatSession struct {
	ID                string              `json:"id"`
	FlowID            string              `json:"flow_id"`
	FlowRunID         string              `json:"flow_run_id,omitempty"`
	Title             string              `json:"title"`
	Harness           string              `json:"harness"`
	Model             string              `json:"model,omitempty"`
	Status            string              `json:"status"`
	ExternalSessionID string              `json:"external_session_id,omitempty"`
	DraftFlow         *workspace.FlowSpec `json:"draft_flow,omitempty"`
	DraftRev          int                 `json:"draft_rev"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// ChatSessionFilter constrains ListChatSessions queries.
type ChatSessionFilter struct {
	FlowID string
	Limit  int
}

// ChatMessage represents a persisted user or assistant message in a ChatSession.
type ChatMessage struct {
	ID                 string              `json:"id"`
	SessionID          string              `json:"session_id"`
	Role               string              `json:"role"`
	Content            string              `json:"content"`
	Thought            string              `json:"thought,omitempty"`
	ToolCalls          []ChatToolCall      `json:"tool_calls"`
	DraftDiff          *DraftDiff          `json:"draft_diff,omitempty"`
	WorkspaceMutations []WorkspaceMutation `json:"workspace_mutations"`
	CreatedAt          time.Time           `json:"created_at"`
}

const chatSessionSelectCols = `
	id, flow_id, flow_run_id, title, harness, model, status,
	external_session_id, draft_flow_json, draft_rev, created_at, updated_at
`

const chatMessageSelectCols = `
	id, session_id, role, content, thought,
	tool_calls_json, draft_diff_json, workspace_mutations_json, created_at
`

func scanChatSession(scanner interface{ Scan(dest ...any) error }) (*ChatSession, error) {
	var cs ChatSession
	var draftJSON string
	var createdRaw, updatedRaw any
	if err := scanner.Scan(
		&cs.ID,
		&cs.FlowID,
		&cs.FlowRunID,
		&cs.Title,
		&cs.Harness,
		&cs.Model,
		&cs.Status,
		&cs.ExternalSessionID,
		&draftJSON,
		&cs.DraftRev,
		&createdRaw,
		&updatedRaw,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(draftJSON) != "" {
		var flow workspace.FlowSpec
		if err := json.Unmarshal([]byte(draftJSON), &flow); err == nil {
			if flow.Nodes == nil {
				flow.Nodes = []workspace.NodeSpec{}
			}
			if flow.Edges == nil {
				flow.Edges = []workspace.EdgeSpec{}
			}
			cs.DraftFlow = &flow
		}
	}
	now := time.Now().UTC()
	cs.CreatedAt = l1store.ParseSQLiteTime(createdRaw, now)
	cs.UpdatedAt = l1store.ParseSQLiteTime(updatedRaw, cs.CreatedAt)
	return &cs, nil
}

func scanChatMessage(scanner interface{ Scan(dest ...any) error }) (*ChatMessage, error) {
	var msg ChatMessage
	var toolCallsJSON, draftDiffJSON, mutationsJSON string
	var createdRaw any
	if err := scanner.Scan(
		&msg.ID,
		&msg.SessionID,
		&msg.Role,
		&msg.Content,
		&msg.Thought,
		&toolCallsJSON,
		&draftDiffJSON,
		&mutationsJSON,
		&createdRaw,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(toolCallsJSON) != "" {
		_ = json.Unmarshal([]byte(toolCallsJSON), &msg.ToolCalls)
	}
	if msg.ToolCalls == nil {
		msg.ToolCalls = []ChatToolCall{}
	}
	for i := range msg.ToolCalls {
		msg.ToolCalls[i].Normalize()
	}

	if strings.TrimSpace(draftDiffJSON) != "" {
		var dd DraftDiff
		if err := json.Unmarshal([]byte(draftDiffJSON), &dd); err == nil {
			dd.Normalize()
			msg.DraftDiff = &dd
		}
	}

	if strings.TrimSpace(mutationsJSON) != "" {
		_ = json.Unmarshal([]byte(mutationsJSON), &msg.WorkspaceMutations)
	}
	if msg.WorkspaceMutations == nil {
		msg.WorkspaceMutations = []WorkspaceMutation{}
	}

	msg.CreatedAt = l1store.ParseSQLiteTime(createdRaw, time.Now().UTC())
	return &msg, nil
}

func marshalDraftFlowJSON(flow *workspace.FlowSpec) (string, error) {
	if flow == nil {
		return "", nil
	}
	cp := *flow
	if cp.Nodes == nil {
		cp.Nodes = []workspace.NodeSpec{}
	}
	if cp.Edges == nil {
		cp.Edges = []workspace.EdgeSpec{}
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return "", fmt.Errorf("marshal draft_flow: %w", err)
	}
	return string(b), nil
}

// CreateChatSession inserts a new ChatSession into brain_chat_sessions and returns the stored record.
func (s *Store) CreateChatSession(ctx context.Context, sess ChatSession) (*ChatSession, error) {
	sess.ID = strings.TrimSpace(sess.ID)
	if sess.ID == "" {
		sess.ID = newPrefixedID("cs")
	}
	sess.FlowID = strings.TrimSpace(sess.FlowID)
	sess.FlowRunID = strings.TrimSpace(sess.FlowRunID)
	sess.Title = strings.TrimSpace(sess.Title)
	if sess.Title == "" {
		sess.Title = "Nova conversa"
	}
	sess.Harness = strings.TrimSpace(sess.Harness)
	sess.Model = strings.TrimSpace(sess.Model)
	sess.Status = strings.TrimSpace(sess.Status)
	if sess.Status == "" {
		sess.Status = ChatSessionStatusIdle
	}
	sess.ExternalSessionID = strings.TrimSpace(sess.ExternalSessionID)
	if sess.DraftRev < 0 {
		sess.DraftRev = 0
	}

	now := time.Now().UTC()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	} else {
		sess.CreatedAt = sess.CreatedAt.UTC()
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	} else {
		sess.UpdatedAt = sess.UpdatedAt.UTC()
	}

	draftJSON, err := marshalDraftFlowJSON(sess.DraftFlow)
	if err != nil {
		return nil, err
	}

	err = s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_chat_sessions (
				id, flow_id, flow_run_id, title, harness, model, status,
				external_session_id, draft_flow_json, draft_rev, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			sess.ID,
			sess.FlowID,
			sess.FlowRunID,
			sess.Title,
			sess.Harness,
			sess.Model,
			sess.Status,
			sess.ExternalSessionID,
			draftJSON,
			sess.DraftRev,
			sess.CreatedAt,
			sess.UpdatedAt,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetChatSession(ctx, sess.ID)
}

// GetChatSession fetches a single ChatSession by ID, returning store.ErrNotFound when absent.
func (s *Store) GetChatSession(ctx context.Context, id string) (*ChatSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+chatSessionSelectCols+` FROM brain_chat_sessions WHERE id = ?`,
		id,
	)
	sess, err := scanChatSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return sess, err
}

// ListChatSessions lists ChatSessions matching filter ordered by updated_at DESC.
func (s *Store) ListChatSessions(ctx context.Context, filter ChatSessionFilter) ([]ChatSession, error) {
	var where []string
	var args []any

	if fid := strings.TrimSpace(filter.FlowID); fid != "" {
		where = append(where, "flow_id = ?")
		args = append(args, fid)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}

	query := `SELECT ` + chatSessionSelectCols + ` FROM brain_chat_sessions`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY updated_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.base.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChatSession, 0)
	for rows.Next() {
		sess, err := scanChatSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

// UpdateChatSession updates an existing ChatSession in brain_chat_sessions and returns the refreshed record.
func (s *Store) UpdateChatSession(ctx context.Context, sess ChatSession) (*ChatSession, error) {
	sess.ID = strings.TrimSpace(sess.ID)
	if sess.ID == "" {
		return nil, l1store.ErrNotFound
	}
	sess.FlowID = strings.TrimSpace(sess.FlowID)
	sess.FlowRunID = strings.TrimSpace(sess.FlowRunID)
	sess.Title = strings.TrimSpace(sess.Title)
	if sess.Title == "" {
		sess.Title = "Nova conversa"
	}
	sess.Harness = strings.TrimSpace(sess.Harness)
	sess.Model = strings.TrimSpace(sess.Model)
	sess.Status = strings.TrimSpace(sess.Status)
	if sess.Status == "" {
		sess.Status = ChatSessionStatusIdle
	}
	sess.ExternalSessionID = strings.TrimSpace(sess.ExternalSessionID)
	if sess.DraftRev < 0 {
		sess.DraftRev = 0
	}

	draftJSON, err := marshalDraftFlowJSON(sess.DraftFlow)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	var affected int64
	err = s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(ctx, `
			UPDATE brain_chat_sessions
			SET flow_id = ?,
				flow_run_id = ?,
				title = ?,
				harness = ?,
				model = ?,
				status = ?,
				external_session_id = ?,
				draft_flow_json = ?,
				draft_rev = ?,
				updated_at = ?
			WHERE id = ?
		`,
			sess.FlowID,
			sess.FlowRunID,
			sess.Title,
			sess.Harness,
			sess.Model,
			sess.Status,
			sess.ExternalSessionID,
			draftJSON,
			sess.DraftRev,
			now,
			sess.ID,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, l1store.ErrNotFound
	}
	return s.GetChatSession(ctx, sess.ID)
}

// UpdateChatSessionExternalID atomically updates only external_session_id (and updated_at)
// on id without overwriting concurrent draft_flow_json, draft_rev, or status changes.
func (s *Store) UpdateChatSessionExternalID(ctx context.Context, id, externalID string) (*ChatSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	externalID = strings.TrimSpace(externalID)
	now := time.Now().UTC()

	var affected int64
	err := s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(
			ctx,
			`UPDATE brain_chat_sessions SET external_session_id = ?, updated_at = ? WHERE id = ?`,
			externalID,
			now,
			id,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, l1store.ErrNotFound
	}
	return s.GetChatSession(ctx, id)
}

// UpdateChatSessionStatus atomically updates only status (and updated_at) on id
// without overwriting concurrent draft_flow_json, draft_rev, or external_session_id changes.
func (s *Store) UpdateChatSessionStatus(ctx context.Context, id, status string) (*ChatSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	status = strings.TrimSpace(status)
	if status == "" {
		status = ChatSessionStatusIdle
	}
	now := time.Now().UTC()

	var affected int64
	err := s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(
			ctx,
			`UPDATE brain_chat_sessions SET status = ?, updated_at = ? WHERE id = ?`,
			status,
			now,
			id,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, l1store.ErrNotFound
	}
	return s.GetChatSession(ctx, id)
}

// UpdateChatSessionDraft atomically updates draft_flow_json (incrementing draft_rev by 1
// and populating flow_id if previously empty) without clobbering status or external_session_id.
func (s *Store) UpdateChatSessionDraft(ctx context.Context, id, flowID string, draftFlow *workspace.FlowSpec) (*ChatSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	flowID = strings.TrimSpace(flowID)
	draftJSON, err := marshalDraftFlowJSON(draftFlow)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	var affected int64
	err = s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(ctx, `
			UPDATE brain_chat_sessions
			SET flow_id = CASE WHEN flow_id = '' AND ? != '' THEN ? ELSE flow_id END,
				draft_flow_json = ?,
				draft_rev = draft_rev + 1,
				updated_at = ?
			WHERE id = ?
		`,
			flowID,
			flowID,
			draftJSON,
			now,
			id,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, l1store.ErrNotFound
	}
	return s.GetChatSession(ctx, id)
}

// DeleteChatSession deletes a ChatSession (and its messages via ON DELETE CASCADE),
// returning store.ErrNotFound when absent.
func (s *Store) DeleteChatSession(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return l1store.ErrNotFound
	}
	var affected int64
	err := s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(
			ctx,
			`DELETE FROM brain_chat_sessions WHERE id = ?`,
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

// RecoverInterruptedChatSessions resets any sessions left in "running" state across a daemon restart back to "idle".
func (s *Store) RecoverInterruptedChatSessions(ctx context.Context) (int64, error) {
	var affected int64
	now := time.Now().UTC()
	err := s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(
			ctx,
			`UPDATE brain_chat_sessions SET status = ?, updated_at = ? WHERE status = ?`,
			ChatSessionStatusIdle,
			now,
			ChatSessionStatusRunning,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

func marshalChatMessageExtras(msg ChatMessage) (toolCallsJSON, draftDiffJSON, mutationsJSON string, err error) {
	tcs := msg.ToolCalls
	if tcs == nil {
		tcs = []ChatToolCall{}
	}
	normTCs := make([]ChatToolCall, len(tcs))
	copy(normTCs, tcs)
	for i := range normTCs {
		normTCs[i].Normalize()
	}
	tcBytes, err := json.Marshal(normTCs)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal chat tool_calls: %w", err)
	}

	if msg.DraftDiff != nil {
		dd := *msg.DraftDiff
		dd.Normalize()
		ddBytes, mErr := json.Marshal(dd)
		if mErr != nil {
			return "", "", "", fmt.Errorf("marshal chat draft_diff: %w", mErr)
		}
		draftDiffJSON = string(ddBytes)
	}

	muts := msg.WorkspaceMutations
	if muts == nil {
		muts = []WorkspaceMutation{}
	}
	mutBytes, err := json.Marshal(muts)
	if err != nil {
		return "", "", "", fmt.Errorf("marshal chat workspace_mutations: %w", err)
	}
	return string(tcBytes), draftDiffJSON, string(mutBytes), nil
}

// InsertChatMessage inserts a new ChatMessage into brain_chat_messages and touches
// the parent session's updated_at timestamp.
func (s *Store) InsertChatMessage(ctx context.Context, msg ChatMessage) (*ChatMessage, error) {
	msg.ID = strings.TrimSpace(msg.ID)
	if msg.ID == "" {
		msg.ID = newPrefixedID("cm")
	}
	msg.SessionID = strings.TrimSpace(msg.SessionID)
	if msg.SessionID == "" {
		return nil, errors.New("chat message session_id is required")
	}
	msg.Role = strings.TrimSpace(msg.Role)
	if msg.Role == "" {
		return nil, errors.New("chat message role is required")
	}
	now := time.Now().UTC()
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = now
	} else {
		msg.CreatedAt = msg.CreatedAt.UTC()
	}

	tcJSON, ddJSON, mutJSON, err := marshalChatMessageExtras(msg)
	if err != nil {
		return nil, err
	}

	err = s.base.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `
			INSERT INTO brain_chat_messages (
				id, session_id, role, content, thought,
				tool_calls_json, draft_diff_json, workspace_mutations_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			msg.ID,
			msg.SessionID,
			msg.Role,
			msg.Content,
			msg.Thought,
			tcJSON,
			ddJSON,
			mutJSON,
			msg.CreatedAt,
		); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(
			ctx,
			`UPDATE brain_chat_sessions SET updated_at = ? WHERE id = ?`,
			now,
			msg.SessionID,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetChatMessage(ctx, msg.ID)
}

// GetChatMessage fetches a single ChatMessage by ID, returning store.ErrNotFound when absent.
func (s *Store) GetChatMessage(ctx context.Context, id string) (*ChatMessage, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+chatMessageSelectCols+` FROM brain_chat_messages WHERE id = ?`,
		id,
	)
	msg, err := scanChatMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return msg, err
}

// ListChatMessages returns all ChatMessages for sessionID ordered chronologically.
func (s *Store) ListChatMessages(ctx context.Context, sessionID string) ([]ChatMessage, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return []ChatMessage{}, nil
	}
	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT `+chatMessageSelectCols+` FROM brain_chat_messages WHERE session_id = ? ORDER BY created_at ASC, rowid ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChatMessage, 0)
	for rows.Next() {
		msg, err := scanChatMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *msg)
	}
	return out, rows.Err()
}

// UpdateChatMessage updates content, thought, tool_calls, draft_diff, and workspace_mutations
// on an existing ChatMessage and returns the refreshed record.
func (s *Store) UpdateChatMessage(ctx context.Context, msg ChatMessage) (*ChatMessage, error) {
	msg.ID = strings.TrimSpace(msg.ID)
	if msg.ID == "" {
		return nil, l1store.ErrNotFound
	}

	tcJSON, ddJSON, mutJSON, err := marshalChatMessageExtras(msg)
	if err != nil {
		return nil, err
	}

	var affected int64
	err = s.base.WithWriteLock(func() error {
		res, execErr := s.base.DB().ExecContext(ctx, `
			UPDATE brain_chat_messages
			SET content = ?,
				thought = ?,
				tool_calls_json = ?,
				draft_diff_json = ?,
				workspace_mutations_json = ?
			WHERE id = ?
		`,
			msg.Content,
			msg.Thought,
			tcJSON,
			ddJSON,
			mutJSON,
			msg.ID,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, l1store.ErrNotFound
	}
	return s.GetChatMessage(ctx, msg.ID)
}
