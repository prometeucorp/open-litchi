package controlplane

import (
	"sync"

	"github.com/prometeucorp/open-litchi/internal/store"
)

// StreamEnvelope is the JSON payload pushed over /ws/sessions/{id}/events.
type StreamEnvelope struct {
	Kind     string              `json:"kind"`
	Event    *store.SessionEvent `json:"event,omitempty"`
	Session  *store.Session      `json:"session,omitempty"`
	Artifact *store.Artifact     `json:"artifact,omitempty"`
	Preview  *store.Preview      `json:"preview,omitempty"`
}

// Broker provides in-memory pub/sub per sessionID for real-time WebSocket updates.
type Broker struct {
	mu   sync.RWMutex
	subs map[string]map[chan StreamEnvelope]struct{}
}

func NewBroker() *Broker {
	return &Broker{
		subs: make(map[string]map[chan StreamEnvelope]struct{}),
	}
}

// Subscribe registers a subscriber channel for a sessionID and returns the
// receive-only channel along with an idempotent unsubscribe function.
func (b *Broker) Subscribe(sessionID string) (<-chan StreamEnvelope, func()) {
	ch := make(chan StreamEnvelope, 256)

	b.mu.Lock()
	set, ok := b.subs[sessionID]
	if !ok {
		set = make(map[chan StreamEnvelope]struct{})
		b.subs[sessionID] = set
	}
	set[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if set, ok := b.subs[sessionID]; ok {
				delete(set, ch)
				if len(set) == 0 {
					delete(b.subs, sessionID)
				}
			}
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

// Publish sends an envelope to all active subscribers for sessionID without blocking.
func (b *Broker) Publish(sessionID string, env StreamEnvelope) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	set := b.subs[sessionID]
	for ch := range set {
		select {
		case ch <- env:
		default:
		}
	}
}

func (b *Broker) PublishEvent(sessionID string, ev *store.SessionEvent) {
	if ev == nil {
		return
	}
	cp := *ev
	b.Publish(sessionID, StreamEnvelope{
		Kind:  "event",
		Event: &cp,
	})
}

func (b *Broker) PublishSession(sess *store.Session) {
	if sess == nil {
		return
	}
	cp := *sess
	b.Publish(sess.ID, StreamEnvelope{
		Kind:    "session",
		Session: &cp,
	})
}

func (b *Broker) PublishArtifact(sessionID string, art *store.Artifact) {
	if art == nil {
		return
	}
	cp := *art
	b.Publish(sessionID, StreamEnvelope{
		Kind:     "artifact",
		Artifact: &cp,
	})
}

func (b *Broker) PublishPreview(sessionID string, prev *store.Preview) {
	if prev == nil {
		return
	}
	cp := *prev
	b.Publish(sessionID, StreamEnvelope{
		Kind:    "preview",
		Preview: &cp,
	})
}
