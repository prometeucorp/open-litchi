package blueprint

import (
	"fmt"
	"strings"

	corebp "github.com/prometeucorp/open-litchi/internal/blueprint"
)

// AgentSpec contains the Layer 2 Autonomous Runner configuration decoded from
// the opaque `agent:` section of a Layer 1 Blueprint.
type AgentSpec struct {
	DefaultCLI   string  `yaml:"default_cli" json:"default_cli"`
	Browser      *bool   `yaml:"browser,omitempty" json:"browser,omitempty"`
	MaxBudgetUSD float64 `yaml:"max_budget_usd,omitempty" json:"max_budget_usd,omitempty"`
	Instructions string  `yaml:"instructions,omitempty" json:"instructions,omitempty"`
}

// DefaultAgentSpec returns the Layer 2 default autonomous agent specification.
func DefaultAgentSpec() AgentSpec {
	browser := true
	return AgentSpec{
		DefaultCLI: "claude-code",
		Browser:    &browser,
	}
}

// BrowserEnabled reports whether the autonomous browser/Playwright stack is enabled.
func (a AgentSpec) BrowserEnabled() bool {
	if a.Browser == nil {
		return true
	}
	return *a.Browser
}

// DecodeAgent decodes the optional opaque `agent:` YAML node from a Layer 1 Blueprint
// into a validated Layer 2 AgentSpec with Layer 2 defaults applied.
func DecodeAgent(bp corebp.Blueprint) (AgentSpec, error) {
	spec := DefaultAgentSpec()
	if bp.AgentRaw.Kind == 0 {
		return spec, nil
	}
	// Treat explicit `agent: null` as defaults.
	if bp.AgentRaw.Tag == "!!null" {
		return spec, nil
	}
	if err := bp.AgentRaw.Decode(&spec); err != nil {
		return AgentSpec{}, fmt.Errorf("decode blueprint agent section: %w", err)
	}
	spec.DefaultCLI = NormalizeDefaultCLI(spec.DefaultCLI)
	if spec.Browser == nil {
		t := true
		spec.Browser = &t
	}
	if spec.MaxBudgetUSD < 0 {
		return AgentSpec{}, fmt.Errorf("invalid agent.max_budget_usd %v (must be >= 0)", spec.MaxBudgetUSD)
	}
	return spec, nil
}

// NormalizeDefaultCLI canonicalizes CLI adapter aliases (e.g. "agy" -> "antigravity").
func NormalizeDefaultCLI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "claude-code"
	}
	switch strings.ToLower(s) {
	case "agy", "antigravity":
		return "antigravity"
	default:
		return s
	}
}
