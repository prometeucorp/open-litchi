package vmrunner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/autonomous/vmrunner/adapters"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

type upstreamMock struct {
	mu       sync.Mutex
	states   []aprotocol.RunStateNotification
	events   []aprotocol.RunEventNotification
	stateCh  chan aprotocol.RunStateNotification
	eventCh  chan aprotocol.RunEventNotification
	artifact aprotocol.ArtifactUploadParams
	preview  protocol.EnvPreviewRegisterParams
}

func newUpstreamMock() *upstreamMock {
	return &upstreamMock{
		stateCh: make(chan aprotocol.RunStateNotification, 64),
		eventCh: make(chan aprotocol.RunEventNotification, 64),
	}
}

func (u *upstreamMock) bind(rpc *protocol.RPCConn) {
	rpc.Handle(aprotocol.RPCServerRunState, func(_ context.Context, raw json.RawMessage) (any, error) {
		var n aprotocol.RunStateNotification
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.states = append(u.states, n)
		u.mu.Unlock()
		select {
		case u.stateCh <- n:
		default:
		}
		return nil, nil
	})
	rpc.Handle(aprotocol.RPCServerRunEvent, func(_ context.Context, raw json.RawMessage) (any, error) {
		var n aprotocol.RunEventNotification
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.events = append(u.events, n)
		u.mu.Unlock()
		select {
		case u.eventCh <- n:
		default:
		}
		return nil, nil
	})
	rpc.Handle(aprotocol.RPCServerRunArtifact, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p aprotocol.ArtifactUploadParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.artifact = p
		u.mu.Unlock()
		return aprotocol.ArtifactUploadResult{
			ArtifactID: "art-1",
			URL:        "/api/v1/artifacts/art-1",
		}, nil
	})
	rpc.Handle(protocol.RPCServerEnvPreview, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.EnvPreviewRegisterParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.preview = p
		u.mu.Unlock()
		return protocol.EnvPreviewRegisterResult{
			PreviewID: "prev-1",
			Path:      fmt.Sprintf("/preview/%s/%d/", p.EnvID, p.Port),
		}, nil
	})
	rpc.Handle(protocol.RPCServerEnvLog, func(_ context.Context, _ json.RawMessage) (any, error) {
		return nil, nil
	})
}

func (u *upstreamMock) waitState(t *testing.T, want aprotocol.RunState, timeout time.Duration) aprotocol.RunStateNotification {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case st := <-u.stateCh:
			if st.State == want {
				return st
			}
		case <-timer.C:
			u.mu.Lock()
			got := append([]aprotocol.RunStateNotification(nil), u.states...)
			u.mu.Unlock()
			t.Fatalf("timed out waiting for state %q; observed: %+v", want, got)
		}
	}
}

func (u *upstreamMock) waitEvent(t *testing.T, want aprotocol.EventType, timeout time.Duration) aprotocol.RunEventNotification {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-u.eventCh:
			if ev.Type == want {
				return ev
			}
		case <-timer.C:
			u.mu.Lock()
			got := append([]aprotocol.RunEventNotification(nil), u.events...)
			u.mu.Unlock()
			t.Fatalf("timed out waiting for event %q; observed: %+v", want, got)
		}
	}
}

