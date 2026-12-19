package workspace

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	l1store "github.com/prometeucorp/open-litchi/internal/store"
	"gopkg.in/yaml.v3"
)

// notFoundError matches workspace.ErrNotFound, store.ErrNotFound, and os.ErrNotExist
// via errors.Is so callers across Layer 3 can inspect 404 conditions uniformly.
type notFoundError struct {
	msg string
}

func (e notFoundError) Error() string { return e.msg }

func (e notFoundError) Is(target error) bool {
	return target == l1store.ErrNotFound || target == os.ErrNotExist
}

var (
	// ErrNotFound indicates a requested context doc, agent, or flow file does not exist.
	ErrNotFound error = notFoundError{msg: "workspace item not found"}
	// ErrInvalidName indicates an empty, malformed, or path-traversal filename/ID.
	ErrInvalidName = errors.New("invalid workspace item name")
	// ErrInvalidSpec indicates a malformed YAML document or invalid agent/flow specification.
	ErrInvalidSpec = errors.New("invalid workspace specification")
)

// Valid circuit DAG node types.
const (
	NodeTypeTrigger         = "trigger"
	NodeTypeContext         = "context"
	NodeTypeClassifier      = "classifier"
	NodeTypeGate            = "gate"
	NodeTypeAgent           = "agent"
	NodeTypeLitchiWorkspace = "litchi_workspace"
	NodeTypeOutbox          = "outbox"
)

// Valid question types for Jev / classifier nodes.
const (
	QuestionTypeNoul   = "noul"
	QuestionTypeChoice = "choice"
	QuestionTypeScore  = "score"
)

var validNodeTypes = map[string]struct{}{
	NodeTypeTrigger:         {},
	NodeTypeContext:         {},
	NodeTypeClassifier:      {},
	NodeTypeGate:            {},
	NodeTypeAgent:           {},
	NodeTypeLitchiWorkspace: {},
	NodeTypeOutbox:          {},
}

// ValidNodeTypes returns the canonical list of supported circuit node types.
func ValidNodeTypes() []string {
	return []string{
		NodeTypeTrigger,
		NodeTypeContext,
		NodeTypeClassifier,
		NodeTypeGate,
		NodeTypeAgent,
		NodeTypeLitchiWorkspace,
		NodeTypeOutbox,
	}
}

// IsValidNodeType reports whether nodeType is one of the 7 supported circuit node types.
func IsValidNodeType(nodeType string) bool {
	_, ok := validNodeTypes[strings.TrimSpace(nodeType)]
	return ok
}

// ContextDoc represents a Markdown document under <brain-dir>/context/*.md.
type ContextDoc struct {
	Filename  string    `json:"filename" yaml:"filename"`
	Title     string    `json:"title" yaml:"title"`
	Content   string    `json:"content" yaml:"content"`
	UpdatedAt time.Time `json:"updated_at" yaml:"updated_at"`
}

// AgentSpec represents a CLI or API agent definition under <brain-dir>/agents/*.yaml.
type AgentSpec struct {
	ID           string   `json:"id" yaml:"id"`
	Name         string   `json:"name" yaml:"name"`
	Harness      string   `json:"harness" yaml:"harness"`
	Model        string   `json:"model" yaml:"model,omitempty"`
	Workdir      string   `json:"workdir" yaml:"workdir,omitempty"`
	MaxTurns     int      `json:"max_turns" yaml:"max_turns,omitempty"`
	TimeoutSec   int      `json:"timeout_sec" yaml:"timeout_sec,omitempty"`
	ContextFiles []string `json:"context_files" yaml:"context_files,omitempty"`
	SystemPrompt string   `json:"system_prompt" yaml:"system_prompt"`
	RawYAML      string   `json:"raw_yaml,omitempty" yaml:"-"`
}

// Position stores 2D visual coordinates for a node on the circuit canvas.
type Position struct {
	X float64 `json:"x" yaml:"x"`
	Y float64 `json:"y" yaml:"y"`
}

// QuestionSpec defines one System 1 classification question (noul, choice, or score).
// Criteria holds map[string]string for "choice" and []string for "score".
type QuestionSpec struct {
	Type         string `json:"type" yaml:"type"`
	Instructions string `json:"instructions" yaml:"instructions"`
	Criteria     any    `json:"criteria,omitempty" yaml:"criteria,omitempty"`
}

