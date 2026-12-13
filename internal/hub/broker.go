package hub

import (
	"sync"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// EnvStreamEnvelope is the JSON payload pushed over /ws/v1/environments/{id}/events.
type EnvStreamEnvelope struct {
	Kind        string                  `json:"kind"` // "environment" | "service" | "preview" | "log" | "event"
	Environment *EnvironmentResponse    `json:"environment,omitempty"`
	Service     *EnvironmentServiceView `json:"service,omitempty"`
	Preview     *PreviewResponse        `json:"preview,omitempty"`
	Event       *store.EnvironmentEvent `json:"event,omitempty"`
}

// EnvBroker provides in-memory pub/sub per environment ID for real-time
// Layer 1 infrastructure updates (lifecycle states, logs, services, previews).
type EnvBroker struct {
	mu   sync.RWMutex
	subs map[string]map[chan EnvStreamEnvelope]struct{}
}

func NewEnvBroker() *EnvBroker {
	return &EnvBroker{
		subs: make(map[string]map[chan EnvStreamEnvelope]struct{}),
	}
}

// Subscribe registers a subscriber channel for envID and returns the
// receive-only channel along with an idempotent unsubscribe function.
func (b *EnvBroker) Subscribe(envID string) (<-chan EnvStreamEnvelope, func()) {
	ch := make(chan EnvStreamEnvelope, 256)

	b.mu.Lock()
	set, ok := b.subs[envID]
	if !ok {
		set = make(map[chan EnvStreamEnvelope]struct{})
		b.subs[envID] = set
	}
	set[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if set, ok := b.subs[envID]; ok {
				delete(set, ch)
				if len(set) == 0 {
					delete(b.subs, envID)
				}
			}
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

// Publish sends an envelope to all active subscribers for envID without blocking.
func (b *EnvBroker) Publish(envID string, env EnvStreamEnvelope) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	set := b.subs[envID]
	for ch := range set {
		select {
		case ch <- env:
		default:
		}
	}
}

func (b *EnvBroker) PublishEnvironment(env *EnvironmentResponse) {
	if env == nil {
		return
	}
	cp := *env
	b.Publish(env.ID, EnvStreamEnvelope{
		Kind:        "environment",
		Environment: &cp,
	})
}

func (b *EnvBroker) PublishEvent(envID string, ev *store.EnvironmentEvent) {
	if ev == nil {
		return
	}
	cp := *ev
	kind := "event"
	if ev.Type == protocol.EnvEventLog {
		kind = "log"
	}
	b.Publish(envID, EnvStreamEnvelope{
		Kind:  kind,
		Event: &cp,
	})
}

func (b *EnvBroker) PublishService(envID string, svc *EnvironmentServiceView) {
	if svc == nil {
		return
	}
	cp := *svc
	b.Publish(envID, EnvStreamEnvelope{
		Kind:    "service",
		Service: &cp,
	})
}

func (b *EnvBroker) PublishPreview(envID string, prev *PreviewResponse) {
	if prev == nil {
		return
	}
	cp := *prev
	b.Publish(envID, EnvStreamEnvelope{
		Kind:    "preview",
		Preview: &cp,
	})
}
