package main

import (
	"testing"

	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/sandbox/mock"
)

func TestAttachAutonomousPluginToggle(t *testing.T) {
	drv := mock.New(mock.Config{BaseDir: t.TempDir()})
	d := node.New(node.Config{
		NodeID:   "cmd-test",
		NodeName: "cmd-test",
		Driver:   drv,
	})

	// Pure Hub mode (--autonomous=false) works in both standard and coreonly builds.
	cleanup, err := attachAutonomousPlugin(d, false, "none", "", "")
	if err != nil {
		t.Fatalf("attachAutonomousPlugin(false): %v", err)
	}
	cleanup()
	if d.AutonomousSupported() {
		t.Fatal("expected AutonomousSupported=false when autonomous disabled")
	}

	cleanup2, err := attachAutonomousPlugin(d, true, "none", "", "")
	if autonomousCompiledIn {
		if err != nil {
			t.Fatalf("attachAutonomousPlugin(true): %v", err)
		}
		defer cleanup2()
		if !d.AutonomousSupported() {
			t.Fatal("expected AutonomousSupported=true when autonomous attached")
		}
	} else {
		if err == nil {
			t.Fatal("expected error when autonomous=true in coreonly build")
		}
	}
}
