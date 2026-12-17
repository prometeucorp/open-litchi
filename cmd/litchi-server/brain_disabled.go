//go:build coreonly

package main

import (
	"errors"

	"github.com/prometeucorp/open-litchi/internal/hub"
)

const brainCompiledIn = false

func attachBrainServer(_ *hub.Hub, cfg serverConfig, _ any) error {
	if cfg.Brain {
		return errors.New("brain mode is disabled in coreonly builds (rebuild without -tags coreonly or pass --brain=false)")
	}
	return nil
}
