package vmagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

type agyTestHarness struct {
	tmp        string
	workspace  string
	homeDir    string
	stateDir   string
	signedIn   string
	loginCount string
	loginPID   string
	promptsLog string
	expireOnce string
	fakeBin    string

	daemon  *Daemon
	up      *upstreamMock
	rpc     *protocol.RPCConn
	cleanup func()
}

func newAgyTestHarness(t *testing.T, initiallySignedIn bool) *agyTestHarness {
	t.Helper()

	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	homeDir := filepath.Join(tmp, "home")
	stateDir := filepath.Join(tmp, "agy-state")
	for _, dir := range []string{workspace, homeDir, stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	t.Setenv("HOME", homeDir)

	signedIn := filepath.Join(stateDir, "signed_in")
	loginCount := filepath.Join(stateDir, "login_count")
	loginPID := filepath.Join(stateDir, "login_pid")
	promptsLog := filepath.Join(stateDir, "prompts.log")
	expireOnce := filepath.Join(stateDir, "expire_once")

	if initiallySignedIn {
		if err := os.WriteFile(signedIn, []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write signed_in: %v", err)
		}
	}

	script := fmt.Sprintf(`#!/bin/sh
set -eu
STATE_DIR=%q
SIGNED_IN=%q
LOGIN_COUNT=%q
LOGIN_PID=%q
PROMPTS_LOG=%q
EXPIRE_ONCE=%q

if [ "${1:-}" = "login" ]; then
  if [ "${2:-}" = "--status" ]; then
    if [ -f "$SIGNED_IN" ]; then
      printf 'Signed in as dev@example.com\n'
      exit 0
    fi
    printf 'Error: not signed in; run '\''agy login'\'' to sign in\n' >&2
    exit 1
  fi

  if [ "${2:-}" = "--no-browser" ]; then
    N=0
    if [ -f "$LOGIN_COUNT" ]; then
      N=$(cat "$LOGIN_COUNT")
    fi
    N=$((N + 1))
    printf '%%s' "$N" > "$LOGIN_COUNT"
    printf '%%s' "$$" > "$LOGIN_PID"

    printf 'Open this URL in a browser to sign in with Google:\n\n'
    printf '  %%s\n\n' "https://accounts.google.com/o/oauth2/auth?client_id=test-client&code_challenge=pkce-${N}&code_challenge_method=S256&redirect_uri=https%%3A%%2F%%2Fantigravity.google%%2Foauth-callback&state=state-${N}"
    printf 'Paste the authorization code (or full callback URL) and press Enter:\n'

    if ! IFS= read -r CODE; then
      printf 'Error: empty authorization code (EOF)\n' >&2
      exit 1
    fi

    case "$CODE" in
      VALID-CODE-123|*code=VALID-CODE-123*)
        printf 'ok\n' > "$SIGNED_IN"
        printf 'Successfully signed in.\n'
        exit 0
        ;;
      *state-mismatch*)
        printf 'Error: oauth callback state mismatch for %%s\n' "$CODE" >&2
        exit 1
        ;;
      *)
        printf 'Error: oauth2: "invalid_grant" malformed code %%s\n' "$CODE" >&2
        exit 1
        ;;
    esac
  fi
fi

# Stream-json interactive agent mode
while IFS= read -r line; do
  printf '%%s\n' "$line" >> "$PROMPTS_LOG"
  if [ -f "$EXPIRE_ONCE" ]; then
    rm -f "$EXPIRE_ONCE" "$SIGNED_IN"
    printf 'Authentication expired. Please log back in.\n' >&2
    exec sleep 30
  fi
  printf '{"event":"init","conversation_id":"conv-agy-login"}\n'
  printf '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","state":"DONE","text_delta":"Handled turn cleanly"}}\n'
  printf '{"event":"result","result":{"status":"SUCCESS","response":"Handled turn cleanly"}}\n'
done
exit 0
`, stateDir, signedIn, loginCount, loginPID, promptsLog, expireOnce)

	fakeBin := filepath.Join(tmp, "fake-agy.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}

	sockPath := shortTestSock(t)
	d := New(Config{
		SockPath:      sockPath,
		InternalAddr:  "127.0.0.1:0",
		InternalToken: "tok-agy-login-test",
		Workspace:     workspace,
		AgyBin:        fakeBin,
	})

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

	up := newUpstreamMock()
	ymx, rpc := dialDaemonYamux(t, sockPath, up)

	h := &agyTestHarness{
		tmp:        tmp,
		workspace:  workspace,
		homeDir:    homeDir,
		stateDir:   stateDir,
		signedIn:   signedIn,
		loginCount: loginCount,
		loginPID:   loginPID,
		promptsLog: promptsLog,
		expireOnce: expireOnce,
		fakeBin:    fakeBin,
		daemon:     d,
		up:         up,
		rpc:        rpc,
	}
	h.cleanup = func() {
		_ = rpc.Close()
		_ = ymx.Close()
		cancel()
		select {
		case err := <-runDone:
			if err != nil {
				t.Errorf("daemon Run returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not shut down cleanly")
		}
	}
	t.Cleanup(h.cleanup)
	return h
}

func waitEventMatching(t *testing.T, up *upstreamMock, desc string, timeout time.Duration, match func(protocol.SessionEventNotification) bool) protocol.SessionEventNotification {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-up.eventCh:
			if match(ev) {
				return ev
			}
		case <-timer.C:
			up.mu.Lock()
			got := append([]protocol.SessionEventNotification(nil), up.events...)
			up.mu.Unlock()
			t.Fatalf("timed out waiting for event (%s); observed: %+v", desc, got)
		}
	}
}

func waitStateMatching(t *testing.T, up *upstreamMock, desc string, timeout time.Duration, match func(protocol.SessionStateNotification) bool) protocol.SessionStateNotification {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case st := <-up.stateCh:
			if match(st) {
				return st
			}
		case <-timer.C:
			up.mu.Lock()
			got := append([]protocol.SessionStateNotification(nil), up.states...)
			up.mu.Unlock()
			t.Fatalf("timed out waiting for state (%s); observed: %+v", desc, got)
		}
	}
}

func waitPIDDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("process PID %d is still alive after %s", pid, timeout)
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q in %s", string(b), path)
	}
	return pid
}

func TestAgyLoginAlreadySignedInSkipsLoginFlow(t *testing.T) {
	h := newAgyTestHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-signed-in",
		CLIAdapter: "antigravity",
		Prompt:     "Summarize repository",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	h.up.waitState(t, protocol.StateReadyForReview, 5*time.Second)

	// Confirm agy login --no-browser was NEVER spawned.
	if _, err := os.Stat(h.loginCount); !os.IsNotExist(err) {
		t.Fatalf("expected agy login --no-browser to be skipped when --status exits 0")
	}

	// Confirm prompt reached AgyAdapter directly.
	promptsBytes, err := os.ReadFile(h.promptsLog)
	if err != nil {
		t.Fatalf("read prompts log: %v", err)
	}
	if !strings.Contains(string(promptsBytes), "Summarize repository") {
		t.Fatalf("expected original prompt in prompts log, got: %s", string(promptsBytes))
	}
}

func TestAgyLoginHappyPathAndFollowUpMessage(t *testing.T) {
	h := newAgyTestHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	startAt := time.Now()
	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-happy-login",
		CLIAdapter: "agy",
		Prompt:     "Build landing page hero",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}
	if elapsed := time.Since(startAt); elapsed > 5*time.Second {
		t.Fatalf("vm.agent.start should return quickly before human input, took %s", elapsed)
	}

	ev := waitEventMatching(t, h.up, "auth_login human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr map[string]any
	if err := json.Unmarshal(ev.Payload, &hr); err != nil {
		t.Fatalf("unmarshal human_request: %v", err)
	}
	reqID, _ := hr["request_id"].(string)
	if !strings.HasPrefix(reqID, "agy-auth-") {
		t.Fatalf("request_id = %q, want prefix agy-auth-", reqID)
	}
	if hr["kind"] != "auth_login" || hr["provider"] != "antigravity" {
		t.Fatalf("unexpected kind/provider: %+v", hr)
	}
	authURL, _ := hr["auth_url"].(string)
	if !strings.HasPrefix(authURL, "https://accounts.google.com/o/oauth2/auth?") || !strings.Contains(authURL, "state=state-1") {
		t.Fatalf("unexpected auth_url: %q", authURL)
	}
	if hr["question"] != agyAuthQuestion || hr["reason"] != agyAuthReason {
		t.Fatalf("unexpected question/reason: %+v", hr)
	}
	if hr["needs_browser_takeover"] != false || hr["attempt"] != float64(1) || hr["previous_error"] != "" {
		t.Fatalf("unexpected attempt/takeover/previous_error fields: %+v", hr)
	}

	st := waitStateMatching(t, h.up, "needs_human with reqID", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateNeedsHuman && s.PendingHumanRequestID == reqID
	})
	if st.Reason == "" {
		t.Fatalf("expected non-empty needs_human reason")
	}

	// Guard: vm.agent.send_message MUST be rejected while login flow is active.
	if err := h.rpc.Call(ctx, "vm.agent.send_message", protocol.SessionMessageParams{
		SessionID: "sess-happy-login",
		Message:   "Too early",
	}, nil); err == nil {
		t.Fatal("expected vm.agent.send_message to fail while agy login is active")
	}

	// Submit full callback URL containing the valid authorization code.
	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-happy-login",
		RequestID: reqID,
		Reply:     "https://antigravity.google/oauth-callback?code=VALID-CODE-123&state=state-1",
	}, nil); err != nil {
		t.Fatalf("vm.agent.human_reply: %v", err)
	}

	waitEventMatching(t, h.up, "auth progress", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		if e.Type != protocol.EventProgress {
			return false
		}
		var m map[string]any
		_ = json.Unmarshal(e.Payload, &m)
		return m["phase"] == "auth" && strings.Contains(fmt.Sprint(m["summary"]), "Sign-in complete")
	})

	waitStateMatching(t, h.up, "ready_for_review after login", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})

	promptsBytes, err := os.ReadFile(h.promptsLog)
	if err != nil {
		t.Fatalf("read prompts log: %v", err)
	}
	if !strings.Contains(string(promptsBytes), "Build landing page hero") {
		t.Fatalf("expected original prompt forwarded to AgyAdapter after login, got: %s", string(promptsBytes))
	}

	// Follow-up vm.agent.send_message must now succeed on the running AgyAdapter.
	if err := h.rpc.Call(ctx, "vm.agent.send_message", protocol.SessionMessageParams{
		SessionID: "sess-happy-login",
		Message:   "Add dark mode toggle",
	}, nil); err != nil {
		t.Fatalf("follow-up vm.agent.send_message: %v", err)
	}
	waitStateMatching(t, h.up, "ready_for_review turn 2", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})
	promptsBytes, _ = os.ReadFile(h.promptsLog)
	if !strings.Contains(string(promptsBytes), "Add dark mode toggle") {
		t.Fatalf("expected follow-up prompt in log, got: %s", string(promptsBytes))
	}
}

