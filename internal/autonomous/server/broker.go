package server

import (
	"sync"

	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
)

// RunStreamEnvelope is the JSON payload pushed over /ws/v1/runs/{id}/events.
type RunStreamEnvelope struct {
	Kind        string                   `json:"kind"` // "run" | "environment" | "event" | "artifact" | "preview"
	Run         *autostore.AgentRun      `json:"run,omitempty"`
	Environment *hub.EnvironmentResponse `json:"environment,omitempty"`
	Event       *autostore.RunEvent      `json:"event,omitempty"`
	Artifact    *autostore.Artifact      `json:"artifact,omitempty"`
	Preview     *hub.PreviewResponse     `json:"preview,omitempty"`
}

// RunBroker provides in-memory pub/sub per runID for real-time WebSocket updates,
// plus global cross-run observers for control-plane lifecycle bridges.
type RunBroker struct {
	mu        sync.RWMutex
	subs      map[string]map[chan RunStreamEnvelope]struct{}
	nextObsID uint64
	observers map[uint64]func(RunStreamEnvelope)
}

func NewRunBroker() *RunBroker {
	return &RunBroker{
		subs:      make(map[string]map[chan RunStreamEnvelope]struct{}),
		observers: make(map[uint64]func(RunStreamEnvelope)),
	}
}

// RegisterObserver registers a callback invoked safely on every PublishRun and
// PublishEvent call across all runs, returning an idempotent unregister function.
func (b *RunBroker) RegisterObserver(fn func(RunStreamEnvelope)) func() {
	if b == nil || fn == nil {
		return func() {}
	}
	b.mu.Lock()
	b.nextObsID++
	id := b.nextObsID
	b.observers[id] = fn
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.observers, id)
			b.mu.Unlock()
		})
	}
}

func (b *RunBroker) notifyObservers(env RunStreamEnvelope) {
	b.mu.RLock()
	if len(b.observers) == 0 {
		b.mu.RUnlock()
		return
	}
	fns := make([]func(RunStreamEnvelope), 0, len(b.observers))
	for _, fn := range b.observers {
		fns = append(fns, fn)
	}
	b.mu.RUnlock()

	for _, fn := range fns {
		func(cb func(RunStreamEnvelope)) {
			defer func() { _ = recover() }()
			cb(env)
		}(fn)
	}
}

// Subscribe registers a subscriber channel for runID and returns the receive-only
// channel along with an idempotent unsubscribe function.
func (b *RunBroker) Subscribe(runID string) (<-chan RunStreamEnvelope, func()) {
	ch := make(chan RunStreamEnvelope, 256)

	b.mu.Lock()
	set, ok := b.subs[runID]
	if !ok {
		set = make(map[chan RunStreamEnvelope]struct{})
		b.subs[runID] = set
	}
	set[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if set, ok := b.subs[runID]; ok {
				delete(set, ch)
				if len(set) == 0 {
					delete(b.subs, runID)
				}
			}
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

// Publish sends an envelope to all active subscribers for runID without blocking.
func (b *RunBroker) Publish(runID string, env RunStreamEnvelope) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	set := b.subs[runID]
	for ch := range set {
		select {
		case ch <- env:
		default:
		}
	}
}

func (b *RunBroker) PublishRun(run *autostore.AgentRun) {
	if run == nil {
		return
	}
	cp := *run
	env := RunStreamEnvelope{
		Kind: "run",
		Run:  &cp,
	}
	b.Publish(run.ID, env)
	b.notifyObservers(env)
}

func (b *RunBroker) PublishEnvironment(runID string, env *hub.EnvironmentResponse) {
	if env == nil || runID == "" {
		return
	}
	cp := *env
	b.Publish(runID, RunStreamEnvelope{
		Kind:        "environment",
		Environment: &cp,
	})
}

func (b *RunBroker) PublishEvent(runID string, ev *autostore.RunEvent) {
	if ev == nil {
		return
	}
	cp := *ev
	if cp.RunID == "" {
		cp.RunID = runID
	}
	targetRunID := runID
	if targetRunID == "" {
		targetRunID = cp.RunID
	}
	env := RunStreamEnvelope{
		Kind:  "event",
		Event: &cp,
	}
	b.Publish(targetRunID, env)
	b.notifyObservers(env)
}

func (b *RunBroker) PublishArtifact(runID string, art *autostore.Artifact) {
	if art == nil {
		return
	}
	cp := *art
	b.Publish(runID, RunStreamEnvelope{
		Kind:     "artifact",
		Artifact: &cp,
	})
}

func (b *RunBroker) PublishPreview(runID string, prev *hub.PreviewResponse) {
	if prev == nil || runID == "" {
		return
	}
	cp := *prev
	b.Publish(runID, RunStreamEnvelope{
		Kind:    "preview",
		Preview: &cp,
	})
}