func dialDaemonYamux(t *testing.T, sockPath string, up *upstreamMock) (*yamux.Session, *protocol.RPCConn) {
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
	p := filepath.Join("/tmp", fmt.Sprintf("litchi-l2-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(p) })
	return p
}

func startTestDaemonWithRunner(t *testing.T, dCfg vmagent.Config, rCfg Config) (*vmagent.Daemon, *Runner, context.CancelFunc, chan error) {
	t.Helper()
	d := vmagent.New(dCfg)
	r, err := Attach(d, rCfg)
	if err != nil {
		t.Fatalf("vmrunner.Attach: %v", err)
	}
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
	return d, r, cancel, runDone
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

type singleConnListener struct {
	conn   net.Conn
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

type testCloseNotifyConn struct {
	net.Conn
	onClose func() error
	once    sync.Once
}

func (c *testCloseNotifyConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		_ = c.onClose()
	})
	return err
}

func newTestSingleConnListener(conn net.Conn) *singleConnListener {
	ln := &singleConnListener{
		conn:   conn,
		ch:     make(chan net.Conn, 1),
		closed: make(chan struct{}),
	}
	ln.ch <- &testCloseNotifyConn{Conn: conn, onClose: ln.Close}
	return ln
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singleConnListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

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
		"GO_WANT_LITCHI_VMRUNNER_SERVICE=1",
		fmt.Sprintf("TEST_SVC_MODE=%s", mode),
		fmt.Sprintf("TEST_SVC_PORT=%d", port),
	}
	envParts = append(envParts, extraEnv...)
	return fmt.Sprintf("%s %q -test.run=^TestHelperServiceProcess$", strings.Join(envParts, " "), exe)
}

func TestHelperServiceProcess(t *testing.T) {
	if os.Getenv("GO_WANT_LITCHI_VMRUNNER_SERVICE") != "1" {
		return
	}
	mode := os.Getenv("TEST_SVC_MODE")
	port := os.Getenv("TEST_SVC_PORT")

	switch mode {
	case "http":
		failCount, _ := strconv.Atoi(os.Getenv("TEST_SVC_FAIL_COUNT"))
		var hits atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			if int(hits.Add(1)) <= failCount {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			os.Exit(1)
		}
		_ = http.Serve(ln, mux)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func TestRunnerFullLifecycleReconnectInternalHTTPAndEnvironmentPrompt(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)

	sysPromptOut := filepath.Join(tmp, "claude-sysprompt.txt")
	fakeClaude := filepath.Join(tmp, "fake-claude.sh")
	script := `#!/bin/sh
set -eu
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--append-system-prompt" ]; then
    printf '%s' "$arg" > "` + sysPromptOut + `"
    break
  fi
  PREV="$arg"
done
IFS= read -r _turn
printf '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Working on repo"}]}}\n'
curl -fsS -X POST "$LITCHI_INTERNAL_URL/internal/progress" \
  -H "Authorization: Bearer $LITCHI_INTERNAL_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"phase":"implementing","summary":"checking local server"}' >/dev/null

RESP=$(curl -fsS -X POST "$LITCHI_INTERNAL_URL/internal/human-request" \
  -H "Authorization: Bearer $LITCHI_INTERNAL_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"question":"Proceed with deployment?","reason":"need confirmation","needs_browser_takeover":true}')

printf '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Got reply: %s"}]}}\n' "$(printf '%s' "$RESP" | tr '"' "'")"
printf '{"type":"result","subtype":"success","is_error":false,"result":"done"}\n'
`
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	sockPath := shortTestSock(t)
	_, r, cancel, runDone := startTestDaemonWithRunner(t,
		vmagent.Config{
			SockPath:  sockPath,
			Workspace: workspace,
			RunDir:    runDir,
			HomeDir:   isolatedHome,
		},
		Config{
			InternalAddr:    "127.0.0.1:0",
			InternalToken:   "tok-test-123",
			LLMProxyAddr:    "127.0.0.1:0",
			ClaudeBin:       fakeClaude,
			DisplayStartBin: filepath.Join(tmp, "no-display-helper"),
		},
	)
	defer stopTestDaemon(t, cancel, runDone)

	up := newUpstreamMock()
	sess1, rpc1 := dialDaemonYamux(t, sockPath, up)

	ctx := context.Background()

	// 1. vm.health reports AutonomousEnabled: true.
	var health protocol.VMHealthResult
	if err := rpc1.Call(ctx, protocol.RPCVMHealth, nil, &health); err != nil {
		t.Fatalf("vm.health: %v", err)
	}
	if !health.OK || !health.AutonomousEnabled {
		t.Fatalf("expected AutonomousEnabled=true, got %+v", health)
	}

	// 2. L1 vm.setup starts a ready HTTP service and includes opaque L2 agent.instructions.
	httpPort := freeLocalPort(t)
	svcName := fmt.Sprintf("web-%d", httpPort)
	t.Cleanup(func() { _ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", svcName)) })
	bpYAML := fmt.Sprintf(`version: 1
name: test-app
services:
  - name: %s
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
agent:
  default_cli: claude-code
  browser: false
  instructions: |
    Test locally at http://127.0.0.1:%d/admin.
`, svcName, helperServiceCommand(t, "http", httpPort), httpPort, httpPort, httpPort)

	if err := rpc1.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-42",
		BlueprintYAML: bpYAML,
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}

	// 3. Test internal :9101 HTTP auth + artifact + preview + takeover-state.
	httpClient := &http.Client{Timeout: 5 * time.Second}
	unauthReq, _ := http.NewRequest("GET", r.InternalURL()+"/internal/takeover-state", nil)
	unauthResp, err := httpClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", unauthResp.StatusCode)
	}

	// Artifact upload -> upstream server.run.artifact
	artBody, _ := json.Marshal(map[string]string{
		"name":      "shot.png",
		"kind":      "screenshot",
		"mime_type": "image/png",
		"data_b64":  base64.StdEncoding.EncodeToString([]byte("fakepng")),
	})
	artReq, _ := http.NewRequest("POST", r.InternalURL()+"/internal/artifact", bytes.NewReader(artBody))
	artReq.Header.Set("Authorization", "Bearer tok-test-123")
	artResp, err := httpClient.Do(artReq)
	if err != nil {
		t.Fatalf("post artifact: %v", err)
	}
	var artRes aprotocol.ArtifactUploadResult
	_ = json.NewDecoder(artResp.Body).Decode(&artRes)
	artResp.Body.Close()
	if artResp.StatusCode != http.StatusOK || artRes.ArtifactID != "art-1" {
		t.Fatalf("unexpected artifact response: status=%d res=%+v", artResp.StatusCode, artRes)
	}

	// Preview registration -> upstream server.env.preview
	prevBody, _ := json.Marshal(map[string]any{"name": "extra", "port": 3001})
	prevReq, _ := http.NewRequest("POST", r.InternalURL()+"/internal/preview", bytes.NewReader(prevBody))
	prevReq.Header.Set("Authorization", "Bearer tok-test-123")
	prevResp, err := httpClient.Do(prevReq)
	if err != nil {
		t.Fatalf("post preview: %v", err)
	}
	var prevRes protocol.EnvPreviewRegisterResult
	_ = json.NewDecoder(prevResp.Body).Decode(&prevRes)
	prevResp.Body.Close()
	if prevResp.StatusCode != http.StatusOK || prevRes.PreviewID != "prev-1" {
		t.Fatalf("unexpected preview response: status=%d res=%+v", prevResp.StatusCode, prevRes)
	}

	// Takeover toggle
	if err := rpc1.Call(ctx, aprotocol.RPCVMAgentTakeover, aprotocol.RunTakeoverParams{
		RunID: "run-42", EnvID: "env-42", Active: true,
	}, nil); err != nil {
		t.Fatalf("vm.agent.takeover: %v", err)
	}
	tkReq, _ := http.NewRequest("GET", r.InternalURL()+"/internal/takeover-state", nil)
	tkReq.Header.Set("Authorization", "Bearer tok-test-123")
	tkResp, err := httpClient.Do(tkReq)
	if err != nil {
		t.Fatalf("get takeover-state: %v", err)
	}
	var tkState struct {
		Active bool `json:"active"`
	}
	_ = json.NewDecoder(tkResp.Body).Decode(&tkState)
	tkResp.Body.Close()
	if !tkState.Active {
		t.Fatal("expected takeover active=true")
	}

	// 4. Start agent with ClaudeAuth oauth_copy -> wait for progress + needs_human.
	if err := rpc1.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-42",
		EnvID:      "env-42",
		CLIAdapter: "claude-code",
		Prompt:     "Run smoke flow",
		ClaudeAuth: &aprotocol.ClaudeAuthBundle{
			Mode:            "oauth_copy",
			CredentialsJSON: `{"accessToken":"test-only"}`,
			ClaudeJSON:      `{"hasCompletedOnboarding":true}`,
		},
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	credInfo, err := os.Stat(filepath.Join(isolatedHome, ".claude", ".credentials.json"))
	if err != nil || credInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 oauth credentials file, info=%v err=%v", credInfo, err)
	}

	up.waitEvent(t, aprotocol.EventProgress, 5*time.Second)
	needsHuman := up.waitState(t, aprotocol.RunStateNeedsHuman, 5*time.Second)
	if needsHuman.PendingHumanRequestID == "" || needsHuman.RunID != "run-42" || needsHuman.EnvID != "env-42" {
		t.Fatalf("unexpected needs_human notification: %+v", needsHuman)
	}

	// 5. Reconnect safety: drop bridge 1 while agent blocks on /internal/human-request, reply over bridge 2.
	_ = rpc1.Close()
	_ = sess1.Close()

	sess2, rpc2 := dialDaemonYamux(t, sockPath, up)
	defer sess2.Close()
	defer rpc2.Close()

	if err := rpc2.Call(ctx, aprotocol.RPCVMAgentHumanReply, aprotocol.RunHumanReplyParams{
		RunID:     "run-42",
		EnvID:     "env-42",
		RequestID: needsHuman.PendingHumanRequestID,
		Reply:     "Yes, ship it!",
	}, nil); err != nil {
		t.Fatalf("vm.agent.human_reply after reconnect: %v", err)
	}

	up.waitState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	// Verify strict state ordering: running ("human replied") strictly before ready_for_review.
	up.mu.Lock()
	runningIdx, readyIdx := -1, -1
	for i, st := range up.states {
		if st.State == aprotocol.RunStateRunning && st.Reason == "human replied" {
			runningIdx = i
		}
		if st.State == aprotocol.RunStateReadyForReview {
			readyIdx = i
		}
	}
	statesCopy := append([]aprotocol.RunStateNotification(nil), up.states...)
	up.mu.Unlock()
	if runningIdx < 0 || readyIdx < 0 || runningIdx >= readyIdx {
		t.Fatalf("expected running('human replied') strictly before ready_for_review; states=%+v", statesCopy)
	}

	// Verify decoded agent.instructions + running services were injected into system prompt!
	promptBytes, err := os.ReadFile(sysPromptOut)
	if err != nil {
		t.Fatalf("read captured claude sysprompt: %v", err)
	}
	promptText := string(promptBytes)
	for _, want := range []string{
		"## Pre-Configured & Running Local Environment",
		fmt.Sprintf("- %s: http://127.0.0.1:%d [status: READY]", svcName, httpPort),
		fmt.Sprintf("Test locally at http://127.0.0.1:%d/admin.", httpPort),
	} {
		if !strings.Contains(promptText, want) {
			t.Errorf("expected injected prompt to contain %q; got:\n%s", want, promptText)
		}
	}
}

func TestRunnerAgentStopNeverKillsL1Services(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")

	fakeClaude := filepath.Join(tmp, "fake-claude-long.sh")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	sockPath := shortTestSock(t)
	_, _, cancel, runDone := startTestDaemonWithRunner(t,
		vmagent.Config{
			SockPath:  sockPath,
			Workspace: workspace,
			RunDir:    runDir,
		},
		Config{
			InternalAddr:    "127.0.0.1:0",
			LLMProxyAddr:    "127.0.0.1:0",
			ClaudeBin:       fakeClaude,
			DisplayStartBin: filepath.Join(tmp, "no-display"),
		},
	)
	defer stopTestDaemon(t, cancel, runDone)

	sess, rpc := dialDaemonYamux(t, sockPath, newUpstreamMock())
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()
	port := freeLocalPort(t)
	svcName := fmt.Sprintf("keepalive-%d", port)
	t.Cleanup(func() { _ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", svcName)) })
	bpYAML := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
agent:
  browser: false
`, svcName, helperServiceCommand(t, "http", port), port, port)

	if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-keepalive",
		BlueprintYAML: bpYAML,
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}

	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-stop-test",
		EnvID:      "env-keepalive",
		CLIAdapter: "claude-code",
		Prompt:     "Hold open",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	// Stop the autonomous agent run -> L1 service MUST stay alive!
	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStop, aprotocol.RunActionParams{
		RunID: "run-stop-test",
		EnvID: "env-keepalive",
	}, nil); err != nil {
		t.Fatalf("vm.agent.stop: %v", err)
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatalf("INVARIANT VIOLATION: L1 blueprint service died after vm.agent.stop: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected L1 service HTTP 200 after vm.agent.stop, got %d", resp.StatusCode)
	}

	var svcStatus protocol.EnvServicesResult
	if err := rpc.Call(ctx, protocol.RPCVMServicesStatus, nil, &svcStatus); err != nil {
		t.Fatalf("vm.services.status: %v", err)
	}
	if len(svcStatus.Services) != 1 || svcStatus.Services[0].Status != "healthy" || !svcStatus.Services[0].Ready {
		t.Fatalf("expected L1 service still healthy after vm.agent.stop, got %+v", svcStatus.Services)
	}
}

func TestRunnerLLMProxyPerProviderSelectiveEnvAndRelay(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	fakeCodex := filepath.Join(tmp, "fake-codex-llm.sh")
	codexScript := `#!/bin/sh
set -eu
RESP=$(curl -fsS -X POST "$OPENAI_BASE_URL/v1/chat/completions" \
  -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-test","messages":[{"role":"user","content":"hi"}]}')
printf '{"type":"thread.started","thread_id":"thr_v2"}\n'
printf '{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"ok %s"}}\n' "$(printf '%s' "$RESP" | tr '"' "'")"
printf '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}\n'
`
	if err := os.WriteFile(fakeCodex, []byte(codexScript), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	argsOut := filepath.Join(tmp, "agy-args.txt")
	fakeAgy := filepath.Join(tmp, "fake-agy-llm.sh")
	agyScript := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsOut + `"
TURN=0
while IFS= read -r _line; do
  TURN=$((TURN + 1))
  if [ "$TURN" -eq 1 ]; then
    RESP=$(curl -fsS -X POST "$GOOGLE_GEMINI_BASE_URL/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse" \
      -H "x-goog-api-key: $GEMINI_API_KEY" \
      -H "Content-Type: application/json" \
      -d '{}')
    printf '{"event":"init","conversation_id":"conv-1","model":"gemini-3.1-pro-preview"}\n'
    printf '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","state":"DONE","text_delta":"ok %s"}}\n' "$(printf '%s' "$RESP" | tr '"' "'" | tr '\n' ' ')"
    printf '{"event":"result","result":{"status":"SUCCESS","response":"done"}}\n'
  else
    printf '{"event":"step_update","step_update":{"step_index":1,"step_type":"agent_response","state":"DONE","text_delta":"turn 2"}}\n'
    printf '{"event":"result","result":{"status":"SUCCESS","response":"turn 2 done"}}\n'
    exit 0
  fi
done
`
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}

	sockPath := shortTestSock(t)
	_, r, cancel, runDone := startTestDaemonWithRunner(t,
		vmagent.Config{
			SockPath:  sockPath,
			Workspace: workspace,
			RunDir:    runDir,
			HomeDir:   isolatedHome,
		},
		Config{
			InternalAddr:    "127.0.0.1:0",
			InternalToken:   "tok-never-in-envsh",
			LLMProxyAddr:    "127.0.0.1:0",
			CodexBin:        fakeCodex,
			AgyBin:          fakeAgy,
			DisplayStartBin: filepath.Join(tmp, "no-display"),
		},
	)
	defer stopTestDaemon(t, cancel, runDone)

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	// Accept VM-initiated StreamLLMProxy streams on the client side.
	var (
		proxyMu     sync.Mutex
		proxyPaths  []string
		proxyAuths  []string
		proxyGoogKs []string
	)
	go func() {
		for {
			s, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func(stream *yamux.Stream) {
				defer stream.Close()
				hdr, err := protocol.ReadStreamHeader(stream)
				if err != nil || hdr.Kind != aprotocol.StreamLLMProxy {
					return
				}
				ln := newTestSingleConnListener(stream)
				srv := &http.Server{
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						proxyMu.Lock()
						proxyPaths = append(proxyPaths, r.URL.Path)
						proxyAuths = append(proxyAuths, r.Header.Get("Authorization"))
						proxyGoogKs = append(proxyGoogKs, r.Header.Get("x-goog-api-key"))
						proxyMu.Unlock()
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Connection", "close")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"ok":true}`))
					}),
				}
				_ = srv.Serve(ln)
			}(s)
		}
	}()

	ctx := context.Background()
	if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-llm-1",
		BlueprintYAML: "version: 1\nagent:\n  browser: false\n",
		Env:           map[string]string{"APP_SECRET": "keep-me"},
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}

	// 1. Configure OpenAI-only proxy (Claude OAuth must NOT be clobbered!).
	if err := rpc.Call(ctx, aprotocol.RPCVMLLMProxyConfigure, aprotocol.VMLLMProxyConfigureParams{
		EnvID: "env-llm-1",
		LLMProxy: &aprotocol.LLMProxyRuntimeConfig{
			Enabled:   true,
			Token:     "litchi-llm-openai-only",
			Providers: aprotocol.LLMProxyProviders{OpenAI: true},
		},
	}, nil); err != nil {
		t.Fatalf("vm.llmproxy.configure openai: %v", err)
	}
	if r.LLMProxyAddr() == "" {
		t.Fatal("expected LLMProxy relay bound")
	}

	envShBytes, err := os.ReadFile(filepath.Join(runDir, "env.sh"))
	if err != nil {
		t.Fatalf("read env.sh: %v", err)
	}
	envSh := string(envShBytes)
	if !strings.Contains(envSh, "export OPENAI_BASE_URL=") || !strings.Contains(envSh, "export OPENAI_API_KEY='litchi-llm-openai-only'") {
		t.Fatalf("expected OPENAI proxy vars in env.sh:\n%s", envSh)
	}
	for _, forbidden := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "GOOGLE_GEMINI_BASE_URL", "GEMINI_API_KEY", "LITCHI_INTERNAL_TOKEN"} {
		if strings.Contains(envSh, forbidden) {
			t.Fatalf("env.sh must NOT contain %s when OpenAI-only proxy is configured:\n%s", forbidden, envSh)
		}
	}

	// Run Codex over StreamLLMProxy.
	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-codex",
		EnvID:      "env-llm-1",
		CLIAdapter: "codex",
		Prompt:     "Test OpenAI relay",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start codex: %v", err)
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	// 2. Switch to Gemini-only proxy -> OpenAI proxy keys cleanly unset, Gemini keys added, APP_SECRET preserved!
	if err := rpc.Call(ctx, aprotocol.RPCVMLLMProxyConfigure, aprotocol.VMLLMProxyConfigureParams{
		EnvID: "env-llm-1",
		LLMProxy: &aprotocol.LLMProxyRuntimeConfig{
			Enabled:   true,
			Token:     "litchi-llm-gemini-only",
			Providers: aprotocol.LLMProxyProviders{Gemini: true},
		},
	}, nil); err != nil {
		t.Fatalf("vm.llmproxy.configure gemini: %v", err)
	}
	envSh2Bytes, _ := os.ReadFile(filepath.Join(runDir, "env.sh"))
	envSh2 := string(envSh2Bytes)
	if !strings.Contains(envSh2, "export GOOGLE_GEMINI_BASE_URL=") || !strings.Contains(envSh2, "export GEMINI_API_KEY='litchi-llm-gemini-only'") || !strings.Contains(envSh2, "export APP_SECRET='keep-me'") {
		t.Fatalf("expected Gemini proxy vars + APP_SECRET in env.sh:\n%s", envSh2)
	}
	if strings.Contains(envSh2, "OPENAI_BASE_URL") || strings.Contains(envSh2, "OPENAI_API_KEY") {
		t.Fatalf("expected stale OpenAI proxy vars unset from env.sh:\n%s", envSh2)
	}

	// Run Antigravity + follow-up turn over StreamLLMProxy.
	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-agy",
		EnvID:      "env-llm-1",
		CLIAdapter: "antigravity",
		Prompt:     "Test Gemini relay turn 1",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start antigravity: %v", err)
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	if err := rpc.Call(ctx, aprotocol.RPCVMAgentSendMessage, aprotocol.RunMessageParams{
		RunID:   "run-agy",
		EnvID:   "env-llm-1",
		Message: "Test Gemini relay turn 2",
	}, nil); err != nil {
		t.Fatalf("vm.agent.send_message: %v", err)
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	proxyMu.Lock()
	gotPaths := append([]string(nil), proxyPaths...)
	gotAuths := append([]string(nil), proxyAuths...)
	gotGoogKs := append([]string(nil), proxyGoogKs...)
	proxyMu.Unlock()

	if len(gotPaths) != 2 || gotPaths[0] != "/llm-proxy/openai/v1/chat/completions" || gotPaths[1] != "/llm-proxy/gemini/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent" {
		t.Fatalf("unexpected relay paths: %v", gotPaths)
	}
	if gotAuths[0] != "Bearer litchi-llm-openai-only" {
		t.Fatalf("unexpected OpenAI auth header: %q", gotAuths[0])
	}
	if gotGoogKs[1] != "litchi-llm-gemini-only" {
		t.Fatalf("unexpected Gemini x-goog-api-key: %q", gotGoogKs[1])
	}

	// 3. Disable proxy -> all proxy keys cleared, APP_SECRET still preserved.
	if err := rpc.Call(ctx, aprotocol.RPCVMLLMProxyConfigure, aprotocol.VMLLMProxyConfigureParams{
		EnvID:    "env-llm-1",
		LLMProxy: &aprotocol.LLMProxyRuntimeConfig{Enabled: false},
	}, nil); err != nil {
		t.Fatalf("vm.llmproxy.configure disable: %v", err)
	}
	envSh3Bytes, _ := os.ReadFile(filepath.Join(runDir, "env.sh"))
	envSh3 := string(envSh3Bytes)
	if strings.Contains(envSh3, "GOOGLE_GEMINI_BASE_URL") || strings.Contains(envSh3, "GEMINI_API_KEY") {
		t.Fatalf("expected Gemini proxy vars cleared on disable:\n%s", envSh3)
	}
	if !strings.Contains(envSh3, "export APP_SECRET='keep-me'") {
		t.Fatalf("expected APP_SECRET preserved:\n%s", envSh3)
	}
}

