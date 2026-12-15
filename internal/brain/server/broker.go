package server

import (
	"sync"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
)

// BrainStreamEnvelope is the JSON payload pushed over GET /ws/v1/brain/events.
type BrainStreamEnvelope struct {
	Kind             string                     `json:"kind"` // "subscribed" | "slack_status" | "thread_upsert" | "threads_read" | "threads_cleared"
	Profile          string                     `json:"profile,omitempty"`
	Status           *SlackStatusResponse       `json:"status,omitempty"`
	Thread           *brainstore.IncomingThread `json:"thread,omitempty"`
	Messages         []brainstore.ThreadMessage `json:"messages,omitempty"`
	RemovedThreadIDs []string                   `json:"removed_thread_ids,omitempty"`
	Stage            string                     `json:"stage,omitempty"` // "ws" | "hydrated" | "sync"
	UnreadTotal      int                        `json:"unread_total"`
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
