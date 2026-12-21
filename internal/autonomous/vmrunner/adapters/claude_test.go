package adapters

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

type recordedEvent struct {
	Type    aprotocol.EventType
	Payload map[string]any
}

type recordedState struct {
	State  aprotocol.RunState
	Reason string
}

type testRecorder struct {
	mu      sync.Mutex
	events  []recordedEvent
	states  []recordedState
	stateCh chan recordedState
}

func newTestRecorder() *testRecorder {
	return &testRecorder{
		stateCh: make(chan recordedState, 32),
	}
}

func (r *testRecorder) callbacks() Callbacks {
	return Callbacks{
		OnEvent: func(eventType aprotocol.EventType, payload any) {
			b, _ := json.Marshal(payload)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			r.mu.Lock()
			r.events = append(r.events, recordedEvent{Type: eventType, Payload: m})
			r.mu.Unlock()
		},
		OnState: func(state aprotocol.RunState, reason string) {
			st := recordedState{State: state, Reason: reason}
			r.mu.Lock()
			r.states = append(r.states, st)
			r.mu.Unlock()
			select {
			case r.stateCh <- st:
			default:
			}
		},
	}
}

func (r *testRecorder) waitForState(t *testing.T, want aprotocol.RunState, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case st := <-r.stateCh:
			if st.State == want {
				return
			}
		case <-timer.C:
			r.mu.Lock()
			got := append([]recordedState(nil), r.states...)
			r.mu.Unlock()
			t.Fatalf("timed out waiting for state %q; observed states: %+v", want, got)
		}
	}
}

func (r *testRecorder) snapshotEvents() []recordedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedEvent, len(r.events))
	copy(out, r.events)
	return out
}

func writeSyntheticScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-claude.sh")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake claude script: %v", err)
	}
	return p
}