// Normalized returns a copy of q with trimmed strings and Criteria coerced into
// canonical Go types (map[string]string for "choice", []string for "score", nil for "noul").
func (q QuestionSpec) Normalized() QuestionSpec {
	qType := strings.ToLower(strings.TrimSpace(q.Type))
	out := QuestionSpec{
		Type:         qType,
		Instructions: strings.TrimSpace(q.Instructions),
	}
	out.Criteria = NormalizeCriteria(qType, q.Criteria)
	return out
}

// ChoiceCriteria extracts choice criteria as map[string]string from either YAML or JSON unmarshaled values.
func (q QuestionSpec) ChoiceCriteria() (map[string]string, bool) {
	return toStringMap(q.Criteria)
}

// ScoreCriteria extracts score criteria as []string from either YAML or JSON unmarshaled values.
func (q QuestionSpec) ScoreCriteria() ([]string, bool) {
	return toStringSlice(q.Criteria)
}

// NormalizeCriteria normalizes raw YAML/JSON criteria representations according to questionType:
// - "choice": map[string]string
// - "score":  []string
// - "noul":   nil
// When questionType is empty, maps normalize to map[string]string and slices normalize to []string.
func NormalizeCriteria(questionType string, raw any) any {
	if raw == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(questionType)) {
	case QuestionTypeNoul:
		return nil
	case QuestionTypeChoice:
		if m, ok := toStringMap(raw); ok && len(m) > 0 {
			return m
		}
		return nil
	case QuestionTypeScore:
		if s, ok := toStringSlice(raw); ok && len(s) > 0 {
			return s
		}
		return nil
	default:
		if m, ok := toStringMap(raw); ok {
			return m
		}
		if s, ok := toStringSlice(raw); ok {
			return s
		}
		return sanitizeJSONCompatible(raw)
	}
}

// GateCondition represents a threshold or equality predicate evaluated by a "gate" node.
type GateCondition struct {
	Signal string `json:"signal" yaml:"signal"`
	Op     string `json:"op" yaml:"op"`
	Value  any    `json:"value" yaml:"value"`
}

// NodeSpec represents a single cognitive building block in a circuit DAG.
type NodeSpec struct {
	ID       string         `json:"id" yaml:"id"`
	Type     string         `json:"type" yaml:"type"`
	Label    string         `json:"label" yaml:"label"`
	Position Position       `json:"position" yaml:"position"`
	Config   map[string]any `json:"config" yaml:"config,omitempty"`
}

// Questions extracts and normalizes classifier QuestionSpecs from n.Config["questions"],
// handling both map-keyed YAML/JSON specs and slice-based question representations.
func (n NodeSpec) Questions() map[string]QuestionSpec {
	return ExtractQuestions(n.Config)
}

// GateConditions extracts "all" and "any" GateCondition slices from n.Config.
func (n NodeSpec) GateConditions() (all []GateCondition, anyConds []GateCondition) {
	return ExtractGateConditions(n.Config)
}

// EdgeSpec represents a directed synapse edge between two nodes in a circuit DAG.
type EdgeSpec struct {
	ID    string `json:"id" yaml:"id"`
	From  string `json:"from" yaml:"from"`
	To    string `json:"to" yaml:"to"`
	Label string `json:"label,omitempty" yaml:"label,omitempty"`
}

// FlowSpec represents a prioritized circuit DAG stored under <brain-dir>/flows/*.yaml.
type FlowSpec struct {
	ID          string     `json:"id" yaml:"id"`
	Name        string     `json:"name" yaml:"name"`
	Description string     `json:"description,omitempty" yaml:"description,omitempty"`
	Enabled     bool       `json:"enabled" yaml:"enabled"`
	Priority    int        `json:"priority" yaml:"priority"`
	Nodes       []NodeSpec `json:"nodes" yaml:"nodes"`
	Edges       []EdgeSpec `json:"edges" yaml:"edges"`
	RawYAML     string     `json:"raw_yaml,omitempty" yaml:"-"`
	UpdatedAt   time.Time  `json:"updated_at,omitempty" yaml:"-"`
}

