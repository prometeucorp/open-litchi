package chat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// ErrSessionBusy indicates a ChatSession already has an in-flight assistant turn.
var ErrSessionBusy = errors.New("chat session already has an active turn")

// ErrMutationConflict indicates a workspace file was modified or reverted after the recorded edit.
var ErrMutationConflict = errors.New("workspace file was modified after this mutation")

// StreamSimulation carries the dry-run payload broadcast on "simulation_completed" events.
type StreamSimulation struct {
	Run             *brainstore.FlowRun     `json:"run"`
	ProposedActions []brainstore.ActionItem `json:"proposed_actions"`
}

// StreamEvent represents a real-time WebSocket chat_event notification emitted by Manager.
type StreamEvent struct {
	SessionID         string                        `json:"session_id"`
	FlowID            string                        `json:"flow_id,omitempty"`
	MessageID         string                        `json:"message_id,omitempty"`
	Type              string                        `json:"type"`
	Delta             string                        `json:"delta,omitempty"`
	ToolCall          *brainstore.ChatToolCall      `json:"tool_call,omitempty"`
	DraftFlow         *workspace.FlowSpec           `json:"draft_flow,omitempty"`
	DraftDiff         *brainstore.DraftDiff         `json:"draft_diff,omitempty"`
	WorkspaceMutation *brainstore.WorkspaceMutation `json:"workspace_mutation,omitempty"`
	Simulation        *StreamSimulation             `json:"simulation,omitempty"`
	Message           *brainstore.ChatMessage       `json:"message,omitempty"`
	Session           *brainstore.ChatSession       `json:"session,omitempty"`
	Error             string                        `json:"error,omitempty"`
}

// CreateSessionRequest configures POST /api/v1/brain/chat/sessions.
type CreateSessionRequest struct {
	FlowID    string              `json:"flow_id"`
	FlowRunID string              `json:"flow_run_id"`
	Title     string              `json:"title"`
	Harness   string              `json:"harness"`
	Model     string              `json:"model"`
	DraftFlow *workspace.FlowSpec `json:"draft_flow"`
}

// SendMessageRequest configures POST /api/v1/brain/chat/sessions/{id}/messages.
type SendMessageRequest struct {
	Content        string              `json:"content"`
	Harness        string              `json:"harness"`
	Model          *string             `json:"model"`
	DraftFlow      *workspace.FlowSpec `json:"draft_flow"`
	DraftRev       *int                `json:"draft_rev"`
	ActiveRunID    *string             `json:"active_run_id"`
	SelectedNodeID string              `json:"selected_node_id"`
}

// RevertMutationRequest configures POST /api/v1/brain/chat/sessions/{id}/revert-mutation.
type RevertMutationRequest struct {
	MessageID string `json:"message_id"`
	Kind      string `json:"kind"`
	TargetID  string `json:"target_id"`
}

// ManagerConfig wires persistence, workspace files, circuit simulation, harness provider,
// and real-time event streaming for the Workflow Copilot Manager.
type ManagerConfig struct {
	Store           *brainstore.Store
	Workspace       *workspace.Manager
	Engine          *circuit.Engine
	WorkspaceBridge circuit.WorkspaceBridge
	Provider        Provider
	LookupSecret    func(key string) (string, bool)
	OnStreamEvent   func(StreamEvent)
}

// Manager orchestrates multi-turn Workflow Copilot sessions, live harness lifecycles,
// mid-thread harness switching, and the in-process loopback HTTP MCP server.
type Manager struct {
	store        *brainstore.Store
	workspace    *workspace.Manager
	engine       *circuit.Engine
	bridge       circuit.WorkspaceBridge
	provider     Provider
	lookupSecret func(key string) (string, bool)
	onStream     func(StreamEvent)
	mcp          *MCPServer

	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	runtimes map[string]*sessionRuntime
}

type sessionRuntime struct {
	mu                    sync.Mutex
	sessionID             string
	mcpToken              string
	workdir               string
	liveSession           Session
	liveHarness           string
	liveModel             string
	lastExtID             string
	activeRunID           string
	selectedNodeID        string
	lastInspectedThreadID string
	startingTurn          bool
	activeTurn            *activeTurnState
}

type activeTurnState struct {
	mu               sync.Mutex
	msg              brainstore.ChatMessage
	stepStreamedText string
	stepHadDelta     bool
	turnErrText      string
	stopped          bool
	cancel           context.CancelFunc
	doneCh           chan struct{}
}

// NewManager initializes a Workflow Copilot Manager and binds its loopback HTTP MCP server.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("chat manager: store is required")
	}
	if cfg.Workspace == nil {
		return nil, errors.New("chat manager: workspace manager is required")
	}
	if cfg.Engine == nil {
		return nil, errors.New("chat manager: circuit engine is required")
	}
	prov := cfg.Provider
	if prov == nil {
		prov = NewRunnerFallbackProvider(nil)
	}
	mcpSrv, err := NewMCPServer()
	if err != nil {
		return nil, err
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &Manager{
		store:        cfg.Store,
		workspace:    cfg.Workspace,
		engine:       cfg.Engine,
		bridge:       cfg.WorkspaceBridge,
		provider:     prov,
		lookupSecret: cfg.LookupSecret,
		onStream:     cfg.OnStreamEvent,
		mcp:          mcpSrv,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		runtimes:     make(map[string]*sessionRuntime),
	}, nil
}

// MCPServer returns the in-process loopback HTTP MCP server.
func (m *Manager) MCPServer() *MCPServer {
	return m.mcp
}

// SessionMCPURL returns the active loopback Streamable HTTP MCP URL for sessionID,
// registering a scoped token if one is not active yet.
func (m *Manager) SessionMCPURL(ctx context.Context, sessionID string) (string, error) {
	sess, err := m.store.GetChatSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	rt, err := m.ensureRuntime(sess.ID, sess.FlowRunID)
	if err != nil {
		return "", err
	}
	rt.mu.Lock()
	token := rt.mcpToken
	rt.mu.Unlock()
	return m.mcp.SessionURL(token), nil
}

// Close interrupts all running turns, closes all live harness sessions, deletes
// ephemeral session workdirs, and shuts down the loopback MCP server.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	rts := make([]*sessionRuntime, 0, len(m.runtimes))
	for _, rt := range m.runtimes {
		rts = append(rts, rt)
	}
	m.runtimes = make(map[string]*sessionRuntime)
	m.mu.Unlock()

	m.baseCancel()

	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, rt := range rts {
		m.teardownRuntime(closeCtx, rt)
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}

	_ = m.mcp.Close()
}

func (m *Manager) emitStream(ev StreamEvent) {
	if m.onStream != nil {
		m.onStream(ev)
	}
}

// DetectHarnesses lists available coding-agent harnesses via the configured Provider.
func (m *Manager) DetectHarnesses(ctx context.Context) []HarnessInfo {
	if m == nil || m.provider == nil {
		return []HarnessInfo{}
	}
	list := m.provider.Detect(ctx)
	if list == nil {
		return []HarnessInfo{}
	}
	return list
}

func (m *Manager) pickDefaultHarness(ctx context.Context) string {
	harnesses := m.DetectHarnesses(ctx)
	for _, h := range harnesses {
		if h.Ready {
			return h.ID
		}
	}
	if len(harnesses) > 0 && strings.TrimSpace(harnesses[0].ID) != "" {
		return harnesses[0].ID
	}
	return HarnessClaude
}

// CreateSession initializes and persists a new Workflow Copilot ChatSession.
func (m *Manager) CreateSession(ctx context.Context, req CreateSessionRequest) (*brainstore.ChatSession, []brainstore.ChatMessage, error) {
	flowID := strings.TrimSpace(req.FlowID)
	draft := req.DraftFlow
	if draft != nil {
		norm := normalizeIncomingDraft(*draft, flowID)
		draft = &norm
		if flowID == "" {
			flowID = draft.ID
		}
	} else if flowID != "" {
		if diskFlow, err := m.workspace.GetFlow(flowID); err == nil && diskFlow != nil {
			draft = diskFlow
		}
	}

	harness := strings.TrimSpace(req.Harness)
	if harness == "" {
		harness = m.pickDefaultHarness(ctx)
	} else {
		harness = NormalizeHarness(harness)
	}

	sess, err := m.store.CreateChatSession(ctx, brainstore.ChatSession{
		FlowID:    flowID,
		FlowRunID: strings.TrimSpace(req.FlowRunID),
		Title:     strings.TrimSpace(req.Title),
		Harness:   harness,
		Model:     strings.TrimSpace(req.Model),
		Status:    brainstore.ChatSessionStatusIdle,
		DraftFlow: draft,
		DraftRev:  0,
	})
	if err != nil {
		return nil, nil, err
	}
	return sess, []brainstore.ChatMessage{}, nil
}

// ListSessions returns persisted ChatSessions matching filter.
func (m *Manager) ListSessions(ctx context.Context, filter brainstore.ChatSessionFilter) ([]brainstore.ChatSession, error) {
	return m.store.ListChatSessions(ctx, filter)
}

// GetSession returns a ChatSession and its chronological message history.
func (m *Manager) GetSession(ctx context.Context, id string) (*brainstore.ChatSession, []brainstore.ChatMessage, error) {
	sess, err := m.store.GetChatSession(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	msgs, err := m.store.ListChatMessages(ctx, sess.ID)
	if err != nil {
		return nil, nil, err
	}
	return sess, msgs, nil
}

// DeleteSession tears down any live harness process for id, deletes the session from SQLite
// idempotently (returning nil if already deleted), and emits a "session_deleted" stream event.
func (m *Manager) DeleteSession(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}

	var flowID string
	if existing, err := m.store.GetChatSession(ctx, id); err == nil && existing != nil {
		flowID = existing.FlowID
	}

	m.mu.Lock()
	rt := m.runtimes[id]
	delete(m.runtimes, id)
	m.mu.Unlock()

	if rt != nil {
		m.teardownRuntime(ctx, rt)
	}

	if err := m.store.DeleteChatSession(ctx, id); err != nil && !errors.Is(err, l1store.ErrNotFound) {
		return err
	}

	m.emitStream(StreamEvent{
		SessionID: id,
		FlowID:    flowID,
		Type:      "session_deleted",
	})
	return nil
}