type fakeLiveAdapter struct {
	mu       sync.Mutex
	stopped  int
	messages []string
	doneCh   chan struct{}
	once     sync.Once
}

func newFakeLiveAdapter() *fakeLiveAdapter {
	return &fakeLiveAdapter{doneCh: make(chan struct{})}
}

func (f *fakeLiveAdapter) Name() string { return "fake" }
func (f *fakeLiveAdapter) Start(_ context.Context, _ adapters.StartConfig, _ adapters.Callbacks) error {
	return nil
}
func (f *fakeLiveAdapter) SendMessage(_ context.Context, msg string) error {
	f.mu.Lock()
	f.messages = append(f.messages, msg)
	f.mu.Unlock()
	return nil
}
func (f *fakeLiveAdapter) Stop(_ context.Context) error {
	f.mu.Lock()
	f.stopped++
	f.mu.Unlock()
	f.once.Do(func() { close(f.doneCh) })
	return nil
}
func (f *fakeLiveAdapter) Done() <-chan struct{} { return f.doneCh }

func TestStaleRunStopAndStoppedRunStartDoNotKillNewRunAdapter(t *testing.T) {
	d := vmagent.New(vmagent.Config{
		Workspace: t.TempDir(),
		RunDir:    t.TempDir(),
	})
	r := &Runner{
		daemon:       d,
		runEnv:       make(map[string]string),
		pendingHuman: make(map[string]chan string),
		stoppedRuns:  make(map[string]struct{}),
	}
	ctx := context.Background()

	// 1. Pre-stopping run_old BEFORE rpcAgentStart arrives records run_old in stoppedRuns
	//    and blocks late rpcAgentStart / rpcAgentSendMessage for run_old!
	preStopRaw, _ := json.Marshal(aprotocol.RunActionParams{RunID: "run_old", EnvID: "env_1", Force: true})
	if _, err := r.rpcAgentStop(ctx, preStopRaw); err != nil {
		t.Fatalf("pre-stop run_old: %v", err)
	}

	oldStartRaw, _ := json.Marshal(aprotocol.VMAgentStartParams{
		RunID:      "run_old",
		EnvID:      "env_1",
		CLIAdapter: "claude-code",
		Prompt:     "Late start from stopped run_old",
	})
	if _, err := r.rpcAgentStart(ctx, oldStartRaw); err == nil {
		t.Fatalf("expected late rpcAgentStart for stopped run_old to be rejected")
	}

	// 2. Simulate run_new active with a live adapter on the reused VM.
	liveNew := newFakeLiveAdapter()
	r.mu.Lock()
	r.agentGen = 2
	r.runID = "run_new"
	r.cliAdapter = "claude-code"
	r.adapter = liveNew
	r.mu.Unlock()

	// 3. A late/stale RPCVMAgentStop carrying RunID="run_old" MUST NOT stop run_new's adapter!
	res, err := r.rpcAgentStop(ctx, preStopRaw)
	if err != nil {
		t.Fatalf("stale rpcAgentStop for run_old returned error: %v", err)
	}
	resMap, _ := res.(map[string]any)
	if resMap["ignored"] != "run_id_mismatch" {
		t.Fatalf("expected ignored=run_id_mismatch on stale stop, got %+v", res)
	}
	liveNew.mu.Lock()
	stoppedAfterStale := liveNew.stopped
	liveNew.mu.Unlock()
	if stoppedAfterStale != 0 {
		t.Fatalf("expected run_new adapter NOT stopped by stale run_old stop, stopped=%d", stoppedAfterStale)
	}
	if r.getRunID() != "run_new" {
		t.Fatalf("expected active runID to remain run_new, got %q", r.getRunID())
	}

	// 4. A late RPCVMAgentSendMessage for run_old is also rejected without touching run_new!
	oldMsgRaw, _ := json.Marshal(aprotocol.RunMessageParams{RunID: "run_old", EnvID: "env_1", Message: "stale"})
	if _, err := r.rpcAgentSendMessage(ctx, oldMsgRaw); err == nil {
		t.Fatalf("expected stale rpcAgentSendMessage for run_old to be rejected")
	}

	// 5. Stopping run_new explicitly (RunID="run_new") DOES stop run_new's adapter!
	newStopRaw, _ := json.Marshal(aprotocol.RunActionParams{RunID: "run_new", EnvID: "env_1", Force: true})
	if _, err := r.rpcAgentStop(ctx, newStopRaw); err != nil {
		t.Fatalf("stop run_new: %v", err)
	}
	liveNew.mu.Lock()
	stoppedAfterNew := liveNew.stopped
	liveNew.mu.Unlock()
	if stoppedAfterNew != 1 {
		t.Fatalf("expected run_new adapter stopped once on matching RunID stop, got %d", stoppedAfterNew)
	}
}