// ExtractQuestions parses and normalizes classifier questions from a node config map.
func ExtractQuestions(config map[string]any) map[string]QuestionSpec {
	out := make(map[string]QuestionSpec)
	if len(config) == 0 {
		return out
	}
	raw, ok := config["questions"]
	if !ok || raw == nil {
		return out
	}

	switch typed := raw.(type) {
	case map[string]QuestionSpec:
		for k, v := range typed {
			key := strings.TrimSpace(k)
			if key != "" {
				out[key] = v.Normalized()
			}
		}
	case map[string]any:
		for k, v := range typed {
			key := strings.TrimSpace(k)
			if key == "" {
				continue
			}
			if qs, ok := parseQuestionEntry(v); ok {
				out[key] = qs
			}
		}
	case map[any]any:
		for k, v := range typed {
			key := strings.TrimSpace(fmt.Sprint(k))
			if key == "" {
				continue
			}
			if qs, ok := parseQuestionEntry(v); ok {
				out[key] = qs
			}
		}
	case []any:
		for _, item := range typed {
			m, ok := toAnyStringMap(item)
			if !ok {
				continue
			}
			key := firstString(m, "signal", "key", "id")
			if key == "" {
				continue
			}
			if qs, ok := parseQuestionEntry(m); ok {
				out[key] = qs
			}
		}
	}
	return out
}

func parseQuestionEntry(v any) (QuestionSpec, bool) {
	if qs, ok := v.(QuestionSpec); ok {
		return qs.Normalized(), true
	}
	m, ok := toAnyStringMap(v)
	if !ok {
		return QuestionSpec{}, false
	}
	qType := firstString(m, "type", "kind")
	if qType == "" {
		qType = QuestionTypeNoul
	}
	instructions := firstString(m, "instructions", "prompt")
	qs := QuestionSpec{
		Type:         qType,
		Instructions: instructions,
		Criteria:     m["criteria"],
	}
	return qs.Normalized(), true
}

// ExtractGateConditions extracts normalized "all" and "any" GateCondition slices from a gate node config.
func ExtractGateConditions(config map[string]any) (all []GateCondition, anyConds []GateCondition) {
	if len(config) == 0 {
		return nil, nil
	}
	all = parseGateConditionSlice(config["all"])
	anyConds = parseGateConditionSlice(config["any"])

	// Support alternate { mode: "all"|"any", rules: [...] } representation if present.
	if len(all) == 0 && len(anyConds) == 0 {
		if rules := parseGateConditionSlice(config["rules"]); len(rules) > 0 {
			mode := strings.ToLower(firstString(config, "mode"))
			if mode == "any" {
				anyConds = rules
			} else {
				all = rules
			}
		}
	}
	return all, anyConds
}

func parseGateConditionSlice(raw any) []GateCondition {
	if raw == nil {
		return nil
	}
	if typed, ok := raw.([]GateCondition); ok {
		out := make([]GateCondition, 0, len(typed))
		for _, c := range typed {
			if strings.TrimSpace(c.Signal) != "" && strings.TrimSpace(c.Op) != "" {
				out = append(out, GateCondition{
					Signal: strings.TrimSpace(c.Signal),
					Op:     strings.TrimSpace(c.Op),
					Value:  sanitizeJSONCompatible(c.Value),
				})
			}
		}
		return out
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]GateCondition, 0, len(items))
	for _, item := range items {
		if gc, ok := item.(GateCondition); ok {
			out = append(out, GateCondition{
				Signal: strings.TrimSpace(gc.Signal),
				Op:     strings.TrimSpace(gc.Op),
				Value:  sanitizeJSONCompatible(gc.Value),
			})
			continue
		}
		m, ok := toAnyStringMap(item)
		if !ok {
			continue
		}
		sig := firstString(m, "signal")
		op := firstString(m, "op")
		if sig == "" || op == "" {
			continue
		}
		out = append(out, GateCondition{
			Signal: sig,
			Op:     op,
			Value:  sanitizeJSONCompatible(m["value"]),
		})
	}
	return out
}

