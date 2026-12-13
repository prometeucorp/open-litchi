//go:build coreonly

package main

import (
	"errors"

	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

const defaultAutonomousEnabled = false

func attachAutonomous(_ *vmagent.Daemon, _ autonomousConfig) error {
	return errors.New("autonomous runner is unavailable in coreonly builds (rebuild without -tags coreonly or pass --autonomous=false)")
}
