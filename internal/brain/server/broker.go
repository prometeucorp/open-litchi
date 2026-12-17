package server

import (
	"sync"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
)

// ThreadView enriches brainstore.IncomingThread with cognitive Oversee counters,
// status, and 1:1 Open Litchi Workspace links for REST & WebSocket payloads.
type ThreadView struct {
	brainstore.IncomingThread
	PendingOverseeCount int    `json:"pending_oversee_count"`
	FailedActionCount   int    `json:"failed_action_count,omitempty"`
	BrainStatus         string `json:"brain_status"`
	LinkedEnvironmentID string `json:"linked_environment_id,omitempty"`
	LinkedProjectSlug   string `json:"linked_project_slug,omitempty"`
}

// BrainStreamEnvelope is the JSON payload pushed over GET /ws/v1/brain/events.
type BrainStreamEnvelope struct {
	Kind                string                     `json:"kind"` // "subscribed" | "slack_status" | "thread_upsert" | "threads_read" | "threads_cleared" | "flow_run" | "action_item_upsert" | "brain_config"
	Profile             string                     `json:"profile,omitempty"`
	Status              *SlackStatusResponse       `json:"status,omitempty"`
	Thread              *ThreadView                `json:"thread,omitempty"`
	Messages            []brainstore.ThreadMessage `json:"messages,omitempty"`
	RemovedThreadIDs    []string                   `json:"removed_thread_ids,omitempty"`
	Stage               string                     `json:"stage,omitempty"` // "ws" | "hydrated" | "sync"
	UnreadTotal         int                        `json:"unread_total"`
	PendingOverseeTotal *int                       `json:"pending_oversee_total,omitempty"`
	FlowRun             *brainstore.FlowRun        `json:"flow_run,omitempty"`
	ActionItem          *brainstore.ActionItem     `json:"action_item,omitempty"`
	BrainConfig         *BrainConfigResponse       `json:"brain_config,omitempty"`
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
	ch := make(chan BrainStreamEnvelope, 256)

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
