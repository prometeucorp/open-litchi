package node

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/hashicorp/yamux"
)

type fakeWatchdogDriver struct {
	mu          sync.Mutex
	stopped     []string
	resumed     []string
	vmRPCByInst map[string]*protocol.RPCConn
	vmReadyCh   chan *protocol.RPCConn
}

func newFakeWatchdogDriver() *fakeWatchdogDriver {
	return &fakeWatchdogDriver{
		vmRPCByInst: make(map[string]*protocol.RPCConn),
		vmReadyCh:   make(chan *protocol.RPCConn, 8),
	}
}

func (f *fakeWatchdogDriver) Name() string { return "fake-watchdog" }
func (f *fakeWatchdogDriver) HostInfo(context.Context) (*protocol.NodeCapabilities, error) {
	return &protocol.NodeCapabilities{Driver: "fake-watchdog", CPUCores: 4, MemoryTotalMB: 8192, MemoryFreeMB: 4096}, nil
}
func (f *fakeWatchdogDriver) Create(context.Context, sandbox.CreateSpec) error                     { return nil }
func (f *fakeWatchdogDriver) CreateFromSnapshot(context.Context, sandbox.CreateSpec, string) error { return nil }
func (f *fakeWatchdogDriver) CreateSnapshot(context.Context, string, string) error                 { return nil }
func (f *fakeWatchdogDriver) DeleteSnapshot(context.Context, string, string) error                 { return nil }
func (f *fakeWatchdogDriver) Start(context.Context, string) error                                  { return nil }
func (f *fakeWatchdogDriver) Hibernate(context.Context, string) error                              { return nil }
func (f *fakeWatchdogDriver) Delete(context.Context, string) error                                 { return nil }
func (f *fakeWatchdogDriver) WaitReady(context.Context, string, time.Duration) error               { return nil }
func (f *fakeWatchdogDriver) ListManaged(context.Context) ([]string, error)                        { return nil, nil }

func (f *fakeWatchdogDriver) Stop(_ context.Context, name string, _ bool) error {
	f.mu.Lock()
	f.stopped = append(f.stopped, name)
	f.mu.Unlock()
	return nil
}

func (f *fakeWatchdogDriver) Resume(_ context.Context, name string) error {
	f.mu.Lock()
	f.resumed = append(f.resumed, name)
	f.mu.Unlock()
	return nil
}

func (f *fakeWatchdogDriver) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stopped)
}