func TestSendMessageWithNonAgyAdapterCancelsStrayAgyLoginAndOverridesDefaultCLI(t *testing.T) {
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "fake-claude")
	script := "#!/bin/sh\nIFS= read -r _line || true\nprintf '{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"ok\"}\\n'\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	sockPath := shortTestSock(t)
	_, r, cancel, runDone := startTestDaemonWithRunner(t,
		vmagent.Config{
			SockPath:  sockPath,
			Workspace: t.TempDir(),
			RunDir:    t.TempDir(),
			HomeDir:   t.TempDir(),
		},
		Config{
			InternalAddr:    "127.0.0.1:0",
			LLMProxyAddr:    "127.0.0.1:0",
			ClaudeBin:       fakeClaude,
			DisplayStartBin: filepath.Join(binDir, "no-display"),
		},
	)
	defer stopTestDaemon(t, cancel, runDone)

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()
	if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-post-resume",
		BlueprintYAML: "version: 1\nagent:\n  default_cli: antigravity\n  browser: false\n",
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}

	// Simulate uninitialized post-resume Runner state where a stray agy login was active.
	loginCanceled := false
	doneCh := make(chan struct{})
	authReplyCh := make(chan string, 1)
	r.mu.Lock()
	r.cliAdapter = ""
	r.adapter = nil
	r.agyLoginActive = true
	r.agyLoginDone = doneCh
	r.agyLoginCancel = func() {
		loginCanceled = true
		close(doneCh)
	}
	r.pendingHuman["agy-auth-stray"] = authReplyCh
	r.lastHumanReqID = "agy-auth-stray"
	r.mu.Unlock()

	if err := rpc.Call(ctx, aprotocol.RPCVMAgentSendMessage, aprotocol.RunMessageParams{
		RunID:      "run-claude-1",
		EnvID:      "env-post-resume",
		CLIAdapter: "claude-code",
		Message:    "Continue with claude-code",
	}, nil); err != nil {
		t.Fatalf("vm.agent.send_message with cli_adapter=claude-code failed: %v", err)
	}
	if !loginCanceled {
		t.Fatalf("expected stray agy login to be canceled when cli_adapter=claude-code")
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

	r.mu.Lock()
	gotAdapter := r.cliAdapter
	stillLogin := r.agyLoginActive
	r.mu.Unlock()
	if gotAdapter != "claude-code" || stillLogin {
		t.Fatalf("expected cliAdapter=claude-code and agyLoginActive=false, got cliAdapter=%q agyLoginActive=%v", gotAdapter, stillLogin)
	}
}

