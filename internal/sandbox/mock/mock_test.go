package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

// TestMain intercepts self-re-exec helper invocations when LITCHI_MOCK_HELPER_AGENT=1
// so unit tests exercise the real Unix-socket yamux bridge without importing or
// building cmd/litchi-vm-agent.
func TestMain(m *testing.M) {
	if os.Getenv("LITCHI_MOCK_HELPER_AGENT") == "1" {
		runHelperVMAgent(os.Args[1:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runHelperVMAgent(args []string) {
	var sockPath, workspace string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--sock":
			if i+1 < len(args) {
				sockPath = args[i+1]
				i++
			}
		case "--workspace":
			if i+1 < len(args) {
				workspace = args[i+1]
				i++
			}
		}
	}
	if sockPath == "" {
		os.Exit(2)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper listen unix %s: %v\n", sockPath, err)
		os.Exit(1)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-sigCh
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go serveHelperBridge(conn, workspace)
	}
}

func serveHelperBridge(conn net.Conn, workspace string) {
	defer conn.Close()
	mux, err := yamux.Server(conn, protocol.YamuxConfig())
	if err != nil {
		return
	}
	defer mux.Close()

	for {
		stream, err := mux.AcceptStream()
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
					return protocol.VMHealthResult{
						OK:        true,
						EnvID:     os.Getenv("TEST_BOOTSTRAP_ENV_ID"),
						Workspace: workspace,
					}, nil
				})
				_ = rpc.Serve()
			case protocol.StreamPTY:
				cmdArgs := hdr.Command
				if len(cmdArgs) == 0 {
					cmdArgs = []string{"/bin/sh"}
				}
				cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
				cmd.Dir = workspace
				cmd.Stdout = s
				cmd.Stderr = s
				_ = cmd.Run()
			case protocol.StreamTCPDial:
				upstream, err := net.DialTimeout("tcp", hdr.Target, 2*time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				_, _ = io.Copy(s, upstream)
			}
		}(stream)
	}
}

func writeHelperWrapper(t *testing.T) string {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-vm-agent")
	script := fmt.Sprintf("#!/bin/sh\nexport LITCHI_MOCK_HELPER_AGENT=1\nexec %q \"$@\"\n", testBin)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write helper wrapper: %v", err)
	}
	return wrapper
}

