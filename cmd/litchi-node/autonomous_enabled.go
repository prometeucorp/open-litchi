//go:build !coreonly

package main

import (
	"github.com/prometeucorp/open-litchi/internal/autonomous/nodeplugin"
	"github.com/prometeucorp/open-litchi/internal/node"
)

const autonomousCompiledIn = true

func defaultAutonomousEnabled() bool {
	return envBoolOrDefault("LITCHI_AUTONOMOUS", true)
}

func attachAutonomousPlugin(d *node.Daemon, enabled bool, claudeAuthMode, anthropicKeyFile, claudeHome string) (func(), error) {
	if !enabled {
		return func() {}, nil
	}
	plugin, err := nodeplugin.Attach(d, nodeplugin.Config{
		ClaudeAuthMode:   claudeAuthMode,
		AnthropicKeyFile: anthropicKeyFile,
		ClaudeHome:       claudeHome,
	})
	if err != nil {
		return nil, err
	}
	return plugin.Close, nil
}