func TestRunnerPreservesCallerGitIdentityAcrossAgentRuns(t *testing.T) {
	// Ensure host test runner git env vars do not pollute child adapter assertions.
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")
	t.Setenv("GIT_COMMITTER_NAME", "")
	t.Setenv("GIT_COMMITTER_EMAIL", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")

	tmp := t.TempDir()
	envDumpPath := filepath.Join(tmp, "captured-git-env.json")
	fakeClaude := filepath.Join(tmp, "fake-claude-git-env.sh")
	script := `#!/bin/sh
set -eu
IFS= read -r _turn || true
cat > "` + envDumpPath + `" <<EOF
{
  "GIT_CONFIG_GLOBAL": "${GIT_CONFIG_GLOBAL-<UNSET>}",
  "GIT_AUTHOR_NAME": "${GIT_AUTHOR_NAME-<UNSET>}",
  "GIT_AUTHOR_EMAIL": "${GIT_AUTHOR_EMAIL-<UNSET>}",
  "GIT_COMMITTER_NAME": "${GIT_COMMITTER_NAME-<UNSET>}",
  "GIT_COMMITTER_EMAIL": "${GIT_COMMITTER_EMAIL-<UNSET>}",
  "APP_RUN_VAR": "${APP_RUN_VAR-<UNSET>}"
}
EOF
printf '{"type":"result","subtype":"success","is_error":false,"result":"done"}\n'
`
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	readCapturedEnv := func(t *testing.T) map[string]string {
		t.Helper()
		raw, err := os.ReadFile(envDumpPath)
		if err != nil {
			t.Fatalf("read captured env: %v", err)
		}
		var out map[string]string
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode captured env: %v\nraw:\n%s", err, string(raw))
		}
		return out
	}

	ctx := context.Background()

	t.Run("caller full and partial git identity survives Hub fallback RunStartParams.Env", func(t *testing.T) {
		sockPath := shortTestSock(t)
		_, _, cancel, runDone := startTestDaemonWithRunner(t,
			vmagent.Config{
				SockPath:  sockPath,
				Workspace: filepath.Join(tmp, "ws-caller"),
				RunDir:    filepath.Join(tmp, "run-caller"),
				HomeDir:   filepath.Join(tmp, "home-caller"),
			},
			Config{
				InternalAddr:    "127.0.0.1:0",
				LLMProxyAddr:    "127.0.0.1:0",
				ClaudeBin:       fakeClaude,
				DisplayStartBin: filepath.Join(tmp, "no-display"),
			},
		)
		defer stopTestDaemon(t, cancel, runDone)

		up := newUpstreamMock()
		sess, rpc := dialDaemonYamux(t, sockPath, up)
		defer sess.Close()
		defer rpc.Close()

		// 1. VM created via CLI --sync-git-identity with partial gitconfig (name set, email intentionally omitted so GIT_CONFIG_GLOBAL resolves it).
		if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
			EnvID:         "env-cli-caller",
			BlueprintYAML: "version: 1\nagent:\n  browser: false\n",
			Env: map[string]string{
				EnvCallerGitIdentityMarker: "1",
				"GIT_CONFIG_GLOBAL":        "/run/litchi/runtime/git/gitconfig",
				"GIT_AUTHOR_NAME":          "Alice CLI Caller",
				"GIT_COMMITTER_NAME":       "Alice CLI Caller",
			},
		}, nil); err != nil {
			t.Fatalf("vm.setup: %v", err)
		}

		// Start Run 1 with Hub's fallback GIT_AUTHOR_* / GIT_COMMITTER_* in VMAgentStartParams.Env.
		if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
			RunID:      "run-hub-fallback-1",
			EnvID:      "env-cli-caller",
			CLIAdapter: "claude-code",
			Prompt:     "Inspect git identity",
			Env: map[string]string{
				"GIT_AUTHOR_NAME":     "Hub Fallback Bot",
				"GIT_AUTHOR_EMAIL":    "hub-fallback@open-litchi.local",
				"GIT_COMMITTER_NAME":  "Hub Fallback Bot",
				"GIT_COMMITTER_EMAIL": "hub-fallback@open-litchi.local",
				"GIT_CONFIG_GLOBAL":   "/tmp/should-not-override-caller-gitconfig",
				"APP_RUN_VAR":         "run-1-secret",
			},
		}, nil); err != nil {
			t.Fatalf("vm.agent.start run 1: %v", err)
		}
		up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

		got1 := readCapturedEnv(t)
		if got1["GIT_AUTHOR_NAME"] != "Alice CLI Caller" || got1["GIT_COMMITTER_NAME"] != "Alice CLI Caller" {
			t.Fatalf("expected caller GIT_AUTHOR_NAME/GIT_COMMITTER_NAME preserved, got %+v", got1)
		}
		// Partial caller gitconfig omitted email in daemonEnv; Hub's fallback email MUST NOT clobber it!
		if got1["GIT_AUTHOR_EMAIL"] != "" || got1["GIT_COMMITTER_EMAIL"] != "" {
			if got1["GIT_AUTHOR_EMAIL"] != "<UNSET>" || got1["GIT_COMMITTER_EMAIL"] != "<UNSET>" {
				t.Fatalf("expected caller unset email to remain unset (not overwritten by Hub fallback), got %+v", got1)
			}
		}
		if got1["GIT_CONFIG_GLOBAL"] != "/run/litchi/runtime/git/gitconfig" {
			t.Fatalf("expected caller GIT_CONFIG_GLOBAL preserved, got %q", got1["GIT_CONFIG_GLOBAL"])
		}
		if got1["APP_RUN_VAR"] != "run-1-secret" {
			t.Fatalf("expected non-git run env var applied, got %q", got1["APP_RUN_VAR"])
		}

		// 2. Explicit per-run override (LITCHI_RUN_EXPLICIT_GIT_IDENTITY=1) DOES override for Run 2!
		if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
			RunID:      "run-explicit-override-2",
			EnvID:      "env-cli-caller",
			CLIAdapter: "claude-code",
			Prompt:     "Run with explicit per-run override",
			Env: map[string]string{
				EnvRunExplicitGitIdentityMarker: "1",
				"GIT_AUTHOR_NAME":               "Explicit Run Bot",
				"GIT_AUTHOR_EMAIL":              "explicit-run@example.com",
				"GIT_COMMITTER_NAME":            "Explicit Run Bot",
				"GIT_COMMITTER_EMAIL":           "explicit-run@example.com",
				"APP_RUN_VAR":                   "run-2-secret",
			},
		}, nil); err != nil {
			t.Fatalf("vm.agent.start run 2: %v", err)
		}
		up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

		got2 := readCapturedEnv(t)
		if got2["GIT_AUTHOR_NAME"] != "Explicit Run Bot" || got2["GIT_AUTHOR_EMAIL"] != "explicit-run@example.com" {
			t.Fatalf("expected explicit run git identity override to take effect, got %+v", got2)
		}

		// 3. Subsequent Run 3 WITHOUT LITCHI_RUN_EXPLICIT_GIT_IDENTITY reverts cleanly to caller git identity!
		if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
			RunID:      "run-hub-fallback-3",
			EnvID:      "env-cli-caller",
			CLIAdapter: "claude-code",
			Prompt:     "Verify Run 2 explicit marker did not leak",
			Env: map[string]string{
				"GIT_AUTHOR_NAME":     "Hub Fallback Bot",
				"GIT_AUTHOR_EMAIL":    "hub-fallback@open-litchi.local",
				"GIT_COMMITTER_NAME":  "Hub Fallback Bot",
				"GIT_COMMITTER_EMAIL": "hub-fallback@open-litchi.local",
				"APP_RUN_VAR":         "run-3-secret",
			},
		}, nil); err != nil {
			t.Fatalf("vm.agent.start run 3: %v", err)
		}
		up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

		got3 := readCapturedEnv(t)
		if got3["GIT_AUTHOR_NAME"] != "Alice CLI Caller" || got3["GIT_AUTHOR_EMAIL"] == "hub-fallback@open-litchi.local" {
			t.Fatalf("expected Run 3 to revert to caller identity without Run 2 bleed, got %+v", got3)
		}
	})

	t.Run("non-caller Hub environment still accepts updated Hub git identity from RunStartParams.Env", func(t *testing.T) {
		sockPath := shortTestSock(t)
		_, _, cancel, runDone := startTestDaemonWithRunner(t,
			vmagent.Config{
				SockPath:  sockPath,
				Workspace: filepath.Join(tmp, "ws-hub"),
				RunDir:    filepath.Join(tmp, "run-hub"),
				HomeDir:   filepath.Join(tmp, "home-hub"),
			},
			Config{
				InternalAddr:    "127.0.0.1:0",
				LLMProxyAddr:    "127.0.0.1:0",
				ClaudeBin:       fakeClaude,
				DisplayStartBin: filepath.Join(tmp, "no-display"),
			},
		)
		defer stopTestDaemon(t, cancel, runDone)

		up := newUpstreamMock()
		sess, rpc := dialDaemonYamux(t, sockPath, up)
		defer sess.Close()
		defer rpc.Close()

		if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
			EnvID:         "env-hub-owned",
			BlueprintYAML: "version: 1\nagent:\n  browser: false\n",
			Env: map[string]string{
				"GIT_AUTHOR_NAME":     "Old Hub Identity",
				"GIT_AUTHOR_EMAIL":    "old@open-litchi.local",
				"GIT_COMMITTER_NAME":  "Old Hub Identity",
				"GIT_COMMITTER_EMAIL": "old@open-litchi.local",
			},
		}, nil); err != nil {
			t.Fatalf("vm.setup: %v", err)
		}

		if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
			RunID:      "run-hub-updated",
			EnvID:      "env-hub-owned",
			CLIAdapter: "claude-code",
			Prompt:     "Verify Hub identity update",
			Env: map[string]string{
				"GIT_AUTHOR_NAME":     "Updated Hub Identity",
				"GIT_AUTHOR_EMAIL":    "updated@open-litchi.local",
				"GIT_COMMITTER_NAME":  "Updated Hub Identity",
				"GIT_COMMITTER_EMAIL": "updated@open-litchi.local",
			},
		}, nil); err != nil {
			t.Fatalf("vm.agent.start: %v", err)
		}
		up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

		got := readCapturedEnv(t)
		if got["GIT_AUTHOR_NAME"] != "Updated Hub Identity" || got["GIT_AUTHOR_EMAIL"] != "updated@open-litchi.local" {
			t.Fatalf("expected Hub-owned VM without caller marker to accept RunStartParams git identity, got %+v", got)
		}
	})
}
