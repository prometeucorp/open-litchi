package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/brain/agents"
)

// Canonical coding-agent harness identifiers (aligned 1:1 with internal/harness).
const (
	HarnessAgy          = "agy"
	HarnessClaude       = "claude"
	HarnessCodex        = "codex"
	HarnessOpenCode     = "opencode"
	HarnessACP          = "acp"
	HarnessAnthropicAPI = "anthropic_api"
	HarnessOpenAIAPI    = "openai_api"
	HarnessGeminiAPI    = "gemini_api"
)

// NormalizeHarness canonicalizes harness names across CLI and HTTP API drivers.
func NormalizeHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "claude", "claude-code", "claude_code":
		return HarnessClaude
	case "agy", "antigravity":
		return HarnessAgy
	case "codex", "openai-codex", "openai_codex":
		return HarnessCodex
	case "opencode", "open-code", "open_code":
		return HarnessOpenCode
	case "acp":
		return HarnessACP
	case "anthropic_api", "anthropic-api", "anthropic":
		return HarnessAnthropicAPI
	case "openai_api", "openai-api", "openai":
		return HarnessOpenAIAPI
	case "gemini_api", "gemini-api", "gemini":
		return HarnessGeminiAPI
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// HarnessLabel returns a human-friendly display label for a harness identifier.
func HarnessLabel(id string) string {
	switch NormalizeHarness(id) {
	case HarnessAgy:
		return "Antigravity"
	case HarnessClaude:
		return "Claude Code"
	case HarnessCodex:
		return "Codex"
	case HarnessOpenCode:
		return "OpenCode"
	case HarnessACP:
		return "ACP Agent"
	case HarnessAnthropicAPI:
		return "Anthropic API"
	case HarnessOpenAIAPI:
		return "OpenAI API"
	case HarnessGeminiAPI:
		return "Gemini API"
	default:
		return id
	}
}

// HarnessInfo describes an available or detected coding-agent harness on the host.
// Its fields and JSON tags are a strict superset of agents.HarnessStatus and match
// internal/harness.Status 1:1.
type HarnessInfo struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	Protocol   string   `json:"protocol"` // "acp" | "stream-json" | "app-server" | "exec-json" | "http-api"
	Installed  bool     `json:"installed"`
	BinaryPath string   `json:"binary_path,omitempty"`
	AuthSource string   `json:"auth_source,omitempty"`
	Ready      bool     `json:"ready"`
	Models     []string `json:"models,omitempty"`
}

// EventKind identifies the streaming event kind emitted by a coding-agent Session.
type EventKind string

const (
	EventAssistantDelta   EventKind = "assistant_delta"
	EventAssistantMessage EventKind = "assistant_message"
	EventThought          EventKind = "thought"
	EventToolCall         EventKind = "tool_call"
	EventToolResult       EventKind = "tool_result"
	EventTurnComplete     EventKind = "turn_complete"
	EventError            EventKind = "error"
	EventLog              EventKind = "log"
)

// Event represents a normalized streaming frame from a coding-agent Session.
type Event struct {
	Kind         EventKind `json:"kind"`
	Text         string    `json:"text,omitempty"`
	Snapshot     bool      `json:"snapshot,omitempty"`
	CallID       string    `json:"call_id,omitempty"`
	ToolName     string    `json:"tool_name,omitempty"`
	Input        any       `json:"input,omitempty"`
	Content      any       `json:"content,omitempty"`
	IsError      bool      `json:"is_error,omitempty"`
	AuthRequired bool      `json:"auth_required,omitempty"`
	SessionRef   string    `json:"session_ref,omitempty"`
	StopReason   string    `json:"stop_reason,omitempty"`
}

// ToolSpec describes one MCP / direct tool exposed to a coding-agent Session.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// DirectToolHandler executes an in-process tool call for HTTP API or fallback drivers.
type DirectToolHandler func(ctx context.Context, name string, args map[string]any) (result any, isErr bool, err error)

// MCPServerConfig configures an HTTP or stdio MCP server attached to a Session.
type MCPServerConfig struct {
	Name        string
	HTTPURL     string
	BearerToken string
	Command     string
	Args        []string
	Env         map[string]string
}

// SessionConfig configures a multi-turn coding-agent Session.
type SessionConfig struct {
	Harness        string
	Model          string
	Workdir        string
	SystemPrompt   string
	ResumeRef      string
	AllowedTools   []string
	MCPServers     []MCPServerConfig
	DirectTools    []ToolSpec
	DirectToolExec DirectToolHandler
	EnvOverrides   map[string]string
	LookupSecret   func(key string) (string, bool)
	OnEvent        func(Event)
}

// Session represents a live multi-turn coding-agent session.
type Session interface {
	Harness() string
	ExternalID() string
	SendTurn(ctx context.Context, prompt string) error
	Interrupt(ctx context.Context) error
	Close(ctx context.Context) error
	Done() <-chan struct{}
}

