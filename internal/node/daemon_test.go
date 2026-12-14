package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

type fakeL1Driver struct {
	mu                 sync.Mutex
	supportsSnapshots  bool
	instances          map[string]sandbox.InstanceStatus
	snapshots          map[string]string
	setups             []protocol.VMSetupParams
	resumes            []protocol.VMResumeParams
	snapshotBuildCalls []protocol.VMSnapshotBuildStepsParams
	agentStartCalled   bool
	stopped            []string
	hibernated         []string
	deleted            []string
	hostPubKey         string
	healthLegacySessID string
	tcpStreamSeen      chan protocol.StreamHeader
}

func newFakeL1Driver() *fakeL1Driver {
	return &fakeL1Driver{
		supportsSnapshots: true,
		instances:         make(map[string]sandbox.InstanceStatus),
		snapshots:         make(map[string]string),
		hostPubKey:        "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey",
		tcpStreamSeen:     make(chan protocol.StreamHeader, 8),
	}
}

func (f *fakeL1Driver) Name() string { return "fake-l1" }
func (f *fakeL1Driver) Capabilities() sandbox.DriverCapabilities {
	return sandbox.DriverCapabilities{
		Provider:          "fake-l1",
		ProviderKind:      "self_hosted",
		SupportsSnapshots: f.supportsSnapshots,
		SupportsHibernate: true,
		SupportedTypes:    []sandbox.RuntimeType{sandbox.RuntimeVM, sandbox.RuntimeContainer},
	}
}
func (f *fakeL1Driver) HostInfo(context.Context) (*protocol.NodeCapabilities, error) {
	return &protocol.NodeCapabilities{Driver: "fake-l1", CPUCores: 4, MemoryTotalMB: 8192, MemoryFreeMB: 4096}, nil
}
func (f *fakeL1Driver) Create(_ context.Context, spec sandbox.CreateSpec) (sandbox.InstanceRef, error) {
	ref := sandbox.InstanceRef{ID: spec.Name, Name: spec.Name, Region: spec.Region}
	f.mu.Lock()
	f.instances[spec.Name] = sandbox.InstanceStatus{Ref: ref, State: "stopped", EnvID: spec.EnvID}
	f.mu.Unlock()
	return ref, nil
}
func (f *fakeL1Driver) CreateFromSnapshot(ctx context.Context, spec sandbox.CreateSpec, src string) (sandbox.InstanceRef, error) {
	f.mu.Lock()
	_, ok := f.snapshots[src]
	f.mu.Unlock()
	if !ok {
		return sandbox.InstanceRef{}, errors.New("snapshot not found")
	}
	return f.Create(ctx, spec)
}
func (f *fakeL1Driver) CreateSnapshot(_ context.Context, ref sandbox.InstanceRef, snapName string) (sandbox.SnapshotRef, error) {
	key := ref.Name + "/" + snapName
	f.mu.Lock()
	f.snapshots[key] = ref.Name
	f.mu.Unlock()
	return sandbox.SnapshotRef{Ref: key, SizeBytes: 4096}, nil
}
func (f *fakeL1Driver) DeleteSnapshot(_ context.Context, ref string) error {
	f.mu.Lock()
	delete(f.snapshots, ref)
	f.mu.Unlock()
	return nil
}
func (f *fakeL1Driver) Start(_ context.Context, ref sandbox.InstanceRef) error {
	f.mu.Lock()
	st := f.instances[ref.Name]
	st.Ref = ref
	st.State = "running"
	f.instances[ref.Name] = st
	f.mu.Unlock()
	return nil
}
func (f *fakeL1Driver) Stop(_ context.Context, ref sandbox.InstanceRef, _ bool) error {
	f.mu.Lock()
	f.stopped = append(f.stopped, ref.Name)
	if st, ok := f.instances[ref.Name]; ok {
		st.State = "stopped"
		f.instances[ref.Name] = st
	}
	f.mu.Unlock()
	return nil
}
func (f *fakeL1Driver) Hibernate(ctx context.Context, ref sandbox.InstanceRef) error {
	f.mu.Lock()
	f.hibernated = append(f.hibernated, ref.Name)
	f.mu.Unlock()
	return f.Stop(ctx, ref, false)
}
func (f *fakeL1Driver) Resume(ctx context.Context, ref sandbox.InstanceRef) error {
	return f.Start(ctx, ref)
}
func (f *fakeL1Driver) Delete(_ context.Context, ref sandbox.InstanceRef) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, ref.Name)
	delete(f.instances, ref.Name)
	f.mu.Unlock()
	return nil
}
func (f *fakeL1Driver) Inspect(_ context.Context, ref sandbox.InstanceRef) (sandbox.InstanceStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.instances[ref.Name]; ok {
		return st, nil
	}
	return sandbox.InstanceStatus{Ref: ref, State: "missing"}, nil
}
func (f *fakeL1Driver) WaitReady(context.Context, sandbox.InstanceRef, time.Duration) error {
	return nil
}
func (f *fakeL1Driver) ListManaged(context.Context) ([]sandbox.InstanceStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sandbox.InstanceStatus, 0, len(f.instances))
	for _, st := range f.instances {
		out = append(out, st)
	}
	return out, nil
}

