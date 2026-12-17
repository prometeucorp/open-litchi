package nodeplugin

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

type fakePluginDriver struct {
	mu              sync.Mutex
	vmMux           *yamux.Session
	vmRPC           *protocol.RPCConn
	vmReadyCh       chan *protocol.RPCConn
	llmProxyConfigs []autoproto.VMLLMProxyConfigureParams
	agentStarts     []autoproto.VMAgentStartParams
	agentStops      []autoproto.RunActionParams
	driverStops     int
}

func newFakePluginDriver() *fakePluginDriver {
	return &fakePluginDriver{
		vmReadyCh: make(chan *protocol.RPCConn, 4),
	}
}

func (f *fakePluginDriver) Name() string { return "fake-plugin" }
func (f *fakePluginDriver) Capabilities() sandbox.DriverCapabilities {
	return sandbox.DriverCapabilities{
		Provider:          "fake-plugin",
		ProviderKind:      "self_hosted",
		SupportsHibernate: true,
		SupportedTypes:    []sandbox.RuntimeType{sandbox.RuntimeVM},
	}
}
func (f *fakePluginDriver) HostInfo(context.Context) (*protocol.NodeCapabilities, error) {
	return &protocol.NodeCapabilities{Driver: "fake-plugin", CPUCores: 4, MemoryTotalMB: 8192, MemoryFreeMB: 4096}, nil
}
func (f *fakePluginDriver) Create(_ context.Context, spec sandbox.CreateSpec) (sandbox.InstanceRef, error) {
	return sandbox.InstanceRef{ID: spec.Name, Name: spec.Name}, nil
}
func (f *fakePluginDriver) Start(context.Context, sandbox.InstanceRef) error { return nil }
func (f *fakePluginDriver) Stop(context.Context, sandbox.InstanceRef, bool) error {
	f.mu.Lock()
	f.driverStops++
	f.mu.Unlock()
	return nil
}
func (f *fakePluginDriver) Hibernate(ctx context.Context, ref sandbox.InstanceRef) error {
	return f.Stop(ctx, ref, false)
}
func (f *fakePluginDriver) Resume(context.Context, sandbox.InstanceRef) error  { return nil }
func (f *fakePluginDriver) Delete(context.Context, sandbox.InstanceRef) error  { return nil }
func (f *fakePluginDriver) Inspect(_ context.Context, ref sandbox.InstanceRef) (sandbox.InstanceStatus, error) {
	return sandbox.InstanceStatus{Ref: ref, State: "running"}, nil
}
func (f *fakePluginDriver) WaitReady(context.Context, sandbox.InstanceRef, time.Duration) error { return nil }
func (f *fakePluginDriver) ListManaged(context.Context) ([]sandbox.InstanceStatus, error)       { return nil, nil }