// Provider discovers coding-agent harnesses and launches multi-turn Sessions.
type Provider interface {
	Detect(ctx context.Context) []HarnessInfo
	StartSession(ctx context.Context, cfg SessionConfig) (Session, error)
}

// ---------------------------------------------------------------------------
// Built-in RunnerFallbackProvider (wraps *agents.Runner)
// ---------------------------------------------------------------------------

// RunnerFallbackProvider adapts *agents.Runner into a multi-turn chat.Provider
// so standalone builds and tests work out of the box when no external Provider
// is injected.
type RunnerFallbackProvider struct {
	runner *agents.Runner
}

// NewRunnerFallbackProvider constructs a Provider backed by *agents.Runner.
func NewRunnerFallbackProvider(runner *agents.Runner) *RunnerFallbackProvider {
	if runner == nil {
		runner = agents.NewRunner()
	}
	return &RunnerFallbackProvider{runner: runner}
}

// Detect maps *agents.Runner.DetectHarnesses into []HarnessInfo while preserving
// exact backward compatibility with existing BrainConfigResponse callers.
func (p *RunnerFallbackProvider) Detect(ctx context.Context) []HarnessInfo {
	if p == nil || p.runner == nil {
		return []HarnessInfo{}
	}
	base := p.runner.DetectHarnesses(ctx)
	out := make([]HarnessInfo, 0, len(base))
	for _, st := range base {
		info := HarnessInfo{
			ID:         st.ID,
			Label:      HarnessLabel(st.ID),
			Installed:  st.Installed,
			BinaryPath: st.BinaryPath,
			AuthSource: st.AuthSource,
			Ready:      st.Ready,
		}
		switch NormalizeHarness(st.ID) {
		case HarnessClaude:
			info.Protocol = "stream-json"
			info.Models = []string{"claude-sonnet-4-20250514", "claude-opus-4-20250514"}
		case HarnessCodex:
			info.Protocol = "app-server"
			info.Models = []string{"gpt-5-codex", "o4-mini", "gpt-4.1"}
		case HarnessAgy:
			info.Protocol = "stream-json"
			info.Models = []string{"gemini-4-neon-high", "gemini-4-carbon-high", "gemini-4-hydrogen-high"}
		default:
			info.Protocol = "http-api"
		}
		out = append(out, info)
	}
	return out
}

// StartSession opens an in-memory multi-turn session backed by *agents.Runner.
func (p *RunnerFallbackProvider) StartSession(_ context.Context, cfg SessionConfig) (Session, error) {
	if p == nil || p.runner == nil {
		return nil, errors.New("runner fallback provider has nil runner")
	}
	h := NormalizeHarness(cfg.Harness)
	extID := cfg.ResumeRef
	if strings.TrimSpace(extID) == "" {
		extID = "fallback_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	return &runnerFallbackSession{
		runner: p.runner,
		cfg:    cfg,
		h:      h,
		extID:  extID,
		doneCh: make(chan struct{}),
	}, nil
}

type fallbackTurnEntry struct {
	role string
	text string
}

type runnerFallbackSession struct {
	runner *agents.Runner
	cfg    SessionConfig
	h      string
	extID  string

	mu         sync.Mutex
	history    []fallbackTurnEntry
	turnCancel context.CancelFunc
	closed     bool

	closeOnce sync.Once
	doneCh    chan struct{}
}

func (s *runnerFallbackSession) Harness() string    { return s.h }
func (s *runnerFallbackSession) ExternalID() string { return s.extID }
func (s *runnerFallbackSession) Done() <-chan struct{} {
	return s.doneCh
}

func (s *runnerFallbackSession) emit(ev Event) {
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(ev)
	}
}