// StopSession interrupts an active assistant turn on sessionID and resets status to "idle".
func (m *Manager) StopSession(ctx context.Context, sessionID string) (*brainstore.ChatSession, error) {
	sess, err := m.store.GetChatSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	rt := m.runtimes[sess.ID]
	m.mu.Unlock()

	if rt != nil {
		rt.mu.Lock()
		turn := rt.activeTurn
		live := rt.liveSession
		rt.mu.Unlock()

		if turn != nil {
			turn.mu.Lock()
			turn.stopped = true
			cancelFn := turn.cancel
			doneCh := turn.doneCh
			turn.mu.Unlock()

			if live != nil {
				_ = live.Interrupt(ctx)
			}
			if cancelFn != nil {
				cancelFn()
			}
			select {
			case <-doneCh:
			case <-ctx.Done():
			case <-time.After(1500 * time.Millisecond):
			}
		}
	}

	refreshed, err := m.store.GetChatSession(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	if refreshed.Status == brainstore.ChatSessionStatusRunning {
		refreshed, err = m.store.UpdateChatSessionStatus(ctx, sess.ID, brainstore.ChatSessionStatusIdle)
		if err != nil {
			return nil, err
		}
	}
	return refreshed, nil
}

// RevertMutation restores previous_content (or deletes newly created files when action is
// MutationActionCreated) for an agent or context doc mutated by message_id in sessionID,
// rejecting conflicts when the file changed after the recorded mutation.
func (m *Manager) RevertMutation(ctx context.Context, sessionID string, req RevertMutationRequest) error {
	sess, err := m.store.GetChatSession(ctx, sessionID)
	if err != nil {
		return err
	}
	msgID := strings.TrimSpace(req.MessageID)
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	targetID := strings.TrimSpace(req.TargetID)
	if msgID == "" || kind == "" || targetID == "" {
		return fmt.Errorf("%w: message_id, kind, and target_id are required", workspace.ErrInvalidSpec)
	}
	if kind != brainstore.MutationKindAgent && kind != brainstore.MutationKindContext {
		return fmt.Errorf("%w: unsupported mutation kind %q", workspace.ErrInvalidSpec, kind)
	}

	msg, err := m.store.GetChatMessage(ctx, msgID)
	if err != nil {
		return err
	}
	if msg.SessionID != sess.ID {
		return l1store.ErrNotFound
	}

	mutIdx := -1
	for i := len(msg.WorkspaceMutations) - 1; i >= 0; i-- {
		cand := msg.WorkspaceMutations[i]
		if cand.Kind == kind && cand.TargetID == targetID {
			mutIdx = i
			break
		}
	}
	if mutIdx < 0 {
		return fmt.Errorf("mutation (%s, %s) on message %s: %w", kind, targetID, msgID, workspace.ErrNotFound)
	}

	mut := msg.WorkspaceMutations[mutIdx]
	if mut.Reverted {
		return fmt.Errorf("%w: mutation (%s, %s) on message %s was already reverted", ErrMutationConflict, kind, targetID, msgID)
	}

	switch kind {
	case brainstore.MutationKindAgent:
		var expectedYAML string
		hasExpected := false
		if mut.ResultContent != nil {
			expectedYAML = *mut.ResultContent
			hasExpected = true
		} else if mut.Agent != nil && mut.Agent.RawYAML != "" {
			expectedYAML = mut.Agent.RawYAML
			hasExpected = true
		}
		if hasExpected {
			currAgent, gErr := m.workspace.GetAgent(targetID)
			if errors.Is(gErr, workspace.ErrNotFound) {
				return fmt.Errorf("%w: agent %q was deleted after this edit", ErrMutationConflict, targetID)
			}
			if gErr != nil {
				return gErr
			}
			if currAgent.RawYAML != expectedYAML {
				return fmt.Errorf("%w: agent %q was modified after this edit", ErrMutationConflict, targetID)
			}
		}

		if mut.Action == brainstore.MutationActionCreated {
			if dErr := m.workspace.DeleteAgent(targetID); dErr != nil && !errors.Is(dErr, workspace.ErrNotFound) {
				return dErr
			}
		} else {
			if _, pErr := m.workspace.PutAgentYAML(targetID, mut.PreviousContent); pErr != nil {
				return pErr
			}
		}

	case brainstore.MutationKindContext:
		var expectedDoc string
		hasExpected := false
		if mut.ResultContent != nil {
			expectedDoc = *mut.ResultContent
			hasExpected = true
		} else if mut.ContextDoc != nil {
			expectedDoc = mut.ContextDoc.Content
			hasExpected = true
		}
		if hasExpected {
			currDoc, gErr := m.workspace.GetContextDoc(targetID)
			if errors.Is(gErr, workspace.ErrNotFound) {
				return fmt.Errorf("%w: context doc %q was deleted after this edit", ErrMutationConflict, targetID)
			}
			if gErr != nil {
				return gErr
			}
			if currDoc.Content != expectedDoc {
				return fmt.Errorf("%w: context doc %q was modified after this edit", ErrMutationConflict, targetID)
			}
		}

		if mut.Action == brainstore.MutationActionCreated {
			if dErr := m.workspace.DeleteContextDoc(targetID); dErr != nil && !errors.Is(dErr, workspace.ErrNotFound) {
				return dErr
			}
		} else {
			if _, pErr := m.workspace.PutContextDoc(targetID, mut.PreviousContent); pErr != nil {
				return pErr
			}
		}
	}

	msg.WorkspaceMutations[mutIdx].Reverted = true
	_, err = m.store.UpdateChatMessage(ctx, *msg)
	return err
}

// SendMessage syncs incoming canvas draft state, handles mid-session harness/model switches,
// persists the user message, launches the asynchronous streaming turn, and returns immediately.
func (m *Manager) SendMessage(
	ctx context.Context,
	sessionID string,
	req SendMessageRequest,
) (*brainstore.ChatSession, *brainstore.ChatMessage, error) {
	userText := strings.TrimSpace(req.Content)
	if userText == "" {
		return nil, nil, fmt.Errorf("%w: message content is required", workspace.ErrInvalidSpec)
	}

	sessCheck, err := m.store.GetChatSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}

	rt, err := m.ensureRuntime(sessCheck.ID, sessCheck.FlowRunID)
	if err != nil {
		return nil, nil, err
	}

	rt.mu.Lock()
	if rt.activeTurn != nil || rt.startingTurn {
		rt.mu.Unlock()
		return nil, nil, ErrSessionBusy
	}
	rt.startingTurn = true
	rt.mu.Unlock()

	handedOff := false
	defer func() {
		if !handedOff {
			rt.mu.Lock()
			rt.startingTurn = false
			rt.mu.Unlock()
		}
	}()

	sess, err := m.store.GetChatSession(ctx, sessCheck.ID)
	if err != nil {
		return nil, nil, err
	}
	priorMsgs, err := m.store.ListChatMessages(ctx, sess.ID)
	if err != nil {
		return nil, nil, err
	}

	rt.mu.Lock()
	if req.ActiveRunID != nil {
		activeRun := strings.TrimSpace(*req.ActiveRunID)
		if activeRun != rt.activeRunID || activeRun != sess.FlowRunID {
			rt.lastInspectedThreadID = ""
		}
		rt.activeRunID = activeRun
		sess.FlowRunID = activeRun
	} else if rt.activeRunID == "" && sess.FlowRunID != "" {
		rt.activeRunID = sess.FlowRunID
	}
	rt.selectedNodeID = strings.TrimSpace(req.SelectedNodeID)
	rt.mu.Unlock()

	// 1. Detect manual canvas edits since the last turn & sync incoming draft_flow.
	var canvasUpdateNote string
	if req.DraftFlow != nil {
		normIncoming := normalizeIncomingDraft(*req.DraftFlow, sess.FlowID)
		if sess.FlowID == "" && normIncoming.ID != "" {
			sess.FlowID = normIncoming.ID
		}
		if sess.DraftFlow != nil && FlowsMeaningfullyDiffer(*sess.DraftFlow, normIncoming) {
			manualDiff := ComputeDraftDiff(*sess.DraftFlow, normIncoming)
			newRev := sess.DraftRev + 1
			if req.DraftRev != nil && *req.DraftRev > sess.DraftRev {
				newRev = *req.DraftRev
			}
			sess.DraftRev = newRev
			if len(priorMsgs) > 0 || (req.DraftRev != nil && *req.DraftRev > 0) {
				canvasUpdateNote = fmt.Sprintf(
					"<canvas_update>\nThe user manually modified the workflow canvas before sending this message (draft_rev=%d, changes: %s).\nCall `%s` to inspect the latest draft_flow so your edits preserve their manual changes.\n</canvas_update>",
					sess.DraftRev,
					manualDiff.Summary,
					ToolWorkflowGetContext,
				)
			}
		} else if req.DraftRev != nil && *req.DraftRev > sess.DraftRev {
			sess.DraftRev = *req.DraftRev
		}
		sess.DraftFlow = &normIncoming
	} else if sess.DraftFlow == nil && sess.FlowID != "" {
		if diskFlow, gErr := m.workspace.GetFlow(sess.FlowID); gErr == nil && diskFlow != nil {
			sess.DraftFlow = diskFlow
		}
	}

	// 2. Detect mid-session harness or model change.
	targetHarness := sess.Harness
	if h := strings.TrimSpace(req.Harness); h != "" {
		targetHarness = NormalizeHarness(h)
	}
	if targetHarness == "" {
		targetHarness = m.pickDefaultHarness(ctx)
	}
	targetModel := sess.Model
	if req.Model != nil {
		targetModel = strings.TrimSpace(*req.Model)
	} else if targetHarness != sess.Harness {
		// Clear harness-specific model when switching harness without an explicit new model.
		targetModel = ""
	}

	switchedAgent := targetHarness != sess.Harness || targetModel != sess.Model
	if switchedAgent {
		sess.Harness = targetHarness
		sess.Model = targetModel
		sess.ExternalSessionID = ""
		rt.mu.Lock()
		rt.lastExtID = ""
		rt.mu.Unlock()
	}

	// Auto-title untitled/starter sessions from the first user prompt.
	if len(priorMsgs) == 0 && (sess.Title == "" || sess.Title == "Nova conversa") {
		sess.Title = summarizeSessionTitle(userText)
	}
	sess.Status = brainstore.ChatSessionStatusRunning

	updatedSess, err := m.store.UpdateChatSession(ctx, *sess)
	if err != nil {
		return nil, nil, err
	}

	userMsg, err := m.store.InsertChatMessage(ctx, brainstore.ChatMessage{
		SessionID: updatedSess.ID,
		Role:      brainstore.ChatRoleUser,
		Content:   userText,
	})
	if err != nil {
		return nil, nil, err
	}

	assistantPlaceholder, err := m.store.InsertChatMessage(ctx, brainstore.ChatMessage{
		SessionID: updatedSess.ID,
		Role:      brainstore.ChatRoleAssistant,
		Content:   "",
	})
	if err != nil {
		return nil, nil, err
	}

	turnCtx, turnCancel := context.WithCancel(m.baseCtx)
	turnState := &activeTurnState{
		msg:    *assistantPlaceholder,
		cancel: turnCancel,
		doneCh: make(chan struct{}),
	}

	var staleSession Session
	rt.mu.Lock()
	if rt.activeTurn != nil {
		rt.mu.Unlock()
		turnCancel()
		return nil, nil, ErrSessionBusy
	}
	if switchedAgent || (rt.liveSession != nil && (rt.liveHarness != targetHarness || rt.liveModel != targetModel)) {
		staleSession = rt.liveSession
		rt.liveSession = nil
		rt.liveHarness = ""
		rt.liveModel = ""
	}
	rt.startingTurn = false
	rt.activeTurn = turnState
	handedOff = true
	activeRunSnap := rt.activeRunID
	selectedNodeSnap := rt.selectedNodeID
	rt.mu.Unlock()

	fullPrompt := buildAgentTurnPrompt(userText, canvasUpdateNote, activeRunSnap, selectedNodeSnap)

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runTurnAsync(turnCtx, rt, turnState, *updatedSess, priorMsgs, staleSession, switchedAgent, fullPrompt)
	}()

	return updatedSess, userMsg, nil
}

