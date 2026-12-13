package protocol

import (
	"encoding/json"
	"testing"

	l1 "github.com/prometeucorp/open-litchi/internal/protocol"
)

func TestRunStateHelpers(t *testing.T) {
	active := []RunState{
		RunStateQueued, RunStateProvisioning, RunStateRunning, RunStateNeedsHuman, RunStateVerifying,
	}
	for _, st := range active {
		if !st.IsValid() || !st.IsActive() || st.IsTerminal() {
			t.Fatalf("unexpected classification for active state %q", st)
		}
	}
	if !RunStateReadyForReview.IsValid() || RunStateReadyForReview.IsActive() || RunStateReadyForReview.IsTerminal() {
		t.Fatal("ready_for_review should be valid, non-active, non-terminal")
	}
	terminal := []RunState{RunStateCompleted, RunStateFailed, RunStateCancelled}
	for _, st := range terminal {
		if !st.IsValid() || st.IsActive() || !st.IsTerminal() {
			t.Fatalf("unexpected classification for terminal state %q", st)
		}
	}
	if RunState("hibernated").IsValid() || RunState("destroyed").IsValid() {
		t.Fatal("L1 infra states must not be valid L2 RunStates")
	}
}

func TestLLMProxyProvidersSelectiveJSON(t *testing.T) {
	cfg := LLMProxyRuntimeConfig{
		Enabled: true,
		Token:   "litchi-llm-abc",
		Providers: LLMProxyProviders{
			OpenAI: true,
		},
		ProviderBaseURLOpenAI: "http://127.0.0.1:9102/llm-proxy/openai",
	}
	if !cfg.Providers.Any() {
		t.Fatal("expected Providers.Any() to be true")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded LLMProxyRuntimeConfig
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Providers.Anthropic || !decoded.Providers.OpenAI || decoded.Providers.Gemini {
		t.Fatalf("unexpected selective providers after round-trip: %+v", decoded.Providers)
	}
	if StreamLLMProxy != l1.StreamKind("llm_proxy") {
		t.Fatalf("unexpected StreamLLMProxy kind: %q", StreamLLMProxy)
	}
}
