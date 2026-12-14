package vmagent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/ssh"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

type l1UpstreamMock struct {
	mu       sync.Mutex
	logs     []protocol.EnvLogNotification
	previews []protocol.EnvPreviewRegisterParams
}

func newL1UpstreamMock() *l1UpstreamMock {
	return &l1UpstreamMock{}
}

func (u *l1UpstreamMock) bind(rpc *protocol.RPCConn) {
	rpc.Handle(protocol.RPCServerEnvLog, func(_ context.Context, raw json.RawMessage) (any, error) {
		var n protocol.EnvLogNotification
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.logs = append(u.logs, n)
		u.mu.Unlock()
		return nil, nil
	})
	rpc.Handle(protocol.RPCServerEnvPreview, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.EnvPreviewRegisterParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.previews = append(u.previews, p)
		u.mu.Unlock()
		return protocol.EnvPreviewRegisterResult{
			PreviewID: fmt.Sprintf("prev-%d", p.Port),
			Path:      fmt.Sprintf("/preview/%s/%d/", p.EnvID, p.Port),
		}, nil
	})
}

func dialDaemonYamux(t *testing.T, sockPath string, up *l1UpstreamMock) (*yamux.Session, *protocol.RPCConn) {
	t.Helper()
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("dial unix %s: %v", sockPath, err)
	}
	sess, err := yamux.Client(conn, protocol.YamuxConfig())
	if err != nil {
		_ = conn.Close()
		t.Fatalf("yamux.Client: %v", err)
	}
	stream, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		t.Fatalf("open rpc stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(stream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		_ = sess.Close()
		t.Fatalf("write rpc header: %v", err)
	}
	rpc := protocol.NewRPCConn(stream)
	if up != nil {
		up.bind(rpc)
	}
	go rpc.Serve()
	return sess, rpc
}

func shortTestSock(t *testing.T) string {
	t.Helper()
	p := filepath.Join("/tmp", fmt.Sprintf("litchi-l1-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(p) })
	return p
}

func startTestDaemon(t *testing.T, cfg Config) (*Daemon, context.CancelFunc, chan error) {
	t.Helper()
	d := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- d.Run(ctx)
	}()
	select {
	case <-d.Ready():
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("daemon failed to become ready")
	}
	return d, cancel, runDone
}

func stopTestDaemon(t *testing.T, cancel context.CancelFunc, runDone chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("daemon Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon shutdown timed out")
	}
}

func generateTestEd25519PubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

func createBareGitRepo(t *testing.T, bareDir, fileName, fileContent string) string {
	t.Helper()
	seedDir := filepath.Join(t.TempDir(), "seed")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Litchi",
			"GIT_AUTHOR_EMAIL=litchi@example.com",
			"GIT_COMMITTER_NAME=Litchi",
			"GIT_COMMITTER_EMAIL=litchi@example.com",
		)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return string(out)
	}
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatalf("mkdir bareDir: %v", err)
	}
	runGit(bareDir, "init", "--bare", "-b", "main")
	runGit(t.TempDir(), "clone", bareDir, seedDir)
	runGit(seedDir, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, fileName), []byte(fileContent), 0o644); err != nil {
		t.Fatalf("write %s: %v", fileName, err)
	}
	runGit(seedDir, "add", ".")
	runGit(seedDir, "-c", "commit.gpgsign=false", "commit", "-m", "initial commit")
	runGit(seedDir, "push", "-u", "origin", "main")
	return strings.TrimSpace(runGit(seedDir, "rev-parse", "HEAD"))
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func helperServiceCommand(t *testing.T, mode string, port int, extraEnv ...string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	envParts := []string{
		"GO_WANT_LITCHI_TEST_SERVICE=1",
		fmt.Sprintf("TEST_SVC_MODE=%s", mode),
		fmt.Sprintf("TEST_SVC_PORT=%d", port),
	}
	envParts = append(envParts, extraEnv...)
	return fmt.Sprintf("%s %q -test.run=^TestHelperServiceProcess$", strings.Join(envParts, " "), exe)
}

func TestHelperServiceProcess(t *testing.T) {
	if os.Getenv("GO_WANT_LITCHI_TEST_SERVICE") != "1" {
		return
	}
	mode := os.Getenv("TEST_SVC_MODE")
	port := os.Getenv("TEST_SVC_PORT")
	if delayMS, err := strconv.Atoi(os.Getenv("TEST_SVC_DELAY_MS")); err == nil && delayMS > 0 {
		time.Sleep(time.Duration(delayMS) * time.Millisecond)
	}

	switch mode {
	case "http":
		failCount, _ := strconv.Atoi(os.Getenv("TEST_SVC_FAIL_COUNT"))
		readyStatus, err := strconv.Atoi(os.Getenv("TEST_SVC_STATUS"))
		if err != nil || readyStatus == 0 {
			readyStatus = http.StatusOK
		}
		var hits atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			n := int(hits.Add(1))
			if n <= failCount {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("warming up"))
				return
			}
			if readyStatus >= 300 && readyStatus < 400 {
				w.Header().Set("Location", "https://nonexistent.invalid/sign_in")
			}
			w.WriteHeader(readyStatus)
			_, _ = w.Write([]byte("ok:" + os.Getenv("SVC_CUSTOM_TAG")))
		})
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen http failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("helper-http-started")
		_ = http.Serve(ln, mux)
		os.Exit(0)

	case "tcp":
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen tcp failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("helper-tcp-started")
		for {
			c, err := ln.Accept()
			if err != nil {
				os.Exit(0)
			}
			_ = c.Close()
		}

	case "crash":
		fmt.Fprintln(os.Stderr, "EARLY_HEADER_SHOULD_BE_TRUNCATED")
		fmt.Fprintln(os.Stderr, strings.Repeat("X", 3000))
		fmt.Fprintln(os.Stderr, "FATAL_CRASH_SENTINEL: database password rejected")
		os.Exit(1)

	case "hang":
		fmt.Println("STILL_BOOTING_SENTINEL: waiting for upstream")
		time.Sleep(30 * time.Second)
		os.Exit(0)

	default:
		os.Exit(2)
	}
}

type pipeRWC struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeRWC) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeRWC) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeRWC) Close() error {
	_ = p.w.Close()
	return p.r.Close()
}