func (m *Manager) runTurnAsync(
	turnCtx context.Context,
	rt *sessionRuntime,
	turnState *activeTurnState,
	sessSnap brainstore.ChatSession,
	priorMsgs []brainstore.ChatMessage,
	staleSession Session,
	switchedAgent bool,
	prompt string,
) {
	defer func() {
		turnState.cancel()
		rt.mu.Lock()
		if rt.activeTurn == turnState {
			rt.activeTurn = nil
		}
		rt.mu.Unlock()
		close(turnState.doneCh)
	}()

	if staleSession != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = staleSession.Close(closeCtx)
		cancel()
	}

	turnState.mu.Lock()
	initialMsgSnap := cloneChatMessage(turnState.msg)
	turnState.mu.Unlock()
	sessCopy := sessSnap

	m.emitStream(StreamEvent{
		SessionID: sessSnap.ID,
		FlowID:    sessSnap.FlowID,
		MessageID: initialMsgSnap.ID,
		Type:      "turn_started",
		Message:   &initialMsgSnap,
		Session:   &sessCopy,
	})

	liveSess, startErr := m.getOrStartLiveSession(turnCtx, rt, sessSnap, priorMsgs, switchedAgent)
	if startErr != nil {
		m.finalizeTurn(rt, turnState, sessSnap.ID, startErr)
		return
	}

	if extID := strings.TrimSpace(liveSess.ExternalID()); extID != "" && extID != sessSnap.ExternalSessionID {
		m.persistExternalSessionID(rt, sessSnap.ID, extID)
	}

	sendErr := liveSess.SendTurn(turnCtx, prompt)

	if extID := strings.TrimSpace(liveSess.ExternalID()); extID != "" {
		m.persistExternalSessionID(rt, sessSnap.ID, extID)
	}

	turnState.mu.Lock()
	wasStopped := turnState.stopped
	turnState.mu.Unlock()

	if wasStopped || errors.Is(sendErr, context.Canceled) {
		rt.mu.Lock()
		if rt.liveSession == liveSess {
			rt.liveSession = nil
			rt.liveHarness = ""
			rt.liveModel = ""
		}
		rt.mu.Unlock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = liveSess.Close(closeCtx)
		cancel()
	}

	m.finalizeTurn(rt, turnState, sessSnap.ID, sendErr)
}

func (m *Manager) getOrStartLiveSession(
	ctx context.Context,
	rt *sessionRuntime,
	sess brainstore.ChatSession,
	priorMsgs []brainstore.ChatMessage,
	switchedAgent bool,
) (Session, error) {
	rt.mu.Lock()
	existing := rt.liveSession
	if existing != nil {
		select {
		case <-existing.Done():
			existing = nil
			rt.liveSession = nil
		default:
		}
	}
	if existing != nil && rt.liveHarness == sess.Harness && rt.liveModel == sess.Model {
		rt.mu.Unlock()
		return existing, nil
	}
	if rt.workdir == "" {
		wd, err := os.MkdirTemp("", "litchi-brain-chat-*")
		if err != nil {
			rt.mu.Unlock()
			return nil, fmt.Errorf("create session workdir: %w", err)
		}
		rt.workdir = wd
	}
	workdir := rt.workdir
	token := rt.mcpToken
	rt.mu.Unlock()

	resumeRef := strings.TrimSpace(sess.ExternalSessionID)
	if switchedAgent {
		resumeRef = ""
	}
	seedHistory := priorMsgs
	if resumeRef != "" && !switchedAgent {
		// Still include concise recent transcript when starting a fresh process in case
		// an HTTP API or stateless driver ignores ResumeRef.
		seedHistory = priorMsgs
	}

	sysPrompt := buildCopilotSystemPrompt(sess, seedHistory)
	mcpURL := m.mcp.SessionURL(token)
	tools := WorkflowToolSpecs()

	allowedTools := make([]string, 0, len(tools)+2)
	allowedTools = append(allowedTools, "mcp__"+MCPServerName+"__*", "mcp__"+MCPServerName)
	for _, ts := range tools {
		if tn := strings.TrimSpace(ts.Name); tn != "" {
			allowedTools = append(allowedTools, "mcp__"+MCPServerName+"__"+tn)
		}
	}

	cfg := SessionConfig{
		Harness:      sess.Harness,
		Model:        sess.Model,
		Workdir:      workdir,
		SystemPrompt: sysPrompt,
		ResumeRef:    resumeRef,
		AllowedTools: allowedTools,
		MCPServers: []MCPServerConfig{
			{
				Name:    MCPServerName,
				HTTPURL: mcpURL,
			},
		},
		DirectTools: tools,
		DirectToolExec: func(tCtx context.Context, name string, args map[string]any) (any, bool, error) {
			return m.execSessionTool(tCtx, sess.ID, name, args)
		},
		LookupSecret: m.lookupSecret,
		OnEvent: func(ev Event) {
			m.handleLiveSessionEvent(rt, sess.ID, ev)
		},
	}

	started, err := m.provider.StartSession(ctx, cfg)
	if err != nil {
		return nil, err
	}

	rt.mu.Lock()
	rt.liveSession = started
	rt.liveHarness = sess.Harness
	rt.liveModel = sess.Model
	rt.mu.Unlock()

	return started, nil
}

