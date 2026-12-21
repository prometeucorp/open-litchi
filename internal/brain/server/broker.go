package server

import (
	"sync"

	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
)

// ThreadView enriches brainstore.IncomingThread with cognitive Oversee counters,
// status, and 1:1 Open Litchi Workspace links for REST & WebSocket payloads.
type ThreadView struct {
	brainstore.IncomingThread
	PendingOverseeCount int                          `json:"pending_oversee_count"`
	FailedActionCount   int                          `json:"failed_action_count,omitempty"`
	BrainStatus         string                       `json:"brain_status"`
	LinkedEnvironmentID string                       `json:"linked_environment_id,omitempty"`
	LinkedProjectSlug   string                       `json:"linked_project_slug,omitempty"`
	LinkedRunID         string                       `json:"linked_run_id,omitempty"`
	WorkspaceStatus     *circuit.WorkspaceLiveStatus `json:"workspace_status,omitempty"`
}

// BrainChatSimulationPayload carries dry-run results on "simulation_completed" chat_event frames.
type BrainChatSimulationPayload struct {
	Run             *brainstore.FlowRun     `json:"run"`
	ProposedActions []brainstore.ActionItem `json:"proposed_actions"`
}

// BrainChatStreamEvent is the real-time Workflow Copilot event carried inside BrainStreamEnvelope.
type BrainChatStreamEvent struct {
	SessionID         string                        `json:"session_id"`
	FlowID            string                        `json:"flow_id,omitempty"`
	MessageID         string                        `json:"message_id,omitempty"`
	Type              string                        `json:"type"` // "turn_started" | "assistant_delta" | "thought_delta" | "tool_call" | "tool_result" | "draft_updated" | "workspace_mutated" | "simulation_completed" | "turn_complete" | "error"
	Delta             string                        `json:"delta,omitempty"`
	ToolCall          *brainstore.ChatToolCall      `json:"tool_call,omitempty"`
	DraftFlow         *workspace.FlowSpec           `json:"draft_flow,omitempty"`
	DraftDiff         *brainstore.DraftDiff         `json:"draft_diff,omitempty"`
	WorkspaceMutation *brainstore.WorkspaceMutation `json:"workspace_mutation,omitempty"`
	Simulation        *BrainChatSimulationPayload   `json:"simulation,omitempty"`
	Message           *brainstore.ChatMessage       `json:"message,omitempty"`
	Session           *brainstore.ChatSession       `json:"session,omitempty"`
	Error             string                        `json:"error,omitempty"`
}

// BrainStreamEnvelope is the JSON payload pushed over GET /ws/v1/brain/events.
type BrainStreamEnvelope struct {
	Kind                  string                       `json:"kind"` // "subscribed" | "slack_status" | "github_status" | "thread_upsert" | "thread_deleted" | "threads_read" | "threads_cleared" | "flow_run" | "action_item_upsert" | "brain_config" | "chat_event" | "workspace_updated"
	Profile               string                       `json:"profile,omitempty"`
	Status                *SlackStatusResponse         `json:"status,omitempty"`
	GitHubStatus          *GitHubStatusResponse        `json:"github_status,omitempty"`
	ThreadID              string                       `json:"thread_id,omitempty"`
	Thread                *ThreadView                  `json:"thread,omitempty"`
	Workspace             *brainstore.ThreadWorkspace  `json:"workspace,omitempty"`
	WorkspaceStatus       *circuit.WorkspaceLiveStatus `json:"workspace_status,omitempty"`
	Messages              []brainstore.ThreadMessage   `json:"messages,omitempty"`
	RemovedThreadIDs      []string                     `json:"removed_thread_ids,omitempty"`
	Stage                 string                       `json:"stage,omitempty"` // "ws" | "hydrated" | "sync"
	UnreadTotal           int                          `json:"unread_total"`
	PendingOverseeTotal   *int                         `json:"pending_oversee_total,omitempty"`
	ActiveWorkspacesTotal *int                         `json:"active_workspaces_total,omitempty"`
	FlowRun               *brainstore.FlowRun          `json:"flow_run,omitempty"`
	ActionItem            *brainstore.ActionItem       `json:"action_item,omitempty"`
	BrainConfig           *BrainConfigResponse         `json:"brain_config,omitempty"`
	ChatEvent             *BrainChatStreamEvent        `json:"chat_event,omitempty"`
}

// BrainBroker provides non-blocking broadcast pub/sub for real-time Brain UI updates.
type BrainBroker struct {
	mu   sync.RWMutex
	subs map[chan BrainStreamEnvelope]struct{}
}

func NewBrainBroker() *BrainBroker {
	return &BrainBroker{
		subs: make(map[chan BrainStreamEnvelope]struct{}),
	}
}

func (b *BrainBroker) Subscribe() (<-chan BrainStreamEnvelope, func()) {
	ch := make(chan BrainStreamEnvelope, 1024)

	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, ch)
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

func (b *BrainBroker) Publish(env BrainStreamEnvelope) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for ch := range b.subs {
		select {
		case ch <- env:
		default:
		}
	}
}