func TestAgyLoginInvalidCodeRetriesWithFreshLinkAndSanitizedError(t *testing.T) {
	h := newAgyTestHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-bad-code",
		CLIAdapter: "antigravity",
		Prompt:     "Run diagnostics",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	ev1 := waitEventMatching(t, h.up, "first human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr1 map[string]any
	_ = json.Unmarshal(ev1.Payload, &hr1)
	reqID1 := hr1["request_id"].(string)
	url1 := hr1["auth_url"].(string)

	// Submit a bad secret code.
	const badCode = "BAD-SECRET-CODE-998877"
	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-bad-code",
		RequestID: reqID1,
		Reply:     badCode,
	}, nil); err != nil {
		t.Fatalf("human_reply bad code: %v", err)
	}

	// Must spawn fresh agy login --no-browser with fresh URL, new reqID, attempt: 2, and sanitized English previous_error.
	ev2 := waitEventMatching(t, h.up, "second human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr2 map[string]any
	_ = json.Unmarshal(ev2.Payload, &hr2)
	reqID2 := hr2["request_id"].(string)
	url2 := hr2["auth_url"].(string)
	prevErr, _ := hr2["previous_error"].(string)

	if reqID2 == reqID1 || !strings.HasPrefix(reqID2, "agy-auth-") {
		t.Fatalf("expected fresh agy-auth-* request_id; reqID1=%q reqID2=%q", reqID1, reqID2)
	}
	if url2 == url1 || !strings.Contains(url2, "state=state-2") {
		t.Fatalf("expected fresh PKCE/state OAuth URL; url1=%q url2=%q", url1, url2)
	}
	if hr2["attempt"] != float64(2) {
		t.Fatalf("attempt = %v, want 2", hr2["attempt"])
	}
	if !strings.Contains(prevErr, "Invalid or expired authorization code") {
		t.Fatalf("expected English invalid code message in previous_error, got %q", prevErr)
	}
	if strings.Contains(prevErr, badCode) {
		t.Fatalf("previous_error leaked pasted code %q: %q", badCode, prevErr)
	}

	waitStateMatching(t, h.up, "needs_human reqID2", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateNeedsHuman && s.PendingHumanRequestID == reqID2
	})

	// Now submit the valid code -> succeeds and runs original prompt!
	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-bad-code",
		RequestID: reqID2,
		Reply:     "VALID-CODE-123",
	}, nil); err != nil {
		t.Fatalf("human_reply valid code: %v", err)
	}

	waitStateMatching(t, h.up, "ready_for_review", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})

	promptsBytes, _ := os.ReadFile(h.promptsLog)
	if !strings.Contains(string(promptsBytes), "Run diagnostics") {
		t.Fatalf("expected original prompt after retry login, got: %s", string(promptsBytes))
	}
}