func TestValidateLoopbackTarget(t *testing.T) {
	valid := []string{
		"127.0.0.1:22",
		"127.0.0.1:5900",
		"127.0.0.1:3000",
		"127.0.0.1:1",
		"127.0.0.1:65535",
	}
	for _, tgt := range valid {
		if _, err := validateLoopbackTarget(tgt); err != nil {
			t.Errorf("expected %q to be valid, got err: %v", tgt, err)
		}
	}

	invalid := []string{
		"",
		"localhost:5900",
		"0.0.0.0:5900",
		"[::1]:5900",
		"192.168.1.50:8000",
		"100.64.0.1:80",
		"10.0.0.1:22",
		"127.0.0.1:0",
		"127.0.0.1:70000",
		"127.0.0.1:@evil.com:80",
		"127.0.0.1",
		// Reserved internal ports MUST be blocked on StreamTCPDial.
		"127.0.0.1:9101",
		"127.0.0.1:9102",
		"127.0.0.1:9222",
	}
	for _, tgt := range invalid {
		if _, err := validateLoopbackTarget(tgt); err == nil {
			t.Errorf("expected %q to be rejected, but it was accepted", tgt)
		}
	}
}

func TestDaemonL1LifecycleServicesPTYTCPDialAndSSH(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", homeDir)

	bareRemote := filepath.Join(tmp, "origin.git")
	createBareGitRepo(t, bareRemote, "hello.txt", "hello v1\n")

	// Simulate ephemeral SSH host key file + local SSH TCP listener.
	hostPubKey := generateTestEd25519PubKey(t)
	userPubKey := generateTestEd25519PubKey(t)
	hostPubPath := filepath.Join(tmp, "ssh_host_ed25519_key.pub")
	if err := os.WriteFile(hostPubPath, []byte(hostPubKey+"\n"), 0o644); err != nil {
		t.Fatalf("write host pubkey: %v", err)
	}
	fakeSSHLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake ssh: %v", err)
	}
	defer fakeSSHLn.Close()
	go func() {
		for {
			c, err := fakeSSHLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	sockPath := shortTestSock(t)
	d, cancel, runDone := startTestDaemon(t, Config{
		SockPath:        sockPath,
		Workspace:       workspace,
		RunDir:          runDir,
		HomeDir:         homeDir,
		SSHHostPubKey:   hostPubPath,
		SSHAddr:         fakeSSHLn.Addr().String(),
		SSHReadyTimeout: 2 * time.Second,
	})
	defer stopTestDaemon(t, cancel, runDone)

	up := newL1UpstreamMock()
	sess1, rpc1 := dialDaemonYamux(t, sockPath, up)

	ctx := context.Background()

	// 1. vm.health reports pure L1 state + SSH readiness.
	var health protocol.VMHealthResult
	if err := rpc1.Call(ctx, protocol.RPCVMHealth, nil, &health); err != nil {
		t.Fatalf("vm.health: %v", err)
	}
	if !health.OK || health.Workspace != workspace || health.AutonomousEnabled {
		t.Fatalf("unexpected health: %+v", health)
	}
	if !health.SSHReady || health.SSHHostPublicKey != hostPubKey {
		t.Fatalf("expected SSHReady=true and host pubkey %q, got %+v", hostPubKey, health)
	}

	// 2. vm.setup with services, runtime_files, env.sh, SSH authorized_keys.
	httpPort := freeLocalPort(t)
	redirPort := freeLocalPort(t)
	tcpPort := freeLocalPort(t)
	httpSvcName := fmt.Sprintf("web-%d", httpPort)
	redirSvcName := fmt.Sprintf("redir-%d", redirPort)
	tcpSvcName := fmt.Sprintf("tcp-%d", tcpPort)
	t.Cleanup(func() {
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", httpSvcName))
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", redirSvcName))
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", tcpSvcName))
	})

	bpYAML := fmt.Sprintf(`version: 1
name: l1-app
start:
  commands:
    - "echo setup-ran-$APP_ENV > .setup-marker"
services:
  - name: %s
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
    env:
      SVC_CUSTOM_TAG: "v2-web"
  - name: %s
    command: %q
    port: %d
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
  - name: %s
    command: %q
    port: %d
    ready_timeout: "15s"
`,
		httpSvcName, helperServiceCommand(t, "http", httpPort, "TEST_SVC_FAIL_COUNT=1"), httpPort, httpPort,
		redirSvcName, helperServiceCommand(t, "http", redirPort, "TEST_SVC_STATUS=302"), redirPort, redirPort,
		tcpSvcName, helperServiceCommand(t, "tcp", tcpPort, "TEST_SVC_DELAY_MS=200"), tcpPort,
	)

	var setupRes protocol.VMSetupResult
	if err := rpc1.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-l1-42",
		RepoURL:       bareRemote,
		DefaultBranch: "main",
		BranchName:    "litchi/env-l1-42",
		BlueprintYAML: bpYAML,
		Env: map[string]string{
			"APP_ENV":               "staging",
			"LITCHI_INTERNAL_TOKEN": "must-never-reach-env-sh",
			"LITCHI_INTERNAL_URL":   "http://127.0.0.1:9101",
		},
		EphemeralRuntimeFiles: []protocol.RuntimeFile{
			{
				Path:        "claude/credentials.json",
				Content:     `{"accessToken":"tmpfs-only"}`,
				Mode:        "0600",
				HomeSymlink: ".claude/.credentials.json",
			},
		},
		SSHAuthorizedKeys: []string{userPubKey + " operator@laptop"},
		SSHEnabled:        true,
	}, &setupRes); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}
	if !setupRes.OK || setupRes.SSHHostPublicKey != hostPubKey || len(setupRes.Services) != 3 {
		t.Fatalf("unexpected vm.setup result: %+v", setupRes)
	}

	// Verify start command ran with runtime env.
	marker, err := os.ReadFile(filepath.Join(workspace, ".setup-marker"))
	if err != nil || strings.TrimSpace(string(marker)) != "setup-ran-staging" {
		t.Fatalf("unexpected .setup-marker: %q err=%v", string(marker), err)
	}

	// Verify /run/litchi/env.sh exists (0600), has APP_ENV, and NEVER contains LITCHI_INTERNAL_TOKEN/URL.
	envShPath := filepath.Join(runDir, "env.sh")
	envShInfo, err := os.Stat(envShPath)
	if err != nil || envShInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected env.sh mode 0600; info=%v err=%v", envShInfo, err)
	}
	envShBytes, _ := os.ReadFile(envShPath)
	envShText := string(envShBytes)
	if !strings.Contains(envShText, "export APP_ENV='staging'") || !strings.Contains(envShText, "export LITCHI_ENV_ID='env-l1-42'") {
		t.Fatalf("unexpected env.sh contents:\n%s", envShText)
	}
	if strings.Contains(envShText, "LITCHI_INTERNAL_TOKEN") || strings.Contains(envShText, "LITCHI_INTERNAL_URL") {
		t.Fatalf("SECURITY VIOLATION: internal token/url leaked to env.sh:\n%s", envShText)
	}

	// Verify ephemeral runtime file in tmpfs and home symlink (mode 0600).
	credLink := filepath.Join(homeDir, ".claude", ".credentials.json")
	if target, err := os.Readlink(credLink); err != nil || !strings.HasPrefix(target, filepath.Join(runDir, "runtime")) {
		t.Fatalf("expected symlink into runDir/runtime, got target=%q err=%v", target, err)
	}
	if credInfo, err := os.Stat(credLink); err != nil || credInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 target on runtime file, got info=%v err=%v", credInfo, err)
	}

	// Verify authorized_keys in tmpfs (0600, comment stripped).
	authKeysPath := filepath.Join(runDir, "authorized_keys")
	akInfo, err := os.Stat(authKeysPath)
	if err != nil || akInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected authorized_keys mode 0600, err=%v", err)
	}
	akBytes, _ := os.ReadFile(authKeysPath)
	if strings.TrimSpace(string(akBytes)) != userPubKey {
		t.Fatalf("unexpected authorized_keys: got %q want %q", string(akBytes), userPubKey)
	}

	// Verify service HTTP response includes per-service env override SVC_CUSTOM_TAG.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", httpPort))
	if err != nil {
		t.Fatalf("GET health: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(bodyBytes) != "ok:v2-web" {
		t.Fatalf("unexpected service response: status=%d body=%q", resp.StatusCode, string(bodyBytes))
	}

	// Verify preview registration reached L1 server.env.preview.
	up.mu.Lock()
	previews := append([]protocol.EnvPreviewRegisterParams(nil), up.previews...)
	up.mu.Unlock()
	if len(previews) != 1 || previews[0].Port != httpPort || previews[0].EnvID != "env-l1-42" {
		t.Fatalf("unexpected preview registrations: %+v", previews)
	}

	// 3. vm.services.status + vm.services.restart
	var svcStatus protocol.EnvServicesResult
	if err := rpc1.Call(ctx, protocol.RPCVMServicesStatus, nil, &svcStatus); err != nil {
		t.Fatalf("vm.services.status: %v", err)
	}
	if len(svcStatus.Services) != 3 || svcStatus.Services[0].Status != "healthy" || !svcStatus.Services[0].Ready {
		t.Fatalf("unexpected services status: %+v", svcStatus)
	}

	var restartRes protocol.EnvServicesResult
	if err := rpc1.Call(ctx, protocol.RPCVMServicesRestart, protocol.EnvServiceRestartParams{
		EnvID: "env-l1-42",
		Name:  httpSvcName,
	}, &restartRes); err != nil {
		t.Fatalf("vm.services.restart: %v", err)
	}
	if len(restartRes.Services) != 3 || restartRes.Services[0].Status != "healthy" {
		t.Fatalf("unexpected services restart result: %+v", restartRes)
	}

	// 4. Reconnect bridge safely and run git diff + git push.
	_ = rpc1.Close()
	_ = sess1.Close()

	sess2, rpc2 := dialDaemonYamux(t, sockPath, up)
	defer sess2.Close()
	defer rpc2.Close()

	if err := os.WriteFile(filepath.Join(workspace, "hello.txt"), []byte("hello v2\n"), 0o644); err != nil {
		t.Fatalf("modify hello.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "extra.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatalf("write extra.txt: %v", err)
	}

	var diffRes protocol.EnvGitDiffResult
	if err := rpc2.Call(ctx, protocol.RPCVMGitDiff, protocol.EnvGitDiffParams{EnvID: "env-l1-42"}, &diffRes); err != nil {
		t.Fatalf("vm.git.diff: %v", err)
	}
	if diffRes.Branch != "litchi/env-l1-42" || !strings.Contains(diffRes.Diff, "hello v2") || len(diffRes.ChangedFiles) < 2 {
		t.Fatalf("unexpected vm.git.diff: %+v", diffRes)
	}

	if err := rpc2.Call(ctx, protocol.RPCVMGitPush, protocol.EnvGitPushParams{
		EnvID:        "env-l1-42",
		RemoteBranch: "main",
	}, nil); err == nil {
		t.Fatal("expected vm.git.push to reject protected branch 'main'")
	}

	var pushRes protocol.EnvGitPushResult
	if err := rpc2.Call(ctx, protocol.RPCVMGitPush, protocol.EnvGitPushParams{
		EnvID:         "env-l1-42",
		RemoteBranch:  "litchi/env-l1-42",
		CommitMessage: "feat: l1 push",
	}, &pushRes); err != nil {
		t.Fatalf("vm.git.push: %v", err)
	}
	if !pushRes.Pushed || pushRes.Branch != "litchi/env-l1-42" || len(pushRes.CommitSHA) < 7 {
		t.Fatalf("unexpected vm.git.push result: %+v", pushRes)
	}

	// 5. StreamPTY + vm.pty.resize
	ptyStream, err := sess2.OpenStream()
	if err != nil {
		t.Fatalf("open pty stream: %v", err)
	}
	_ = protocol.WriteStreamHeader(ptyStream, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
		Cols:    100,
		Rows:    30,
		Command: []string{"/bin/sh", "-c", "printf 'PTY-L1-OK:%s\n' \"$APP_ENV\""},
	})
	ptyOut, _ := io.ReadAll(ptyStream)
	_ = ptyStream.Close()
	if !strings.Contains(string(ptyOut), "PTY-L1-OK:staging") {
		t.Fatalf("expected PTY-L1-OK:staging, got %q", string(ptyOut))
	}

	resizePTY, err := sess2.OpenStream()
	if err != nil {
		t.Fatalf("open interactive pty: %v", err)
	}
	_ = protocol.WriteStreamHeader(resizePTY, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
		Cols:    80,
		Rows:    24,
		Command: []string{"/bin/sh"},
	})
	time.Sleep(100 * time.Millisecond)
	var resizeRes map[string]any
	if err := rpc2.Call(ctx, protocol.RPCVMPTYResize, protocol.PTYResizeParams{
		EnvID: "env-l1-42",
		Cols:  132,
		Rows:  40,
	}, &resizeRes); err != nil {
		t.Fatalf("vm.pty.resize: %v", err)
	}
	if resized, _ := resizeRes["resized"].(float64); resized < 1 {
		t.Fatalf("expected at least 1 PTY resized, got %+v", resizeRes)
	}
	_, _ = resizePTY.Write([]byte("exit\n"))
	_, _ = io.ReadAll(resizePTY)
	_ = resizePTY.Close()

	// 6. StreamTCPDial: loopback allowed; non-loopback AND reserved internal ports (9101, 9102, 9222) blocked!
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		c, err := echoLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()

	tcpStream, err := sess2.OpenStream()
	if err != nil {
		t.Fatalf("open tcp dial: %v", err)
	}
	_ = protocol.WriteStreamHeader(tcpStream, protocol.StreamHeader{
		Kind:   protocol.StreamTCPDial,
		Target: echoLn.Addr().String(),
	})
	_, _ = tcpStream.Write([]byte("ping-ssh"))
	buf := make([]byte, 8)
	if _, err := io.ReadFull(tcpStream, buf); err != nil {
		t.Fatalf("read tcp echo: %v", err)
	}
	_ = tcpStream.Close()
	if string(buf) != "ping-ssh" {
		t.Fatalf("expected ping-ssh, got %q", string(buf))
	}

	for _, blocked := range []string{"192.168.1.1:80", "127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9222"} {
		badStream, err := sess2.OpenStream()
		if err != nil {
			t.Fatalf("open bad tcp stream for %s: %v", blocked, err)
		}
		_ = protocol.WriteStreamHeader(badStream, protocol.StreamHeader{
			Kind:   protocol.StreamTCPDial,
			Target: blocked,
		})
		badOut, _ := io.ReadAll(badStream)
		_ = badStream.Close()
		if len(badOut) != 0 {
			t.Fatalf("expected blocked tcp dial target %q to return 0 bytes, got %d", blocked, len(badOut))
		}
	}

	// 7. RunBridge forwarding stdin/stdout <-> Unix socket.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	bridgeCtx, bridgeCancel := context.WithCancel(ctx)
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- RunBridge(bridgeCtx, sockPath, inR, outW)
		_ = outW.Close()
	}()
	pipeConn := &pipeRWC{r: outR, w: inW}
	bridgeSess, err := yamux.Client(pipeConn, protocol.YamuxConfig())
	if err != nil {
		t.Fatalf("yamux over RunBridge: %v", err)
	}
	bStream, err := bridgeSess.OpenStream()
	if err != nil {
		t.Fatalf("open rpc over RunBridge: %v", err)
	}
	_ = protocol.WriteStreamHeader(bStream, protocol.StreamHeader{Kind: protocol.StreamRPC})
	bRPC := protocol.NewRPCConn(bStream)
	go bRPC.Serve()
	var bHealth protocol.VMHealthResult
	if err := bRPC.Call(ctx, protocol.RPCVMHealth, nil, &bHealth); err != nil {
		t.Fatalf("vm.health over RunBridge: %v", err)
	}
	if !bHealth.OK || bHealth.EnvID != "env-l1-42" {
		t.Fatalf("unexpected bridge health: %+v", bHealth)
	}
	_ = bRPC.Close()
	_ = bridgeSess.Close()
	bridgeCancel()
	_ = inW.Close()
	_ = outR.Close()
	<-bridgeDone

	// 8. WriteLeaseFile write & clear.
	if err := d.WriteLeaseFile(map[string]any{"holder": "ssh", "exclusive": true}); err != nil {
		t.Fatalf("WriteLeaseFile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "lease.json")); err != nil {
		t.Fatalf("expected lease.json: %v", err)
	}
	if err := d.WriteLeaseFile(nil); err != nil {
		t.Fatalf("clear WriteLeaseFile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "lease.json")); !os.IsNotExist(err) {
		t.Fatalf("expected lease.json removed, err=%v", err)
	}
}

func TestDaemonMultiRepoUmbrellaAndPathNormalization(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)

	// Unit test resolveRepoDir for both relative and absolute paths.
	cases := []struct {
		raw      string
		repoName string
		wantRel  string
		wantErr  bool
	}{
		{raw: ".", repoName: "root", wantRel: "."},
		{raw: "api", repoName: "api", wantRel: "api"},
		{raw: "/workspace", repoName: "root", wantRel: "."},
		{raw: "/workspace/web", repoName: "web", wantRel: "web"},
		{raw: filepath.Join(ws, "shared"), repoName: "shared", wantRel: "shared"},
		{raw: "", repoName: "worker", wantRel: "worker"},
		{raw: "/etc/passwd", repoName: "bad", wantErr: true},
		{raw: "../escape", repoName: "bad", wantErr: true},
		{raw: "/workspace/../etc", repoName: "bad", wantErr: true},
		{raw: "api/.git/hooks", repoName: "bad", wantErr: true},
	}
	for _, tc := range cases {
		_, gotRel, err := resolveRepoDir(ws, tc.raw, tc.repoName)
		if tc.wantErr {
			if err == nil {
				t.Errorf("resolveRepoDir(%q) expected error, got rel=%q", tc.raw, gotRel)
			}
			continue
		}
		if err != nil {
			t.Errorf("resolveRepoDir(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if gotRel != tc.wantRel {
			t.Errorf("resolveRepoDir(%q) = %q, want %q", tc.raw, gotRel, tc.wantRel)
		}
	}

	// End-to-end multi-repo setup with mixed absolute ("/workspace/web") + relative ("api") paths
	// and workspace.entry: workspace umbrella git initialization.
	webBare := filepath.Join(tmp, "web.git")
	apiBare := filepath.Join(tmp, "api.git")
	createBareGitRepo(t, webBare, "index.tsx", "export const v = 1;\n")
	createBareGitRepo(t, apiBare, "main.go", "package main\n")

	sockPath := shortTestSock(t)
	_, cancel, runDone := startTestDaemon(t, Config{
		SockPath:  sockPath,
		Workspace: ws,
		RunDir:    runDir,
	})
	defer stopTestDaemon(t, cancel, runDone)

	sess, rpc := dialDaemonYamux(t, sockPath, newL1UpstreamMock())
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()
	bpYAML := `version: 2
name: fullstack-v2
workspace:
  entry: workspace
  env_files:
    - path: api/.env.local
      keys: [DATABASE_URL]
start:
  commands:
    - cmd: "echo api-ready > .api-started"
      workdir: api
    - cmd: "echo web-ready > .web-started"
      workdir: web
`
	if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-multi-1",
		BlueprintYAML: bpYAML,
		BranchName:    "litchi/multi-1",
		Env: map[string]string{
			"DATABASE_URL": "postgres://localhost/app",
		},
		Repos: []protocol.RepoSpec{
			{
				Name:          "web",
				URL:           webBare,
				DefaultBranch: "main",
				Path:          "/workspace/web",
				Primary:       true,
			},
			{
				Name:          "api",
				URL:           apiBare,
				DefaultBranch: "main",
				Path:          "api",
			},
		},
	}, nil); err != nil {
		t.Fatalf("multi-repo vm.setup: %v", err)
	}

	// Verify umbrella /workspace/.git initialized cleanly with .gitignore ignoring web/ and api/.
	if _, err := os.Stat(filepath.Join(ws, ".git")); err != nil {
		t.Fatalf("expected umbrella /workspace/.git for entry=workspace: %v", err)
	}
	giBytes, err := os.ReadFile(filepath.Join(ws, ".gitignore"))
	if err != nil || !strings.Contains(string(giBytes), "web/") || !strings.Contains(string(giBytes), "api/") {
		t.Fatalf("unexpected umbrella .gitignore: %q err=%v", string(giBytes), err)
	}

	// Verify per-workdir start commands ran in correct subdirectories.
	if _, err := os.Stat(filepath.Join(ws, "api", ".api-started")); err != nil {
		t.Fatalf("expected api/.api-started: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "web", ".web-started")); err != nil {
		t.Fatalf("expected web/.web-started: %v", err)
	}

	// Verify pre-push guardrail installed in BOTH repos.
	for _, sub := range []string{"web", "api"} {
		if _, err := os.Stat(filepath.Join(ws, sub, ".git", "hooks", "pre-push")); err != nil {
			t.Fatalf("expected pre-push hook in %s: %v", sub, err)
		}
	}

	// Verify workspace.env_files symlink created in api/.env.local pointing into tmpfs runDir/envfiles.
	envLocal := filepath.Join(ws, "api", ".env.local")
	if target, err := os.Readlink(envLocal); err != nil || !strings.HasPrefix(target, filepath.Join(runDir, "envfiles")) {
		t.Fatalf("expected api/.env.local symlink into envfiles, got target=%q err=%v", target, err)
	}
	envContent, _ := os.ReadFile(envLocal)
	if strings.TrimSpace(string(envContent)) != "DATABASE_URL=postgres://localhost/app" {
		t.Fatalf("unexpected api/.env.local content: %q", string(envContent))
	}

	// Modify files in BOTH repos and verify multi-repo vm.git.diff (full + filtered) and vm.git.push.
	if err := os.WriteFile(filepath.Join(ws, "web", "index.tsx"), []byte("export const v = 2;\n"), 0o644); err != nil {
		t.Fatalf("edit web: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "api", "main.go"), []byte("package main // updated\n"), 0o644); err != nil {
		t.Fatalf("edit api: %v", err)
	}

	var allDiff protocol.EnvGitDiffResult
	if err := rpc.Call(ctx, protocol.RPCVMGitDiff, protocol.EnvGitDiffParams{EnvID: "env-multi-1"}, &allDiff); err != nil {
		t.Fatalf("multi-repo vm.git.diff: %v", err)
	}
	if len(allDiff.Repos) != 2 || !strings.Contains(allDiff.Diff, "export const v = 2") || !strings.Contains(allDiff.Diff, "package main // updated") {
		t.Fatalf("unexpected multi-repo diff: %+v", allDiff)
	}

	var apiDiff protocol.EnvGitDiffResult
	if err := rpc.Call(ctx, protocol.RPCVMGitDiff, protocol.EnvGitDiffParams{EnvID: "env-multi-1", Repo: "api"}, &apiDiff); err != nil {
		t.Fatalf("filtered vm.git.diff api: %v", err)
	}
	if apiDiff.Repo != "api" || !strings.Contains(apiDiff.Diff, "package main // updated") || strings.Contains(apiDiff.Diff, "export const v = 2") {
		t.Fatalf("unexpected filtered api diff: %+v", apiDiff)
	}

	// Targeted push on repo "web" succeeds on feature branch, rejects main.
	if err := rpc.Call(ctx, protocol.RPCVMGitPush, protocol.EnvGitPushParams{
		EnvID:        "env-multi-1",
		Repo:         "web",
		RemoteBranch: "main",
	}, nil); err == nil {
		t.Fatal("expected push to main on web to be rejected")
	}
	var pushWeb protocol.EnvGitPushResult
	if err := rpc.Call(ctx, protocol.RPCVMGitPush, protocol.EnvGitPushParams{
		EnvID:         "env-multi-1",
		Repo:          "web",
		RemoteBranch:  "litchi/multi-1",
		CommitMessage: "feat: bump web v2",
	}, &pushWeb); err != nil {
		t.Fatalf("targeted vm.git.push web: %v", err)
	}
	if !pushWeb.Pushed || pushWeb.Repo != "web" || pushWeb.Branch != "litchi/multi-1" {
		t.Fatalf("unexpected web push result: %+v", pushWeb)
	}
}

func TestDaemonSSHKeysRuntimeFilesAndEnvFileGuards(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}

	d := New(Config{
		Workspace: ws,
		RunDir:    runDir,
		HomeDir:   homeDir,
	})

	key1 := generateTestEd25519PubKey(t)
	key2 := generateTestEd25519PubKey(t)

	// 1. SSH key validation rejects options, multiline, and garbage.
	for _, bad := range []string{
		`command="/bin/evil" ` + key1,
		`environment="FOO=bar" ` + key1,
		key1 + "\n" + key2,
		"not-a-valid-key",
	} {
		if _, err := ParseAndNormalizeAuthorizedKey(bad); err == nil {
			t.Errorf("expected ParseAndNormalizeAuthorizedKey(%q) to fail", bad)
		}
	}

	// Merge and replace via rpcSSHKeys.
	raw1, _ := json.Marshal(protocol.EnvSSHKeysParams{AuthorizedKeys: []string{key1}})
	res1Any, err := d.rpcSSHKeys(context.Background(), raw1)
	if err != nil {
		t.Fatalf("rpcSSHKeys add key1: %v", err)
	}
	if res1 := res1Any.(protocol.EnvSSHKeysResult); !res1.OK || res1.Count != 1 {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	raw2, _ := json.Marshal(protocol.EnvSSHKeysParams{AuthorizedKeys: []string{key2}, Replace: false})
	res2Any, err := d.rpcSSHKeys(context.Background(), raw2)
	if err != nil {
		t.Fatalf("rpcSSHKeys merge key2: %v", err)
	}
	if res2 := res2Any.(protocol.EnvSSHKeysResult); res2.Count != 2 {
		t.Fatalf("expected 2 merged keys, got %+v", res2)
	}

	rawClear, _ := json.Marshal(protocol.EnvSSHKeysParams{AuthorizedKeys: nil, Replace: true})
	resClearAny, err := d.rpcSSHKeys(context.Background(), rawClear)
	if err != nil {
		t.Fatalf("rpcSSHKeys clear: %v", err)
	}
	if resClear := resClearAny.(protocol.EnvSSHKeysResult); resClear.Count != 0 {
		t.Fatalf("expected 0 keys after clear, got %+v", resClear)
	}
	if _, err := os.Stat(filepath.Join(runDir, "authorized_keys")); !os.IsNotExist(err) {
		t.Fatalf("expected authorized_keys removed when empty, err=%v", err)
	}

	// 2. Runtime files security rejections.
	badFiles := [][]protocol.RuntimeFile{
		{{Path: "../escape", Content: "x"}},
		{{Path: "/etc/passwd", Content: "x"}},
		{{Path: "ok.json", Content: "x", Mode: "0777"}},
		{{Path: "big.json", Content: strings.Repeat("a", maxRuntimeFileBytes+1)}},
		{{Path: "ok.json", Content: "x", HomeSymlink: ".bashrc"}},
		{{Path: "ok.json", Content: "x", HomeSymlink: ".ssh/authorized_keys"}},
	}
	for i, files := range badFiles {
		if err := d.applyRuntimeFiles(files); err == nil {
			t.Errorf("case %d: expected applyRuntimeFiles to reject %+v", i, files)
		}
	}

	// 3. workspace.env_files refuses regular file, non-litchi symlink, and git-tracked file.
	if err := os.WriteFile(filepath.Join(ws, ".env.existing"), []byte("LOCAL=1\n"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if err := d.UpdateRuntimeEnv(map[string]string{"SECRET": "val"}, nil); err != nil {
		t.Fatalf("UpdateRuntimeEnv: %v", err)
	}

	// Regular file refusal via vm.setup blueprint.
	setupReg, _ := json.Marshal(protocol.VMSetupParams{
		EnvID: "env-guard",
		BlueprintYAML: `version: 2
workspace:
  env_files:
    - path: .env.existing
      keys: [SECRET]
`,
		Env: map[string]string{"SECRET": "val"},
	})
	if _, err := d.rpcSetup(context.Background(), setupReg); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected regular file refusal, got: %v", err)
	}

	// Non-litchi symlink refusal.
	if err := os.Symlink("/etc/hosts", filepath.Join(ws, ".env.foreign")); err != nil {
		t.Fatalf("symlink foreign: %v", err)
	}
	setupSym, _ := json.Marshal(protocol.VMSetupParams{
		EnvID: "env-guard",
		BlueprintYAML: `version: 2
workspace:
  env_files:
    - path: .env.foreign
      keys: [SECRET]
`,
		Env: map[string]string{"SECRET": "val"},
	})
	if _, err := d.rpcSetup(context.Background(), setupSym); err == nil || !strings.Contains(err.Error(), "non-litchi symlink") {
		t.Fatalf("expected non-litchi symlink refusal, got: %v", err)
	}

	// Git-tracked file refusal (even if file was deleted from working tree so Lstat returns ENOENT!).
	trackedWS := filepath.Join(tmp, "tracked-ws")
	trackedBare := filepath.Join(tmp, "tracked.git")
	createBareGitRepo(t, trackedBare, ".env.tracked", "TRACKED=1\n")
	dTracked := New(Config{Workspace: trackedWS, RunDir: filepath.Join(tmp, "tracked-run"), HomeDir: homeDir})
	if err := dTracked.setupGitRepo(context.Background(), trackedBare, "main", "", ""); err != nil {
		t.Fatalf("clone tracked repo: %v", err)
	}
	// Remove from working tree so only git index tracks it — isGitTrackedPath must STILL catch it!
	_ = os.Remove(filepath.Join(trackedWS, ".env.tracked"))
	setupTracked, _ := json.Marshal(protocol.VMSetupParams{
		EnvID: "env-tracked",
		BlueprintYAML: `version: 2
workspace:
  env_files:
    - path: .env.tracked
      keys: [SECRET]
`,
		Env: map[string]string{"SECRET": "val"},
	})
	if _, err := dTracked.rpcSetup(context.Background(), setupTracked); err == nil || !strings.Contains(err.Error(), "git-tracked") {
		t.Fatalf("expected git-tracked file refusal, got: %v", err)
	}
}

func TestDaemonServiceFailureAndResumeAutoHeal(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")

	sockPath := shortTestSock(t)
	_, cancel, runDone := startTestDaemon(t, Config{
		SockPath:  sockPath,
		Workspace: workspace,
		RunDir:    runDir,
	})
	defer stopTestDaemon(t, cancel, runDone)

	sess, rpc := dialDaemonYamux(t, sockPath, newL1UpstreamMock())
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()

	// 1. Fail-fast crash with bounded 2 KiB log tail.
	crashPort := freeLocalPort(t)
	crashSvcName := fmt.Sprintf("crash-%d", crashPort)
	t.Cleanup(func() { _ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", crashSvcName)) })
	crashBP := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "30s"
`, crashSvcName, helperServiceCommand(t, "crash", crashPort), crashPort, crashPort)

	startCrash := time.Now()
	err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-crash",
		BlueprintYAML: crashBP,
	}, nil)
	if err == nil {
		t.Fatal("expected vm.setup to fail fast on crashed service")
	}
	if time.Since(startCrash) > 5*time.Second {
		t.Fatalf("expected fail-fast <5s, took %s", time.Since(startCrash))
	}
	if !strings.Contains(err.Error(), "FATAL_CRASH_SENTINEL: database password rejected") {
		t.Fatalf("expected crash sentinel in error, got: %v", err)
	}
	if strings.Contains(err.Error(), "EARLY_HEADER_SHOULD_BE_TRUNCATED") {
		t.Fatalf("expected log tail bounded to 2 KiB, got: %v", err)
	}

	// 2. Readiness timeout with log tail.
	hangPort := freeLocalPort(t)
	hangSvcName := fmt.Sprintf("hang-%d", hangPort)
	t.Cleanup(func() { _ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", hangSvcName)) })
	hangBP := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    ready_timeout: "1s"
`, hangSvcName, helperServiceCommand(t, "hang", hangPort), hangPort)

	err = rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-hang",
		BlueprintYAML: hangBP,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "STILL_BOOTING_SENTINEL") {
		t.Fatalf("expected timeout error with log tail, got: %v", err)
	}

	// 3. vm.resume auto-heal: runs resume.commands with RuntimeEnv, re-writes env.sh & authorized_keys, starts services.
	port := freeLocalPort(t)
	svcName := fmt.Sprintf("resumed-web-%d", port)
	t.Cleanup(func() { _ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", svcName)) })
	resumeBP := fmt.Sprintf(`version: 1
name: resume-app
resume:
  commands:
    - "printf 'healed-env=%%s' \"$RESUME_MARKER_ENV\" > .resume-healed"
services:
  - name: %s
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
`, svcName, helperServiceCommand(t, "http", port, "TEST_SVC_FAIL_COUNT=1"), port, port)

	userKey := generateTestEd25519PubKey(t)
	var resumeRes protocol.VMResumeResult
	if err := rpc.Call(ctx, protocol.RPCVMResume, protocol.VMResumeParams{
		EnvID:             "env-resume-1",
		BlueprintYAML:     resumeBP,
		RuntimeEnv:        map[string]string{"RESUME_MARKER_ENV": "pg-ready-ok"},
		SSHAuthorizedKeys: []string{userKey},
		SSHEnabled:        true,
	}, &resumeRes); err != nil {
		t.Fatalf("vm.resume: %v", err)
	}
	if !resumeRes.OK || len(resumeRes.Services) != 1 || !resumeRes.Services[0].Ready {
		t.Fatalf("unexpected vm.resume result: %+v", resumeRes)
	}

	marker, err := os.ReadFile(filepath.Join(workspace, ".resume-healed"))
	if err != nil || string(marker) != "healed-env=pg-ready-ok" {
		t.Fatalf("unexpected .resume-healed: %q err=%v", string(marker), err)
	}
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected resumed service HTTP 200, resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// Failing resume command fails cleanly.
	failBP := "version: 1\nresume:\n  commands:\n    - \"echo pg_isready_failed >&2; exit 2\"\n"
	err = rpc.Call(ctx, protocol.RPCVMResume, protocol.VMResumeParams{
		EnvID:         "env-resume-1",
		BlueprintYAML: failBP,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "pg_isready_failed") {
		t.Fatalf("expected vm.resume failure with stderr, got: %v", err)
	}
}

func TestDaemonSnapshotMultiRepoAndHygieneAssertions(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("GEMINI_API_KEY", "host-secret-must-be-stripped")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", `{"private_key":"must-strip"}`)

	// Seed ambient CLI auth dirs that vm.snapshot.build_steps MUST scrub cleanly.
	for _, rel := range []string{
		filepath.Join(".gemini", "oauth.json"),
		filepath.Join(".config", "antigravity", "session.json"),
		filepath.Join(".config", "gcloud", "application_default_credentials.json"),
		filepath.Join(".claude", ".credentials.json"),
	} {
		p := filepath.Join(homeDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	webBare := filepath.Join(tmp, "web.git")
	apiBare := filepath.Join(tmp, "api.git")
	webSHA := createBareGitRepo(t, webBare, ".env.example", "FOO=bar\n")
	apiSHA := createBareGitRepo(t, apiBare, "go.mod", "module example.com/api\n")

	d := New(Config{
		Workspace: ws,
		RunDir:    runDir,
		HomeDir:   homeDir,
	})
	ctx := context.Background()

	// 1. Clean multi-repo snapshot build succeeds (allowing .env.example), returns RepoCommits + BaseCommitSHA.
	paramsRaw, _ := json.Marshal(protocol.VMSnapshotBuildStepsParams{
		Repos: []protocol.RepoSpec{
			{Name: "web", URL: webBare, DefaultBranch: "main", Path: "/workspace/web", Primary: true},
			{Name: "api", URL: apiBare, DefaultBranch: "main", Path: "api"},
		},
		BlueprintYAML: `version: 2
build:
  commands:
    - cmd: "printf 'G=%s|ADC=%s' \"${GEMINI_API_KEY:-}\" \"${GOOGLE_APPLICATION_CREDENTIALS_JSON:-}\" > .env-check"
      workdir: api
`,
	})
	resAny, err := d.rpcSnapshotBuildSteps(ctx, paramsRaw)
	if err != nil {
		t.Fatalf("multi-repo rpcSnapshotBuildSteps: %v", err)
	}
	res := resAny.(protocol.VMSnapshotBuildStepsResult)
	if res.BaseCommitSHA != webSHA {
		t.Fatalf("BaseCommitSHA = %q, want %q", res.BaseCommitSHA, webSHA)
	}
	if res.RepoCommits["web"] != webSHA || res.RepoCommits["api"] != apiSHA {
		t.Fatalf("unexpected RepoCommits: %+v", res.RepoCommits)
	}
	envCheck, _ := os.ReadFile(filepath.Join(ws, "api", ".env-check"))
	if string(envCheck) != "G=|ADC=" {
		t.Fatalf("snapshot build leaked env vars: %q", string(envCheck))
	}
	for _, scrubbed := range []string{
		filepath.Join(homeDir, ".gemini"),
		filepath.Join(homeDir, ".config", "antigravity"),
		filepath.Join(homeDir, ".config", "gcloud"),
		filepath.Join(homeDir, ".claude", ".credentials.json"),
	} {
		if _, err := os.Stat(scrubbed); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be scrubbed", scrubbed)
		}
	}

	// 2. Negative check: .env.local in workspace MUST fail snapshot build!
	badEnvRaw, _ := json.Marshal(protocol.VMSnapshotBuildStepsParams{
		BlueprintYAML: "version: 2\nbuild:\n  commands:\n    - cmd: \"echo SECRET=1 > .env.local\"\n      workdir: api\n",
	})
	if _, err := d.rpcSnapshotBuildSteps(ctx, badEnvRaw); err == nil || !strings.Contains(err.Error(), ".env.local") {
		t.Fatalf("expected snapshot build to reject .env.local, got: %v", err)
	}
	_ = os.Remove(filepath.Join(ws, "api", ".env.local"))

	// 3. Negative check: symlink into /run/litchi MUST fail snapshot build!
	if err := os.Symlink("/run/litchi/envfiles/secret.env", filepath.Join(ws, "api", "leaked-link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	emptyRaw, _ := json.Marshal(protocol.VMSnapshotBuildStepsParams{BlueprintYAML: "version: 2\n"})
	if _, err := d.rpcSnapshotBuildSteps(ctx, emptyRaw); err == nil || !strings.Contains(err.Error(), "runtime dir") {
		t.Fatalf("expected snapshot build to reject symlink into /run/litchi, got: %v", err)
	}
	_ = os.Remove(filepath.Join(ws, "api", "leaked-link"))

	// 4. Negative check: ~/.ssh/authorized_keys MUST fail snapshot build!
	if err := os.MkdirAll(filepath.Join(homeDir, ".ssh"), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".ssh", "authorized_keys"), []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatalf("write authorized_keys: %v", err)
	}
	if _, err := d.rpcSnapshotBuildSteps(ctx, emptyRaw); err == nil || !strings.Contains(err.Error(), "authorized_keys") {
		t.Fatalf("expected snapshot build to reject ~/.ssh/authorized_keys, got: %v", err)
	}
}

func TestGitAskpassPlacedOutsideRunDirAndExecutable(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "run")
	homeDir := filepath.Join(tmp, "home")
	ws := filepath.Join(tmp, "workspace")

	d := New(Config{
		Workspace: ws,
		RunDir:    runDir,
		HomeDir:   homeDir,
	})

	const token = "ghp_test_ram_only_token_12345"

	d.mu.Lock()
	d.gitToken = token
	if err := d.writeGitAskpassLocked(token); err != nil {
		d.mu.Unlock()
		t.Fatalf("writeGitAskpassLocked: %v", err)
	}
	if err := d.writeRuntimeEnvFileLocked(); err != nil {
		d.mu.Unlock()
		t.Fatalf("writeRuntimeEnvFileLocked: %v", err)
	}
	helperPath := d.gitAskpassHelperPathLocked()
	d.mu.Unlock()

	wantHelper := filepath.Join(homeDir, ".local", "bin", "litchi-git-askpass")
	if helperPath != wantHelper {
		t.Fatalf("git askpass helper path = %q, want %q (outside noexec runDir)", helperPath, wantHelper)
	}
	if strings.HasPrefix(helperPath, runDir+string(os.PathSeparator)) {
		t.Fatalf("git askpass helper %q must not live inside runDir %q", helperPath, runDir)
	}

	// Token stays in runDir tmpfs; wrapper contains ZERO secret material.
	helperBytes, err := os.ReadFile(helperPath)
	if err != nil {
		t.Fatalf("read helper: %v", err)
	}
	if strings.Contains(string(helperBytes), token) {
		t.Fatalf("git askpass wrapper must not contain secret token")
	}

	envBytes, err := os.ReadFile(filepath.Join(runDir, "env.sh"))
	if err != nil {
		t.Fatalf("read env.sh: %v", err)
	}
	if !strings.Contains(string(envBytes), "export GIT_ASKPASS='"+wantHelper+"'") {
		t.Fatalf("env.sh missing executable GIT_ASKPASS=%s:\n%s", wantHelper, string(envBytes))
	}

	// Execute the wrapper directly for both Username and Password prompts.
	outUser, err := exec.Command(helperPath, "Username for 'https://github.com':").CombinedOutput()
	if err != nil {
		t.Fatalf("exec helper (username): %v (%s)", err, string(outUser))
	}
	if strings.TrimSpace(string(outUser)) != "x-access-token" {
		t.Fatalf("username output = %q, want x-access-token", string(outUser))
	}

	outPass, err := exec.Command(helperPath, "Password for 'https://x-access-token@github.com':").CombinedOutput()
	if err != nil {
		t.Fatalf("exec helper (password): %v (%s)", err, string(outPass))
	}
	if strings.TrimSpace(string(outPass)) != token {
		t.Fatalf("password output = %q, want %q", string(outPass), token)
	}

	// Clearing token removes both tmpfs token and wrapper cleanly.
	d.mu.Lock()
	err = d.writeGitAskpassLocked("")
	d.mu.Unlock()
	if err != nil {
		t.Fatalf("clear git askpass: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "git.token")); !os.IsNotExist(err) {
		t.Fatalf("expected git.token removed on clear")
	}
	if _, err := os.Stat(helperPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed on clear", helperPath)
	}
}

func TestRuntimeGHTokenAndGitConfigGlobal(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "run")
	homeDir := filepath.Join(tmp, "home")
	ws := filepath.Join(tmp, "workspace")

	d := New(Config{
		Workspace: ws,
		RunDir:    runDir,
		HomeDir:   homeDir,
	})

	const token = "ghp_runtime_gh_token_98765"

	// 1. When d.gitToken is set and neither GH_TOKEN nor GITHUB_TOKEN is in d.env,
	//    both env.sh and MergedProcessEnv export GH_TOKEN from RAM-only d.gitToken.
	d.mu.Lock()
	d.gitToken = token
	if err := d.writeRuntimeEnvFileLocked(); err != nil {
		d.mu.Unlock()
		t.Fatalf("writeRuntimeEnvFileLocked: %v", err)
	}
	d.mu.Unlock()

	envSh, err := os.ReadFile(filepath.Join(runDir, "env.sh"))
	if err != nil {
		t.Fatalf("read env.sh: %v", err)
	}
	if !strings.Contains(string(envSh), "export GH_TOKEN='"+token+"'") {
		t.Fatalf("expected GH_TOKEN exported in env.sh:\n%s", string(envSh))
	}
	foundMergedGH := false
	for _, kv := range d.MergedProcessEnv() {
		if kv == "GH_TOKEN="+token {
			foundMergedGH = true
			break
		}
	}
	if !foundMergedGH {
		t.Fatalf("expected GH_TOKEN in MergedProcessEnv")
	}

	// 2. When GITHUB_TOKEN is explicitly provided in d.env, GH_TOKEN fallback must NOT override it.
	d.mu.Lock()
	d.env["GITHUB_TOKEN"] = "ghp_explicit_vault_token"
	if err := d.writeRuntimeEnvFileLocked(); err != nil {
		d.mu.Unlock()
		t.Fatalf("writeRuntimeEnvFileLocked (explicit): %v", err)
	}
	d.mu.Unlock()

	envSh2, err := os.ReadFile(filepath.Join(runDir, "env.sh"))
	if err != nil {
		t.Fatalf("read env.sh (explicit): %v", err)
	}
	if strings.Contains(string(envSh2), "export GH_TOKEN=") {
		t.Fatalf("GH_TOKEN fallback must not be emitted when GITHUB_TOKEN is already set:\n%s", string(envSh2))
	}
	if !strings.Contains(string(envSh2), "export GITHUB_TOKEN='ghp_explicit_vault_token'") {
		t.Fatalf("expected explicit GITHUB_TOKEN in env.sh:\n%s", string(envSh2))
	}

	// 3. Ephemeral git/gitconfig runtime file + GIT_CONFIG_GLOBAL works with real git.
	if err := d.applyRuntimeFiles([]protocol.RuntimeFile{
		{
			Path:    "git/gitconfig",
			Content: "[user]\n\tname = \"Grace Hopper\"\n\temail = \"grace@example.com\"\n",
			Mode:    "0600",
		},
	}); err != nil {
		t.Fatalf("applyRuntimeFiles(git/gitconfig): %v", err)
	}
	gitCfgPath := filepath.Join(runDir, "runtime", "git", "gitconfig")
	d.mu.Lock()
	d.env["GIT_CONFIG_GLOBAL"] = gitCfgPath
	if err := d.writeRuntimeEnvFileLocked(); err != nil {
		d.mu.Unlock()
		t.Fatalf("writeRuntimeEnvFileLocked (gitconfig): %v", err)
	}
	d.mu.Unlock()

	cmd := exec.Command("git", "config", "--get", "user.name")
	cmd.Dir = tmp
	cmd.Env = append(d.MergedProcessEnv(), "HOME="+homeDir, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git config --get user.name failed: %v", err)
	}
	if strings.TrimSpace(string(out)) != "Grace Hopper" {
		t.Fatalf("git user.name = %q, want Grace Hopper", strings.TrimSpace(string(out)))
	}
}