func TestMockDriverLifecycleAndStreams(t *testing.T) {
	tmp := t.TempDir()
	vmAgentBin := writeHelperWrapper(t)

	drv := New(Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    filepath.Join(tmp, "deeply", "nested", "mock-sandboxes"),
	})

	capsStatic := drv.Capabilities()
	if capsStatic.Provider != "mock" || capsStatic.ProviderKind != "self_hosted" || !capsStatic.SupportsSnapshots || !capsStatic.SupportsHibernate {
		t.Fatalf("unexpected static capabilities: %+v", capsStatic)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const instName = "litchi-test-01"
	ref, err := drv.Create(ctx, sandbox.CreateSpec{
		EnvID:        "env-test-01",
		Name:         instName,
		RuntimeType:  sandbox.RuntimeVM,
		VCPU:         2,
		MemoryMB:     2048,
		DiskGB:       10,
		BootstrapEnv: map[string]string{"TEST_BOOTSTRAP_ENV_ID": "env-test-01"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), ref) }()

	if ref.ID != instName || ref.Name != instName {
		t.Fatalf("unexpected ref: %+v", ref)
	}

	managed, err := drv.ListManaged(ctx)
	if err != nil || len(managed) != 1 || managed[0].Ref.Name != instName || managed[0].EnvID != "env-test-01" || managed[0].State != "stopped" {
		t.Fatalf("ListManaged: got %+v err=%v", managed, err)
	}

	if err := drv.Start(ctx, ref); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := drv.WaitReady(ctx, ref, 10*time.Second); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	st, err := drv.Inspect(ctx, ref)
	if err != nil || st.State != "running" || st.EnvID != "env-test-01" {
		t.Fatalf("Inspect running = (%+v, %v)", st, err)
	}

	caps, err := drv.HostInfo(ctx)
	if err != nil {
		t.Fatalf("HostInfo: %v", err)
	}
	if caps.Driver != "mock" || caps.ActiveEnvironments != 1 {
		t.Fatalf("unexpected HostInfo: %+v", caps)
	}

	bridge, err := drv.OpenBridge(ctx, ref)
	if err != nil {
		t.Fatalf("OpenBridge: %v", err)
	}
	defer bridge.Close()

	ymx, err := yamux.Client(bridge, protocol.YamuxConfig())
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer ymx.Close()

	// 1. StreamRPC -> vm.health
	rpcStream, err := ymx.OpenStream()
	if err != nil {
		t.Fatalf("open rpc stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC, EnvID: "env-test-01"}); err != nil {
		t.Fatalf("write rpc header: %v", err)
	}
	rpc := protocol.NewRPCConn(rpcStream)
	go rpc.Serve()
	defer rpc.Close()

	var health protocol.VMHealthResult
	if err := rpc.Call(ctx, protocol.RPCVMHealth, nil, &health); err != nil {
		t.Fatalf("vm.health: %v", err)
	}
	if !health.OK || health.EnvID != "env-test-01" {
		t.Fatalf("expected health OK with BootstrapEnv EnvID, got %+v", health)
	}

	// 2. StreamPTY -> echo command
	ptyStream, err := ymx.OpenStream()
	if err != nil {
		t.Fatalf("open pty stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(ptyStream, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
		EnvID:   "env-test-01",
		Cols:    80,
		Rows:    24,
		Command: []string{"/bin/sh", "-c", "echo MOCK-PTY-WORKS"},
	}); err != nil {
		t.Fatalf("write pty header: %v", err)
	}
	out, err := io.ReadAll(ptyStream)
	_ = ptyStream.Close()
	if err != nil {
		t.Fatalf("read pty stream: %v", err)
	}
	if !strings.Contains(string(out), "MOCK-PTY-WORKS") {
		t.Fatalf("expected MOCK-PTY-WORKS, got %q", string(out))
	}

	// 3. StreamTCPDial -> local loopback server
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("HELLO-TCP"))
	}()

	tcpStream, err := ymx.OpenStream()
	if err != nil {
		t.Fatalf("open tcp stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(tcpStream, protocol.StreamHeader{
		Kind:   protocol.StreamTCPDial,
		EnvID:  "env-test-01",
		Target: ln.Addr().String(),
	}); err != nil {
		t.Fatalf("write tcp header: %v", err)
	}
	tcpOut, err := io.ReadAll(tcpStream)
	_ = tcpStream.Close()
	if err != nil {
		t.Fatalf("read tcp stream: %v", err)
	}
	if string(tcpOut) != "HELLO-TCP" {
		t.Fatalf("expected HELLO-TCP, got %q", string(tcpOut))
	}

	// 4. Stop and Delete
	if err := drv.Stop(ctx, ref, false); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := drv.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	missing, err := drv.Inspect(ctx, ref)
	if err != nil || missing.State != "missing" {
		t.Fatalf("expected missing after delete, got %+v err=%v", missing, err)
	}
	managedAfter, err := drv.ListManaged(ctx)
	if err != nil || len(managedAfter) != 0 {
		t.Fatalf("expected 0 managed instances after delete, got %+v err=%v", managedAfter, err)
	}
}