func TestAgyLoginRetryGeneratesNewURLAndReqIDWithoutErrorIncrement(t *testing.T) {
	h := newAgyTestHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-retry",
		CLIAdapter: "antigravity",
		Prompt:     "Verify retry link",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	ev1 := waitEventMatching(t, h.up, "first human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr1 map[string]any
	_ = json.Unmarshal(ev1.Payload, &hr1)
	reqID1 := hr1["request_id"].(string)
	url1 := hr1["auth_url"].(string)
	pid1 := readPIDFile(t, h.loginPID)

	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-retry",
		RequestID: reqID1,
		Reply:     "retry",
	}, nil); err != nil {
		t.Fatalf("human_reply retry: %v", err)
	}

	ev2 := waitEventMatching(t, h.up, "retry human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr2 map[string]any
	_ = json.Unmarshal(ev2.Payload, &hr2)
	reqID2 := hr2["request_id"].(string)
	url2 := hr2["auth_url"].(string)

	if reqID2 == reqID1 || !strings.HasPrefix(reqID2, "agy-auth-") {
		t.Fatalf("expected new reqID after retry; reqID1=%q reqID2=%q", reqID1, reqID2)
	}
	if url2 == url1 || !strings.Contains(url2, "state=state-2") {
		t.Fatalf("expected new auth URL after retry; url1=%q url2=%q", url1, url2)
	}
	if hr2["attempt"] != float64(1) || hr2["previous_error"] != "" {
		t.Fatalf("explicit retry should preserve attempt=1 and clear previous_error; got %+v", hr2)
	}

	waitPIDDead(t, pid1, 3*time.Second)

	waitStateMatching(t, h.up, "needs_human reqID2", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateNeedsHuman && s.PendingHumanRequestID == reqID2
	})

	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-retry",
		RequestID: reqID2,
		Reply:     "VALID-CODE-123",
	}, nil); err != nil {
		t.Fatalf("human_reply valid after retry: %v", err)
	}
	waitStateMatching(t, h.up, "ready_for_review", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})
}

func TestAgyLoginCancelFailsCleanlyAndKillsChild(t *testing.T) {
	h := newAgyTestHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-cancel",
		CLIAdapter: "antigravity",
		Prompt:     "Will be canceled",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	ev1 := waitEventMatching(t, h.up, "human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr map[string]any
	_ = json.Unmarshal(ev1.Payload, &hr)
	reqID := hr["request_id"].(string)
	pid := readPIDFile(t, h.loginPID)

	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-cancel",
		RequestID: reqID,
		Reply:     "cancel",
	}, nil); err != nil {
		t.Fatalf("human_reply cancel: %v", err)
	}

	waitEventMatching(t, h.up, "cancel error event", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventError
	})
	waitStateMatching(t, h.up, "failed after cancel", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateFailed
	})
	waitPIDDead(t, pid, 3*time.Second)
}

