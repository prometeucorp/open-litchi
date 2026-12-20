// Package harness provides a Layer-1-safe, host-safe coding-agent discovery
// and multi-turn streaming session abstraction across CLI coding agents
// (Antigravity agy, Claude Code claude, OpenAI Codex codex, OpenCode opencode,
// generic Agent Client Protocol acp agents) and direct HTTP API fallbacks
// (anthropic_api, openai_api, gemini_api).
package harness

import (
	"context"
	"errors"
	"strings"
)

const (
	HarnessAgy          = "agy"
	HarnessClaude       = "claude"
	HarnessCodex        = "codex"
	HarnessOpenCode     = "opencode"
	HarnessACP          = "acp"
	HarnessAnthropicAPI = "anthropic_api"
	HarnessOpenAIAPI    = "openai_api"
	HarnessGeminiAPI    = "gemini_api"

	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultOpenAIBaseURL    = "https://api.openai.com"
	DefaultGeminiBaseURL    = "https://generativelanguage.googleapis.com"

	DefaultAnthropicModel = "claude-sonnet-4-20250514"
	DefaultOpenAIModel    = "gpt-4.1"
	DefaultGeminiModel    = "gemini-2.5-flash"
)

var (
	ErrHarnessNotInstalled = errors.New("agent CLI binary is not installed")
	ErrMissingCredentials  = errors.New("agent credentials are not configured")
	ErrUnsupportedHarness  = errors.New("unsupported agent harness")
	ErrSessionClosed       = errors.New("harness session is closed")
	ErrTurnInProgress      = errors.New("harness turn is already in progress")
)

// NormalizeHarness canonicalizes harness identifiers across CLI and HTTP API names.
func NormalizeHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "agy", "antigravity":
		return HarnessAgy
	case "", "claude", "claude-code", "claude_code":
		return HarnessClaude
	case "codex", "openai-codex", "openai_codex":
		return HarnessCodex
	case "opencode", "open-code", "open_code":
		return HarnessOpenCode
	case "acp", "agent-client-protocol":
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

// Status reports host installation, protocol, authentication source, readiness,
// and suggested models for a coding-agent harness.
type Status struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	Protocol   string   `json:"protocol"` // "acp" | "stream-json" | "app-server" | "exec-json" | "http-api"
	Installed  bool     `json:"installed"`
	BinaryPath string   `json:"binary_path,omitempty"`
	AuthSource string   `json:"auth_source,omitempty"`
	Ready      bool     `json:"ready"`
	Models     []string `json:"models,omitempty"`
}

// EventKind classifies normalized streaming events emitted during a session turn.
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

// Event represents a normalized streaming event emitted by any harness driver.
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

// ToolSpec defines a JSON-Schema tool exposed directly to HTTP API fallback drivers.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// DirectToolHandler executes an in-process tool call for HTTP API fallback drivers.
type DirectToolHandler func(ctx context.Context, name string, args map[string]any) (result any, isErr bool, err error)

// MCPServerConfig describes an HTTP or stdio Model Context Protocol server to wire
// into a CLI or ACP agent session without mutating global host configuration files.
type MCPServerConfig struct {
	Name        string
	HTTPURL     string
	BearerToken string
	Command     string
	Args        []string
	Env         map[string]string
}

// SessionConfig configures a multi-turn coding-agent session.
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

// Session represents a live or resumable multi-turn coding-agent session.
type Session interface {
	Harness() string
	ExternalID() string
	SendTurn(ctx context.Context, prompt string) error
	Interrupt(ctx context.Context) error
	Close(ctx context.Context) error
	Done() <-chan struct{}
}