func (m *Manager) handleLiveSessionEvent(rt *sessionRuntime, sessionID string, ev Event) {
	if ref := strings.TrimSpace(ev.SessionRef); ref != "" {
		m.persistExternalSessionID(rt, sessionID, ref)
	}

	rt.mu.Lock()
	turn := rt.activeTurn
	rt.mu.Unlock()
	if turn == nil {
		return
	}

	flowID := m.currentSessionFlowID(sessionID)

	switch ev.Kind {
	case EventAssistantDelta:
		if ev.Text == "" {
			return
		}
		turn.mu.Lock()
		turn.msg.Content += ev.Text
		turn.stepStreamedText += ev.Text
		turn.stepHadDelta = true
		msgID := turn.msg.ID
		turn.mu.Unlock()

		m.emitStream(StreamEvent{
			SessionID: sessionID,
			FlowID:    flowID,
			MessageID: msgID,
			Type:      "assistant_delta",
			Delta:     ev.Text,
		})

	case EventAssistantMessage:
		if ev.Text == "" {
			return
		}
		var delta string
		var msgID string
		turn.mu.Lock()
		msgID = turn.msg.ID
		switch {
		case ev.Snapshot:
			// Complete turn/step snapshot: only emit unstreamed suffix (never overwrite or duplicate).
			switch {
			case turn.msg.Content == "":
				delta = ev.Text
				turn.msg.Content = ev.Text
				turn.stepStreamedText = ev.Text
			case strings.HasPrefix(ev.Text, turn.msg.Content) && len(ev.Text) > len(turn.msg.Content):
				delta = ev.Text[len(turn.msg.Content):]
				turn.msg.Content = ev.Text
				turn.stepStreamedText = ev.Text
			case turn.stepStreamedText != "" &&
				strings.HasPrefix(ev.Text, turn.stepStreamedText) &&
				len(ev.Text) > len(turn.stepStreamedText):
				delta = ev.Text[len(turn.stepStreamedText):]
				turn.msg.Content += delta
				turn.stepStreamedText = ev.Text
			}

		case turn.stepHadDelta && strings.HasPrefix(ev.Text, turn.stepStreamedText):
			// Completion frame matching deltas just streamed in the current step.
			if len(ev.Text) > len(turn.stepStreamedText) {
				delta = ev.Text[len(turn.stepStreamedText):]
				turn.msg.Content += delta
			}
			turn.stepStreamedText = ""
			turn.stepHadDelta = false

		default:
			// Separate discrete message or content block (e.g., Anthropic multi-block responses).
			if turn.msg.Content != "" &&
				!strings.HasSuffix(turn.msg.Content, "\n") &&
				!strings.HasPrefix(ev.Text, "\n") {
				delta = "\n\n" + ev.Text
			} else {
				delta = ev.Text
			}
			turn.msg.Content += delta
			turn.stepStreamedText = ""
			turn.stepHadDelta = false
		}
		turn.mu.Unlock()

		if delta != "" {
			m.emitStream(StreamEvent{
				SessionID: sessionID,
				FlowID:    flowID,
				MessageID: msgID,
				Type:      "assistant_delta",
				Delta:     delta,
			})
		}

	case EventThought:
		if ev.Text == "" {
			return
		}
		turn.mu.Lock()
		turn.msg.Thought += ev.Text
		msgID := turn.msg.ID
		turn.mu.Unlock()

		m.emitStream(StreamEvent{
			SessionID: sessionID,
			FlowID:    flowID,
			MessageID: msgID,
			Type:      "thought_delta",
			Delta:     ev.Text,
		})

	case EventToolCall:
		normName := NormalizeToolName(ev.ToolName)
		if normName == "" {
			normName = "tool"
		}
		callID := strings.TrimSpace(ev.CallID)
		if callID == "" {
			callID = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		}
		tc := brainstore.ChatToolCall{
			ID:       callID,
			CallID:   callID,
			Name:     normName,
			ToolName: normName,
			Status:   brainstore.ToolCallStatusRunning,
			Input:    ev.Input,
		}
		tc.Normalize()

		turn.mu.Lock()
		turn.stepStreamedText = ""
		turn.stepHadDelta = false
		msgID := turn.msg.ID
		replaced := false
		for i := range turn.msg.ToolCalls {
			if turn.msg.ToolCalls[i].CallID == callID {
				turn.msg.ToolCalls[i] = tc
				replaced = true
				break
			}
		}
		if !replaced {
			turn.msg.ToolCalls = append(turn.msg.ToolCalls, tc)
		}
		turn.mu.Unlock()

		tcCopy := tc
		m.emitStream(StreamEvent{
			SessionID: sessionID,
			FlowID:    flowID,
			MessageID: msgID,
			Type:      "tool_call",
			ToolCall:  &tcCopy,
		})

	case EventToolResult:
		callID := strings.TrimSpace(ev.CallID)
		normName := NormalizeToolName(ev.ToolName)

		var matchedTC brainstore.ChatToolCall
		var msgID string
		turn.mu.Lock()
		msgID = turn.msg.ID
		idx := -1
		for i := len(turn.msg.ToolCalls) - 1; i >= 0; i-- {
			if callID != "" && turn.msg.ToolCalls[i].CallID == callID {
				idx = i
				break
			}
			if callID == "" && turn.msg.ToolCalls[i].Status == brainstore.ToolCallStatusRunning {
				if normName == "" || turn.msg.ToolCalls[i].Name == normName {
					idx = i
					break
				}
			}
		}
		status := brainstore.ToolCallStatusCompleted
		if ev.IsError {
			status = brainstore.ToolCallStatusError
		}
		if idx >= 0 {
			turn.msg.ToolCalls[idx].Status = status
			turn.msg.ToolCalls[idx].Output = ev.Content
			turn.msg.ToolCalls[idx].IsError = ev.IsError
			if normName != "" && turn.msg.ToolCalls[idx].Name == "" {
				turn.msg.ToolCalls[idx].Name = normName
				turn.msg.ToolCalls[idx].ToolName = normName
			}
			turn.msg.ToolCalls[idx].Normalize()
			matchedTC = turn.msg.ToolCalls[idx]
		} else {
			if callID == "" {
				callID = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			}
			if normName == "" {
				normName = "tool"
			}
			matchedTC = brainstore.ChatToolCall{
				ID:       callID,
				CallID:   callID,
				Name:     normName,
				ToolName: normName,
				Status:   status,
				Output:   ev.Content,
				IsError:  ev.IsError,
			}
			matchedTC.Normalize()
			turn.msg.ToolCalls = append(turn.msg.ToolCalls, matchedTC)
		}
		turn.mu.Unlock()

		m.emitStream(StreamEvent{
			SessionID: sessionID,
			FlowID:    flowID,
			MessageID: msgID,
			Type:      "tool_result",
			ToolCall:  &matchedTC,
		})

	case EventError:
		if strings.TrimSpace(ev.Text) != "" {
			turn.mu.Lock()
			turn.turnErrText = strings.TrimSpace(ev.Text)
			turn.mu.Unlock()
		}
	}
}

func (m *Manager) finalizeTurn(
	_ *sessionRuntime,
	turnState *activeTurnState,
	sessionID string,
	sendErr error,
) {
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	turnState.mu.Lock()
	wasStopped := turnState.stopped
	errText := turnState.turnErrText
	if errText == "" && sendErr != nil && !wasStopped {
		errText = sendErr.Error()
	}
	for i := range turnState.msg.ToolCalls {
		if turnState.msg.ToolCalls[i].Status == brainstore.ToolCallStatusRunning {
			if wasStopped {
				turnState.msg.ToolCalls[i].Status = brainstore.ToolCallStatusCompleted
			} else if errText != "" {
				turnState.msg.ToolCalls[i].Status = brainstore.ToolCallStatusError
				turnState.msg.ToolCalls[i].IsError = true
			} else {
				turnState.msg.ToolCalls[i].Status = brainstore.ToolCallStatusCompleted
			}
		}
	}
	msgSnap := cloneChatMessage(turnState.msg)
	turnState.mu.Unlock()

	savedMsg, mErr := m.store.UpdateChatMessage(persistCtx, msgSnap)
	if mErr != nil || savedMsg == nil {
		cp := msgSnap
		savedMsg = &cp
	}

	nextStatus := brainstore.ChatSessionStatusIdle
	if errText != "" && !wasStopped {
		nextStatus = brainstore.ChatSessionStatusError
	}
	savedSess, sErr := m.store.UpdateChatSessionStatus(persistCtx, sessionID, nextStatus)
	if sErr != nil {
		savedSess, _ = m.store.GetChatSession(persistCtx, sessionID)
	}

	flowID := ""
	if savedSess != nil {
		flowID = savedSess.FlowID
	}

	if errText != "" && !wasStopped {
		m.emitStream(StreamEvent{
			SessionID: sessionID,
			FlowID:    flowID,
			MessageID: savedMsg.ID,
			Type:      "error",
			Error:     errText,
			Message:   savedMsg,
			Session:   savedSess,
		})
		return
	}

	m.emitStream(StreamEvent{
		SessionID: sessionID,
		FlowID:    flowID,
		MessageID: savedMsg.ID,
		Type:      "turn_complete",
		Message:   savedMsg,
		Session:   savedSess,
	})
}

func (m *Manager) persistExternalSessionID(rt *sessionRuntime, sessionID, extID string) {
	extID = strings.TrimSpace(extID)
	if extID == "" {
		return
	}
	if rt != nil {
		rt.mu.Lock()
		if rt.lastExtID == extID {
			rt.mu.Unlock()
			return
		}
		rt.lastExtID = extID
		rt.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = m.store.UpdateChatSessionExternalID(ctx, sessionID, extID)
}

func (m *Manager) currentSessionFlowID(sessionID string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sess, err := m.store.GetChatSession(ctx, sessionID)
	if err != nil || sess == nil {
		return ""
	}
	return sess.FlowID
}

func (m *Manager) ensureRuntime(sessionID, initialRunID string) (*sessionRuntime, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("chat manager is closed")
	}
	if rt, ok := m.runtimes[sessionID]; ok {
		return rt, nil
	}
	token, err := generateRandomHexToken(16)
	if err != nil {
		return nil, err
	}
	rt := &sessionRuntime{
		sessionID:   sessionID,
		mcpToken:    token,
		activeRunID: strings.TrimSpace(initialRunID),
	}
	m.mcp.RegisterSession(token, func(ctx context.Context, name string, args map[string]any) (any, bool, error) {
		return m.execSessionTool(ctx, sessionID, name, args)
	})
	m.runtimes[sessionID] = rt
	return rt, nil
}

func (m *Manager) teardownRuntime(ctx context.Context, rt *sessionRuntime) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	turn := rt.activeTurn
	live := rt.liveSession
	rt.liveSession = nil
	token := rt.mcpToken
	workdir := rt.workdir
	rt.workdir = ""
	rt.mu.Unlock()

	m.mcp.UnregisterSession(token)

	if turn != nil {
		turn.mu.Lock()
		turn.stopped = true
		cancelFn := turn.cancel
		doneCh := turn.doneCh
		turn.mu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		if live != nil {
			_ = live.Interrupt(ctx)
		}
		select {
		case <-doneCh:
		case <-time.After(1 * time.Second):
		}
	}
	if live != nil {
		_ = live.Close(ctx)
	}
	if workdir != "" {
		_ = os.RemoveAll(workdir)
	}
}

// ---------------------------------------------------------------------------
// In-Process MCP & Direct Tool Implementations
// ---------------------------------------------------------------------------