func (f *fakePluginDriver) OpenBridge(ctx context.Context, _ sandbox.InstanceRef) (io.ReadWriteCloser, error) {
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
		rpc.Handle(protocol.RPCVMHealth, func(context.Context, json.RawMessage) (any, error) {
			return protocol.VMHealthResult{OK: true, Workspace: "/workspace", AutonomousEnabled: true}, nil
		})
		rpc.Handle(protocol.RPCVMSetup, func(context.Context, json.RawMessage) (any, error) {
			return protocol.VMSetupResult{OK: true}, nil
		})
		rpc.Handle(autoproto.RPCVMLLMProxyConfigure, func(_ context.Context, raw json.RawMessage) (any, error) {
			var p autoproto.VMLLMProxyConfigureParams
			_ = json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.llmProxyConfigs = append(f.llmProxyConfigs, p)
			f.mu.Unlock()
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle(autoproto.RPCVMAgentStart, func(_ context.Context, raw json.RawMessage) (any, error) {
			var p autoproto.VMAgentStartParams
			_ = json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.agentStarts = append(f.agentStarts, p)
			f.mu.Unlock()
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle(autoproto.RPCVMAgentStop, func(_ context.Context, raw json.RawMessage) (any, error) {
			var p autoproto.RunActionParams
			_ = json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.agentStops = append(f.agentStops, p)
			f.mu.Unlock()
			return map[string]bool{"ok": true}, nil
		})
		f.mu.Lock()
		f.vmMux = vmMux
		f.vmRPC = rpc
		f.mu.Unlock()
		f.vmReadyCh <- rpc
		_ = rpc.Serve()
	}()
	return clientConn, nil
}

type fakeControlPlaneHarness struct {
	cpRPC            *protocol.RPCConn
	registeredParams chan protocol.NodeRegisterParams
	runStates        chan autoproto.RunStateNotification
	llmStreams       chan protocol.StreamHeader
}

func startNodeWithFakeCP(t *testing.T, d *node.Daemon) *fakeControlPlaneHarness {
	t.Helper()
	nodeSide, cpSide := net.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = nodeSide.Close()
		_ = cpSide.Close()
	})

	h := &fakeControlPlaneHarness{
		registeredParams: make(chan protocol.NodeRegisterParams, 1),
		runStates:        make(chan autoproto.RunStateNotification, 32),
		llmStreams:       make(chan protocol.StreamHeader, 8),
	}

	cpReady := make(chan struct{})
	go func() {
		srvMux, err := yamux.Server(cpSide, protocol.YamuxConfig())
		if err != nil {
			return
		}
		defer srvMux.Close()
		go func() {
			<-ctx.Done()
			_ = srvMux.Close()
		}()

		for {
			s, err := srvMux.AcceptStream()
			if err != nil {
				return
			}
			go func(stream net.Conn) {
				defer stream.Close()
				hdr, err := protocol.ReadStreamHeader(stream)
				if err != nil {
					return
				}
				switch hdr.Kind {
				case protocol.StreamRPC:
					rpc := protocol.NewRPCConn(stream)
					rpc.Handle(protocol.RPCServerNodeRegister, func(_ context.Context, raw json.RawMessage) (any, error) {
						var p protocol.NodeRegisterParams
						_ = json.Unmarshal(raw, &p)
						h.registeredParams <- p
						return protocol.NodeRegisterResult{Accepted: true, NodeID: p.NodeID}, nil
					})
					rpc.Handle(protocol.RPCServerEnvState, func(context.Context, json.RawMessage) (any, error) {
						return map[string]bool{"ok": true}, nil
					})
					rpc.Handle(autoproto.RPCServerRunState, func(_ context.Context, raw json.RawMessage) (any, error) {
						var n autoproto.RunStateNotification
						if json.Unmarshal(raw, &n) == nil {
							h.runStates <- n
						}
						return map[string]bool{"ok": true}, nil
					})
					rpc.Handle(autoproto.RPCServerRunEvent, func(context.Context, json.RawMessage) (any, error) {
						return map[string]bool{"ok": true}, nil
					})
					h.cpRPC = rpc
					close(cpReady)
					_ = rpc.Serve()
				case autoproto.StreamLLMProxy:
					h.llmStreams <- hdr
					buf, _ := io.ReadAll(stream)
					_, _ = stream.Write([]byte("PROXIED:" + string(buf)))
				}
			}(s)
		}
	}()

	go func() {
		_, _ = d.ServeConn(ctx, nodeSide)
	}()

	select {
	case <-cpReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fake CP RPC stream")
	}
	return h
}

func waitForRunState(t *testing.T, ch <-chan autoproto.RunStateNotification, want autoproto.RunState, timeout time.Duration) autoproto.RunStateNotification {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case n := <-ch:
			if n.State == want {
				return n
			}
		case <-deadline:
			t.Fatalf("timed out waiting for run state %q", want)
		}
	}
}

