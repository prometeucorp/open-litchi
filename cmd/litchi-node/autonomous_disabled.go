//go:build coreonly

package main

import (
	"errors"

	"github.com/prometeucorp/open-litchi/internal/node"
)

const autonomousCompiledIn = false

func defaultAutonomousEnabled() bool {
	return envBoolOrDefault("LITCHI_AUTONOMOUS", false)
}

func attachAutonomousPlugin(_ *node.Daemon, enabled bool, _, _, _ string) (func(), error) {
	if enabled {
		return nil, errors.New("autonomous mode is disabled in coreonly builds (rebuild without -tags coreonly or pass --autonomous=false)")
	}
	return func() {}, nil
}