func (f *fakeL1Driver) OpenBridge(ctx context.Context, ref sandbox.InstanceRef) (io.ReadWriteCloser, error) {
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

		for {
			stream, err := vmMux.AcceptStream()
			if err != nil {
				return
			}
			go func(s net.Conn) {
				defer s.Close()
				hdr, err := protocol.ReadStreamHeader(s)
				if err != nil {
					return
				}
				switch hdr.Kind {
				case protocol.StreamRPC:
					rpc := protocol.NewRPCConn(s)
					rpc.Handle(protocol.RPCVMHealth, func(context.Context, json.RawMessage) (any, error) {
						f.mu.Lock()
						legacyID := f.healthLegacySessID
						st := f.instances[ref.Name]
						pub := f.hostPubKey
						f.mu.Unlock()
						if legacyID != "" {
							// Simulate v0.2.0 VM emitting legacy "session_id".
							return map[string]any{"ok": true, "session_id": legacyID, "workspace": "/workspace"}, nil
						}
						return protocol.VMHealthResult{
							OK:               true,
							EnvID:            st.EnvID,
							Workspace:        "/workspace",
							SSHReady:         true,
							SSHHostPublicKey: pub,
						}, nil
					})
					rpc.Handle(protocol.RPCVMSetup, func(_ context.Context, raw json.RawMessage) (any, error) {
						var p protocol.VMSetupParams
						_ = json.Unmarshal(raw, &p)
						f.mu.Lock()
						f.setups = append(f.setups, p)
						pub := f.hostPubKey
						f.mu.Unlock()
						return protocol.VMSetupResult{
							OK:               true,
							SSHHostPublicKey: pub,
							Services:         []protocol.VMServiceStatus{{Name: "web", Port: 3000, Status: "healthy", Ready: true}},
						}, nil
					})
					rpc.Handle(protocol.RPCVMResume, func(_ context.Context, raw json.RawMessage) (any, error) {
						var p protocol.VMResumeParams
						_ = json.Unmarshal(raw, &p)
						f.mu.Lock()
						f.resumes = append(f.resumes, p)
						pub := f.hostPubKey
						f.mu.Unlock()
						return protocol.VMResumeResult{
							OK:               true,
							SSHHostPublicKey: pub,
						}, nil
					})
					rpc.Handle("vm.agent.start", func(context.Context, json.RawMessage) (any, error) {
						f.mu.Lock()
						f.agentStartCalled = true
						f.mu.Unlock()
						return map[string]bool{"ok": true}, nil
					})
					rpc.Handle(protocol.RPCVMSnapshotBuildSteps, func(_ context.Context, raw json.RawMessage) (any, error) {
						var p protocol.VMSnapshotBuildStepsParams
						_ = json.Unmarshal(raw, &p)
						f.mu.Lock()
						f.snapshotBuildCalls = append(f.snapshotBuildCalls, p)
						f.mu.Unlock()
						return protocol.VMSnapshotBuildStepsResult{
							BaseCommitSHA: "deadbeef1234",
							RepoCommits:   map[string]string{"api": "aaa111", "web": "bbb222"},
						}, nil
					})
					rpc.Handle(protocol.RPCVMSSHKeys, func(_ context.Context, raw json.RawMessage) (any, error) {
						var p protocol.EnvSSHKeysParams
						_ = json.Unmarshal(raw, &p)
						return protocol.EnvSSHKeysResult{OK: true, Count: len(p.AuthorizedKeys)}, nil
					})
					rpc.Handle(protocol.RPCVMGitPush, func(_ context.Context, raw json.RawMessage) (any, error) {
						var p protocol.EnvGitPushParams
						_ = json.Unmarshal(raw, &p)
						return nil, errors.New("push failed with token " + p.GitToken)
					})
					_ = rpc.Serve()
				case protocol.StreamTCPDial:
					f.tcpStreamSeen <- hdr
					_, _ = s.Write([]byte("OK:" + hdr.Target))
				}
			}(stream)
		}
	}()
	return clientConn, nil
}

