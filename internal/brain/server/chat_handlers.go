package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func (m *Module) publishChatStreamEvent(ev chat.StreamEvent) {
	if m == nil || m.broker == nil {
		return
	}
	var sim *BrainChatSimulationPayload
	if ev.Simulation != nil {
		actions := ev.Simulation.ProposedActions
		if actions == nil {
			actions = []brainstore.ActionItem{}
		}
		sim = &BrainChatSimulationPayload{
			Run:             ev.Simulation.Run,
			ProposedActions: actions,
		}
	}

	wsEv := BrainChatStreamEvent{
		SessionID:         ev.SessionID,
		FlowID:            ev.FlowID,
		MessageID:         ev.MessageID,
		Type:              ev.Type,
		Delta:             ev.Delta,
		ToolCall:          ev.ToolCall,
		DraftFlow:         ev.DraftFlow,
		DraftDiff:         ev.DraftDiff,
		WorkspaceMutation: ev.WorkspaceMutation,
		Simulation:        sim,
		Message:           ev.Message,
		Session:           ev.Session,
		Error:             ev.Error,
	}

	m.broker.Publish(BrainStreamEnvelope{
		Kind:      "chat_event",
		ChatEvent: &wsEv,
	})
}

func (m *Module) handleListChatSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	sessions, err := m.chatMgr.ListSessions(r.Context(), brainstore.ChatSessionFilter{
		FlowID: q.Get("flow_id"),
		Limit:  limit,
	})
	if err != nil {
		writeChatError(w, err)
		return
	}
	if sessions == nil {
		sessions = []brainstore.ChatSession{}
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"sessions": sessions,
	})
}

func (m *Module) handleCreateChatSession(w http.ResponseWriter, r *http.Request) {
	var body chat.CreateSessionRequest
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, msgs, err := m.chatMgr.CreateSession(r.Context(), body)
	if err != nil {
		writeChatError(w, err)
		return
	}
	if msgs == nil {
		msgs = []brainstore.ChatMessage{}
	}
	hub.WriteJSON(w, http.StatusCreated, map[string]any{
		"session":  sess,
		"messages": msgs,
	})
}

func (m *Module) handleGetChatSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	sess, msgs, err := m.chatMgr.GetSession(r.Context(), id)
	if err != nil {
		writeChatError(w, err)
		return
	}
	if msgs == nil {
		msgs = []brainstore.ChatMessage{}
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"session":  sess,
		"messages": msgs,
	})
}

func (m *Module) handleDeleteChatSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := m.chatMgr.DeleteSession(r.Context(), id); err != nil && !errors.Is(err, l1store.ErrNotFound) {
		writeChatError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true,
	})
}

func (m *Module) handleSendChatMessage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body chat.SendMessageRequest
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, userMsg, err := m.chatMgr.SendMessage(r.Context(), id, body)
	if err != nil {
		writeChatError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusAccepted, map[string]any{
		"session":      sess,
		"user_message": userMsg,
	})
}

func (m *Module) handleStopChatSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	sess, err := m.chatMgr.StopSession(r.Context(), id)
	if err != nil {
		writeChatError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": sess,
	})
}

func (m *Module) handleRevertChatMutation(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body chat.RevertMutationRequest
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := m.chatMgr.RevertMutation(r.Context(), id, body); err != nil {
		writeChatError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true,
	})
}

func writeChatError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, chat.ErrSessionBusy) || errors.Is(err, chat.ErrMutationConflict):
		hub.WriteJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, workspace.ErrNotFound) || errors.Is(err, l1store.ErrNotFound):
		hub.WriteJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, workspace.ErrInvalidName) ||
		errors.Is(err, workspace.ErrInvalidSpec) ||
		errors.Is(err, circuit.ErrCycleDetected) ||
		errors.Is(err, circuit.ErrInvalidFlow):
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
	default:
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
	}
}