// ParseAgentYAML parses and validates a YAML agent specification, populating RawYAML.
func ParseAgentYAML(rawYAML string) (*AgentSpec, error) {
	trimmed := strings.TrimSpace(rawYAML)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty agent yaml", ErrInvalidSpec)
	}
	var spec AgentSpec
	if err := yaml.Unmarshal([]byte(rawYAML), &spec); err != nil {
		return nil, fmt.Errorf("%w: parse agent yaml: %v", ErrInvalidSpec, err)
	}
	normalizeAgentSpec(&spec)
	spec.RawYAML = ensureTrailingNewline(rawYAML)
	return &spec, nil
}

// MarshalAgentYAML validates and serializes an AgentSpec into canonical YAML, returning the YAML string.
func MarshalAgentYAML(spec AgentSpec) (string, error) {
	normalizeAgentSpec(&spec)
	if err := ValidateAgentSpec(spec); err != nil {
		return "", err
	}
	data, err := yaml.Marshal(&spec)
	if err != nil {
		return "", fmt.Errorf("%w: marshal agent yaml: %v", ErrInvalidSpec, err)
	}
	return ensureTrailingNewline(string(data)), nil
}

// ValidateAgentSpec checks that an AgentSpec has a safe ID, name, and harness.
func ValidateAgentSpec(spec AgentSpec) error {
	if _, err := sanitizeID(spec.ID); err != nil {
		return fmt.Errorf("%w: agent id: %w", ErrInvalidSpec, err)
	}
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("%w: agent name is required", ErrInvalidSpec)
	}
	if strings.TrimSpace(spec.Harness) == "" {
		return fmt.Errorf("%w: agent harness is required", ErrInvalidSpec)
	}
	if spec.MaxTurns < 0 {
		return fmt.Errorf("%w: max_turns must be >= 0", ErrInvalidSpec)
	}
	if spec.TimeoutSec < 0 {
		return fmt.Errorf("%w: timeout_sec must be >= 0", ErrInvalidSpec)
	}
	for _, cf := range spec.ContextFiles {
		if _, err := sanitizeMarkdownFilename(cf); err != nil {
			return fmt.Errorf("%w: invalid context_file %q: %w", ErrInvalidSpec, cf, err)
		}
	}
	return nil
}

func normalizeAgentSpec(spec *AgentSpec) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Harness = strings.TrimSpace(spec.Harness)
	spec.Model = strings.TrimSpace(spec.Model)
	spec.Workdir = strings.TrimSpace(spec.Workdir)
	if spec.Name == "" && spec.ID != "" {
		spec.Name = spec.ID
	}
	if spec.ContextFiles == nil {
		spec.ContextFiles = []string{}
	} else {
		cleaned := make([]string, 0, len(spec.ContextFiles))
		for _, f := range spec.ContextFiles {
			if tf := strings.TrimSpace(f); tf != "" {
				cleaned = append(cleaned, tf)
			}
		}
		spec.ContextFiles = cleaned
	}
}

// ParseFlowYAML parses, normalizes, and validates a YAML flow specification, populating RawYAML.
func ParseFlowYAML(rawYAML string) (*FlowSpec, error) {
	return parseFlowYAMLInternal(rawYAML, "")
}

func parseFlowYAMLInternal(rawYAML string, fallbackID string) (*FlowSpec, error) {
	trimmed := strings.TrimSpace(rawYAML)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty flow yaml", ErrInvalidSpec)
	}
	var spec FlowSpec
	if err := yaml.Unmarshal([]byte(rawYAML), &spec); err != nil {
		return nil, fmt.Errorf("%w: parse flow yaml: %v", ErrInvalidSpec, err)
	}
	if strings.TrimSpace(spec.ID) == "" && strings.TrimSpace(fallbackID) != "" {
		spec.ID = strings.TrimSpace(fallbackID)
	}
	normalizeFlowSpec(&spec)
	if err := ValidateFlowSpec(spec); err != nil {
		return nil, err
	}
	spec.RawYAML = ensureTrailingNewline(rawYAML)
	return &spec, nil
}

