package mock

import (
	"context"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

func TestMockDriverLifecycleAndStreams(t *testing.T) {
	tmp := t.TempDir()
	vmAgentBin := filepath.Join(tmp, "litchi-vm-agent")

	buildCmd := exec.Command("go", "build", "-o", vmAgentBin, "../../../cmd/litchi-vm-agent")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build litchi-vm-agent: %v\n%s", err, string(out))
	}

	drv := New(Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    filepath.Join(tmp, "deeply", "nested", "mock-sandboxes"),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const instName = "litchi-test-01"
	if err := drv.Create(ctx, sandbox.CreateSpec{
		Name:        instName,
		RuntimeType: sandbox.RuntimeVM,
		VCPU:        2,
		MemoryMB:    2048,
		DiskGB:      10,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), instName) }()

	managed, err := drv.ListManaged(ctx)
	if err != nil || len(managed) != 1 || managed[0] != instName {
		t.Fatalf("ListManaged: got %v err=%v", managed, err)
	}

	if err := drv.Start(ctx, instName); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := drv.WaitReady(ctx, instName, 10*time.Second); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	caps, err := drv.HostInfo(ctx)
	if err != nil {
		t.Fatalf("HostInfo: %v", err)
	}
	if caps.Driver != "mock" || caps.ActiveSessions != 1 {
		t.Fatalf("unexpected HostInfo: %+v", caps)
	}

	bridge, err := drv.OpenBridge(ctx, instName)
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
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		t.Fatalf("write rpc header: %v", err)
	}
	rpc := protocol.NewRPCConn(rpcStream)
	go rpc.Serve()
	defer rpc.Close()

	var health protocol.VMHealthResult
	if err := rpc.Call(ctx, "vm.health", nil, &health); err != nil {
		t.Fatalf("vm.health: %v", err)
	}
	if !health.OK {
		t.Fatalf("expected health OK, got %+v", health)
	}

	// 2. StreamPTY -> echo command
	ptyStream, err := ymx.OpenStream()
	if err != nil {
		t.Fatalf("open pty stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(ptyStream, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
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
	if err := drv.Stop(ctx, instName, false); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := drv.Delete(ctx, instName); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	managedAfter, err := drv.ListManaged(ctx)
	if err != nil || len(managedAfter) != 0 {
		t.Fatalf("expected 0 managed instances after delete, got %v err=%v", managedAfter, err)
	}
}

func TestMockDriverSnapshotAndHibernateResume(t *testing.T) {
	tmp := t.TempDir()
	vmAgentBin := filepath.Join(tmp, "litchi-vm-agent")

	buildCmd := exec.Command("go", "build", "-o", vmAgentBin, "../../../cmd/litchi-vm-agent")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build litchi-vm-agent: %v\n%s", err, string(out))
	}

	drv := New(Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    filepath.Join(tmp, "mock-m2"),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Create template instance, write golden marker inside workspace, stop & snapshot.
	const tplName = "litchi-tpl-proj-01"
	const snapName = "snap-01"
	if err := drv.Create(ctx, sandbox.CreateSpec{Name: tplName, RuntimeType: sandbox.RuntimeVM}); err != nil {
		t.Fatalf("Create template: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), tplName) }()

	if err := drv.Start(ctx, tplName); err != nil {
		t.Fatalf("Start template: %v", err)
	}
	if err := drv.WaitReady(ctx, tplName, 10*time.Second); err != nil {
		t.Fatalf("WaitReady template: %v", err)
	}

	// Write a golden build artifact inside the template workspace via PTY.
	tplBridge, err := drv.OpenBridge(ctx, tplName)
	if err != nil {
		t.Fatalf("OpenBridge template: %v", err)
	}
	tplMux, err := yamux.Client(tplBridge, protocol.YamuxConfig())
	if err != nil {
		t.Fatalf("yamux template: %v", err)
	}
	pStream, err := tplMux.OpenStream()
	if err != nil {
		t.Fatalf("open template pty: %v", err)
	}
	_ = protocol.WriteStreamHeader(pStream, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
		Command: []string{"/bin/sh", "-c", "printf 'GOLDEN-CACHE-OK' > .golden-marker"},
	})
	_, _ = io.ReadAll(pStream)
	_ = pStream.Close()
	_ = tplMux.Close()
	_ = tplBridge.Close()

	if err := drv.Stop(ctx, tplName, false); err != nil {
		t.Fatalf("Stop template: %v", err)
	}
	if err := drv.CreateSnapshot(ctx, tplName, snapName); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}

	// 2. Clone a new session instance from the Golden Snapshot.
	const sessInst = "litchi-sess-cow-1"
	if err := drv.CreateFromSnapshot(ctx, sandbox.CreateSpec{
		Name:        sessInst,
		RuntimeType: sandbox.RuntimeVM,
	}, tplName+"/"+snapName); err != nil {
		t.Fatalf("CreateFromSnapshot: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), sessInst) }()

	if err := drv.Start(ctx, sessInst); err != nil {
		t.Fatalf("Start cloned instance: %v", err)
	}
	if err := drv.WaitReady(ctx, sessInst, 10*time.Second); err != nil {
		t.Fatalf("WaitReady cloned instance: %v", err)
	}

	runPTYCmd := func(inst, shellCmd string) string {
		t.Helper()
		b, err := drv.OpenBridge(ctx, inst)
		if err != nil {
			t.Fatalf("OpenBridge %s: %v", inst, err)
		}
		defer b.Close()
		m, err := yamux.Client(b, protocol.YamuxConfig())
		if err != nil {
			t.Fatalf("yamux %s: %v", inst, err)
		}
		defer m.Close()
		s, err := m.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream %s: %v", inst, err)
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

	if got := runPTYCmd(sessInst, "cat .golden-marker"); !strings.Contains(got, "GOLDEN-CACHE-OK") {
		t.Fatalf("cloned snapshot workspace missing .golden-marker; got %q", got)
	}

	// 3. Write session-specific state, Hibernate, Resume, verify BOTH files survived!
	_ = runPTYCmd(sessInst, "printf 'SESSION-DELTA-OK' > session-work.txt")

	if err := drv.Hibernate(ctx, sessInst); err != nil {
		t.Fatalf("Hibernate: %v", err)
	}
	capsHib, err := drv.HostInfo(ctx)
	if err != nil {
		t.Fatalf("HostInfo while hibernated: %v", err)
	}
	if capsHib.ActiveSessions != 0 {
		t.Fatalf("expected 0 active sessions while hibernated, got %d", capsHib.ActiveSessions)
	}

	if err := drv.Resume(ctx, sessInst); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := runPTYCmd(sessInst, "cat .golden-marker && echo ':' && cat session-work.txt"); !strings.Contains(got, "GOLDEN-CACHE-OK") || !strings.Contains(got, "SESSION-DELTA-OK") {
		t.Fatalf("workspace delta lost across hibernate/resume; got %q", got)
	}

	// 4. DeleteSnapshot cleanup.
	if err := drv.DeleteSnapshot(ctx, tplName, snapName); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if err := drv.CreateFromSnapshot(ctx, sandbox.CreateSpec{Name: "litchi-should-fail"}, tplName+"/"+snapName); err == nil {
		t.Fatal("expected CreateFromSnapshot to fail after DeleteSnapshot")
	}
}