func (m *Manager) execSessionTool(
	ctx context.Context,
	sessionID string,
	rawName string,
	args map[string]any,
) (result any, isErr bool, err error) {
	if args == nil {
		args = map[string]any{}
	}
	name := NormalizeToolName(rawName)

	sess, sErr := m.store.GetChatSession(ctx, sessionID)
	if sErr != nil {
		return map[string]any{"error": fmt.Sprintf("chat session %q not found", sessionID)}, true, nil
	}
	rt, rErr := m.ensureRuntime(sess.ID, sess.FlowRunID)
	if rErr != nil {
		return map[string]any{"error": rErr.Error()}, true, nil
	}

	switch name {
	case ToolWorkflowGetContext:
		return m.toolGetContext(ctx, sess, rt)
	case ToolWorkflowInspectRun:
		return m.toolInspectRun(ctx, sess, rt, args)
	case ToolWorkflowApplyDraft:
		return m.toolApplyDraft(ctx, sess, rt, args)
	case ToolWorkflowSimulate:
		return m.toolSimulate(ctx, sess, rt, args)
	case ToolWorkflowGetAgent:
		return m.toolGetAgent(args)
	case ToolWorkflowUpsertAgent:
		return m.toolUpsertAgent(ctx, sess, rt, args)
	case ToolWorkflowGetContextDoc:
		return m.toolGetContextDoc(args)
	case ToolWorkflowUpsertContextDoc:
		return m.toolUpsertContextDoc(ctx, sess, rt, args)
	default:
		return map[string]any{
			"error": fmt.Sprintf("unknown tool %q", name),
		}, true, nil
	}
}

func (m *Manager) resolveSessionDraftFlow(sess *brainstore.ChatSession) *workspace.FlowSpec {
	if sess == nil {
		return nil
	}
	if sess.DraftFlow != nil {
		cp := *sess.DraftFlow
		if strings.TrimSpace(cp.RawYAML) == "" {
			if y, err := workspace.MarshalFlowYAML(cp); err == nil {
				cp.RawYAML = y
			}
		}
		return &cp
	}
	if sess.FlowID != "" {
		if diskFlow, err := m.workspace.GetFlow(sess.FlowID); err == nil && diskFlow != nil {
			return diskFlow
		}
	}
	return nil
}

func (m *Manager) toolGetContext(
	ctx context.Context,
	sess *brainstore.ChatSession,
	rt *sessionRuntime,
) (any, bool, error) {
	rt.mu.Lock()
	activeRunID := firstNonEmptyStr(rt.activeRunID, sess.FlowRunID)
	selectedNodeID := rt.selectedNodeID
	rt.mu.Unlock()

	draftFlow := m.resolveSessionDraftFlow(sess)
	var selectedNode *workspace.NodeSpec
	if draftFlow != nil && selectedNodeID != "" {
		for i := range draftFlow.Nodes {
			if draftFlow.Nodes[i].ID == selectedNodeID {
				cp := draftFlow.Nodes[i]
				selectedNode = &cp
				break
			}
		}
	}

	agentsList, _ := m.workspace.ListAgents()
	if agentsList == nil {
		agentsList = []workspace.AgentSpec{}
	}
	contextDocs, _ := m.workspace.ListContextDocs()
	if contextDocs == nil {
		contextDocs = []workspace.ContextDoc{}
	}

	type slackWorkspaceSummary struct {
		Profile          string            `json:"profile"`
		WorkspaceID      string            `json:"workspace_id"`
		WorkspaceName    string            `json:"workspace_name"`
		Enabled          bool              `json:"enabled"`
		CaptureAllDMs    bool              `json:"capture_all_dms"`
		CaptureMentions  bool              `json:"capture_mentions"`
		FollowedChannels []map[string]any  `json:"followed_channels"`
		TotalChannels    int               `json:"total_channels"`
	}
	wsConfigs, _ := m.store.ListWorkspaceConfigs(ctx)
	slackSummaries := make([]slackWorkspaceSummary, 0, len(wsConfigs))
	for _, wc := range wsConfigs {
		chans, _ := m.store.ListChannels(ctx, wc.Profile)
		followed := make([]map[string]any, 0)
		for _, ch := range chans {
			if ch.Followed != nil && *ch.Followed {
				followed = append(followed, map[string]any{
					"channel_id":   ch.ChannelID,
					"name":         ch.Name,
					"display_name": ch.DisplayName,
					"kind":         ch.Kind,
				})
			}
		}
		slackSummaries = append(slackSummaries, slackWorkspaceSummary{
			Profile:          wc.Profile,
			WorkspaceID:      wc.WorkspaceID,
			WorkspaceName:    wc.WorkspaceName,
			Enabled:          wc.Enabled,
			CaptureAllDMs:    wc.CaptureAllDMs,
			CaptureMentions:  wc.CaptureMentions,
			FollowedChannels: followed,
			TotalChannels:    len(chans),
		})
	}

	projects := m.listLitchiProjects(ctx)

	return map[string]any{
		"session_id":       sess.ID,
		"flow_id":          sess.FlowID,
		"draft_rev":        sess.DraftRev,
		"draft_flow":       draftFlow,
		"active_run_id":    activeRunID,
		"selected_node_id": selectedNodeID,
		"selected_node":    selectedNode,
		"schema_reference": WorkflowSchemaReference(),
		"agents":           agentsList,
		"context_docs":     contextDocs,
		"slack_workspaces": slackSummaries,
		"litchi_projects":  projects,
	}, false, nil
}

func (m *Manager) listLitchiProjects(ctx context.Context) []circuit.ProjectSummary {
	if m.bridge != nil {
		if projs, err := m.bridge.ListProjects(ctx); err == nil && projs != nil {
			return projs
		}
	}
	if m.store != nil && m.store.Base() != nil {
		if dbProjs, err := m.store.Base().ListProjects(ctx); err == nil {
			out := make([]circuit.ProjectSummary, 0, len(dbProjs))
			for _, p := range dbProjs {
				out = append(out, circuit.ProjectSummary{
					ID:            p.ID,
					Slug:          firstNonEmptyStr(p.Slug, p.ID),
					Name:          p.Name,
					RepoURL:       p.RepoURL,
					DefaultBranch: p.DefaultBranch,
				})
			}
			return out
		}
	}
	return []circuit.ProjectSummary{}
}

func (m *Manager) toolInspectRun(
	ctx context.Context,
	sess *brainstore.ChatSession,
	rt *sessionRuntime,
	args map[string]any,
) (any, bool, error) {
	runID := strings.TrimSpace(stringArg(args, "run_id"))
	if runID == "" {
		rt.mu.Lock()
		runID = firstNonEmptyStr(rt.activeRunID, sess.FlowRunID)
		rt.mu.Unlock()
	}
	if runID == "" {
		return map[string]any{
			"error": "no run_id provided and session has no active_run_id; pass run_id explicitly",
		}, true, nil
	}

	run, err := m.store.GetFlowRun(ctx, runID)
	if errors.Is(err, l1store.ErrNotFound) {
		return map[string]any{
			"error": fmt.Sprintf("flow run %q not found", runID),
		}, true, nil
	}
	if err != nil {
		return map[string]any{"error": err.Error()}, true, nil
	}

	rt.mu.Lock()
	rt.activeRunID = run.ID
	rt.lastInspectedThreadID = strings.TrimSpace(run.ThreadID)
	rt.mu.Unlock()

	var thread *brainstore.IncomingThread
	messages := []brainstore.ThreadMessage{}
	if strings.TrimSpace(run.ThreadID) != "" {
		if th, msgs, tErr := m.store.GetThreadDetail(ctx, run.ThreadID); tErr == nil && th != nil {
			thread = th
			if msgs != nil {
				messages = msgs
			}
		}
	}

	actions, _ := m.store.ListActionItems(ctx, brainstore.ActionItemFilter{
		FlowRunID: run.ID,
		Limit:     100,
	})
	if len(actions) == 0 && run.Mode == brainstore.FlowRunModeDryRun {
		actions = ReconstructDryRunActions(*run)
	}
	if actions == nil {
		actions = []brainstore.ActionItem{}
	}

	return map[string]any{
		"run":      run,
		"thread":   thread,
		"messages": messages,
		"actions":  actions,
	}, false, nil
}

