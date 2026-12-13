package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildDaemonAutonomousToggle(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	sock := filepath.Join("/tmp", "litchi-cli-test-"+t.Name()+".sock")

	// Explicit --autonomous=false works identically in both default and coreonly builds.
	var errBuf bytes.Buffer
	d, err := buildDaemon([]string{
		"--autonomous=false",
		"--sock", sock,
		"--workspace", ws,
		"--run-dir", runDir,
		"--ssh-host-pubkey", "",
	}, &errBuf)
	if err != nil {
		t.Fatalf("buildDaemon(--autonomous=false) failed: %v", err)
	}
	if d.AutonomousEnabled() {
		t.Fatal("expected AutonomousEnabled() == false when --autonomous=false")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-d.Ready():
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("daemon failed to become ready")
	}
	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("daemon Run returned error: %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon shutdown timed out")
	}

	// Verify LITCHI_AUTONOMOUS=false env override also disables Layer 2 cleanly.
	t.Setenv("LITCHI_AUTONOMOUS", "false")
	dEnv, err := buildDaemon([]string{
		"--sock", sock,
		"--workspace", ws,
		"--run-dir", runDir,
		"--ssh-host-pubkey", "",
	}, &errBuf)
	if err != nil {
		t.Fatalf("buildDaemon with LITCHI_AUTONOMOUS=false failed: %v", err)
	}
	if dEnv.AutonomousEnabled() {
		t.Fatal("expected AutonomousEnabled() == false when LITCHI_AUTONOMOUS=false")
	}
}

func TestBuildDaemonDefaultAutonomousMode(t *testing.T) {
	t.Setenv("LITCHI_AUTONOMOUS", "")
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	sock := filepath.Join("/tmp", "litchi-cli-def-"+t.Name()+".sock")

	var errBuf bytes.Buffer
	d, err := buildDaemon([]string{
		"--sock", sock,
		"--workspace", ws,
		"--run-dir", runDir,
		"--ssh-host-pubkey", "",
		"--internal-addr", "127.0.0.1:0",
		"--llm-proxy-addr", "127.0.0.1:0",
	}, &errBuf)
	if err != nil {
		t.Fatalf("buildDaemon(default) failed: %v", err)
	}
	if d.AutonomousEnabled() != defaultAutonomousEnabled {
		t.Fatalf("AutonomousEnabled() = %v, want %v", d.AutonomousEnabled(), defaultAutonomousEnabled)
	}

	if !defaultAutonomousEnabled {
		if _, err := buildDaemon([]string{
			"--autonomous=true",
			"--sock", sock,
			"--workspace", ws,
			"--run-dir", runDir,
			"--ssh-host-pubkey", "",
		}, &errBuf); err == nil {
			t.Fatal("expected --autonomous=true to fail under -tags coreonly")
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-d.Ready():
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("daemon failed to become ready")
	}
	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("daemon Run returned error: %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon shutdown timed out")
	}
}

func TestBuildDaemonMockVsVMPathDefaults(t *testing.T) {
	t.Setenv("LITCHI_RUN_DIR", "")
	t.Setenv("LITCHI_SSH_HOST_PUBKEY", "")
	t.Setenv("LITCHI_SSH_ADDR", "")
	t.Setenv("LITCHI_VM_SOCK", "")
	t.Setenv("LITCHI_WORKSPACE", "")

	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	sock := filepath.Join("/tmp", "litchi-mock-def-"+t.Name()+".sock")

	var errBuf bytes.Buffer
	dMock, err := buildDaemon([]string{
		"--autonomous=false",
		"--sock", sock,
		"--workspace", ws,
	}, &errBuf)
	if err != nil {
		t.Fatalf("buildDaemon(mock) failed: %v", err)
	}
	if dMock.RunDir() == "/run/litchi" {
		t.Fatalf("expected mock daemon to derive writable non-/run/litchi RunDir, got %q", dMock.RunDir())
	}

	dVM, err := buildDaemon([]string{"--autonomous=false"}, &errBuf)
	if err != nil {
		t.Fatalf("buildDaemon(vm default) failed: %v", err)
	}
	if dVM.RunDir() != "/run/litchi" {
		t.Fatalf("expected default VM daemon RunDir=/run/litchi, got %q", dVM.RunDir())
	}
}
