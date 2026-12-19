package chat

import (
	"context"

	"github.com/prometeucorp/open-litchi/internal/harness"
)

// HarnessProvider adapts *harness.Registry to chat.Provider so Brain Workflow
// Copilot sessions natively discover and run host CLI coding agents (agy,
// claude, codex, opencode, acp) and HTTP API fallbacks (*_api).
type HarnessProvider struct {
	registry *harness.Registry
}

// NewHarnessProvider wraps a *harness.Registry as a chat.Provider.
func NewHarnessProvider(reg *harness.Registry) *HarnessProvider {
	if reg == nil {
		reg = harness.NewRegistry(nil)
	}
	return &HarnessProvider{registry: reg}
}

// Detect queries the underlying harness.Registry and maps []harness.Status -> []HarnessInfo.
func (p *HarnessProvider) Detect(ctx context.Context) []HarnessInfo {
	if p == nil || p.registry == nil {
		return []HarnessInfo{}
	}
	statuses := p.registry.Detect(ctx)
	out := make([]HarnessInfo, len(statuses))
	for i, st := range statuses {
		out[i] = HarnessInfo(st)
	}
	return out
}

// StartSession maps chat.SessionConfig -> harness.SessionConfig and launches a live session.
func (p *HarnessProvider) StartSession(ctx context.Context, cfg SessionConfig) (Session, error) {
	var reg *harness.Registry
	if p != nil {
		reg = p.registry
	}
	if reg == nil {
		reg = harness.NewRegistry(cfg.LookupSecret)
	}
	var mcpServers []harness.MCPServerConfig
	if len(cfg.MCPServers) > 0 {
		mcpServers = make([]harness.MCPServerConfig, len(cfg.MCPServers))
		for i, srv := range cfg.MCPServers {
			mcpServers[i] = harness.MCPServerConfig(srv)
		}
	}
	var directTools []harness.ToolSpec
	if len(cfg.DirectTools) > 0 {
		directTools = make([]harness.ToolSpec, len(cfg.DirectTools))
		for i, ts := range cfg.DirectTools {
			directTools[i] = harness.ToolSpec(ts)
		}
	}
	var directExec harness.DirectToolHandler
	if cfg.DirectToolExec != nil {
		directExec = harness.DirectToolHandler(cfg.DirectToolExec)
	}
	var onEvent func(harness.Event)
	if cfg.OnEvent != nil {
		onEvent = func(ev harness.Event) {
			cfg.OnEvent(Event{
				Kind:         EventKind(ev.Kind),
				Text:         ev.Text,
				Snapshot:     ev.Snapshot,
				CallID:       ev.CallID,
				ToolName:     ev.ToolName,
				Input:        ev.Input,
				Content:      ev.Content,
				IsError:      ev.IsError,
				AuthRequired: ev.AuthRequired,
				SessionRef:   ev.SessionRef,
				StopReason:   ev.StopReason,
			})
		}
	}
	return reg.StartSession(ctx, harness.SessionConfig{
		Harness:        cfg.Harness,
		Model:          cfg.Model,
		Workdir:        cfg.Workdir,
		SystemPrompt:   cfg.SystemPrompt,
		ResumeRef:      cfg.ResumeRef,
		AllowedTools:   cfg.AllowedTools,
		MCPServers:     mcpServers,
		DirectTools:    directTools,
		DirectToolExec: directExec,
		EnvOverrides:   cfg.EnvOverrides,
		LookupSecret:   cfg.LookupSecret,
		OnEvent:        onEvent,
	})
}