func (s *runnerFallbackSession) SendTurn(ctx context.Context, prompt string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session is closed")
	}
	turnCtx, cancel := context.WithCancel(ctx)
	s.turnCancel = cancel
	s.history = append(s.history, fallbackTurnEntry{role: "user", text: prompt})
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		s.turnCancel = nil
		s.mu.Unlock()
	}()

	const maxToolSteps = 6
	for step := 0; step < maxToolSteps; step++ {
		sysPrompt := s.buildSystemPrompt()
		userPrompt := s.buildTranscriptPrompt()

		resp, err := s.runner.Execute(turnCtx, agents.ExecuteRequest{
			Harness:      s.h,
			Model:        s.cfg.Model,
			Workdir:      s.cfg.Workdir,
			MaxTurns:     1,
			SystemPrompt: sysPrompt,
			UserPrompt:   userPrompt,
			EnvOverrides: s.cfg.EnvOverrides,
		})
		if err != nil {
			s.emit(Event{
				Kind:       EventError,
				Text:       err.Error(),
				IsError:    true,
				SessionRef: s.extID,
			})
			return err
		}

		// Support optional <tool_call>{"name":"...","arguments":{...}}</tool_call> invocations
		// when DirectToolExec is wired so fallback HTTP/CLI turns can execute workflow tools.
		if s.cfg.DirectToolExec != nil && len(s.cfg.DirectTools) > 0 {
			if prefix, tcName, tcArgs, found := parseEmbeddedToolCall(resp); found {
				if strings.TrimSpace(prefix) != "" {
					s.emit(Event{
						Kind:       EventAssistantDelta,
						Text:       strings.TrimSpace(prefix) + "\n",
						SessionRef: s.extID,
					})
				}
				callID := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
				s.emit(Event{
					Kind:       EventToolCall,
					CallID:     callID,
					ToolName:   tcName,
					Input:      tcArgs,
					SessionRef: s.extID,
				})
				res, isErr, execErr := s.cfg.DirectToolExec(turnCtx, tcName, tcArgs)
				var content any = res
				if execErr != nil {
					isErr = true
					content = execErr.Error()
				}
				s.emit(Event{
					Kind:       EventToolResult,
					CallID:     callID,
					ToolName:   tcName,
					Content:    content,
					IsError:    isErr,
					SessionRef: s.extID,
				})
				resBytes, _ := json.Marshal(content)
				s.mu.Lock()
				s.history = append(
					s.history,
					fallbackTurnEntry{role: "assistant", text: resp},
					fallbackTurnEntry{role: "tool_result", text: fmt.Sprintf("Tool %s (is_error=%v): %s", tcName, isErr, string(resBytes))},
				)
				s.mu.Unlock()
				continue
			}
		}

		s.mu.Lock()
		s.history = append(s.history, fallbackTurnEntry{role: "assistant", text: resp})
		s.mu.Unlock()

		if resp != "" {
			s.emit(Event{
				Kind:       EventAssistantDelta,
				Text:       resp,
				SessionRef: s.extID,
			})
		}
		s.emit(Event{
			Kind:       EventTurnComplete,
			SessionRef: s.extID,
			StopReason: "end_turn",
		})
		return nil
	}

	s.emit(Event{
		Kind:       EventTurnComplete,
		SessionRef: s.extID,
		StopReason: "max_steps",
	})
	return nil
}

func (s *runnerFallbackSession) Interrupt(_ context.Context) error {
	s.mu.Lock()
	cancel := s.turnCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *runnerFallbackSession) Close(ctx context.Context) error {
	_ = s.Interrupt(ctx)
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.closeOnce.Do(func() {
		close(s.doneCh)
	})
	return nil
}

func (s *runnerFallbackSession) buildSystemPrompt() string {
	var b strings.Builder
	if sys := strings.TrimSpace(s.cfg.SystemPrompt); sys != "" {
		b.WriteString(sys)
	}
	if s.cfg.DirectToolExec != nil && len(s.cfg.DirectTools) > 0 {
		toolsJSON, _ := json.Marshal(s.cfg.DirectTools)
		b.WriteString("\n\nAvailable tools (to invoke a tool, emit `<tool_call>{\"name\":\"<tool_name>\",\"arguments\":{...}}</tool_call>`):\n")
		b.Write(toolsJSON)
	}
	return b.String()
}

func (s *runnerFallbackSession) buildTranscriptPrompt() string {
	s.mu.Lock()
	entries := append([]fallbackTurnEntry(nil), s.history...)
	s.mu.Unlock()

	if len(entries) == 1 {
		return entries[0].text
	}
	var b strings.Builder
	for i, e := range entries {
		if i > 0 {
			b.WriteString("\n\n")
		}
		switch e.role {
		case "user":
			b.WriteString("User:\n")
		case "assistant":
			b.WriteString("Assistant:\n")
		case "tool_result":
			b.WriteString("Tool Result:\n")
		}
		b.WriteString(e.text)
	}
	return b.String()
}

func parseEmbeddedToolCall(raw string) (prefix string, name string, args map[string]any, ok bool) {
	const openTag = "<tool_call>"
	const closeTag = "</tool_call>"
	start := strings.Index(raw, openTag)
	if start < 0 {
		return "", "", nil, false
	}
	rest := raw[start+len(openTag):]
	end := strings.Index(rest, closeTag)
	if end < 0 {
		return "", "", nil, false
	}
	payload := strings.TrimSpace(rest[:end])
	var parsed struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil || strings.TrimSpace(parsed.Name) == "" {
		return "", "", nil, false
	}
	if parsed.Arguments == nil {
		parsed.Arguments = map[string]any{}
	}
	return raw[:start], strings.TrimSpace(parsed.Name), parsed.Arguments, true
}