func (m *Manager) toolApplyDraft(
	ctx context.Context,
	sess *brainstore.ChatSession,
	rt *sessionRuntime,
	args map[string]any,
) (any, bool, error) {
	rawYAML := stringArg(args, "raw_yaml")
	flowObj, fErr := decodeFlowArg(args["flow"])
	if fErr != nil {
		return map[string]any{
			"error": fmt.Sprintf("invalid 'flow' object: %v", fErr),
		}, true, nil
	}

	prevDraft := m.resolveSessionDraftFlow(sess)
	fallbackID := sess.FlowID
	if fallbackID == "" && prevDraft != nil {
		fallbackID = prevDraft.ID
	}

	updatedFlow, diff, warnings, err := ValidateAndLayoutDraft(
		m.workspace,
		fallbackID,
		prevDraft,
		flowObj,
		rawYAML,
	)
	if err != nil {
		return map[string]any{
			"error": err.Error(),
			"hint":  "Fix the validation or DAG cycle/edge error and call workflow_apply_draft again.",
		}, true, nil
	}

	savedSess, uErr := m.store.UpdateChatSessionDraft(ctx, sess.ID, updatedFlow.ID, updatedFlow)
	if uErr != nil {
		return map[string]any{"error": uErr.Error()}, true, nil
	}

	activeMsgID := m.recordDraftDiffOnMessage(ctx, rt, savedSess.ID, diff)

	diffCopy := diff
	m.emitStream(StreamEvent{
		SessionID: savedSess.ID,
		FlowID:    savedSess.FlowID,
		MessageID: activeMsgID,
		Type:      "draft_updated",
		DraftFlow: updatedFlow,
		DraftDiff: &diffCopy,
		Session:   savedSess,
	})

	resp := map[string]any{
		"ok":         true,
		"draft_rev":  savedSess.DraftRev,
		"draft_diff": diff,
		"draft_flow": updatedFlow,
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	return resp, false, nil
}

func (m *Manager) toolSimulate(
	ctx context.Context,
	sess *brainstore.ChatSession,
	rt *sessionRuntime,
	args map[string]any,
) (any, bool, error) {
	draftFlow := m.resolveSessionDraftFlow(sess)
	if draftFlow == nil || len(draftFlow.Nodes) == 0 {
		return map[string]any{
			"error": "session has no draft_flow with nodes to simulate; call workflow_apply_draft first",
		}, true, nil
	}

	explicitThreadID := strings.TrimSpace(stringArg(args, "thread_id"))
	calCaseID := strings.TrimSpace(stringArg(args, "calibration_case_id"))
	runAgents := boolArg(args, "run_agents", false)

	var testInput *struct {
		ChannelName  string `json:"channel_name"`
		ChannelKind  string `json:"channel_kind"`
		AuthorName   string `json:"author_name"`
		Text         string `json:"text"`
		MentionsSelf bool   `json:"mentions_self"`
	}
	if rawTI, hasTI := args["test_input"]; hasTI && rawTI != nil {
		b, _ := json.Marshal(rawTI)
		_ = json.Unmarshal(b, &testInput)
	}

	var (
		thread        brainstore.IncomingThread
		messages      []brainstore.ThreadMessage
		triggerSource = "simulate"
	)

	switch {
	case testInput != nil && strings.TrimSpace(testInput.Text) != "":
		triggerSource = "simulate_custom"
		chName := strings.TrimPrefix(strings.TrimSpace(testInput.ChannelName), "#")
		if chName == "" {
			chName = "incidents"
		}
		chKind := strings.ToLower(strings.TrimSpace(testInput.ChannelKind))
		switch chKind {
		case "public_channel", "private_channel", "dm", "mpim":
		default:
			chKind = "public_channel"
		}
		author := firstNonEmptyStr(testInput.AuthorName, "Colega")
		txt := strings.TrimSpace(testInput.Text)
		now := time.Now().UTC()
		sampleTS := fmt.Sprintf("%d.000100", now.Unix())
		chID := "C_SIM"
		if chKind == "dm" {
			chID = "D_SIM"
		}
		thread = brainstore.IncomingThread{
			ID:             "sim_custom_input",
			Profile:        "simulate",
			WorkspaceID:    "T_SIM",
			WorkspaceName:  "Test Workspace",
			ChannelID:      chID,
			ChannelName:    chName,
			ChannelKind:    chKind,
			ThreadTS:       sampleTS,
			IsActualThread: chKind != "dm",
			MentionsSelf:   testInput.MentionsSelf,
			LastAuthorName: author,
			FirstMessageTS: sampleTS,
			LastMessageTS:  sampleTS,
			PreviewText:    txt,
			MessageCount:   1,
			FirstSeenAt:    now,
			LastEventAt:    now,
		}
		messages = []brainstore.ThreadMessage{{
			ThreadID:     thread.ID,
			Profile:      thread.Profile,
			ChannelID:    thread.ChannelID,
			MessageTS:    sampleTS,
			ThreadTS:     sampleTS,
			AuthorID:     "U_SIM_AUTHOR",
			AuthorName:   author,
			RawText:      txt,
			RenderedText: txt,
			Source:       "simulate",
			MessageTime:  now,
			CreatedAt:    now,
		}}

	case calCaseID != "":
		cal, cErr := m.store.GetCalibrationCase(ctx, calCaseID)
		if errors.Is(cErr, l1store.ErrNotFound) {
			return map[string]any{"error": fmt.Sprintf("calibration case %q not found", calCaseID)}, true, nil
		}
		if cErr != nil {
			return map[string]any{"error": cErr.Error()}, true, nil
		}
		triggerSource = "calibration_replay"
		if cal.ThreadID != "" {
			if th, dbMsgs, tErr := m.store.GetThreadDetail(ctx, cal.ThreadID); tErr == nil && th != nil {
				thread = *th
				messages = dbMsgs
			}
		}
		if thread.ID == "" {
			thread = brainstore.IncomingThread{
				ID:            firstNonEmptyStr(cal.ThreadID, cal.ID),
				Profile:       "replay",
				WorkspaceName: "Calibration Replay",
				ChannelID:     "C_REPLAY",
				ChannelName:   "calibration-replay",
				ChannelKind:   "public_channel",
				ThreadTS:      firstNonEmptyStr(cal.MessageTS, "1734300000.000100"),
				LastMessageTS: firstNonEmptyStr(cal.MessageTS, "1734300000.000100"),
				MentionsSelf:  true,
			}
		}
		if len(cal.MessagesSnapshot) > 0 {
			messages = cal.MessagesSnapshot
		}

	case explicitThreadID != "":
		th, msgs, tErr := m.store.GetThreadDetail(ctx, explicitThreadID)
		if errors.Is(tErr, l1store.ErrNotFound) {
			return map[string]any{"error": fmt.Sprintf("thread %q not found", explicitThreadID)}, true, nil
		}
		if tErr != nil {
			return map[string]any{"error": tErr.Error()}, true, nil
		}
		thread = *th
		messages = msgs

	default:
		// Default to the inspected run's thread_id when available!
		inspectedThreadID := m.resolveInspectedThreadID(ctx, rt, sess.FlowRunID)
		if inspectedThreadID != "" {
			if th, msgs, tErr := m.store.GetThreadDetail(ctx, inspectedThreadID); tErr == nil && th != nil {
				thread = *th
				messages = msgs
			}
		}
		if thread.ID == "" {
			recent, _ := m.store.ListThreads(ctx, brainstore.ThreadFilter{Limit: 1})
			if len(recent) > 0 {
				if th, msgs, tErr := m.store.GetThreadDetail(ctx, recent[0].ID); tErr == nil && th != nil {
					thread = *th
					messages = msgs
				}
			}
		}
		if thread.ID == "" {
			now := time.Now().UTC()
			sampleTS := fmt.Sprintf("%d.000100", now.Unix())
			thread = brainstore.IncomingThread{
				ID:             "sim_sample_thread",
				Profile:        "sample",
				WorkspaceID:    "T_SAMPLE",
				WorkspaceName:  "Sample Workspace",
				ChannelID:      "C_INCIDENTS",
				ChannelName:    "incidents",
				ChannelKind:    "public_channel",
				ThreadTS:       sampleTS,
				IsActualThread: true,
				MentionsSelf:   true,
				LastAuthorName: "Alice",
				FirstMessageTS: sampleTS,
				LastMessageTS:  sampleTS,
				PreviewText:    "Prod 500 timeout bug on webhook handler — can we investigate?",
				MessageCount:   1,
				FirstSeenAt:    now,
				LastEventAt:    now,
			}
			messages = []brainstore.ThreadMessage{{
				ThreadID:     thread.ID,
				Profile:      thread.Profile,
				ChannelID:    thread.ChannelID,
				MessageTS:    sampleTS,
				ThreadTS:     sampleTS,
				AuthorID:     "U_ALICE",
				AuthorName:   "Alice",
				RawText:      "Prod 500 timeout bug on webhook handler — can we investigate and patch the repo?",
				RenderedText: "Prod 500 timeout bug on webhook handler — can we investigate and patch the repo?",
				Source:       "simulate",
				MessageTime:  now,
				CreatedAt:    now,
			}}
		}
	}

	settings, _ := m.store.GetSettings(ctx)
	res, err := m.engine.ExecuteFlow(ctx, circuit.RunInput{
		Flow:          *draftFlow,
		Thread:        thread,
		Messages:      messages,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: triggerSource,
		JevBaseURL:    settings.JevBaseURL,
		RunAgents:     runAgents,
	})
	if err != nil {
		return map[string]any{"error": err.Error()}, true, nil
	}

	proposed := res.ProposedActions
	if proposed == nil {
		proposed = []brainstore.ActionItem{}
	}

	activeMsgID := ""
	rt.mu.Lock()
	if res.Run != nil {
		rt.activeRunID = res.Run.ID
		rt.lastInspectedThreadID = strings.TrimSpace(res.Run.ThreadID)
	}
	if rt.activeTurn != nil {
		rt.activeTurn.mu.Lock()
		activeMsgID = rt.activeTurn.msg.ID
		rt.activeTurn.mu.Unlock()
	}
	rt.mu.Unlock()

	m.emitStream(StreamEvent{
		SessionID: sess.ID,
		FlowID:    sess.FlowID,
		MessageID: activeMsgID,
		Type:      "simulation_completed",
		Simulation: &StreamSimulation{
			Run:             res.Run,
			ProposedActions: proposed,
		},
	})

	var signals map[string]any
	var traces []brainstore.NodeTrace
	if res.Run != nil {
		signals = res.Run.Signals
		traces = res.Run.NodeTraces
	}
	return map[string]any{
		"run":              res.Run,
		"signals":          signals,
		"node_traces":      traces,
		"proposed_actions": proposed,
	}, false, nil
}

func (m *Manager) resolveInspectedThreadID(ctx context.Context, rt *sessionRuntime, fallbackRunID string) string {
	rt.mu.Lock()
	lastTh := rt.lastInspectedThreadID
	activeRun := firstNonEmptyStr(rt.activeRunID, fallbackRunID)
	rt.mu.Unlock()

	if lastTh != "" {
		return lastTh
	}
	if activeRun != "" {
		if run, err := m.store.GetFlowRun(ctx, activeRun); err == nil && run != nil {
			tid := strings.TrimSpace(run.ThreadID)
			if tid != "" {
				rt.mu.Lock()
				rt.lastInspectedThreadID = tid
				rt.mu.Unlock()
				return tid
			}
		}
	}
	return ""
}

func (m *Manager) toolGetAgent(args map[string]any) (any, bool, error) {
	id := firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "agent_id"))
	if id == "" {
		return map[string]any{"error": "agent 'id' is required"}, true, nil
	}
	ag, err := m.workspace.GetAgent(id)
	if err != nil {
		return map[string]any{"error": err.Error()}, true, nil
	}
	return map[string]any{"agent": ag}, false, nil
}

