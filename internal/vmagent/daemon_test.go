package vmagent

import (
	"bytes"
	"context"
	"encoding/base64"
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

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

type upstreamMock struct {
	mu       sync.Mutex
	states   []protocol.SessionStateNotification
	events   []protocol.SessionEventNotification
	stateCh  chan protocol.SessionStateNotification
	eventCh  chan protocol.SessionEventNotification
	artifact protocol.ArtifactUploadParams
	preview  protocol.PreviewRegisterParams
}

func newUpstreamMock() *upstreamMock {
	return &upstreamMock{
		stateCh: make(chan protocol.SessionStateNotification, 64),
		eventCh: make(chan protocol.SessionEventNotification, 64),
	}
}

func (u *upstreamMock) bind(rpc *protocol.RPCConn) {
	rpc.Handle("server.session.state", func(_ context.Context, raw json.RawMessage) (any, error) {
		var n protocol.SessionStateNotification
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
	rpc.Handle("server.session.event", func(_ context.Context, raw json.RawMessage) (any, error) {
		var n protocol.SessionEventNotification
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
	rpc.Handle("server.session.artifact", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.ArtifactUploadParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.artifact = p
		u.mu.Unlock()
		return protocol.ArtifactUploadResult{
			ArtifactID: "art-1",
			URL:        "/api/v1/artifacts/art-1",
		}, nil
	})
	rpc.Handle("server.session.preview", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.PreviewRegisterParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		u.mu.Lock()
		u.preview = p
		u.mu.Unlock()
		return protocol.PreviewRegisterResult{
			PreviewID: "prev-1",
			Path:      fmt.Sprintf("/preview/%s/%d/", p.SessionID, p.Port),
		}, nil
	})
}

func (u *upstreamMock) waitState(t *testing.T, want protocol.SessionState, timeout time.Duration) protocol.SessionStateNotification {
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
			got := append([]protocol.SessionStateNotification(nil), u.states...)
			u.mu.Unlock()
			t.Fatalf("timed out waiting for state %q; observed: %+v", want, got)
		}
	}
}

func (u *upstreamMock) waitEvent(t *testing.T, want protocol.EventType, timeout time.Duration) protocol.SessionEventNotification {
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
			got := append([]protocol.SessionEventNotification(nil), u.events...)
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
	p := filepath.Join("/tmp", fmt.Sprintf("litchi-t-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(p) })
	return p
}

func TestDaemonFullLifecycleReconnectPTYAndTCPDial(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)

	// Create a local source git repo so vm.setup tests real git clone + branch + diff.
	srcRepo := filepath.Join(tmp, "src-repo")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatalf("mkdir srcRepo: %v", err)
	}
	runCmd := func(dir string, name string, args ...string) {
		t.Helper()
		c := exec.Command(name, args...)
		c.Dir = dir
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Litchi",
			"GIT_AUTHOR_EMAIL=litchi@example.com",
			"GIT_COMMITTER_NAME=Litchi",
			"GIT_COMMITTER_EMAIL=litchi@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
	}
	runCmd(srcRepo, "git", "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(srcRepo, "hello.txt"), []byte("hello v1\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	runCmd(srcRepo, "git", "add", ".")
	runCmd(srcRepo, "git", "commit", "-m", "initial")

	// Synthetic Claude CLI script that uses internal HTTP API + waits on human-request!
	fakeClaude := filepath.Join(tmp, "fake-claude.sh")
	script := `#!/bin/sh
set -eu
IFS= read -r _turn
printf '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Working on repo"}]}}\n'
curl -fsS -X POST "$LITCHI_INTERNAL_URL/internal/progress" \
  -H "Authorization: Bearer $LITCHI_INTERNAL_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"phase":"implementing","summary":"editing hello.txt"}' >/dev/null

echo "hello v2" > hello.txt
echo "new file" > extra.txt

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
	d := New(Config{
		SockPath:      sockPath,
		InternalAddr:  "127.0.0.1:0",
		InternalToken: "tok-test-123",
		Workspace:     workspace,
		ClaudeBin:     fakeClaude,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- d.Run(ctx)
	}()

	select {
	case <-d.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("daemon failed to become ready")
	}

	up := newUpstreamMock()
	sess1, rpc1 := dialDaemonYamux(t, sockPath, up)

	// 1. vm.health
	var health protocol.VMHealthResult
	if err := rpc1.Call(ctx, "vm.health", nil, &health); err != nil {
		t.Fatalf("vm.health: %v", err)
	}
	if !health.OK || health.Workspace != workspace {
		t.Fatalf("unexpected health: %+v", health)
	}

	// 2. vm.setup (git clone + branch + start command + oauth_copy auth)
	bpYAML := `version: 1
name: test-app
start:
  commands:
    - "echo setup-ran > .setup-marker"
`
	if err := rpc1.Call(ctx, "vm.setup", protocol.VMSetupParams{
		SessionID:     "sess-42",
		RepoURL:       srcRepo,
		DefaultBranch: "main",
		BranchName:    "litchi/sess-42",
		BlueprintYAML: bpYAML,
		ClaudeAuth: &protocol.ClaudeAuthBundle{
			Mode:            "oauth_copy",
			CredentialsJSON: `{"accessToken":"test-only"}`,
			ClaudeJSON:      `{"hasCompletedOnboarding":true}`,
		},
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}

	if _, err := os.Stat(filepath.Join(workspace, ".setup-marker")); err != nil {
		t.Fatalf("expected start command marker file: %v", err)
	}
	credInfo, err := os.Stat(filepath.Join(isolatedHome, ".claude", ".credentials.json"))
	if err != nil {
		t.Fatalf("expected runtime oauth credentials file: %v", err)
	}
	if credInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on credentials file, got %o", credInfo.Mode().Perm())
	}

	// 3. Test internal HTTP auth + artifact + preview + takeover-state
	httpClient := &http.Client{Timeout: 5 * time.Second}
	unauthReq, _ := http.NewRequest("GET", d.InternalURL()+"/internal/takeover-state", nil)
	unauthResp, err := httpClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", unauthResp.StatusCode)
	}

	// Artifact upload via internal HTTP -> upstream RPC call
	artBody, _ := json.Marshal(map[string]string{
		"name":      "shot.png",
		"kind":      "screenshot",
		"mime_type": "image/png",
		"data_b64":  base64.StdEncoding.EncodeToString([]byte("fakepng")),
	})
	artReq, _ := http.NewRequest("POST", d.InternalURL()+"/internal/artifact", bytes.NewReader(artBody))
	artReq.Header.Set("Authorization", "Bearer tok-test-123")
	artResp, err := httpClient.Do(artReq)
	if err != nil {
		t.Fatalf("post artifact: %v", err)
	}
	var artRes protocol.ArtifactUploadResult
	_ = json.NewDecoder(artResp.Body).Decode(&artRes)
	artResp.Body.Close()
	if artResp.StatusCode != http.StatusOK || artRes.ArtifactID != "art-1" {
		t.Fatalf("unexpected artifact response: status=%d res=%+v", artResp.StatusCode, artRes)
	}

	// Preview registration via internal HTTP -> upstream RPC call
	prevBody, _ := json.Marshal(map[string]any{"name": "web", "port": 3000})
	prevReq, _ := http.NewRequest("POST", d.InternalURL()+"/internal/preview", bytes.NewReader(prevBody))
	prevReq.Header.Set("Authorization", "Bearer tok-test-123")
	prevResp, err := httpClient.Do(prevReq)
	if err != nil {
		t.Fatalf("post preview: %v", err)
	}
	var prevRes protocol.PreviewRegisterResult
	_ = json.NewDecoder(prevResp.Body).Decode(&prevRes)
	prevResp.Body.Close()
	if prevResp.StatusCode != http.StatusOK || prevRes.PreviewID != "prev-1" {
		t.Fatalf("unexpected preview response: status=%d res=%+v", prevResp.StatusCode, prevRes)
	}

	// Takeover toggle reflected in GET /internal/takeover-state
	if err := rpc1.Call(ctx, "vm.agent.takeover", protocol.SessionTakeoverParams{SessionID: "sess-42", Active: true}, nil); err != nil {
		t.Fatalf("vm.agent.takeover: %v", err)
	}
	tkReq, _ := http.NewRequest("GET", d.InternalURL()+"/internal/takeover-state", nil)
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

	// 4. Start agent -> wait for progress + needs_human
	if err := rpc1.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-42",
		CLIAdapter: "claude-code",
		Prompt:     "Run smoke flow",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	up.waitEvent(t, protocol.EventProgress, 5*time.Second)
	needsHuman := up.waitState(t, protocol.StateNeedsHuman, 5*time.Second)
	if needsHuman.PendingHumanRequestID == "" {
		t.Fatal("expected non-empty PendingHumanRequestID in needs_human notification")
	}

	// 5. RECONNECT SAFETY: close first bridge completely while Claude is blocked on /internal/human-request!
	_ = rpc1.Close()
	_ = sess1.Close()

	// Reconnect a brand new yamux bridge and deliver human_reply over the new bridge!
	sess2, rpc2 := dialDaemonYamux(t, sockPath, up)
	defer sess2.Close()
	defer rpc2.Close()

	if err := rpc2.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-42",
		RequestID: needsHuman.PendingHumanRequestID,
		Reply:     "Yes, ship it!",
	}, nil); err != nil {
		t.Fatalf("vm.agent.human_reply after reconnect: %v", err)
	}

	// Agent should resume and complete with ready_for_review over the new bridge!
	up.waitState(t, protocol.StateReadyForReview, 10*time.Second)

	// Verify strict state ordering: running ("human replied") must arrive strictly before ready_for_review.
	up.mu.Lock()
	runningIdx, readyIdx := -1, -1
	for i, st := range up.states {
		if st.State == protocol.StateRunning && st.Reason == "human replied" {
			runningIdx = i
		}
		if st.State == protocol.StateReadyForReview {
			readyIdx = i
		}
	}
	statesCopy := append([]protocol.SessionStateNotification(nil), up.states...)
	up.mu.Unlock()
	if runningIdx < 0 || readyIdx < 0 || runningIdx >= readyIdx {
		t.Fatalf("expected running('human replied') strictly before ready_for_review; runningIdx=%d readyIdx=%d states=%+v", runningIdx, readyIdx, statesCopy)
	}

	// 6. vm.git.diff
	var diffRes protocol.SessionDiffResult
	if err := rpc2.Call(ctx, "vm.git.diff", protocol.SessionActionParams{SessionID: "sess-42"}, &diffRes); err != nil {
		t.Fatalf("vm.git.diff: %v", err)
	}
	if diffRes.Branch != "litchi/sess-42" {
		t.Errorf("expected branch litchi/sess-42, got %q", diffRes.Branch)
	}
	if !strings.Contains(diffRes.Diff, "hello v2") {
		t.Errorf("expected diff to contain hello v2, got:\n%s", diffRes.Diff)
	}
	if len(diffRes.ChangedFiles) < 2 {
		t.Errorf("expected modified + untracked changed files, got %v", diffRes.ChangedFiles)
	}

	// 7. StreamPTY echo + vm.pty.resize
	ptyStream, err := sess2.OpenStream()
	if err != nil {
		t.Fatalf("open pty stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(ptyStream, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
		Cols:    100,
		Rows:    30,
		Command: []string{"/bin/sh", "-c", "printf 'PTY-OK\n'"},
	}); err != nil {
		t.Fatalf("write pty header: %v", err)
	}
	ptyOut, err := io.ReadAll(ptyStream)
	_ = ptyStream.Close()
	if err != nil {
		t.Fatalf("read pty output: %v", err)
	}
	if !strings.Contains(string(ptyOut), "PTY-OK") {
		t.Fatalf("expected PTY-OK in output, got %q", string(ptyOut))
	}

	// 8. StreamTCPDial loopback allowed + non-loopback rejected
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback echo: %v", err)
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
		t.Fatalf("open tcp dial stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(tcpStream, protocol.StreamHeader{
		Kind:   protocol.StreamTCPDial,
		Target: echoLn.Addr().String(),
	}); err != nil {
		t.Fatalf("write tcp dial header: %v", err)
	}
	if _, err := tcpStream.Write([]byte("ping-rfb")); err != nil {
		t.Fatalf("write tcp stream: %v", err)
	}
	buf := make([]byte, 8)
	if _, err := io.ReadFull(tcpStream, buf); err != nil {
		t.Fatalf("read tcp stream: %v", err)
	}
	_ = tcpStream.Close()
	if string(buf) != "ping-rfb" {
		t.Fatalf("expected ping-rfb, got %q", string(buf))
	}

	// Verify non-loopback target is strictly rejected and closed immediately.
	badStream, err := sess2.OpenStream()
	if err != nil {
		t.Fatalf("open bad tcp stream: %v", err)
	}
	_ = protocol.WriteStreamHeader(badStream, protocol.StreamHeader{
		Kind:   protocol.StreamTCPDial,
		Target: "192.168.1.1:80",
	})
	badOut, _ := io.ReadAll(badStream)
	_ = badStream.Close()
	if len(badOut) != 0 {
		t.Fatalf("expected rejected tcp dial stream to return 0 bytes, got %d", len(badOut))
	}

	// 9. Interactive StreamPTY + vm.pty.resize RPC
	resizePTY, err := sess2.OpenStream()
	if err != nil {
		t.Fatalf("open interactive pty stream: %v", err)
	}
	if err := protocol.WriteStreamHeader(resizePTY, protocol.StreamHeader{
		Kind:    protocol.StreamPTY,
		Cols:    80,
		Rows:    24,
		Command: []string{"/bin/sh"},
	}); err != nil {
		t.Fatalf("write interactive pty header: %v", err)
	}
	// Wait briefly for PTY registration then resize it via RPC.
	time.Sleep(100 * time.Millisecond)
	var resizeRes map[string]any
	if err := rpc2.Call(ctx, "vm.pty.resize", protocol.PTYResizeParams{
		SessionID: "sess-42",
		Cols:      132,
		Rows:      40,
	}, &resizeRes); err != nil {
		t.Fatalf("vm.pty.resize: %v", err)
	}
	if resized, _ := resizeRes["resized"].(float64); resized < 1 {
		t.Fatalf("expected at least 1 PTY resized, got %+v", resizeRes)
	}
	_, _ = resizePTY.Write([]byte("exit\n"))
	_, _ = io.ReadAll(resizePTY)
	_ = resizePTY.Close()

	// 10. RunBridge forwarding stdin/stdout pipes <-> Unix socket (Incus OpenBridge path)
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
		t.Fatalf("open rpc stream over RunBridge: %v", err)
	}
	if err := protocol.WriteStreamHeader(bStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		t.Fatalf("write header over RunBridge: %v", err)
	}
	bRPC := protocol.NewRPCConn(bStream)
	go bRPC.Serve()
	var bHealth protocol.VMHealthResult
	if err := bRPC.Call(ctx, "vm.health", nil, &bHealth); err != nil {
		t.Fatalf("vm.health over RunBridge: %v", err)
	}
	if !bHealth.OK || bHealth.SessionID != "sess-42" {
		t.Fatalf("unexpected bridge health: %+v", bHealth)
	}
	_ = bRPC.Close()
	_ = bridgeSess.Close()
	bridgeCancel()
	_ = inW.Close()
	_ = outR.Close()
	<-bridgeDone

	// Clean shutdown
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("daemon Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down cleanly")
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
	valid := []string{"127.0.0.1:5900", "127.0.0.1:3000", "127.0.0.1:1", "127.0.0.1:65535"}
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
	}
	for _, tgt := range invalid {
		if _, err := validateLoopbackTarget(tgt); err == nil {
			t.Errorf("expected %q to be rejected, but it was accepted", tgt)
		}
	}
}

func TestDaemonLLMProxyRelaySnapshotStepsGitPushAndAdapters(t *testing.T) {
	tmp := t.TempDir()
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)

	// Set up bare remote + source repo with an initial commit on main.
	bareRemote := filepath.Join(tmp, "remote.git")
	seedRepo := filepath.Join(tmp, "seed")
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
	if err := os.MkdirAll(bareRemote, 0o755); err != nil {
		t.Fatalf("mkdir bareRemote: %v", err)
	}
	runGit(bareRemote, "init", "--bare", "-b", "main")
	runGit(tmp, "clone", bareRemote, seedRepo)
	runGit(seedRepo, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedRepo, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit(seedRepo, "add", ".")
	runGit(seedRepo, "commit", "-m", "init")
	runGit(seedRepo, "push", "-u", "origin", "main")

	// Synthetic Codex script that calls $ANTHROPIC_BASE_URL (or $OPENAI_BASE_URL)
	// through the VM-local LLM proxy relay -> StreamLLMProxy yamux tunnel!
	fakeCodex := filepath.Join(tmp, "fake-codex-llm.sh")
	codexScript := `#!/bin/sh
set -eu
RESP=$(curl -fsS -X POST "$OPENAI_BASE_URL/v1/chat/completions" \
  -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-test","messages":[{"role":"user","content":"hi"}]}')
printf 'v2-from-codex\n' > app.txt
printf '{"type":"thread.started","thread_id":"thr_m3"}\n'
printf '{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"LLM proxy replied: %s"}}\n' "$(printf '%s' "$RESP" | tr '"' "'")"
printf '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}\n'
`
	if err := os.WriteFile(fakeCodex, []byte(codexScript), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	workspace := filepath.Join(tmp, "ws")
	sockPath := shortTestSock(t)
	d := New(Config{
		SockPath:      sockPath,
		InternalAddr:  "127.0.0.1:0",
		InternalToken: "tok-m3",
		LLMProxyAddr:  "127.0.0.1:0",
		Workspace:     workspace,
		CodexBin:      fakeCodex,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- d.Run(ctx)
	}()
	select {
	case <-d.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("daemon not ready")
	}

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	// Accept VM-initiated StreamLLMProxy streams on the client side (simulating litchi-node -> litchi-server!).
	var (
		proxyMu    sync.Mutex
		proxyPaths []string
		proxyAuths []string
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
				if err != nil || hdr.Kind != protocol.StreamLLMProxy {
					return
				}
				ln := newTestSingleConnListener(stream)
				srv := &http.Server{
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						proxyMu.Lock()
						proxyPaths = append(proxyPaths, r.URL.Path)
						proxyAuths = append(proxyAuths, r.Header.Get("Authorization"))
						proxyMu.Unlock()
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Connection", "close")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"ok":true,"provider":"openai"}`))
					}),
				}
				_ = srv.Serve(ln)
			}(s)
		}
	}()

	// 1. vm.snapshot.build_steps (runs build.commands without secrets, returns BaseCommitSHA)
	var buildRes protocol.VMSnapshotBuildStepsResult
	if err := rpc.Call(ctx, "vm.snapshot.build_steps", protocol.VMSnapshotBuildStepsParams{
		RepoURL:       bareRemote,
		DefaultBranch: "main",
		BlueprintYAML: "version: 1\nbuild:\n  commands:\n    - \"echo built > .build-ok\"\n",
	}, &buildRes); err != nil {
		t.Fatalf("vm.snapshot.build_steps: %v", err)
	}
	if len(buildRes.BaseCommitSHA) < 7 {
		t.Fatalf("expected BaseCommitSHA from build_steps, got %+v", buildRes)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".build-ok")); err != nil {
		t.Fatalf("expected .build-ok created by build_steps: %v", err)
	}

	// 2. vm.setup with LLMProxy enabled + branch checkout + pre-push guardrail
	if err := rpc.Call(ctx, "vm.setup", protocol.VMSetupParams{
		SessionID:       "sess-m3",
		DefaultBranch:   "main",
		BranchName:      "litchi/sess-m3",
		ProtectBranches: []string{"main", "master"},
		LLMProxy: &protocol.LLMProxyRuntimeConfig{
			Enabled: true,
			Token:   "litchi-llm-ephemeral-42",
		},
	}, nil); err != nil {
		t.Fatalf("vm.setup with llm proxy: %v", err)
	}
	if d.LLMProxyAddr() == "" {
		t.Fatal("expected LLMProxy relay to be bound")
	}

	// 3. Run Codex adapter -> calls $OPENAI_BASE_URL -> flows over StreamLLMProxy yamux!
	if err := rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-m3",
		CLIAdapter: "codex",
		Prompt:     "Run with LLM proxy",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start codex: %v", err)
	}
	up.waitState(t, protocol.StateReadyForReview, 10*time.Second)

	proxyMu.Lock()
	gotPaths := append([]string(nil), proxyPaths...)
	gotAuths := append([]string(nil), proxyAuths...)
	proxyMu.Unlock()
	if len(gotPaths) == 0 || gotPaths[0] != "/llm-proxy/openai/v1/chat/completions" {
		t.Fatalf("expected LLM proxy path /llm-proxy/openai/v1/chat/completions, got %v", gotPaths)
	}
	if len(gotAuths) == 0 || gotAuths[0] != "Bearer litchi-llm-ephemeral-42" {
		t.Fatalf("expected ephemeral proxy bearer token, got %v", gotAuths)
	}

	// 4. vm.git.push: rejects main, succeeds on litchi/sess-m3!
	if err := rpc.Call(ctx, "vm.git.push", protocol.SessionPushParams{
		SessionID:    "sess-m3",
		RemoteBranch: "main",
	}, nil); err == nil {
		t.Fatal("expected vm.git.push to reject protected branch 'main'")
	}

	var pushRes protocol.SessionPushResult
	if err := rpc.Call(ctx, "vm.git.push", protocol.SessionPushParams{
		SessionID:     "sess-m3",
		RemoteBranch:  "litchi/sess-m3",
		CommitMessage: "feat: codex m3 update",
	}, &pushRes); err != nil {
		t.Fatalf("vm.git.push litchi/sess-m3: %v", err)
	}
	if !pushRes.Pushed || pushRes.Branch != "litchi/sess-m3" || len(pushRes.CommitSHA) < 7 {
		t.Fatalf("unexpected vm.git.push result: %+v", pushRes)
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("daemon Run: %v", err)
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
			_, _ = w.Write([]byte("ok"))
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

func TestDaemonReadinessGateAndEnvPrompt(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	sysPromptOut := filepath.Join(tmp, "claude-sysprompt.txt")

	fakeClaude := filepath.Join(tmp, "fake-claude-env.sh")
	claudeScript := `#!/bin/sh
set -eu
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--append-system-prompt" ]; then
    printf '%s' "$arg" > "` + sysPromptOut + `"
    break
  fi
  PREV="$arg"
done
IFS= read -r _turn || true
printf '{"type":"result","subtype":"success","is_error":false,"result":"verified"}\n'
`
	if err := os.WriteFile(fakeClaude, []byte(claudeScript), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	sockPath := shortTestSock(t)
	_, cancel, runDone := startTestDaemon(t, Config{
		SockPath:      sockPath,
		InternalAddr:  "127.0.0.1:0",
		InternalToken: "tok-ready",
		Workspace:     workspace,
		ClaudeBin:     fakeClaude,
	})
	defer stopTestDaemon(t, cancel, runDone)

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()

	// 1. HTTP ready_url (503 -> 200) + HTTP redirect (302) + TCP-only service readiness + EnvPrompt injection.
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
name: readiness-app
services:
  - name: %s
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
  - name: %s
    command: %q
    port: %d
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
  - name: %s
    command: %q
    port: %d
    ready_timeout: "15s"
agent:
  default_cli: claude-code
  instructions: |
    Test locally at http://127.0.0.1:%d/backoffice/sign_in.
    Never visit production URLs.
`,
		httpSvcName, helperServiceCommand(t, "http", httpPort, "TEST_SVC_FAIL_COUNT=1"), httpPort, httpPort,
		redirSvcName, helperServiceCommand(t, "http", redirPort, "TEST_SVC_STATUS=302"), redirPort, redirPort,
		tcpSvcName, helperServiceCommand(t, "tcp", tcpPort, "TEST_SVC_DELAY_MS=250"), tcpPort,
		httpPort,
	)

	if err := rpc.Call(ctx, "vm.setup", protocol.VMSetupParams{
		SessionID:     "sess-ready-1",
		BlueprintYAML: bpYAML,
	}, nil); err != nil {
		t.Fatalf("vm.setup readiness gate failed: %v", err)
	}

	// Verify HTTP service is ALREADY responding 200 the instant vm.setup returns.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", httpPort))
	if err != nil {
		t.Fatalf("expected HTTP service to be ready immediately after vm.setup: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 after vm.setup, got %d", resp.StatusCode)
	}

	// Verify log file captured stdout/stderr instead of io.Discard.
	logPath := fmt.Sprintf("/tmp/litchi-service-%s.log", httpSvcName)
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read service log %s: %v", logPath, err)
	}
	if !strings.Contains(string(logBytes), "helper-http-started") {
		t.Fatalf("expected service log to contain helper-http-started, got %q", string(logBytes))
	}

	// Verify preview registration and READY EventLog entries.
	up.mu.Lock()
	gotPreview := up.preview
	var readyServices []string
	for _, ev := range up.events {
		if ev.Type != protocol.EventLog {
			continue
		}
		var p map[string]any
		if json.Unmarshal(ev.Payload, &p) == nil && p["status"] == "ready" {
			if svcName, ok := p["service"].(string); ok {
				readyServices = append(readyServices, svcName)
			}
		}
	}
	up.mu.Unlock()
	if gotPreview.Port != httpPort || gotPreview.Name != httpSvcName {
		t.Fatalf("expected preview registration for %s:%d, got %+v", httpSvcName, httpPort, gotPreview)
	}
	if len(readyServices) != 3 {
		t.Fatalf("expected 3 READY service log events, got %v", readyServices)
	}

	// Start Claude adapter and confirm EnvironmentPrompt was dynamically injected!
	if err := rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-ready-1",
		CLIAdapter: "claude-code",
		Prompt:     "Login to backoffice",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}
	up.waitState(t, protocol.StateReadyForReview, 5*time.Second)

	promptBytes, err := os.ReadFile(sysPromptOut)
	if err != nil {
		t.Fatalf("read captured claude sysprompt: %v", err)
	}
	promptText := string(promptBytes)
	for _, want := range []string{
		"## Pre-Configured & Running Local Environment",
		"NEVER external/production URLs",
		fmt.Sprintf("- %s: http://127.0.0.1:%d [status: READY] (logs: %s) (healthcheck: http://127.0.0.1:%d/health)", httpSvcName, httpPort, logPath, httpPort),
		fmt.Sprintf("- %s: http://127.0.0.1:%d [status: READY]", tcpSvcName, tcpPort),
		"### Project Environment Notes",
		fmt.Sprintf("Test locally at http://127.0.0.1:%d/backoffice/sign_in.", httpPort),
	} {
		if !strings.Contains(promptText, want) {
			t.Errorf("expected injected environment prompt to contain %q; got:\n%s", want, promptText)
		}
	}

	// 2. Fail-fast on crashed service with last 2 KiB of service log.
	crashPort := freeLocalPort(t)
	crashSvcName := fmt.Sprintf("crash-%d", crashPort)
	t.Cleanup(func() {
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", crashSvcName))
	})
	crashBP := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "30s"
`, crashSvcName, helperServiceCommand(t, "crash", crashPort), crashPort, crashPort)

	startCrash := time.Now()
	err = rpc.Call(ctx, "vm.setup", protocol.VMSetupParams{
		SessionID:     "sess-ready-1",
		BlueprintYAML: crashBP,
	}, nil)
	crashElapsed := time.Since(startCrash)
	if err == nil {
		t.Fatal("expected vm.setup to fail fast for crashed service, got nil")
	}
	if crashElapsed > 5*time.Second {
		t.Fatalf("expected fail-fast in <5s (ready_timeout was 30s), took %s", crashElapsed)
	}
	if !strings.Contains(err.Error(), "FATAL_CRASH_SENTINEL: database password rejected") {
		t.Fatalf("expected crash error to include log tail sentinel, got: %v", err)
	}
	if strings.Contains(err.Error(), "EARLY_HEADER_SHOULD_BE_TRUNCATED") {
		t.Fatalf("expected log tail to be bounded to last 2 KiB, but early header appeared: %v", err)
	}

	// 3. Readiness timeout includes log tail.
	hangPort := freeLocalPort(t)
	hangSvcName := fmt.Sprintf("hang-%d", hangPort)
	t.Cleanup(func() {
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", hangSvcName))
	})
	hangBP := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    ready_timeout: "1s"
`, hangSvcName, helperServiceCommand(t, "hang", hangPort), hangPort)

	err = rpc.Call(ctx, "vm.setup", protocol.VMSetupParams{
		SessionID:     "sess-ready-1",
		BlueprintYAML: hangBP,
	}, nil)
	if err == nil {
		t.Fatal("expected vm.setup to time out on hanging service, got nil")
	}
	if !strings.Contains(err.Error(), "STILL_BOOTING_SENTINEL") {
		t.Fatalf("expected timeout error to include service log tail, got: %v", err)
	}
}

func TestDaemonResumeAutoHeal(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	sysPromptOut := filepath.Join(tmp, "resume-claude-sysprompt.txt")

	fakeClaude := filepath.Join(tmp, "fake-claude-resume.sh")
	claudeScript := `#!/bin/sh
set -eu
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--append-system-prompt" ]; then
    printf '%s' "$arg" > "` + sysPromptOut + `"
    break
  fi
  PREV="$arg"
done
IFS= read -r _turn || true
printf '{"type":"result","subtype":"success","is_error":false,"result":"resumed-ok"}\n'
`
	if err := os.WriteFile(fakeClaude, []byte(claudeScript), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	// Start a completely fresh Daemon (simulating VM reboot after hibernation with zero in-memory state).
	sockPath := shortTestSock(t)
	_, cancel, runDone := startTestDaemon(t, Config{
		SockPath:      sockPath,
		InternalAddr:  "127.0.0.1:0",
		InternalToken: "tok-resume",
		Workspace:     workspace,
		ClaudeBin:     fakeClaude,
	})
	defer stopTestDaemon(t, cancel, runDone)

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()
	port := freeLocalPort(t)
	svcName := fmt.Sprintf("resumed-web-%d", port)
	t.Cleanup(func() {
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", svcName))
	})

	bpYAML := fmt.Sprintf(`version: 1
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
agent:
  default_cli: claude-code
  instructions: "Resumed service is already running locally."
`, svcName, helperServiceCommand(t, "http", port, "TEST_SVC_FAIL_COUNT=1"), port, port)

	if err := rpc.Call(ctx, "vm.resume", protocol.SessionResumeParams{
		SessionID:     "sess-resume-1",
		CLIAdapter:    "claude-code",
		BlueprintYAML: bpYAML,
		RuntimeEnv: map[string]string{
			"RESUME_MARKER_ENV": "pg-ready-ok",
		},
	}, nil); err != nil {
		t.Fatalf("vm.resume failed: %v", err)
	}

	// 1. Verify resume.commands ran with merged RuntimeEnv.
	markerBytes, err := os.ReadFile(filepath.Join(workspace, ".resume-healed"))
	if err != nil {
		t.Fatalf("expected .resume-healed marker file: %v", err)
	}
	if string(markerBytes) != "healed-env=pg-ready-ok" {
		t.Fatalf("unexpected resume marker content: %q", string(markerBytes))
	}

	// 2. Verify service is immediately HTTP 200 right after vm.resume returns.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatalf("expected resumed service to respond HTTP 200: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 after vm.resume, got %d", resp.StatusCode)
	}

	// 3. Follow-up send_message auto-starts adapter and injects the resumed EnvironmentPrompt!
	if err := rpc.Call(ctx, "vm.agent.send_message", protocol.SessionMessageParams{
		SessionID: "sess-resume-1",
		Message:   "Continue working after resume",
	}, nil); err != nil {
		t.Fatalf("vm.agent.send_message after resume: %v", err)
	}
	up.waitState(t, protocol.StateReadyForReview, 5*time.Second)

	promptBytes, err := os.ReadFile(sysPromptOut)
	if err != nil {
		t.Fatalf("read resumed claude sysprompt: %v", err)
	}
	promptText := string(promptBytes)
	for _, want := range []string{
		"## Pre-Configured & Running Local Environment",
		fmt.Sprintf("- %s: http://127.0.0.1:%d [status: READY]", svcName, port),
		"Resumed service is already running locally.",
	} {
		if !strings.Contains(promptText, want) {
			t.Errorf("expected resumed environment prompt to contain %q; got:\n%s", want, promptText)
		}
	}

	// 4. Failing resume command must fail vm.resume cleanly.
	failBP := "version: 1\nresume:\n  commands:\n    - \"echo pg_isready_failed >&2; exit 2\"\n"
	err = rpc.Call(ctx, "vm.resume", protocol.SessionResumeParams{
		SessionID:     "sess-resume-1",
		BlueprintYAML: failBP,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "pg_isready_failed") {
		t.Fatalf("expected vm.resume to fail with resume command output, got: %v", err)
	}
}

func TestDaemonAntigravityAdapterWiringLLMProxyAndSnapshotScrubbing(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	isolatedHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", isolatedHome)
	t.Setenv("GEMINI_API_KEY", "host-secret-must-be-scrubbed-in-snapshot")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", `{"type":"service_account","private_key":"must-scrub"}`)

	// Seed auth dirs that MUST be scrubbed by vm.snapshot.build_steps.
	for _, rel := range []string{
		filepath.Join(".gemini", "oauth.json"),
		filepath.Join(".config", "antigravity", "session.json"),
		filepath.Join(".config", "gcloud", "application_default_credentials.json"),
	} {
		p := filepath.Join(isolatedHome, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Synthetic agy script that calls $GOOGLE_GEMINI_BASE_URL through the VM-local LLM proxy relay
	// and handles two persistent stream-json turns.
	argsOut := filepath.Join(tmp, "agy-daemon-args.txt")
	fakeAgy := filepath.Join(tmp, "fake-agy-daemon.sh")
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
    printf '{"event":"init","conversation_id":"conv-daemon-1","model":"gemini-3.1-pro-preview"}\n'
    printf '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","state":"DONE","text_delta":"Gemini proxy ok: %s"}}\n' "$(printf '%s' "$RESP" | tr '"' "'" | tr '\n' ' ')"
    printf '{"event":"result","result":{"status":"SUCCESS","response":"done"}}\n'
  else
    printf '{"event":"step_update","step_update":{"step_index":1,"step_type":"agent_response","state":"DONE","text_delta":"Turn 2 ok"}}\n'
    printf '{"event":"result","result":{"status":"SUCCESS","response":"turn 2 done"}}\n'
    exit 0
  fi
done
`
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}

	sockPath := shortTestSock(t)
	_, cancel, runDone := startTestDaemon(t, Config{
		SockPath:      sockPath,
		InternalAddr:  "127.0.0.1:0",
		InternalToken: "tok-agy-daemon",
		LLMProxyAddr:  "127.0.0.1:0",
		Workspace:     workspace,
		AgyBin:        fakeAgy,
	})
	defer stopTestDaemon(t, cancel, runDone)

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	// Accept VM-initiated StreamLLMProxy streams on the client side.
	var (
		proxyMu     sync.Mutex
		proxyPaths  []string
		proxyQuery  []string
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
				if err != nil || hdr.Kind != protocol.StreamLLMProxy {
					return
				}
				ln := newTestSingleConnListener(stream)
				srv := &http.Server{
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						proxyMu.Lock()
						proxyPaths = append(proxyPaths, r.URL.Path)
						proxyQuery = append(proxyQuery, r.URL.RawQuery)
						proxyGoogKs = append(proxyGoogKs, r.Header.Get("x-goog-api-key"))
						proxyMu.Unlock()
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Connection", "close")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"ok":true,"provider":"gemini"}`))
					}),
				}
				_ = srv.Serve(ln)
			}(s)
		}
	}()

	ctx := context.Background()

	// 1. Verify vm.snapshot.build_steps strips Gemini/ADC env vars and scrubs .gemini/.config/antigravity/.config/gcloud.
	if err := rpc.Call(ctx, "vm.snapshot.build_steps", protocol.VMSnapshotBuildStepsParams{
		BlueprintYAML: "version: 1\nbuild:\n  commands:\n    - \"printf 'G=%s|ADC=%s' \\\"${GEMINI_API_KEY:-}\\\" \\\"${GOOGLE_APPLICATION_CREDENTIALS_JSON:-}\\\" > .env-check\"\n",
	}, nil); err != nil {
		t.Fatalf("vm.snapshot.build_steps: %v", err)
	}
	envCheck, err := os.ReadFile(filepath.Join(workspace, ".env-check"))
	if err != nil {
		t.Fatalf("read .env-check: %v", err)
	}
	if string(envCheck) != "G=|ADC=" {
		t.Fatalf("snapshot build leaked Gemini/ADC env vars: %q", string(envCheck))
	}
	for _, scrubbed := range []string{
		filepath.Join(isolatedHome, ".gemini"),
		filepath.Join(isolatedHome, ".config", "antigravity"),
		filepath.Join(isolatedHome, ".config", "gcloud"),
	} {
		if _, err := os.Stat(scrubbed); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be scrubbed during snapshot build, stat err=%v", scrubbed, err)
		}
	}

	// Clear host test env vars before launching agy via LLMProxy so ADC doesn't leak from host process env.
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("AGY_ADC_AUTH", "")

	// 2. Setup session with LLMProxy enabled.
	if err := rpc.Call(ctx, "vm.setup", protocol.VMSetupParams{
		SessionID: "sess-agy-daemon",
		LLMProxy: &protocol.LLMProxyRuntimeConfig{
			Enabled: true,
			Token:   "litchi-llm-ephemeral-agy",
		},
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}

	// 3. Start agent with "antigravity" adapter -> exercises GOOGLE_GEMINI_BASE_URL + GEMINI_API_KEY relay!
	if err := rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-agy-daemon",
		CLIAdapter: "antigravity",
		Prompt:     "Run Antigravity turn 1",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start antigravity: %v", err)
	}
	up.waitState(t, protocol.StateReadyForReview, 10*time.Second)

	argsBytes, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read agy args: %v", err)
	}
	if !strings.Contains(string(argsBytes), `"modelProvider":"gemini"`) {
		t.Fatalf("expected Gemini modelProvider in --settings under LLMProxy, got:\n%s", string(argsBytes))
	}

	proxyMu.Lock()
	gotPaths := append([]string(nil), proxyPaths...)
	gotQueries := append([]string(nil), proxyQuery...)
	gotKeys := append([]string(nil), proxyGoogKs...)
	proxyMu.Unlock()

	if len(gotPaths) != 1 || gotPaths[0] != "/llm-proxy/gemini/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent" {
		t.Fatalf("unexpected Gemini relay path: %v", gotPaths)
	}
	if len(gotQueries) != 1 || gotQueries[0] != "alt=sse" {
		t.Fatalf("unexpected Gemini relay query: %v", gotQueries)
	}
	if len(gotKeys) != 1 || gotKeys[0] != "litchi-llm-ephemeral-agy" {
		t.Fatalf("unexpected Gemini relay x-goog-api-key: %v", gotKeys)
	}

	// 4. Send follow-up message over persistent stream-json stdin.
	if err := rpc.Call(ctx, "vm.agent.send_message", protocol.SessionMessageParams{
		SessionID: "sess-agy-daemon",
		Message:   "Run Antigravity turn 2",
	}, nil); err != nil {
		t.Fatalf("vm.agent.send_message: %v", err)
	}
	up.waitState(t, protocol.StateReadyForReview, 10*time.Second)

	// 5. Verify "agy" alias also starts AgyAdapter cleanly.
	if err := rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-agy-daemon",
		CLIAdapter: "agy",
		Prompt:     "Verify agy alias",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start agy alias: %v", err)
	}
	up.waitState(t, protocol.StateReadyForReview, 10*time.Second)
}