func (f *fakeWatchdogDriver) OpenBridge(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	clientConn, serverConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		vmMux, err := yamux.Server(serverConn, protocol.YamuxConfig())
		if err != nil {
			return
		}
		defer vmMux.Close()
		go func() {
			<-ctx.Done()
			_ = vmMux.Close()
		}()
		stream, err := vmMux.AcceptStream()
		if err != nil {
			return
		}
		defer stream.Close()
		if _, err := protocol.ReadStreamHeader(stream); err != nil {
			return
		}
		rpc := protocol.NewRPCConn(stream)
		rpc.Handle("vm.health", func(context.Context, json.RawMessage) (any, error) {
			return protocol.VMHealthResult{OK: true}, nil
		})
		rpc.Handle("vm.setup", func(context.Context, json.RawMessage) (any, error) {
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle("vm.agent.start", func(context.Context, json.RawMessage) (any, error) {
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle("vm.agent.stop", func(context.Context, json.RawMessage) (any, error) {
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle("vm.resume", func(context.Context, json.RawMessage) (any, error) {
			return map[string]bool{"ok": true}, nil
		})
		f.mu.Lock()
		f.vmRPCByInst[name] = rpc
		f.mu.Unlock()
		f.vmReadyCh <- rpc
		_ = rpc.Serve()
	}()
	return clientConn, nil
}

func attachFakeControlPlane(t *testing.T, d *Daemon) (stateCh <-chan protocol.SessionStateNotification) {
	t.Helper()
	nodeSide, cpSide := net.Pipe()
	nodeRPC := protocol.NewRPCConn(nodeSide)
	cpRPC := protocol.NewRPCConn(cpSide)

	states := make(chan protocol.SessionStateNotification, 32)
	cpRPC.Handle("server.session.state", func(_ context.Context, raw json.RawMessage) (any, error) {
		var n protocol.SessionStateNotification
		if err := json.Unmarshal(raw, &n); err == nil {
			states <- n
		}
		return map[string]bool{"ok": true}, nil
	})
	cpRPC.Handle("server.session.event", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})

	go func() { _ = nodeRPC.Serve() }()
	go func() { _ = cpRPC.Serve() }()

	d.setServerConn(nil, nodeRPC)
	t.Cleanup(func() {
		d.clearServerConn(nodeRPC)
		_ = nodeRPC.Close()
		_ = cpRPC.Close()
		_ = nodeSide.Close()
		_ = cpSide.Close()
	})

	return states
}

func waitForState(t *testing.T, ch <-chan protocol.SessionStateNotification, want protocol.SessionState, timeout time.Duration) protocol.SessionStateNotification {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case n := <-ch:
			if n.State == want {
				return n
			}
		case <-deadline:
			t.Fatalf("timed out waiting for control plane state %q", want)
		}
	}
}

func TestWatchdogDisarmsOnIdleStatesAndRearmsOnRunning(t *testing.T) {
	drv := newFakeWatchdogDriver()
	d := New(Config{
		NodeID:   "wd-node",
		NodeName: "wd-node",
		Driver:   drv,
	})
	t.Cleanup(d.closeAllSessionBridges)
	stateCh := attachFakeControlPlane(t, d)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Start session with 1s timeout; verify timeoutDur is stored and watchdog armed.
	startRaw, _ := json.Marshal(protocol.SessionStartParams{
		SessionID:  "sess-wd-1",
		Prompt:     "test watchdog lifecycle",
		TimeoutSec: 1,
	})
	if _, err := d.handleSessionStart(ctx, startRaw); err != nil {
		t.Fatalf("handleSessionStart: %v", err)
	}
	vmRPC := <-drv.vmReadyCh

	sess := d.getSession("sess-wd-1")
	if sess == nil {
		t.Fatal("expected active session after start")
	}
	if got := sess.getTimeoutDur(); got != time.Second {
		t.Fatalf("expected timeoutDur=1s, got %s", got)
	}

	// Shorten timeoutDur for fast deterministic verification.
	sess.mu.Lock()
	sess.timeoutDur = 120 * time.Millisecond
	hasWD := sess.watchdog != nil
	sess.mu.Unlock()
	if !hasWD {
		t.Fatal("expected watchdog armed after handleSessionStart")
	}

	// 1. StateReadyForReview MUST disarm the watchdog so idle sessions are never killed.
	if err := vmRPC.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: "sess-wd-1",
		State:     protocol.StateReadyForReview,
		Reason:    "turn complete",
	}, nil); err != nil {
		t.Fatalf("emit ready_for_review: %v", err)
	}
	waitForState(t, stateCh, protocol.StateReadyForReview, 2*time.Second)

	sess.mu.Lock()
	hasWD = sess.watchdog != nil
	sess.mu.Unlock()
	if hasWD {
		t.Fatal("expected watchdog disarmed on StateReadyForReview")
	}

	time.Sleep(260 * time.Millisecond)
	if d.getSession("sess-wd-1") == nil {
		t.Fatal("session was killed while in StateReadyForReview")
	}
	if drv.stopCount() != 0 {
		t.Fatalf("expected 0 driver Stop calls while idle, got %d", drv.stopCount())
	}

	// 2. StateRunning re-arms watchdog, then StateNeedsHuman disarms it again.
	if err := vmRPC.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: "sess-wd-1",
		State:     protocol.StateRunning,
		Reason:    "follow-up turn",
	}, nil); err != nil {
		t.Fatalf("emit running: %v", err)
	}
	waitForState(t, stateCh, protocol.StateRunning, 2*time.Second)

	sess.mu.Lock()
	hasWD = sess.watchdog != nil
	sess.mu.Unlock()
	if !hasWD {
		t.Fatal("expected watchdog re-armed on StateRunning")
	}

	if err := vmRPC.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: "sess-wd-1",
		State:     protocol.StateNeedsHuman,
		Reason:    "waiting for operator",
	}, nil); err != nil {
		t.Fatalf("emit needs_human: %v", err)
	}
	waitForState(t, stateCh, protocol.StateNeedsHuman, 2*time.Second)

	sess.mu.Lock()
	hasWD = sess.watchdog != nil
	sess.mu.Unlock()
	if hasWD {
		t.Fatal("expected watchdog disarmed on StateNeedsHuman")
	}

	time.Sleep(260 * time.Millisecond)
	if d.getSession("sess-wd-1") == nil {
		t.Fatal("session was killed while in StateNeedsHuman")
	}
	if drv.stopCount() != 0 {
		t.Fatalf("expected 0 driver Stop calls while waiting for human, got %d", drv.stopCount())
	}

	// 3. Transitioning back to StateRunning re-arms the watchdog and DOES fire on runaway turn.
	if err := vmRPC.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: "sess-wd-1",
		State:     protocol.StateRunning,
		Reason:    "runaway turn",
	}, nil); err != nil {
		t.Fatalf("emit running (runaway): %v", err)
	}
	waitForState(t, stateCh, protocol.StateRunning, 2*time.Second)

	failedNotif := waitForState(t, stateCh, protocol.StateFailed, 2*time.Second)
	if !strings.Contains(failedNotif.Reason, "session timeout exceeded") {
		t.Fatalf("expected timeout failure reason, got %q", failedNotif.Reason)
	}
	if d.getSession("sess-wd-1") != nil {
		t.Fatal("expected timed-out session removed from active sessions")
	}
	if drv.stopCount() != 1 {
		t.Fatalf("expected 1 driver Stop call after runaway turn timeout, got %d", drv.stopCount())
	}
}