// MarshalFlowYAML validates and serializes a FlowSpec into canonical YAML.
func MarshalFlowYAML(spec FlowSpec) (string, error) {
	normalizeFlowSpec(&spec)
	if err := ValidateFlowSpec(spec); err != nil {
		return "", err
	}
	data, err := yaml.Marshal(&spec)
	if err != nil {
		return "", fmt.Errorf("%w: marshal flow yaml: %v", ErrInvalidSpec, err)
	}
	return ensureTrailingNewline(string(data)), nil
}

// ValidateFlowSpec validates flow identifiers, node types, node ID uniqueness, and edge endpoints.
func ValidateFlowSpec(spec FlowSpec) error {
	if _, err := sanitizeID(spec.ID); err != nil {
		return fmt.Errorf("%w: flow id: %w", ErrInvalidSpec, err)
	}
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("%w: flow name is required", ErrInvalidSpec)
	}

	nodeIDs := make(map[string]struct{}, len(spec.Nodes))
	for i, n := range spec.Nodes {
		if n.ID == "" {
			return fmt.Errorf("%w: node[%d] id is required", ErrInvalidSpec, i)
		}
		if _, dup := nodeIDs[n.ID]; dup {
			return fmt.Errorf("%w: duplicate node id %q", ErrInvalidSpec, n.ID)
		}
		if !IsValidNodeType(n.Type) {
			return fmt.Errorf("%w: node %q has unsupported type %q (valid: %s)", ErrInvalidSpec, n.ID, n.Type, strings.Join(ValidNodeTypes(), ", "))
		}
		nodeIDs[n.ID] = struct{}{}
	}

	edgeIDs := make(map[string]struct{}, len(spec.Edges))
	for i, e := range spec.Edges {
		if e.ID == "" {
			return fmt.Errorf("%w: edge[%d] id is required", ErrInvalidSpec, i)
		}
		if _, dup := edgeIDs[e.ID]; dup {
			return fmt.Errorf("%w: duplicate edge id %q", ErrInvalidSpec, e.ID)
		}
		if _, ok := nodeIDs[e.From]; !ok {
			return fmt.Errorf("%w: edge %q references unknown source node %q", ErrInvalidSpec, e.ID, e.From)
		}
		if _, ok := nodeIDs[e.To]; !ok {
			return fmt.Errorf("%w: edge %q references unknown target node %q", ErrInvalidSpec, e.ID, e.To)
		}
		if e.From == e.To {
			return fmt.Errorf("%w: edge %q forms a self-loop on node %q", ErrInvalidSpec, e.ID, e.From)
		}
		edgeIDs[e.ID] = struct{}{}
	}
	return nil
}

func normalizeFlowSpec(spec *FlowSpec) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Description = strings.TrimSpace(spec.Description)
	if spec.Name == "" && spec.ID != "" {
		spec.Name = spec.ID
	}
	if spec.Nodes == nil {
		spec.Nodes = []NodeSpec{}
	}
	for i := range spec.Nodes {
		spec.Nodes[i].ID = strings.TrimSpace(spec.Nodes[i].ID)
		spec.Nodes[i].Type = strings.TrimSpace(spec.Nodes[i].Type)
		spec.Nodes[i].Label = strings.TrimSpace(spec.Nodes[i].Label)
		if spec.Nodes[i].Label == "" {
			spec.Nodes[i].Label = spec.Nodes[i].ID
		}
		if spec.Nodes[i].Config == nil {
			spec.Nodes[i].Config = map[string]any{}
		} else {
			sanitized, ok := sanitizeJSONCompatible(spec.Nodes[i].Config).(map[string]any)
			if ok {
				spec.Nodes[i].Config = sanitized
			} else {
				spec.Nodes[i].Config = map[string]any{}
			}
		}
		// Normalize embedded classifier question criteria for consistent YAML <-> JSON roundtrips.
		if spec.Nodes[i].Type == NodeTypeClassifier {
			normalizeClassifierNodeConfig(spec.Nodes[i].Config)
		}
	}

	if spec.Edges == nil {
		spec.Edges = []EdgeSpec{}
	}
	usedEdgeIDs := make(map[string]struct{}, len(spec.Edges))
	for i := range spec.Edges {
		spec.Edges[i].ID = strings.TrimSpace(spec.Edges[i].ID)
		spec.Edges[i].From = strings.TrimSpace(spec.Edges[i].From)
		spec.Edges[i].To = strings.TrimSpace(spec.Edges[i].To)
		spec.Edges[i].Label = strings.TrimSpace(spec.Edges[i].Label)
		if spec.Edges[i].ID != "" {
			usedEdgeIDs[spec.Edges[i].ID] = struct{}{}
		}
	}
	for i := range spec.Edges {
		if spec.Edges[i].ID == "" {
			candidate := fmt.Sprintf("e%d", i+1)
			for n := i + 1; ; n++ {
				if _, exists := usedEdgeIDs[candidate]; !exists {
					break
				}
				candidate = fmt.Sprintf("e%d_%d", i+1, n)
			}
			spec.Edges[i].ID = candidate
			usedEdgeIDs[candidate] = struct{}{}
		}
	}
}

