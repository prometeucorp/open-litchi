package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"
)

func TestRPCConnCallAndNotify(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	srv := NewRPCConn(c1)
	cli := NewRPCConn(c2)

	notifyCh := make(chan string, 1)
	srv.Handle("ping", func(ctx context.Context, params json.RawMessage) (any, error) {
		var in map[string]string
		if err := json.Unmarshal(params, &in); err != nil {
			return nil, err
		}
		return map[string]string{"echo": in["msg"]}, nil
	})
	srv.Handle("note", func(ctx context.Context, params json.RawMessage) (any, error) {
		var in string
		_ = json.Unmarshal(params, &in)
		notifyCh <- in
		return nil, nil
	})

	go srv.Serve()
	go cli.Serve()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var out map[string]string
	if err := cli.Call(ctx, "ping", map[string]string{"msg": "hello"}, &out); err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if out["echo"] != "hello" {
		t.Fatalf("expected echo=hello, got %v", out)
	}

	if err := cli.Notify("note", "async-event"); err != nil {
		t.Fatalf("Notify failed: %v", err)
	}
	select {
	case got := <-notifyCh:
		if got != "async-event" {
			t.Fatalf("expected async-event, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notification")
	}
}

func TestStreamHeaderDoesNotOverRead(t *testing.T) {
	var buf bytes.Buffer
	want := StreamHeader{Kind: StreamTCPDial, EnvID: "env-1", Target: "127.0.0.1:22"}
	if err := WriteStreamHeader(&buf, want); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}
	rawPayload := []byte("SSH-2.0-OpenSSH_9.6\r\n\x00\x01\xff")
	buf.Write(rawPayload)

	got, err := ReadStreamHeader(&buf)
	if err != nil {
		t.Fatalf("ReadStreamHeader: %v", err)
	}
	if got.Kind != want.Kind || got.Target != want.Target || got.EnvID != want.EnvID {
		t.Fatalf("header mismatch: got %+v want %+v", got, want)
	}
	rest, err := io.ReadAll(&buf)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(rest, rawPayload) {
		t.Fatalf("remaining payload corrupted: got %x want %x", rest, rawPayload)
	}
}

func TestVMHealthLegacySessionIDFallback(t *testing.T) {
	var h VMHealthResult
	if err := json.Unmarshal([]byte(`{"ok":true,"session_id":"legacy-123","workspace":"/workspace"}`), &h); err != nil {
		t.Fatalf("unmarshal legacy health: %v", err)
	}
	if !h.OK || h.EnvID != "legacy-123" || h.Workspace != "/workspace" {
		t.Fatalf("unexpected legacy health result: %+v", h)
	}

	var h2 VMHealthResult
	if err := json.Unmarshal([]byte(`{"ok":true,"env_id":"env-456","session_id":"legacy-123","workspace":"/workspace","ssh_ready":true,"ssh_host_public_key":"ssh-ed25519 AAAA..."}`), &h2); err != nil {
		t.Fatalf("unmarshal v2 health: %v", err)
	}
	if h2.EnvID != "env-456" || !h2.SSHReady || h2.SSHHostPublicKey != "ssh-ed25519 AAAA..." {
		t.Fatalf("unexpected v2 health result: %+v", h2)
	}
}

func TestBlockedPortsPolicy(t *testing.T) {
	for _, p := range []int{PortMCPInternal, PortLLMProxyRelay, PortChromiumCDP} {
		if !IsBlockedTCPDialPort(p) {
			t.Fatalf("expected port %d to be blocked on TCP dial", p)
		}
		if !IsBlockedPreviewPort(p) {
			t.Fatalf("expected port %d to be blocked on preview proxy", p)
		}
	}
	for _, p := range []int{PortSSH, PortVNC} {
		if IsBlockedTCPDialPort(p) {
			t.Fatalf("expected port %d to be allowed on TCP dial", p)
		}
		if !IsBlockedPreviewPort(p) {
			t.Fatalf("expected port %d to be blocked on preview proxy", p)
		}
	}
	for _, p := range []int{3000, 5173, 8080} {
		if IsBlockedTCPDialPort(p) || IsBlockedPreviewPort(p) {
			t.Fatalf("expected app port %d to be allowed", p)
		}
	}
}

func TestEnvStateHelpers(t *testing.T) {
	valid := []EnvState{
		EnvStateCreating, EnvStateRunning, EnvStateHibernating, EnvStateHibernated,
		EnvStateResuming, EnvStateError, EnvStateDestroying, EnvStateDestroyed,
	}
	for _, st := range valid {
		if !st.IsValid() {
			t.Fatalf("expected %q to be valid", st)
		}
	}
	if EnvState("stopped").IsValid() || EnvState("needs_human").IsValid() {
		t.Fatal("expected non-canonical state to be invalid")
	}
	if !EnvStateRunning.IsActive() || !EnvStateCreating.IsActive() || EnvStateHibernated.IsActive() || EnvStateDestroyed.IsActive() {
		t.Fatal("unexpected IsActive results")
	}
}