func TestNodePluginRunLifecycleWatchdogLLMProxyAndHooks(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	_ = os.MkdirAll(claudeDir, 0o700)
	_ = os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{"tok":"host-fallback"}`), 0o600)

	drv := newFakePluginDriver()
	d := node.New(node.Config{
		NodeID:            "np-node",
		NodeName:          "NP Node",
		Driver:            drv,
		HeartbeatInterval: time.Hour,
	})
	plugin, err := Attach(d, Config{
		ClaudeAuthMode: AuthModeOAuthCopy,
		ClaudeHome:     home,
		DefaultTimeout: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	t.Cleanup(plugin.Close)

	cp := startNodeWithFakeCP(t, d)

	// 1. Node registration advertises AutonomousSupported=true.
	reg := <-cp.registeredParams
	if !reg.Capabilities.AutonomousSupported {
		t.Fatalf("expected AutonomousSupported=true in registration, got %+v", reg.Capabilities)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 2. Provision pure L1 environment via node.env.create.
	var envRes protocol.EnvCreateResult
	if err := cp.cpRPC.Call(ctx, protocol.RPCNodeEnvCreate, protocol.EnvCreateParams{
		EnvID:      "env-run-1",
		SSHEnabled: true,
	}, &envRes); err != nil {
		t.Fatalf("node.env.create: %v", err)
	}
	vmRPC := <-drv.vmReadyCh

	// 3. Start L2 run via node.run.start with OpenAI-only LLMProxy -> configures proxy + passes host Claude fallback!
	if err := cp.cpRPC.Call(ctx, autoproto.RPCNodeRunStart, autoproto.RunStartParams{
		RunID:      "run-1",
		EnvID:      "env-run-1",
		CLIAdapter: "claude-code",
		Prompt:     "fix the bug",
		LLMProxy: &autoproto.LLMProxyRuntimeConfig{
			Enabled:   true,
			Token:     "litchi-llm-tok",
			Providers: autoproto.LLMProxyProviders{OpenAI: true},
		},
	}, nil); err != nil {
		t.Fatalf("node.run.start: %v", err)
	}

	drv.mu.Lock()
	if len(drv.llmProxyConfigs) != 1 || drv.llmProxyConfigs[0].RunID != "run-1" {
		t.Fatalf("expected vm.llmproxy.configure called once, got %+v", drv.llmProxyConfigs)
	}
	if len(drv.agentStarts) != 1 || drv.agentStarts[0].ClaudeAuth == nil || drv.agentStarts[0].ClaudeAuth.Mode != AuthModeOAuthCopy {
		t.Fatalf("expected host Claude fallback on OpenAI-only LLMProxy, got %+v", drv.agentStarts)
	}
	drv.mu.Unlock()

	// 4. Verify StreamLLMProxy splices VM -> Server and enforces envID confinement.
	drv.mu.Lock()
	vmMux := drv.vmMux
	drv.mu.Unlock()

	// Spoofed env_id must be rejected cleanly.
	spoofStream, err := vmMux.Open()
	if err != nil {
		t.Fatalf("open spoof stream: %v", err)
	}
	_ = protocol.WriteStreamHeader(spoofStream, protocol.StreamHeader{Kind: autoproto.StreamLLMProxy, EnvID: "other-env"})
	spoofResp, _ := io.ReadAll(spoofStream)
	_ = spoofStream.Close()
	if len(spoofResp) != 0 {
		t.Fatalf("spoofed llm_proxy stream should be closed immediately, got %q", string(spoofResp))
	}

	// Legitimate StreamLLMProxy splices to Control Plane.
	okStream, err := vmMux.Open()
	if err != nil {
		t.Fatalf("open llm_proxy stream: %v", err)
	}
	_ = protocol.WriteStreamHeader(okStream, protocol.StreamHeader{Kind: autoproto.StreamLLMProxy, EnvID: "env-run-1"})
	_, _ = okStream.Write([]byte("REQ"))
	_ = okStream.Close()
	gotHdr := <-cp.llmStreams
	if gotHdr.EnvID != "env-run-1" {
		t.Fatalf("llm_proxy header EnvID = %q, want env-run-1", gotHdr.EnvID)
	}

	// 5. Watchdog disarms on ReadyForReview, re-arms on Running, and stops ONLY agent (not VM!) on timeout.
	if err := vmRPC.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: "run-1",
		State: autoproto.RunStateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("emit ready_for_review: %v", err)
	}
	waitForRunState(t, cp.runStates, autoproto.RunStateReadyForReview, 2*time.Second)

	time.Sleep(240 * time.Millisecond)
	drv.mu.Lock()
	stopsWhileIdle := len(drv.agentStops)
	drv.mu.Unlock()
	if stopsWhileIdle != 0 {
		t.Fatalf("expected 0 vm.agent.stop calls while idle in ready_for_review, got %d", stopsWhileIdle)
	}

	// Re-enter Running -> watchdog fires after 150ms -> calls vm.agent.stop, NEVER Driver.Stop!
	if err := vmRPC.Call(ctx, autoproto.RPCServerRunState, autoproto.RunStateNotification{
		RunID: "run-1",
		State: autoproto.RunStateRunning,
	}, nil); err != nil {
		t.Fatalf("emit running: %v", err)
	}
	waitForRunState(t, cp.runStates, autoproto.RunStateRunning, 2*time.Second)
	failed := waitForRunState(t, cp.runStates, autoproto.RunStateFailed, 2*time.Second)
	if !strings.Contains(failed.Reason, "agent run timeout exceeded") {
		t.Fatalf("unexpected timeout reason: %+v", failed)
	}

	drv.mu.Lock()
	if len(drv.agentStops) != 1 || drv.driverStops != 0 {
		t.Fatalf("timeout must stop ONLY agent (agentStops=%d driverStops=%d)", len(drv.agentStops), drv.driverStops)
	}
	drv.mu.Unlock()

	// 6. L1 Hibernate fires beforeEnvTeardown hook calling vm.agent.stop before Driver.Hibernate.
	if err := cp.cpRPC.Call(ctx, protocol.RPCNodeEnvHibernate, protocol.EnvHibernateParams{EnvID: "env-run-1"}, nil); err != nil {
		t.Fatalf("node.env.hibernate: %v", err)
	}
	drv.mu.Lock()
	if len(drv.agentStops) != 2 || drv.driverStops != 1 {
		t.Fatalf("expected before-hibernate hook vm.agent.stop + 1 driver stop, got agentStops=%d driverStops=%d", len(drv.agentStops), drv.driverStops)
	}
	drv.mu.Unlock()
}

func TestStaleRunStopDoesNotEvictNewerRunOnReusedEnv(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	_ = os.MkdirAll(claudeDir, 0o700)
	_ = os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{"tok":"host-fallback"}`), 0o600)

	drv := newFakePluginDriver()
	d := node.New(node.Config{
		NodeID:            "np-node-2",
		NodeName:          "NP Node 2",
		Driver:            drv,
		HeartbeatInterval: time.Hour,
	})
	plugin, err := Attach(d, Config{
		ClaudeAuthMode: AuthModeOAuthCopy,
		ClaudeHome:     home,
		DefaultTimeout: time.Hour,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	t.Cleanup(plugin.Close)

	cp := startNodeWithFakeCP(t, d)
	<-cp.registeredParams

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var envRes protocol.EnvCreateResult
	if err := cp.cpRPC.Call(ctx, protocol.RPCNodeEnvCreate, protocol.EnvCreateParams{EnvID: "env-reuse-1"}, &envRes); err != nil {
		t.Fatalf("node.env.create: %v", err)
	}
	<-drv.vmReadyCh

	// Start run-new on env-reuse-1, then send a stale RPCNodeRunStop for run-old!
	if err := cp.cpRPC.Call(ctx, autoproto.RPCNodeRunStart, autoproto.RunStartParams{
		RunID:      "run-new",
		EnvID:      "env-reuse-1",
		CLIAdapter: "claude-code",
		Prompt:     "New run",
	}, nil); err != nil {
		t.Fatalf("node.run.start run-new: %v", err)
	}

	var stopOut map[string]any
	if err := cp.cpRPC.Call(ctx, autoproto.RPCNodeRunStop, autoproto.RunActionParams{
		RunID: "run-old",
		EnvID: "env-reuse-1",
		Force: true,
	}, &stopOut); err != nil {
		t.Fatalf("stale node.run.stop: %v", err)
	}
	if stopOut["ignored"] != "run_id_mismatch" {
		t.Fatalf("expected ignored=run_id_mismatch from nodeplugin, got %+v", stopOut)
	}
	if cur := plugin.getRunByEnv("env-reuse-1"); cur == nil || cur.runID != "run-new" {
		t.Fatalf("expected run-new to remain active in runByEnv after stale stop, got %+v", cur)
	}
}
