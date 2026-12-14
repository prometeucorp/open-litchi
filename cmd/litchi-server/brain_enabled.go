//go:build !coreonly

package main

import (
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	"github.com/prometeucorp/open-litchi/internal/hub"
)

const brainCompiledIn = true

func attachBrainServer(h *hub.Hub, cfg serverConfig) error {
	if !cfg.Brain {
		return nil
	}
	_, err := brainserver.Attach(h, brainserver.Config{})
	return err
}