func TestClaudeAdapterStreamJSONLifecycleAndSanitization(t *testing.T) {
	t.Setenv("LITCHI_BROWSER_CDP_URL", "")
	tmp := t.TempDir()
	argsOut := filepath.Join(tmp, "args.txt")
	mcpOut := filepath.Join(tmp, "mcp-copy.json")
	stdinOut := filepath.Join(tmp, "stdin.ndjson")
	envOut := filepath.Join(tmp, "env.txt")

	// Synthetic Claude CLI script that:
	// 1. Records CLI args, MCP config JSON, and env vars.
	// 2. Reads user turns from stdin NDJSON.
	// 3. Turn 1 emits system init, thinking, assistant text, tool_use, oversized (>256KiB) base64 tool_result, and success result.
	// 4. Turn 2 emits assistant reply and success result, then exits cleanly.
	script := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsOut + `"
printf 'URL=%s\nTOKEN=%s\nKEY=%s\nSID=%s\n' "${LITCHI_INTERNAL_URL:-}" "${LITCHI_INTERNAL_TOKEN:-}" "${ANTHROPIC_API_KEY:-}" "${LITCHI_SESSION_ID:-}" > "` + envOut + `"

MCP_CFG=""
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--mcp-config" ]; then
    MCP_CFG="$arg"
    break
  fi
  PREV="$arg"
done
if [ -n "$MCP_CFG" ] && [ -f "$MCP_CFG" ]; then
  cp "$MCP_CFG" "` + mcpOut + `"
fi

TURN=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + stdinOut + `"
  TURN=$((TURN + 1))
  if [ "$TURN" -eq 1 ]; then
    printf '{"type":"system","subtype":"init","model":"claude-sonnet-test","session_id":"cli-1"}\n'
    printf '{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Inspecting workspace"},{"type":"text","text":"Starting task now."},{"type":"tool_use","id":"tu_1","name":"browser_screenshot","input":{"label":"home"}}]}}\n'
    # Build >300 KiB base64 payload using POSIX awk/tr (fast on macOS and Linux)
    HUGE_B64=$(awk 'BEGIN{for(i=0;i<310000;i++) printf "A"}')
    printf '{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","is_error":false,"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}},{"type":"text","text":"data:image/png;base64,%s"}]}]}}\n' "$HUGE_B64" "$HUGE_B64"
    printf '{"type":"result","subtype":"success","is_error":false,"result":"Starting task now."}\n'
  else
    printf '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Follow-up complete."}]}}\n'
    printf '{"type":"result","subtype":"success","is_error":false,"result":"Follow-up complete."}\n'
    exit 0
  fi
done
`
	fakeBin := writeSyntheticScript(t, script)

	rec := newTestRecorder()
	adapter := NewClaudeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	err := adapter.Start(ctx, StartConfig{
		SessionID:     "sess-123",
		Workspace:     tmp,
		Prompt:        "Build the feature",
		ClaudeBin:     fakeBin,
		MCPPath:       "/opt/litchi/litchi-mcp/dist/index.js",
		InternalURL:   "http://127.0.0.1:9101",
		InternalToken: "secret-internal-tok",
		Auth: &aprotocol.ClaudeAuthBundle{
			Mode:   "api_key",
			APIKey: "sk-ant-test-key",
		},
		DataDir: tmp,
	}, rec.callbacks())
	if err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	// Wait for first turn completion -> ready_for_review.
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	// Send follow-up user turn via stdin NDJSON.
	if err := adapter.SendMessage(ctx, "Please also verify footer"); err != nil {
		t.Fatalf("adapter.SendMessage: %v", err)
	}
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	select {
	case <-adapter.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not exit after second turn")
	}

	// Verify CLI arguments passed to claude.
	argsBytes, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	argsText := string(argsBytes)
	for _, wantFlag := range []string{
		"-p",
		"--verbose",
		"--input-format",
		"stream-json",
		"--output-format",
		"--mcp-config",
		"--dangerously-skip-permissions",
		"--append-system-prompt",
	} {
		if !strings.Contains(argsText, wantFlag) {
			t.Errorf("expected CLI args to contain %q; got:\n%s", wantFlag, argsText)
		}
	}

	// Verify generated MCP config JSON was valid and contained internal URL + token.
	mcpBytes, err := os.ReadFile(mcpOut)
	if err != nil {
		t.Fatalf("read mcp config copy: %v", err)
	}
	var mcpDoc struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpBytes, &mcpDoc); err != nil {
		t.Fatalf("parse mcp config: %v", err)
	}
	litchiSrv, ok := mcpDoc.MCPServers["litchi"]
	if !ok {
		t.Fatalf("expected litchi server in mcpServers, got %+v", mcpDoc.MCPServers)
	}
	if litchiSrv.Command != "node" || len(litchiSrv.Args) != 1 || litchiSrv.Args[0] != "/opt/litchi/litchi-mcp/dist/index.js" {
		t.Errorf("unexpected litchi mcp server command/args: %+v", litchiSrv)
	}
	if litchiSrv.Env["LITCHI_INTERNAL_URL"] != "http://127.0.0.1:9101" || litchiSrv.Env["LITCHI_INTERNAL_TOKEN"] != "secret-internal-tok" {
		t.Errorf("unexpected litchi mcp env: %+v", litchiSrv.Env)
	}
	if litchiSrv.Env["LITCHI_BROWSER_CDP_URL"] != DefaultBrowserCDPURL {
		t.Errorf("expected LITCHI_BROWSER_CDP_URL=%q in litchi mcp env, got %+v", DefaultBrowserCDPURL, litchiSrv.Env)
	}

	// Verify runtime env propagation to claude subprocess.
	envBytes, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	envText := string(envBytes)
	for _, want := range []string{
		"URL=http://127.0.0.1:9101",
		"TOKEN=secret-internal-tok",
		"KEY=sk-ant-test-key",
		"SID=sess-123",
	} {
		if !strings.Contains(envText, want) {
			t.Errorf("expected env output to contain %q, got:\n%s", want, envText)
		}
	}

	// Verify stdin NDJSON format for both turns.
	stdinBytes, err := os.ReadFile(stdinOut)
	if err != nil {
		t.Fatalf("read stdin file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(stdinBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 stdin turns, got %d: %q", len(lines), string(stdinBytes))
	}
	for i, wantMsg := range []string{"Build the feature", "Please also verify footer"} {
		var turn claudeUserTurn
		if err := json.Unmarshal([]byte(lines[i]), &turn); err != nil {
			t.Fatalf("parse stdin turn %d: %v", i, err)
		}
		if turn.Type != "user" || turn.Message.Role != "user" || turn.Message.Content != wantMsg {
			t.Errorf("turn %d mismatch: got %+v, want content %q", i, turn, wantMsg)
		}
	}

	// Verify parsed events, cli_adapter/model metadata, and base64 truncation (>256 KiB).
	events := rec.snapshotEvents()
	var sawInitLog, sawPlan, sawAssistant1, sawAssistant2, sawToolCall, sawToolResult bool
	for _, ev := range events {
		switch ev.Type {
		case aprotocol.EventLog:
			if ev.Payload["subtype"] == "init" && ev.Payload["cli_adapter"] == "claude-code" && ev.Payload["model"] == "claude-sonnet-test" {
				sawInitLog = true
			}
		case aprotocol.EventPlan:
			if ev.Payload["text"] == "Inspecting workspace" {
				sawPlan = true
			}
		case aprotocol.EventAssistantMessage:
			if ev.Payload["text"] == "Starting task now." && ev.Payload["cli_adapter"] == "claude-code" && ev.Payload["model"] == "claude-sonnet-test" {
				sawAssistant1 = true
			}
			if ev.Payload["text"] == "Follow-up complete." && ev.Payload["cli_adapter"] == "claude-code" {
				sawAssistant2 = true
			}
		case aprotocol.EventToolCall:
			if ev.Payload["id"] == "tu_1" && ev.Payload["name"] == "browser_screenshot" {
				sawToolCall = true
			}
		case aprotocol.EventToolResult:
			sawToolResult = true
			raw, _ := json.Marshal(ev.Payload)
			if len(raw) > 16*1024 {
				t.Errorf("oversized base64 payload was NOT truncated: marshaled len=%d", len(raw))
			}
			if !strings.Contains(string(raw), "truncated base64 image") {
				t.Errorf("expected truncation marker in tool_result payload, got %s", string(raw))
			}
		}
	}

	if !sawInitLog || !sawPlan || !sawAssistant1 || !sawAssistant2 || !sawToolCall || !sawToolResult {
		t.Fatalf("missing expected events: init=%v plan=%v assistant1=%v assistant2=%v toolCall=%v toolResult=%v (all=%+v)",
			sawInitLog, sawPlan, sawAssistant1, sawAssistant2, sawToolCall, sawToolResult, events)
	}

	// Verify temporary MCP config file was cleaned up on exit.
	matches, _ := filepath.Glob(filepath.Join(tmp, "litchi-mcp-*.json"))
	if len(matches) != 0 {
		t.Errorf("expected temp mcp config files to be removed, found: %v", matches)
	}
}

func TestClaudeAdapterErrorResultAndNonZeroExit(t *testing.T) {
	script := `#!/bin/sh
IFS= read -r _line || true
printf '{"type":"error","error":{"message":"rate limit hit"}}\n'
printf '{"type":"result","subtype":"error_max_turns","is_error":true,"result":"budget exceeded"}\n'
exit 1
`
	fakeBin := writeSyntheticScript(t, script)
	t.Setenv("LITCHI_CLAUDE_BIN", fakeBin)

	rec := newTestRecorder()
	adapter := NewClaudeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Leave ClaudeBin empty to verify LITCHI_CLAUDE_BIN env override.
	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-err",
		Workspace: t.TempDir(),
		Prompt:    "Trigger error",
		DataDir:   t.TempDir(),
	}, rec.callbacks()); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	rec.waitForState(t, aprotocol.RunStateFailed, 5*time.Second)

	select {
	case <-adapter.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not exit")
	}

	events := rec.snapshotEvents()
	errCount := 0
	for _, ev := range events {
		if ev.Type == aprotocol.EventError {
			errCount++
		}
	}
	if errCount < 2 {
		t.Fatalf("expected at least 2 error events (error + result error), got %d (%+v)", errCount, events)
	}
}

func TestClaudeAdapterCleanStopDoesNotEmitFailed(t *testing.T) {
	script := `#!/bin/sh
IFS= read -r _line || true
printf '{"type":"assistant","message":{"role":"assistant","content":"working..."}}\n'
sleep 30
`
	fakeBin := writeSyntheticScript(t, script)

	rec := newTestRecorder()
	adapter := NewClaudeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-stop",
		Workspace: t.TempDir(),
		Prompt:    "Long running",
		ClaudeBin: fakeBin,
		DataDir:   t.TempDir(),
	}, rec.callbacks()); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	// Wait briefly until first event arrives.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(rec.snapshotEvents()) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := adapter.Stop(ctx); err != nil {
		t.Fatalf("adapter.Stop: %v", err)
	}

	select {
	case <-adapter.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("adapter did not terminate after Stop")
	}

	rec.mu.Lock()
	states := append([]recordedState(nil), rec.states...)
	rec.mu.Unlock()
	for _, st := range states {
		if st.State == aprotocol.RunStateFailed {
			t.Fatalf("clean Stop should not emit StateFailed; got states=%+v", states)
		}
	}
}

func TestSanitizeBase64Boundaries(t *testing.T) {
	smallB64 := strings.Repeat("A", 1024)
	if got := SanitizeString(smallB64); got != smallB64 {
		t.Fatalf("small base64 (<256 KiB) should not be modified, got %q", got)
	}

	largeB64 := strings.Repeat("QUJD", (MaxBase64Bytes/4)+100)
	gotRaw := SanitizeString(largeB64)
	if !strings.Contains(gotRaw, "truncated base64") || len(gotRaw) > 256 {
		t.Fatalf("expected raw oversized base64 to be truncated, got len=%d %q", len(gotRaw), gotRaw)
	}

	dataURI := "data:image/png;base64," + largeB64
	gotURI := SanitizeString(dataURI)
	if !strings.HasPrefix(gotURI, "data:image/png;base64,[truncated base64 image:") {
		t.Fatalf("expected data URI truncation, got %q", gotURI)
	}
}

func TestClaudeAdapterEnvironmentPromptInjection(t *testing.T) {
	tmp := t.TempDir()
	sysPromptOut := filepath.Join(tmp, "sysprompt.txt")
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
IFS= read -r _turn || true
printf '{"type":"result","subtype":"success","is_error":false,"result":"ok"}\n'
`
	fakeBin := writeSyntheticScript(t, script)
	rec := newTestRecorder()
	adapter := NewClaudeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	envPrompt := "## Pre-Configured & Running Local Environment\n\n- web: http://127.0.0.1:3000 [status: READY] (logs: /tmp/litchi-service-web.log)"
	if err := adapter.Start(ctx, StartConfig{
		SessionID:         "sess-env-claude",
		Workspace:         tmp,
		Prompt:            "Check login",
		ClaudeBin:         fakeBin,
		EnvironmentPrompt: envPrompt,
		DataDir:           tmp,
	}, rec.callbacks()); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	rec.waitForState(t, aprotocol.RunStateReadyForReview, 5*time.Second)
	select {
	case <-adapter.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not exit")
	}

	gotBytes, err := os.ReadFile(sysPromptOut)
	if err != nil {
		t.Fatalf("read sysprompt file: %v", err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, DefaultLitchiSystemPrompt) {
		t.Errorf("expected default system prompt to remain present; got:\n%s", got)
	}
	if !strings.Contains(got, envPrompt) {
		t.Errorf("expected EnvironmentPrompt to be appended to --append-system-prompt; got:\n%s", got)
	}
}
