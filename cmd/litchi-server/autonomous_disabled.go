//go:build coreonly

package main

import (
	"errors"

	"github.com/prometeucorp/open-litchi/internal/hub"
)

const autonomousCompiledIn = false

func attachAutonomousServer(_ *hub.Hub, cfg serverConfig) error {
	if cfg.Autonomous {
		return errors.New("autonomous mode is disabled in coreonly builds (rebuild without -tags coreonly or pass --autonomous=false)")
	}
	return nil
}