func (m *Manager) toolUpsertAgent(
	ctx context.Context,
	sess *brainstore.ChatSession,
	rt *sessionRuntime,
	args map[string]any,
) (any, bool, error) {
	rawYAML := stringArg(args, "raw_yaml")
	idArg := firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "agent_id"))

	var parsedSpec workspace.AgentSpec
	useRawYAML := strings.TrimSpace(rawYAML) != ""

	if useRawYAML {
		sp, err := workspace.ParseAgentYAML(rawYAML)
		if err != nil {
			return map[string]any{"error": err.Error()}, true, nil
		}
		if sp.ID == "" && idArg != "" {
			sp.ID = idArg
		}
		if err := workspace.ValidateAgentSpec(*sp); err != nil {
			return map[string]any{"error": err.Error()}, true, nil
		}
		parsedSpec = *sp
	} else {
		source := args
		if nested, ok := args["agent"].(map[string]any); ok && len(nested) > 0 {
			source = nested
		}
		b, _ := json.Marshal(source)
		if err := json.Unmarshal(b, &parsedSpec); err != nil {
			return map[string]any{"error": fmt.Sprintf("invalid agent specification: %v", err)}, true, nil
		}
		if parsedSpec.ID == "" && idArg != "" {
			parsedSpec.ID = idArg
		}
		if parsedSpec.Name == "" && parsedSpec.ID != "" {
			parsedSpec.Name = parsedSpec.ID
		}
		if err := workspace.ValidateAgentSpec(parsedSpec); err != nil {
			return map[string]any{"error": err.Error()}, true, nil
		}
	}

	existing, gErr := m.workspace.GetAgent(parsedSpec.ID)
	action := brainstore.MutationActionCreated
	prevContent := ""
	if gErr == nil && existing != nil {
		action = brainstore.MutationActionUpdated
		prevContent = existing.RawYAML
	} else if !errors.Is(gErr, workspace.ErrNotFound) {
		return map[string]any{"error": gErr.Error()}, true, nil
	}

	var saved *workspace.AgentSpec
	var saveErr error
	if useRawYAML {
		saved, saveErr = m.workspace.PutAgentYAML(parsedSpec.ID, rawYAML)
	} else {
		saved, saveErr = m.workspace.PutAgent(parsedSpec)
	}
	if saveErr != nil {
		return map[string]any{"error": saveErr.Error()}, true, nil
	}

	actionLabel := "criado"
	if action == brainstore.MutationActionUpdated {
		actionLabel = "atualizado"
	}
	resAgentYAML := saved.RawYAML
	mut := brainstore.WorkspaceMutation{
		Kind:            brainstore.MutationKindAgent,
		TargetID:        saved.ID,
		Action:          action,
		Summary:         fmt.Sprintf("Agente %s %s", saved.ID, actionLabel),
		PreviousContent: prevContent,
		ResultContent:   &resAgentYAML,
		Agent:           saved,
	}

	effectiveMut, activeMsgID := m.recordWorkspaceMutationOnMessage(ctx, rt, sess.ID, mut)

	m.emitStream(StreamEvent{
		SessionID:         sess.ID,
		FlowID:            sess.FlowID,
		MessageID:         activeMsgID,
		Type:              "workspace_mutated",
		WorkspaceMutation: &effectiveMut,
	})

	return map[string]any{
		"ok":       true,
		"agent":    saved,
		"mutation": effectiveMut,
	}, false, nil
}

func (m *Manager) toolGetContextDoc(args map[string]any) (any, bool, error) {
	filename := normalizeDocFilenameArg(stringArg(args, "filename"))
	if filename == "" {
		return map[string]any{"error": "'filename' is required"}, true, nil
	}
	doc, err := m.workspace.GetContextDoc(filename)
	if err != nil {
		return map[string]any{"error": err.Error()}, true, nil
	}
	return map[string]any{"context_doc": doc}, false, nil
}

func (m *Manager) toolUpsertContextDoc(
	ctx context.Context,
	sess *brainstore.ChatSession,
	rt *sessionRuntime,
	args map[string]any,
) (any, bool, error) {
	filename := normalizeDocFilenameArg(stringArg(args, "filename"))
	if filename == "" {
		return map[string]any{"error": "'filename' is required"}, true, nil
	}
	mode := strings.ToLower(strings.TrimSpace(stringArg(args, "mode")))
	if mode == "" {
		mode = "replace"
	}
	if mode != "replace" && mode != "append_bullet" {
		return map[string]any{
			"error": fmt.Sprintf("invalid mode %q (expected 'replace' or 'append_bullet')", mode),
		}, true, nil
	}

	rawContent, hasContent := args["content"]
	var content string
	if hasContent {
		strContent, ok := rawContent.(string)
		if !ok {
			return map[string]any{"error": "'content' must be a string"}, true, nil
		}
		content = strContent
	} else if mode == "append_bullet" {
		if rawBullet, hasBullet := args["bullet"]; hasBullet {
			strBullet, ok := rawBullet.(string)
			if !ok {
				return map[string]any{"error": "'bullet' must be a string"}, true, nil
			}
			content = strBullet
			hasContent = true
		}
	}
	if !hasContent {
		return map[string]any{"error": "'content' is required and must be a string"}, true, nil
	}
	if mode == "append_bullet" && strings.TrimSpace(content) == "" {
		return map[string]any{"error": "'content' is required for append_bullet mode"}, true, nil
	}

	existing, gErr := m.workspace.GetContextDoc(filename)
	action := brainstore.MutationActionCreated
	prevContent := ""
	if gErr == nil && existing != nil {
		action = brainstore.MutationActionUpdated
		prevContent = existing.Content
	} else if !errors.Is(gErr, workspace.ErrNotFound) {
		return map[string]any{"error": gErr.Error()}, true, nil
	}

	var saved *workspace.ContextDoc
	var saveErr error
	if mode == "append_bullet" {
		if aErr := m.workspace.AppendMarkdownBullet(filename, content); aErr != nil {
			return map[string]any{"error": aErr.Error()}, true, nil
		}
		saved, saveErr = m.workspace.GetContextDoc(filename)
	} else {
		saved, saveErr = m.workspace.PutContextDoc(filename, content)
	}
	if saveErr != nil {
		return map[string]any{"error": saveErr.Error()}, true, nil
	}

	actionLabel := "criado"
	if action == brainstore.MutationActionUpdated {
		actionLabel = "atualizado"
	}
	resDocContent := saved.Content
	mut := brainstore.WorkspaceMutation{
		Kind:            brainstore.MutationKindContext,
		TargetID:        saved.Filename,
		Action:          action,
		Summary:         fmt.Sprintf("Contexto %s %s", saved.Filename, actionLabel),
		PreviousContent: prevContent,
		ResultContent:   &resDocContent,
		ContextDoc:      saved,
	}

	effectiveMut, activeMsgID := m.recordWorkspaceMutationOnMessage(ctx, rt, sess.ID, mut)

	m.emitStream(StreamEvent{
		SessionID:         sess.ID,
		FlowID:            sess.FlowID,
		MessageID:         activeMsgID,
		Type:              "workspace_mutated",
		WorkspaceMutation: &effectiveMut,
	})

	return map[string]any{
		"ok":          true,
		"context_doc": saved,
		"mutation":    effectiveMut,
	}, false, nil
}

func (m *Manager) recordDraftDiffOnMessage(
	ctx context.Context,
	rt *sessionRuntime,
	sessionID string,
	diff brainstore.DraftDiff,
) string {
	diff.Normalize()

	rt.mu.Lock()
	turn := rt.activeTurn
	rt.mu.Unlock()

	if turn != nil {
		turn.mu.Lock()
		cp := diff
		turn.msg.DraftDiff = &cp
		snap := cloneChatMessage(turn.msg)
		turn.mu.Unlock()

		_, _ = m.store.UpdateChatMessage(ctx, snap)
		return snap.ID
	}

	// Fallback when invoked directly via loopback HTTP MCP outside an active SendMessage turn.
	msgs, err := m.store.ListChatMessages(ctx, sessionID)
	if err == nil {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == brainstore.ChatRoleAssistant {
				cp := diff
				msgs[i].DraftDiff = &cp
				_, _ = m.store.UpdateChatMessage(ctx, msgs[i])
				return msgs[i].ID
			}
		}
	}
	return ""
}

func (m *Manager) recordWorkspaceMutationOnMessage(
	ctx context.Context,
	rt *sessionRuntime,
	sessionID string,
	mut brainstore.WorkspaceMutation,
) (brainstore.WorkspaceMutation, string) {
	coalesce := func(list []brainstore.WorkspaceMutation) ([]brainstore.WorkspaceMutation, brainstore.WorkspaceMutation) {
		for i := range list {
			if list[i].Kind == mut.Kind && list[i].TargetID == mut.TargetID && !list[i].Reverted {
				// Preserve initial Action and PreviousContent from before this message first mutated TargetID!
				merged := mut
				merged.Action = list[i].Action
				merged.PreviousContent = list[i].PreviousContent
				if merged.Action == brainstore.MutationActionCreated {
					if merged.Kind == brainstore.MutationKindAgent {
						merged.Summary = fmt.Sprintf("Agente %s criado", merged.TargetID)
					} else {
						merged.Summary = fmt.Sprintf("Contexto %s criado", merged.TargetID)
					}
				}
				list[i] = merged
				return list, merged
			}
		}
		return append(list, mut), mut
	}

	rt.mu.Lock()
	turn := rt.activeTurn
	rt.mu.Unlock()

	if turn != nil {
		turn.mu.Lock()
		updatedList, effective := coalesce(turn.msg.WorkspaceMutations)
		turn.msg.WorkspaceMutations = updatedList
		snap := cloneChatMessage(turn.msg)
		turn.mu.Unlock()

		_, _ = m.store.UpdateChatMessage(ctx, snap)
		return effective, snap.ID
	}

	// Fallback when invoked directly via loopback HTTP MCP outside an active SendMessage turn:
	// attach to latest assistant message or create a synthetic tool-mutation assistant record.
	msgs, err := m.store.ListChatMessages(ctx, sessionID)
	if err == nil {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == brainstore.ChatRoleAssistant {
				updatedList, effective := coalesce(msgs[i].WorkspaceMutations)
				msgs[i].WorkspaceMutations = updatedList
				_, _ = m.store.UpdateChatMessage(ctx, msgs[i])
				return effective, msgs[i].ID
			}
		}
	}

	created, cErr := m.store.InsertChatMessage(ctx, brainstore.ChatMessage{
		SessionID:          sessionID,
		Role:               brainstore.ChatRoleAssistant,
		Content:            mut.Summary,
		WorkspaceMutations: []brainstore.WorkspaceMutation{mut},
	})
	if cErr == nil && created != nil {
		return mut, created.ID
	}
	return mut, ""
}