func TestHandleSessionResumeEmitsReadyForReviewWithoutWatchdog(t *testing.T) {
	drv := newFakeWatchdogDriver()
	d := New(Config{
		NodeID:   "resume-node",
		NodeName: "resume-node",
		Driver:   drv,
	})
	t.Cleanup(d.closeAllSessionBridges)
	stateCh := attachFakeControlPlane(t, d)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Default resume (no custom timeout in blueprint) -> stores defaultSessionTimeoutSec,
	//    emits StateReadyForReview ("resumed"), and does NOT arm the kill watchdog.
	resDefaultRaw, _ := json.Marshal(protocol.SessionResumeParams{
		SessionID:    "sess-resume-default",
		InstanceName: "litchi-res-default",
	})
	if _, err := d.handleSessionResume(ctx, resDefaultRaw); err != nil {
		t.Fatalf("handleSessionResume(default): %v", err)
	}
	<-drv.vmReadyCh

	gotState := waitForState(t, stateCh, protocol.StateReadyForReview, 2*time.Second)
	if gotState.SessionID != "sess-resume-default" || gotState.Reason != "resumed" {
		t.Fatalf("unexpected resume state notification: %+v", gotState)
	}

	sessDef := d.getSession("sess-resume-default")
	if sessDef == nil {
		t.Fatal("expected active session after default resume")
	}
	if got := sessDef.getTimeoutDur(); got != time.Duration(defaultSessionTimeoutSec)*time.Second {
		t.Fatalf("expected default timeoutDur=%s, got %s", time.Duration(defaultSessionTimeoutSec)*time.Second, got)
	}
	sessDef.mu.Lock()
	hasWD := sessDef.watchdog != nil
	sessDef.mu.Unlock()
	if hasWD {
		t.Fatal("handleSessionResume MUST NOT arm watchdog when no agent turn is running")
	}

	// 2. Resume with a short blueprint timeout (120ms): must stay alive indefinitely
	//    while idle in ready_for_review, and only arm/fire once a turn emits StateRunning.
	resShortRaw, _ := json.Marshal(protocol.SessionResumeParams{
		SessionID:     "sess-resume-short",
		InstanceName:  "litchi-res-short",
		BlueprintYAML: "version: 1\nname: short-timeout\nruntime:\n  type: vm\n  timeout: 120ms\n",
	})
	if _, err := d.handleSessionResume(ctx, resShortRaw); err != nil {
		t.Fatalf("handleSessionResume(short): %v", err)
	}
	vmRPC := <-drv.vmReadyCh

	gotShort := waitForState(t, stateCh, protocol.StateReadyForReview, 2*time.Second)
	if gotShort.SessionID != "sess-resume-short" || gotShort.Reason != "resumed" {
		t.Fatalf("unexpected short-resume notification: %+v", gotShort)
	}

	time.Sleep(260 * time.Millisecond)
	if d.getSession("sess-resume-short") == nil {
		t.Fatal("resumed idle session was killed even though no turn was running")
	}
	if drv.stopCount() != 0 {
		t.Fatalf("expected 0 driver Stop calls on idle resumed session, got %d", drv.stopCount())
	}

	// Now start a turn by emitting StateRunning -> watchdog arms with 120ms and fires!
	if err := vmRPC.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: "sess-resume-short",
		State:     protocol.StateRunning,
		Reason:    "processing follow-up message",
	}, nil); err != nil {
		t.Fatalf("emit running after resume: %v", err)
	}
	waitForState(t, stateCh, protocol.StateRunning, 2*time.Second)
	failedNotif := waitForState(t, stateCh, protocol.StateFailed, 2*time.Second)
	if failedNotif.SessionID != "sess-resume-short" || !strings.Contains(failedNotif.Reason, "session timeout exceeded") {
		t.Fatalf("expected timeout failure after resumed turn started, got %+v", failedNotif)
	}

	// 3. Re-resuming the now-stopped/failed session works cleanly!
	if _, err := d.handleSessionResume(ctx, resShortRaw); err != nil {
		t.Fatalf("handleSessionResume(after timeout): %v", err)
	}
	<-drv.vmReadyCh
	gotReResumed := waitForState(t, stateCh, protocol.StateReadyForReview, 2*time.Second)
	if gotReResumed.SessionID != "sess-resume-short" || gotReResumed.Reason != "resumed" {
		t.Fatalf("unexpected re-resume notification: %+v", gotReResumed)
	}
	if d.getSession("sess-resume-short") == nil {
		t.Fatal("expected session active again after re-resuming from timeout")
	}
}