func TestAgyLoginStopCancelsSubprocessCleanlyWithoutFailedState(t *testing.T) {
	h := newAgyTestHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-stop-login",
		CLIAdapter: "antigravity",
		Prompt:     "Stop during login",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	waitEventMatching(t, h.up, "human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	pid := readPIDFile(t, h.loginPID)

	if err := h.rpc.Call(ctx, "vm.agent.stop", map[string]any{}, nil); err != nil {
		t.Fatalf("vm.agent.stop: %v", err)
	}

	waitPIDDead(t, pid, 3*time.Second)

	// Give any async goroutines a moment and assert NO StateFailed or EventError was emitted.
	time.Sleep(150 * time.Millisecond)
	h.up.mu.Lock()
	states := append([]protocol.SessionStateNotification(nil), h.up.states...)
	events := append([]protocol.SessionEventNotification(nil), h.up.events...)
	h.up.mu.Unlock()

	for _, st := range states {
		if st.State == protocol.StateFailed {
			t.Fatalf("vm.agent.stop during login must NOT emit StateFailed; got %+v", states)
		}
	}
	for _, ev := range events {
		if ev.Type == protocol.EventError {
			t.Fatalf("vm.agent.stop during login must NOT emit EventError; got %+v", events)
		}
	}
}

func TestAgyLoginIdleTimeoutRecoversOnNextMessage(t *testing.T) {
	origTimeout := agyLoginReplyTimeout
	agyLoginReplyTimeout = 250 * time.Millisecond
	t.Cleanup(func() { agyLoginReplyTimeout = origTimeout })

	h := newAgyTestHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-timeout",
		CLIAdapter: "antigravity",
		Prompt:     "Initial prompt",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}

	waitEventMatching(t, h.up, "first human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	pid1 := readPIDFile(t, h.loginPID)

	// Idle timeout should kill child and transition to ready_for_review (d.adapter == nil).
	waitStateMatching(t, h.up, "ready_for_review after idle timeout", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})
	waitPIDDead(t, pid1, 3*time.Second)

	// Restore longer timeout before triggering recovery via next message.
	agyLoginReplyTimeout = 10 * time.Second

	if err := h.rpc.Call(ctx, "vm.agent.send_message", protocol.SessionMessageParams{
		SessionID: "sess-timeout",
		Message:   "Try again now",
	}, nil); err != nil {
		t.Fatalf("vm.agent.send_message after idle timeout: %v", err)
	}

	ev2 := waitEventMatching(t, h.up, "recovered human_request", 5*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr2 map[string]any
	_ = json.Unmarshal(ev2.Payload, &hr2)
	if !strings.Contains(fmt.Sprint(hr2["auth_url"]), "state=state-2") {
		t.Fatalf("expected fresh login link after timeout recovery, got %+v", hr2)
	}
}

func TestAgyLoginMidSessionExpirationTriggersGuidedReAuth(t *testing.T) {
	h := newAgyTestHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Turn 1 succeeds while signed in.
	if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  "sess-mid-expire",
		CLIAdapter: "antigravity",
		Prompt:     "First turn works",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start: %v", err)
	}
	waitStateMatching(t, h.up, "ready_for_review turn 1", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})

	// Arm mid-session token expiration for turn 2.
	if err := os.WriteFile(h.expireOnce, []byte("1\n"), 0o600); err != nil {
		t.Fatalf("write expire_once: %v", err)
	}
	if err := h.rpc.Call(ctx, "vm.agent.send_message", protocol.SessionMessageParams{
		SessionID: "sess-mid-expire",
		Message:   "Fix checkout bug",
	}, nil); err != nil {
		t.Fatalf("vm.agent.send_message turn 2: %v", err)
	}

	// Daemon must detect Authentication expired, kill stale agy without StateFailed,
	// and trigger guided login via EventHumanRequest + StateNeedsHuman.
	ev := waitEventMatching(t, h.up, "mid-session auth_login human_request", 6*time.Second, func(e protocol.SessionEventNotification) bool {
		return e.Type == protocol.EventHumanRequest
	})
	var hr map[string]any
	_ = json.Unmarshal(ev.Payload, &hr)
	reqID, _ := hr["request_id"].(string)
	if !strings.HasPrefix(reqID, "agy-auth-") || hr["kind"] != "auth_login" {
		t.Fatalf("unexpected mid-session human_request: %+v", hr)
	}
	if prevErr, _ := hr["previous_error"].(string); !strings.Contains(strings.ToLower(prevErr), "expired") {
		t.Fatalf("expected English expired session message in previous_error, got %q", prevErr)
	}

	waitStateMatching(t, h.up, "mid-session needs_human", 5*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateNeedsHuman && s.PendingHumanRequestID == reqID
	})

	// Verify StateFailed was NEVER emitted during mid-session expiration recovery.
	h.up.mu.Lock()
	for _, st := range h.up.states {
		if st.State == protocol.StateFailed {
			h.up.mu.Unlock()
			t.Fatalf("mid-session auth expiration must NOT emit StateFailed; got %+v", h.up.states)
		}
	}
	h.up.mu.Unlock()

	// Complete guided re-login and verify the last user prompt ("Fix checkout bug") runs cleanly!
	if err := h.rpc.Call(ctx, "vm.agent.human_reply", protocol.SessionHumanReplyParams{
		SessionID: "sess-mid-expire",
		RequestID: reqID,
		Reply:     "VALID-CODE-123",
	}, nil); err != nil {
		t.Fatalf("human_reply mid-session: %v", err)
	}

	waitStateMatching(t, h.up, "ready_for_review after re-auth", 6*time.Second, func(s protocol.SessionStateNotification) bool {
		return s.State == protocol.StateReadyForReview
	})

	promptsBytes, _ := os.ReadFile(h.promptsLog)
	if strings.Count(string(promptsBytes), "Fix checkout bug") < 2 {
		t.Fatalf("expected 'Fix checkout bug' to be replayed after guided re-auth; log:\n%s", string(promptsBytes))
	}
}

