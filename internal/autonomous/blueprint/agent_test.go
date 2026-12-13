package blueprint

import (
	"testing"

	corebp "github.com/prometeucorp/open-litchi/internal/blueprint"
)

func TestDecodeAgentDefaultsWhenOmitted(t *testing.T) {
	bp, err := corebp.Parse([]byte("version: 2\nname: pure-hub\n"))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	spec, err := DecodeAgent(bp)
	if err != nil {
		t.Fatalf("DecodeAgent failed: %v", err)
	}
	if spec.DefaultCLI != "claude-code" || !spec.BrowserEnabled() || spec.MaxBudgetUSD != 0 {
		t.Fatalf("unexpected default AgentSpec: %+v", spec)
	}
}

func TestDecodeAgentFieldsAndAntigravityAliases(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "canonical", raw: "agent:\n  default_cli: antigravity\n", want: "antigravity"},
		{name: "alias agy", raw: "agent:\n  default_cli: agy\n", want: "antigravity"},
		{name: "alias AGY uppercase", raw: "agent:\n  default_cli: \"  AGY  \"\n", want: "antigravity"},
		{name: "codex", raw: "agent:\n  default_cli: codex\n", want: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bp, err := corebp.Parse([]byte(tc.raw))
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			spec, err := DecodeAgent(bp)
			if err != nil {
				t.Fatalf("DecodeAgent failed: %v", err)
			}
			if spec.DefaultCLI != tc.want {
				t.Fatalf("DefaultCLI = %q, want %q", spec.DefaultCLI, tc.want)
			}
		})
	}

	rawFull := `
version: 2
agent:
  default_cli: codex
  browser: false
  max_budget_usd: 7.5
  instructions: |
    Always test against 127.0.0.1:3000.
`
	bp, err := corebp.Parse([]byte(rawFull))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	spec, err := DecodeAgent(bp)
	if err != nil {
		t.Fatalf("DecodeAgent failed: %v", err)
	}
	if spec.DefaultCLI != "codex" || spec.BrowserEnabled() || spec.MaxBudgetUSD != 7.5 || spec.Instructions == "" {
		t.Fatalf("unexpected decoded AgentSpec: %+v", spec)
	}
}

func TestDecodeAgentRejectsNegativeBudget(t *testing.T) {
	bp, err := corebp.Parse([]byte("agent:\n  max_budget_usd: -1.0\n"))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if _, err := DecodeAgent(bp); err == nil {
		t.Fatal("expected error for negative max_budget_usd, got nil")
	}
}