func TestMockDriverSnapshotAndHibernateResume(t *testing.T) {
	tmp := t.TempDir()
	vmAgentBin := writeHelperWrapper(t)

	drv := New(Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    filepath.Join(tmp, "mock-m2"),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Create template instance, write golden marker inside workspace, stop & snapshot.
	const tplName = "litchi-tpl-proj-01"
	const snapName = "snap-01"
	tplRef, err := drv.Create(ctx, sandbox.CreateSpec{Name: tplName, RuntimeType: sandbox.RuntimeVM})
	if err != nil {
		t.Fatalf("Create template: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), tplRef) }()

	if err := drv.Start(ctx, tplRef); err != nil {
		t.Fatalf("Start template: %v", err)
	}
	if err := drv.WaitReady(ctx, tplRef, 10*time.Second); err != nil {
		t.Fatalf("WaitReady template: %v", err)
	}

	runPTYCmd := func(ref sandbox.InstanceRef, shellCmd string) string {
		t.Helper()
		b, err := drv.OpenBridge(ctx, ref)
		if err != nil {
			t.Fatalf("OpenBridge %s: %v", ref.Name, err)
		}
		defer b.Close()
		m, err := yamux.Client(b, protocol.YamuxConfig())
		if err != nil {
			t.Fatalf("yamux %s: %v", ref.Name, err)
		}
		defer m.Close()
		s, err := m.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream %s: %v", ref.Name, err)
		}
		defer s.Close()
		if err := protocol.WriteStreamHeader(s, protocol.StreamHeader{
			Kind:    protocol.StreamPTY,
			Command: []string{"/bin/sh", "-c", shellCmd},
		}); err != nil {
			t.Fatalf("WriteStreamHeader: %v", err)
		}
		out, _ := io.ReadAll(s)
		return string(out)
	}

	_ = runPTYCmd(tplRef, "printf 'GOLDEN-CACHE-OK' > .golden-marker")

	if err := drv.Stop(ctx, tplRef, false); err != nil {
		t.Fatalf("Stop template: %v", err)
	}
	snapRef, err := drv.CreateSnapshot(ctx, tplRef, snapName)
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if snapRef.Ref != tplName+"/"+snapName || snapRef.SizeBytes <= 0 {
		t.Fatalf("unexpected SnapshotRef: %+v", snapRef)
	}

	// 2. Clone a new env instance from the Golden Snapshot.
	const envInst = "litchi-env-cow-1"
	envRef, err := drv.CreateFromSnapshot(ctx, sandbox.CreateSpec{
		EnvID:       "env-cow-1",
		Name:        envInst,
		RuntimeType: sandbox.RuntimeVM,
	}, snapRef.Ref)
	if err != nil {
		t.Fatalf("CreateFromSnapshot: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), envRef) }()

	if err := drv.Start(ctx, envRef); err != nil {
		t.Fatalf("Start cloned instance: %v", err)
	}
	if err := drv.WaitReady(ctx, envRef, 10*time.Second); err != nil {
		t.Fatalf("WaitReady cloned instance: %v", err)
	}

	if got := runPTYCmd(envRef, "cat .golden-marker"); !strings.Contains(got, "GOLDEN-CACHE-OK") {
		t.Fatalf("cloned snapshot workspace missing .golden-marker; got %q", got)
	}

	// 3. Write env-specific state, Hibernate, Resume, verify BOTH files survived.
	_ = runPTYCmd(envRef, "printf 'ENV-DELTA-OK' > env-work.txt")

	if err := drv.Hibernate(ctx, envRef); err != nil {
		t.Fatalf("Hibernate: %v", err)
	}
	capsHib, err := drv.HostInfo(ctx)
	if err != nil {
		t.Fatalf("HostInfo while hibernated: %v", err)
	}
	if capsHib.ActiveEnvironments != 0 {
		t.Fatalf("expected 0 active environments while hibernated, got %d", capsHib.ActiveEnvironments)
	}

	if err := drv.Resume(ctx, envRef); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := runPTYCmd(envRef, "cat .golden-marker && echo ':' && cat env-work.txt"); !strings.Contains(got, "GOLDEN-CACHE-OK") || !strings.Contains(got, "ENV-DELTA-OK") {
		t.Fatalf("workspace delta lost across hibernate/resume; got %q", got)
	}

	// 4. DeleteSnapshot cleanup.
	if err := drv.DeleteSnapshot(ctx, snapRef.Ref); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if _, err := drv.CreateFromSnapshot(ctx, sandbox.CreateSpec{Name: "litchi-should-fail"}, snapRef.Ref); err == nil {
		t.Fatal("expected CreateFromSnapshot to fail after DeleteSnapshot")
	}
}