func normalizeClassifierNodeConfig(cfg map[string]any) {
	rawQ, hasQ := cfg["questions"]
	if !hasQ || rawQ == nil {
		return
	}
	qMap, ok := toAnyStringMap(rawQ)
	if !ok {
		return
	}
	normalized := make(map[string]any, len(qMap))
	keys := make([]string, 0, len(qMap))
	for k := range qMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		qs, ok := parseQuestionEntry(qMap[k])
		if !ok {
			normalized[k] = sanitizeJSONCompatible(qMap[k])
			continue
		}
		entry := map[string]any{
			"type":         qs.Type,
			"instructions": qs.Instructions,
		}
		if qs.Criteria != nil {
			entry["criteria"] = qs.Criteria
		}
		normalized[k] = entry
	}
	cfg["questions"] = normalized
}

// sanitizeJSONCompatible recursively converts map[any]any produced by YAML unmarshaling
// into map[string]any so encoding/json never fails on arbitrary node configs.
func sanitizeJSONCompatible(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = sanitizeJSONCompatible(item)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[fmt.Sprint(k)] = sanitizeJSONCompatible(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = sanitizeJSONCompatible(item)
		}
		return out
	default:
		return v
	}
}

func toAnyStringMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[fmt.Sprint(k)] = val
		}
		return out, true
	default:
		return nil, false
	}
}

func toStringMap(v any) (map[string]string, bool) {
	switch m := v.(type) {
	case map[string]string:
		out := make(map[string]string, len(m))
		for k, val := range m {
			out[strings.TrimSpace(k)] = strings.TrimSpace(val)
		}
		return out, true
	case map[string]any:
		out := make(map[string]string, len(m))
		for k, val := range m {
			if val == nil {
				out[strings.TrimSpace(k)] = ""
				continue
			}
			out[strings.TrimSpace(k)] = strings.TrimSpace(fmt.Sprint(val))
		}
		return out, true
	case map[any]any:
		out := make(map[string]string, len(m))
		for k, val := range m {
			ks := strings.TrimSpace(fmt.Sprint(k))
			if val == nil {
				out[ks] = ""
				continue
			}
			out[ks] = strings.TrimSpace(fmt.Sprint(val))
		}
		return out, true
	default:
		return nil, false
	}
}

func toStringSlice(v any) ([]string, bool) {
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			out = append(out, strings.TrimSpace(item))
		}
		return out, true
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if item == nil {
				continue
			}
			out = append(out, strings.TrimSpace(fmt.Sprint(item)))
		}
		return out, true
	default:
		return nil, false
	}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			if s, isStr := raw.(string); isStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			} else if trimmed := strings.TrimSpace(fmt.Sprint(raw)); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func ensureTrailingNewline(s string) string {
	if s == "" {
		return ""
	}
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// extractMarkdownTitle extracts the first top-level "# Heading" from content,
// falling back to a humanized title derived from filename.
func extractMarkdownTitle(filename, content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			title := strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			if title != "" {
				return title
			}
		}
	}
	stem := strings.TrimSuffix(filename, ".md")
	stem = strings.ReplaceAll(stem, "_", " ")
	stem = strings.ReplaceAll(stem, "-", " ")
	parts := strings.Fields(stem)
	for i, p := range parts {
		if strings.EqualFold(p, "okrs") {
			parts[i] = "OKRs"
			continue
		}
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	if len(parts) == 0 {
		return filename
	}
	return strings.Join(parts, " ")
}
