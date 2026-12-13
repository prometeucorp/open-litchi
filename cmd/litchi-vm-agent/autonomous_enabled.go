//go:build !coreonly

package main

import (
	"github.com/prometeucorp/open-litchi/internal/autonomous/vmrunner"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

const defaultAutonomousEnabled = true

func attachAutonomous(d *vmagent.Daemon, cfg autonomousConfig) error {
	_, err := vmrunner.Attach(d, vmrunner.Config{
		InternalAddr:    cfg.InternalAddr,
		InternalToken:   cfg.InternalToken,
		LLMProxyAddr:    cfg.LLMProxyAddr,
		MCPPath:         cfg.MCPPath,
		ClaudeBin:       cfg.ClaudeBin,
		CodexBin:        cfg.CodexBin,
		OpenCodeBin:     cfg.OpenCodeBin,
		AgyBin:          cfg.AgyBin,
		DisplayStartBin: cfg.DisplayStartBin,
	})
	return err
}