// ---------------------------------------------------------------------------
// Prompt Builders & Argument Helpers
// ---------------------------------------------------------------------------

func buildCopilotSystemPrompt(sess brainstore.ChatSession, priorMsgs []brainstore.ChatMessage) string {
	var b strings.Builder
	b.WriteString("You are the Open Litchi Brain Workflow Copilot — an expert cognitive-circuit architect embedded inside the visual workflow canvas.\n\n")
	b.WriteString("CAPABILITIES & MCP TOOLS (`litchi_workflow`):\n")
	b.WriteString("- `workflow_get_context`: Inspect the live canvas `draft_flow` (including unsaved manual edits), full node/signal schema reference, existing `agents/*.yaml`, `context/*.md`, Slack workspaces/channels, and Open Litchi projects.\n")
	b.WriteString("- `workflow_inspect_run`: Inspect any historical or dry-run `FlowRun` (its Jev signals, per-node traces, Slack thread messages, and proposed/dispatched actions).\n")
	b.WriteString("- `workflow_apply_draft`: Validate and apply an updated workflow DAG directly to the user's live visual canvas (never overwrites production `flows/*.yaml` on disk until the user clicks Save). Preserve existing node `(x, y)` coordinates on unchanged/edited nodes, and omit `position` (or set `{x: 0, y: 0}`) on newly added nodes so topological coordinates are assigned automatically. If validation returns an error, fix it and call `workflow_apply_draft` again in the same turn.\n")
	b.WriteString("- `workflow_simulate`: Run a dry-run simulation of the current `draft_flow` against the inspected run's Slack thread, another thread, a calibration case, or synthetic `test_input` to verify gates, signals, and proposed actions live on the canvas.\n")
	b.WriteString("- `workflow_get_agent` / `workflow_upsert_agent`: Read, create, or edit System 2 agent definitions (`agents/*.yaml`) with automatic 1-click Revert tracking.\n")
	b.WriteString("- `workflow_get_context_doc` / `workflow_upsert_context_doc`: Read, replace, or append calibration/memory bullets (`mode: \"append_bullet\"`) to `context/*.md` with automatic 1-click Revert tracking.\n\n")
	b.WriteString("OPERATING GUIDELINES:\n")
	b.WriteString("1. Always call `workflow_get_context` (and `workflow_inspect_run` when an `active_run_id` is attached) before guessing node IDs, signal names, or agent specs.\n")
	b.WriteString("2. After applying a non-trivial workflow edit with `workflow_apply_draft`, validate your change with `workflow_simulate` when appropriate.\n")
	b.WriteString("3. Reply concisely in the same language as the user (typically Portuguese), explaining root causes, gate thresholds, and exact changes applied.\n")

	if sess.FlowID != "" {
		b.WriteString(fmt.Sprintf("\nCurrent workflow flow_id: %s\n", sess.FlowID))
	}

	// Seed recent conversation transcript so mid-session harness/model switches or
	// fresh stateless sessions retain full conversational continuity.
	if len(priorMsgs) > 0 {
		start := 0
		const maxSeedMessages = 16
		if len(priorMsgs) > maxSeedMessages {
			start = len(priorMsgs) - maxSeedMessages
		}
		b.WriteString("\n<conversation_history>\n")
		for _, m := range priorMsgs[start:] {
			roleLabel := "User"
			if m.Role == brainstore.ChatRoleAssistant {
				roleLabel = "Assistant"
			}
			b.WriteString(fmt.Sprintf("[%s]: %s\n", roleLabel, strings.TrimSpace(m.Content)))
			if m.DraftDiff != nil && m.DraftDiff.Summary != "" {
				b.WriteString(fmt.Sprintf("  (Applied canvas diff: %s)\n", m.DraftDiff.Summary))
			}
			for _, mut := range m.WorkspaceMutations {
				b.WriteString(fmt.Sprintf("  (Workspace mutation: %s %s [%s])\n", mut.Kind, mut.TargetID, mut.Action))
			}
		}
		b.WriteString("</conversation_history>\n")
	}

	return b.String()
}

func buildAgentTurnPrompt(userText, canvasUpdateNote, activeRunID, selectedNodeID string) string {
	var parts []string
	if canvasUpdateNote != "" {
		parts = append(parts, canvasUpdateNote)
	}
	if activeRunID != "" || selectedNodeID != "" {
		var attrs []string
		if activeRunID != "" {
			attrs = append(attrs, fmt.Sprintf("active_run_id=%q", activeRunID))
		}
		if selectedNodeID != "" {
			attrs = append(attrs, fmt.Sprintf("selected_node_id=%q", selectedNodeID))
		}
		parts = append(parts, "<turn_context "+strings.Join(attrs, " ")+" />")
	}
	parts = append(parts, userText)
	return strings.Join(parts, "\n\n")
}

func normalizeIncomingDraft(spec workspace.FlowSpec, fallbackID string) workspace.FlowSpec {
	if strings.TrimSpace(fallbackID) != "" {
		spec.ID = strings.TrimSpace(fallbackID)
	}
	if strings.TrimSpace(spec.Name) == "" && strings.TrimSpace(spec.ID) != "" {
		spec.Name = spec.ID
	}
	if spec.Nodes == nil {
		spec.Nodes = []workspace.NodeSpec{}
	}
	if spec.Edges == nil {
		spec.Edges = []workspace.EdgeSpec{}
	}
	if y, err := workspace.MarshalFlowYAML(spec); err == nil {
		if parsed, pErr := workspace.ParseFlowYAML(y); pErr == nil && parsed != nil {
			// Preserve incoming positions exactly.
			posByID := make(map[string]workspace.Position, len(spec.Nodes))
			for _, n := range spec.Nodes {
				posByID[strings.TrimSpace(n.ID)] = n.Position
			}
			for i := range parsed.Nodes {
				if pos, ok := posByID[parsed.Nodes[i].ID]; ok {
					parsed.Nodes[i].Position = pos
				}
			}
			if ry, mErr := workspace.MarshalFlowYAML(*parsed); mErr == nil {
				parsed.RawYAML = ry
			}
			return *parsed
		}
	}
	return spec
}

func decodeFlowArg(raw any) (*workspace.FlowSpec, error) {
	if raw == nil {
		return nil, nil
	}
	switch typed := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return nil, nil
		}
		var spec workspace.FlowSpec
		if err := json.Unmarshal([]byte(trimmed), &spec); err != nil {
			return nil, err
		}
		return &spec, nil
	default:
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		if string(b) == "null" || string(b) == "{}" {
			return nil, nil
		}
		var spec workspace.FlowSpec
		if err := json.Unmarshal(b, &spec); err != nil {
			return nil, err
		}
		return &spec, nil
	}
}

func normalizeDocFilenameArg(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	if !strings.Contains(name, "/") &&
		!strings.Contains(name, "\\") &&
		!strings.HasPrefix(name, ".") &&
		!strings.HasSuffix(strings.ToLower(name), ".md") {
		name += ".md"
	}
	return name
}

func summarizeSessionTitle(prompt string) string {
	single := strings.Join(strings.Fields(prompt), " ")
	if single == "" {
		return "Nova conversa"
	}
	const maxRunes = 48
	if utf8.RuneCountInString(single) <= maxRunes {
		return single
	}
	runes := []rune(single)
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}

func generateRandomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func stringArg(args map[string]any, key string) string {
	if len(args) == 0 {
		return ""
	}
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, isStr := v.(string); isStr {
		return s
	}
	return fmt.Sprint(v)
}

func boolArg(args map[string]any, key string, fallback bool) bool {
	if len(args) == 0 {
		return fallback
	}
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true", "1", "yes":
			return true
		case "false", "0", "no":
			return false
		}
	case float64:
		return b != 0
	case int:
		return b != 0
	}
	return fallback
}

func cloneChatMessage(in brainstore.ChatMessage) brainstore.ChatMessage {
	out := in
	if in.ToolCalls != nil {
		out.ToolCalls = make([]brainstore.ChatToolCall, len(in.ToolCalls))
		copy(out.ToolCalls, in.ToolCalls)
	}
	if in.DraftDiff != nil {
		dd := *in.DraftDiff
		dd.AddedNodeIDs = append([]string(nil), dd.AddedNodeIDs...)
		dd.UpdatedNodeIDs = append([]string(nil), dd.UpdatedNodeIDs...)
		dd.RemovedNodeIDs = append([]string(nil), dd.RemovedNodeIDs...)
		dd.AddedEdgeIDs = append([]string(nil), dd.AddedEdgeIDs...)
		dd.RemovedEdgeIDs = append([]string(nil), dd.RemovedEdgeIDs...)
		dd.Normalize()
		out.DraftDiff = &dd
	}
	if in.WorkspaceMutations != nil {
		out.WorkspaceMutations = make([]brainstore.WorkspaceMutation, len(in.WorkspaceMutations))
		copy(out.WorkspaceMutations, in.WorkspaceMutations)
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
