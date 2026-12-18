//go:build coreonly

package main

import (
	"errors"

	"github.com/prometeucorp/open-litchi/internal/hub"
)

const autonomousCompiledIn = false

func attachAutonomousServer(_ *hub.Hub, cfg serverConfig) (any, error) {
	if cfg.Autonomous {
		return nil, errors.New("autonomous mode is disabled in coreonly builds (rebuild without -tags coreonly or pass --autonomous=false)")
	}
	return nil, nil
}
