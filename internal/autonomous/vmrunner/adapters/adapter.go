package adapters

import (
	"context"
	"os"
	"strings"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

// DefaultBrowserCDPURL is the local Chromium DevTools Protocol endpoint exposed
// by the persistent VM Chromium service (litchi-browser.service).
const DefaultBrowserCDPURL = "http://127.0.0.1:9222"

// Callbacks receives structured events and state transitions emitted by a CLI adapter.
type Callbacks struct {
	OnEvent        func(eventType aprotocol.EventType, payload any)
	OnState        func(state aprotocol.RunState, reason string)
	OnAuthRequired func(reason string)
}

// StartConfig holds runtime parameters for starting a coding agent CLI process.
type StartConfig struct {
	RunID             string
	EnvID             string
	SessionID         string // Legacy alias for RunID (populated when RunID is empty)
	Workspace         string
	Prompt            string
	ClaudeBin         string
	CodexBin          string
	OpenCodeBin       string
	AgyBin            string
	MCPPath           string
	InternalURL       string
	InternalToken     string
	Env               map[string]string
	Auth              *aprotocol.ClaudeAuthBundle
	SystemPrompt      string
	EnvironmentPrompt string
	DataDir           string
}

func (c StartConfig) effectiveRunID() string {
	if s := strings.TrimSpace(c.RunID); s != "" {
		return s
	}
	return strings.TrimSpace(c.SessionID)
}

func buildSystemPrompt(cfg StartConfig) string {
	sysPrompt := strings.TrimSpace(cfg.SystemPrompt)
	if sysPrompt == "" {
		sysPrompt = DefaultLitchiSystemPrompt
	}
	if envPrompt := strings.TrimSpace(cfg.EnvironmentPrompt); envPrompt != "" {
		return sysPrompt + "\n\n" + envPrompt
	}
	return sysPrompt
}

func resolveMCPDisplay(cfg StartConfig) string {
	if v := strings.TrimSpace(cfg.Env["DISPLAY"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("DISPLAY")); v != "" {
		return v
	}
	return ":99"
}

func resolveBrowserCDPURL(cfg StartConfig, display string) string {
	if v, ok := cfg.Env["LITCHI_BROWSER_CDP_URL"]; ok {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	if v := strings.TrimSpace(os.Getenv("LITCHI_BROWSER_CDP_URL")); v != "" {
		return v
	}
	if strings.TrimSpace(display) != "" {
		return DefaultBrowserCDPURL
	}
	return ""
}

// Adapter wraps a coding agent CLI (such as Claude Code, Codex, OpenCode, or Antigravity)
// inside the sandbox VM.
type Adapter interface {
	Name() string
	Start(ctx context.Context, cfg StartConfig, cb Callbacks) error
	SendMessage(ctx context.Context, message string) error
	Stop(ctx context.Context) error
	Done() <-chan struct{}
}