func TestAgyLoginDirectAuthBypassAndHelpers(t *testing.T) {
	t.Run("stripLinuxDBusEnv only strips on linux", func(t *testing.T) {
		m := map[string]string{"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/bus", "HOME": "/home/litchi"}
		stripLinuxDBusEnv(m, "linux")
		if _, ok := m["DBUS_SESSION_BUS_ADDRESS"]; ok {
			t.Fatalf("expected DBUS_SESSION_BUS_ADDRESS removed on linux")
		}
		m2 := map[string]string{"DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/bus"}
		stripLinuxDBusEnv(m2, "darwin")
		if m2["DBUS_SESSION_BUS_ADDRESS"] == "" {
			t.Fatalf("expected DBUS_SESSION_BUS_ADDRESS preserved on darwin")
		}
	})

	t.Run("sanitizeAgyLoginError never leaks pasted code or callback URL", func(t *testing.T) {
		const secretURL = "https://antigravity.google/oauth-callback?code=4/0ASuperSecret123&state=pkce-xyz"
		msg := sanitizeAgyLoginError("Error: unknown failure for "+secretURL+" token 4/0ASuperSecret123", secretURL, errors.New("exit 1"))
		for _, leaked := range []string{"0ASuperSecret123", "pkce-xyz", "oauth-callback"} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("sanitizeAgyLoginError leaked %q in %q", leaked, msg)
			}
		}
	})

	t.Run("GEMINI_API_KEY direct auth skips agy login --status and --no-browser", func(t *testing.T) {
		h := newAgyTestHarness(t, false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := h.rpc.Call(ctx, "vm.setup", protocol.VMSetupParams{
			SessionID: "sess-direct-gemini",
			Env: map[string]string{
				"GEMINI_API_KEY": "AIza-direct-key-test",
			},
		}, nil); err != nil {
			t.Fatalf("vm.setup: %v", err)
		}
		if err := h.rpc.Call(ctx, "vm.agent.start", protocol.VMAgentStartParams{
			SessionID:  "sess-direct-gemini",
			CLIAdapter: "antigravity",
			Prompt:     "Direct key turn",
		}, nil); err != nil {
			t.Fatalf("vm.agent.start: %v", err)
		}
		waitStateMatching(t, h.up, "ready_for_review direct key", 5*time.Second, func(s protocol.SessionStateNotification) bool {
			return s.State == protocol.StateReadyForReview
		})
		if _, err := os.Stat(h.loginCount); !os.IsNotExist(err) {
			t.Fatalf("expected agy login --no-browser NOT called when GEMINI_API_KEY is set")
		}
	})
}