func TestIsAllowedTCPDialTargetSecurityPolicy(t *testing.T) {
	allowed := []string{
		"127.0.0.1:22",
		"127.0.0.1:3000",
		"127.0.0.1:5900",
		"127.0.0.1:8080",
	}
	for _, target := range allowed {
		if !isAllowedTCPDialTarget(target) {
			t.Errorf("isAllowedTCPDialTarget(%q) = false, want true", target)
		}
	}

	blocked := []string{
		"127.0.0.1:9101", // MCP internal
		"127.0.0.1:9102", // LLMProxy relay
		"127.0.0.1:9222", // Chromium CDP
		"127.0.0.1:0",
		"127.0.0.1:70000",
		"localhost:22",
		"[::1]:22",
		"10.0.0.5:22",
		"169.254.169.254:80",
		"not-a-hostport",
	}
	for _, target := range blocked {
		if isAllowedTCPDialTarget(target) {
			t.Errorf("SECURITY VIOLATION: isAllowedTCPDialTarget(%q) = true, want false", target)
		}
	}
}

func TestL1EnvLifecycleNeverStartsAgentAndFiresHooks(t *testing.T) {
	drv := newFakeL1Driver()
	d := New(Config{
		NodeID:   "l1-node",
		NodeName: "L1 Node",
		Driver:   drv,
	})
	t.Cleanup(d.closeAllEnvBridges)

	var (
		hookMu         sync.Mutex
		beforeHibCalls []string
		beforeDesCalls []string
		rpcAliveInHook bool
	)
	d.RegisterEnvBeforeHibernateHook(func(_ context.Context, envID string, _ bool) {
		_, alive := d.GetEnvRPC(envID)
		hookMu.Lock()
		beforeHibCalls = append(beforeHibCalls, envID)
		rpcAliveInHook = alive
		hookMu.Unlock()
	})
	d.RegisterEnvBeforeDestroyHook(func(_ context.Context, envID string, _ bool) {
		hookMu.Lock()
		beforeDesCalls = append(beforeDesCalls, envID)
		hookMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Create environment (pure L1 — must NOT call vm.agent.start).
	createRaw, _ := json.Marshal(protocol.EnvCreateParams{
		EnvID:             "env-l1-1",
		SSHEnabled:        true,
		SSHAuthorizedKeys: []string{"ssh-ed25519 AAAA..."},
		EphemeralRuntimeFiles: []protocol.RuntimeFile{
			{Path: "claude/credentials.json", Content: `{"tok":"x"}`, HomeSymlink: ".claude/.credentials.json"},
		},
		Repos: []protocol.RepoSpec{
			{Name: "api", URL: "https://github.com/acme/api.git", Branch: "main", Path: "api", Primary: true},
		},
	})
	resAny, err := d.handleEnvCreate(ctx, createRaw)
	if err != nil {
		t.Fatalf("handleEnvCreate: %v", err)
	}
	createRes, ok := resAny.(*protocol.EnvCreateResult)
	if !ok {
		t.Fatalf("expected *protocol.EnvCreateResult, got %T", resAny)
	}
	if createRes.SSHHostPublicKey != drv.hostPubKey || len(createRes.Services) != 1 {
		t.Fatalf("unexpected create result: %+v", createRes)
	}

	drv.mu.Lock()
	if drv.agentStartCalled {
		t.Fatal("LAYER VIOLATION: L1 node.env.create called vm.agent.start!")
	}
	if len(drv.setups) != 1 || len(drv.setups[0].EphemeralRuntimeFiles) != 1 || len(drv.setups[0].Repos) != 1 {
		t.Fatalf("unexpected vm.setup params: %+v", drv.setups)
	}
	drv.mu.Unlock()

	// 2. Proxy node.env.ssh.keys & verify token redaction on node.env.git.push.
	sshRaw, _ := json.Marshal(protocol.EnvSSHKeysParams{EnvID: "env-l1-1", AuthorizedKeys: []string{"ssh-ed25519 AAAA..."}})
	if _, err := d.proxyEnvToVM(protocol.RPCVMSSHKeys)(ctx, sshRaw); err != nil {
		t.Fatalf("node.env.ssh.keys: %v", err)
	}
	pushRaw, _ := json.Marshal(protocol.EnvGitPushParams{EnvID: "env-l1-1", GitToken: "ghp_super_secret_token"})
	if _, err := d.handleEnvGitPush(ctx, pushRaw); err == nil || strings.Contains(err.Error(), "ghp_super_secret_token") {
		t.Fatalf("expected redacted git push error, got: %v", err)
	}

	// 3. StreamTCPDial allows port 22 and rejects blocked port 9222.
	c1, s1 := net.Pipe()
	go d.handleServerStream(s1)
	_ = protocol.WriteStreamHeader(c1, protocol.StreamHeader{Kind: protocol.StreamTCPDial, EnvID: "env-l1-1", Target: "127.0.0.1:22"})
	gotBanner, _ := io.ReadAll(c1)
	_ = c1.Close()
	if string(gotBanner) != "OK:127.0.0.1:22" {
		t.Fatalf("expected OK:127.0.0.1:22, got %q", string(gotBanner))
	}

	c2, s2 := net.Pipe()
	go d.handleServerStream(s2)
	_ = protocol.WriteStreamHeader(c2, protocol.StreamHeader{Kind: protocol.StreamTCPDial, EnvID: "env-l1-1", Target: "127.0.0.1:9222"})
	blockedOut, _ := io.ReadAll(c2)
	_ = c2.Close()
	if len(blockedOut) != 0 {
		t.Fatalf("blocked port 9222 must be closed immediately, got %q", string(blockedOut))
	}

	// 4. Hibernate fires before-hibernate hook while VM RPC is still live!
	hibRaw, _ := json.Marshal(protocol.EnvHibernateParams{EnvID: "env-l1-1"})
	if _, err := d.handleEnvHibernate(ctx, hibRaw); err != nil {
		t.Fatalf("handleEnvHibernate: %v", err)
	}
	hookMu.Lock()
	if len(beforeHibCalls) != 1 || !rpcAliveInHook {
		t.Fatalf("expected before-hibernate hook with live VM RPC, calls=%v alive=%v", beforeHibCalls, rpcAliveInHook)
	}
	hookMu.Unlock()

	// 5. Resume re-establishes bridge and passes refreshed keys + ephemeral files.
	resRaw, _ := json.Marshal(protocol.EnvResumeParams{
		EnvID:             "env-l1-1",
		SSHAuthorizedKeys: []string{"ssh-ed25519 AAAAnew..."},
		SSHEnabled:        true,
	})
	resumedAny, err := d.handleEnvResume(ctx, resRaw)
	if err != nil {
		t.Fatalf("handleEnvResume: %v", err)
	}
	resumed := resumedAny.(*protocol.EnvResumeResult)
	if !resumed.OK || resumed.SSHHostPublicKey != drv.hostPubKey {
		t.Fatalf("unexpected resume result: %+v", resumed)
	}

	// 6. Destroy fires before-destroy hook and removes instance.
	desRaw, _ := json.Marshal(protocol.EnvActionParams{EnvID: "env-l1-1", Force: true})
	if _, err := d.handleEnvDestroy(ctx, desRaw); err != nil {
		t.Fatalf("handleEnvDestroy: %v", err)
	}
	hookMu.Lock()
	if len(beforeDesCalls) != 1 {
		t.Fatalf("expected before-destroy hook fired once, got %v", beforeDesCalls)
	}
	hookMu.Unlock()
}

func TestMultiRepoSnapshotBuildAndDeleteAndLegacyReconcile(t *testing.T) {
	drv := newFakeL1Driver()
	d := New(Config{
		NodeID:   "snap-node",
		NodeName: "Snap Node",
		Driver:   drv,
	})
	t.Cleanup(d.closeAllEnvBridges)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Multi-repo snapshot build (no legacy RepoURL needed when Repos is populated).
	snapRaw, _ := json.Marshal(protocol.SnapshotBuildParams{
		SnapshotID: "snap-multi-1",
		ProjectID:  "acme",
		Repos: []protocol.RepoSpec{
			{Name: "api", URL: "https://github.com/acme/api.git", Path: "api"},
			{Name: "web", URL: "https://github.com/acme/web.git", Path: "web"},
		},
	})
	resAny, err := d.handleSnapshotBuild(ctx, snapRaw)
	if err != nil {
		t.Fatalf("handleSnapshotBuild: %v", err)
	}
	snapRes := resAny.(*protocol.SnapshotBuildResult)
	if snapRes.DriverSnapshotRef == "" || snapRes.BaseCommitSHA != "deadbeef1234" || snapRes.RepoCommits["api"] != "aaa111" || snapRes.SizeBytes != 4096 {
		t.Fatalf("unexpected snapshot build result: %+v", snapRes)
	}

	// Delete snapshot cleans up both snapshot and litchi-tpl-* template instance.
	delRaw, _ := json.Marshal(protocol.SnapshotDeleteParams{DriverSnapshotRef: snapRes.DriverSnapshotRef})
	if _, err := d.handleSnapshotDelete(ctx, delRaw); err != nil {
		t.Fatalf("handleSnapshotDelete: %v", err)
	}

	// Reconcile running instance reporting legacy v0.2.0 "session_id" from vm.health.
	drv.mu.Lock()
	drv.healthLegacySessID = "legacy-sess-99"
	drv.instances["litchi-legacy99"] = sandbox.InstanceStatus{
		Ref:   sandbox.InstanceRef{ID: "litchi-legacy99", Name: "litchi-legacy99"},
		State: "running",
	}
	drv.mu.Unlock()

	managed := d.reconcileManagedInstances(ctx)
	if len(managed) != 1 || managed[0] != "litchi-legacy99" {
		t.Fatalf("expected reconciled managed instance, got %v", managed)
	}
	if _, ok := d.GetEnvRPC("legacy-sess-99"); !ok {
		t.Fatal("expected legacy v0.2.0 session_id reconciled into active env map")
	}
}

func TestNodeReplaysPendingSnapshotAndEnvStatusesOnReconnect(t *testing.T) {
	drv := newFakeL1Driver()
	d := New(Config{
		NodeID:   "replay-node",
		NodeName: "Replay Node",
		Driver:   drv,
	})
	t.Cleanup(d.closeAllEnvBridges)

	// Emit snapshot ready + env running while disconnected from control plane (srvRPC == nil).
	d.notifySnapshotStatus(protocol.SnapshotStatusNotification{
		SnapshotID:        "snap-offline-1",
		ProjectID:         "proj-1",
		Status:            "ready",
		DriverSnapshotRef: "litchi-tpl-proj/snap-offline-1",
		BaseCommitSHA:     "deadbeef",
	})
	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:            "env-offline-1",
		State:            protocol.EnvStateRunning,
		Reason:           "ready",
		InstanceName:     "litchi-env-offline-1",
		SSHHostPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey111111111111111111111111111111",
	})

	// Simulate reconnect by attaching an in-memory server RPC peer.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	srvRPC := protocol.NewRPCConn(c2)
	var snapCount, envCount int
	var mu sync.Mutex
	srvRPC.Handle(protocol.RPCServerSnapshotStatus, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SnapshotStatusNotification
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		if p.SnapshotID == "snap-offline-1" && p.Status == "ready" {
			snapCount++
		}
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	srvRPC.Handle(protocol.RPCServerEnvState, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.EnvStateNotification
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		if p.EnvID == "env-offline-1" && p.State == protocol.EnvStateRunning {
			envCount++
		}
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	go func() { _ = srvRPC.Serve() }()
	defer srvRPC.Close()

	nodeRPC := protocol.NewRPCConn(c1)
	go func() { _ = nodeRPC.Serve() }()
	defer nodeRPC.Close()

	d.setServerConn(nil, nodeRPC)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// First replay delivers both; second replay must be a no-op (delivered == true).
	d.replayPendingStatuses(ctx)
	d.replayPendingStatuses(ctx)

	mu.Lock()
	defer mu.Unlock()
	if snapCount != 1 || envCount != 1 {
		t.Fatalf("expected exactly 1 snapshot replay and 1 env replay, got snap=%d env=%d", snapCount, envCount)
	}
}
