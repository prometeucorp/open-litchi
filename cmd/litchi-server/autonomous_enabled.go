//go:build !coreonly

package main

import (
	"path/filepath"

	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	"github.com/prometeucorp/open-litchi/internal/hub"
)

const autonomousCompiledIn = true

func attachAutonomousServer(h *hub.Hub, cfg serverConfig) (any, error) {
	if !cfg.Autonomous {
		return nil, nil
	}
	artifactDir := ""
	if cfg.DataDir != "" {
		artifactDir = filepath.Join(cfg.DataDir, "artifacts")
	}
	return autoserver.Attach(h, autoserver.Config{
		ArtifactDir:         artifactDir,
		GitHubWebhookSecret: cfg.GitHubWebhookSecret,
		AnthropicUpstream:   cfg.AnthropicUpstream,
		OpenAIUpstream:      cfg.OpenAIUpstream,
		GeminiUpstream:      cfg.GeminiUpstream,
		EnableLLMProxy:      cfg.EnableLLMProxy,
	})
}
