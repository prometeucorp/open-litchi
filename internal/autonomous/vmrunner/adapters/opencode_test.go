package adapters

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

func TestOpenCodeAdapterMultiTurnConfigAndSanitization(t *testing.T) {
	t.Setenv("LITCHI_BROWSER_CDP_URL", "")
	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "opencode-args.log")
	cfgCopy := filepath.Join(tmp, "opencode-cfg-copy.json")
	turnCountFile := filepath.Join(tmp, "turn-count")

	script := `#!/bin/sh
set -eu
printf 'CALL: %s\n' "$*" >> "` + argsLog + `"
if [ -n "${OPENCODE_CONFIG:-}" ] && [ -f "$OPENCODE_CONFIG" ]; then
  cp "$OPENCODE_CONFIG" "` + cfgCopy + `"
fi

COUNT=0
if [ -f "` + turnCountFile + `" ]; then
  COUNT=$(cat "` + turnCountFile + `")
fi
COUNT=$((COUNT + 1))
printf '%s' "$COUNT" > "` + turnCountFile + `"

if [ "$COUNT" -eq 1 ]; then
  printf '{"type":"reasoning","sessionID":"oc_sess_77","part":{"text":"Analyzing codebase"}}\n'
  HUGE_B64=$(awk 'BEGIN{for(i=0;i<300000;i++) printf "B"}')
  printf '{"type":"tool_use","sessionID":"oc_sess_77","part":{"callID":"call_1","tool":"litchi_screenshot","state":{"status":"completed","input":{"url":"http://localhost:3000"},"output":"data:image/png;base64,%s"}}}\n' "$HUGE_B64"
  printf '{"type":"text","sessionID":"oc_sess_77","part":{"text":"Initial implementation ready."}}\n'
  printf '{"type":"step_finish","sessionID":"oc_sess_77","part":{"reason":"stop","cost":0.02}}\n'
else
  printf '{"type":"text","sessionID":"oc_sess_77","part":{"text":"Follow-up applied cleanly."}}\n'
  printf '{"type":"step_finish","sessionID":"oc_sess_77","part":{"reason":"stop"}}\n'
fi
`
	fakeBin := filepath.Join(tmp, "fake-opencode.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode: %v", err)
	}

	rec := newTestRecorder()
	adapter := NewOpenCodeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID:     "sess-oc-1",
		Workspace:     tmp,
		Prompt:        "Build dashboard",
		OpenCodeBin:   fakeBin,
		MCPPath:       "/opt/litchi/litchi-mcp/dist/index.js",
		InternalURL:   "http://127.0.0.1:9101",
		InternalToken: "tok-oc",
		DataDir:       tmp,
	}, rec.callbacks()); err != nil {
		t.Fatalf("opencode Start: %v", err)
	}

	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	if err := adapter.SendMessage(ctx, "Polish CSS"); err != nil {
		t.Fatalf("opencode SendMessage: %v", err)
	}
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	if err := adapter.Stop(ctx); err != nil {
		t.Fatalf("opencode Stop: %v", err)
	}

	// Verify generated opencode.json config had MCP server + internal env.
	cfgBytes, err := os.ReadFile(cfgCopy)
	if err != nil {
		t.Fatalf("read opencode config copy: %v", err)
	}
	var doc struct {
		Instructions []string `json:"instructions"`
		MCP          map[string]struct {
			Type        string            `json:"type"`
			Command     []string          `json:"command"`
			Environment map[string]string `json:"environment"`
			Enabled     bool              `json:"enabled"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(cfgBytes, &doc); err != nil {
		t.Fatalf("parse opencode config json: %v", err)
	}
	srv, ok := doc.MCP["litchi"]
	if !ok || !srv.Enabled || srv.Type != "local" {
		t.Fatalf("expected enabled local litchi mcp config, got %+v", doc.MCP)
	}
	if len(srv.Command) != 2 || srv.Command[0] != "node" || srv.Command[1] != "/opt/litchi/litchi-mcp/dist/index.js" {
		t.Errorf("unexpected mcp command: %+v", srv.Command)
	}
	if srv.Environment["LITCHI_INTERNAL_URL"] != "http://127.0.0.1:9101" || srv.Environment["LITCHI_INTERNAL_TOKEN"] != "tok-oc" {
		t.Errorf("unexpected mcp env: %+v", srv.Environment)
	}
	if srv.Environment["LITCHI_BROWSER_CDP_URL"] != DefaultBrowserCDPURL {
		t.Errorf("expected LITCHI_BROWSER_CDP_URL=%q in opencode mcp env, got %+v", DefaultBrowserCDPURL, srv.Environment)
	}
	if len(doc.Instructions) != 1 {
		t.Errorf("expected 1 instructions file, got %v", doc.Instructions)
	}

	// Verify temp config + instructions files were removed on Stop().
	if matches, _ := filepath.Glob(filepath.Join(tmp, "litchi-opencode-*")); len(matches) != 0 {
		t.Errorf("expected temp opencode files to be cleaned up, found: %v", matches)
	}

	// Verify Turn 2 passed --session oc_sess_77.
	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 opencode turns, got %d:\n%s", len(lines), string(argsBytes))
	}
	if !strings.Contains(lines[0], "run --format json") {
		t.Errorf("turn 1 missing run --format json: %s", lines[0])
	}
	if !strings.Contains(lines[1], "--session oc_sess_77") {
		t.Errorf("turn 2 missing --session oc_sess_77: %s", lines[1])
	}

	// Verify canonical events, cli_adapter metadata, + base64 truncation.
	events := rec.snapshotEvents()
	var sawInitLog, sawPlan, sawMsg1, sawMsg2, sawToolCall, sawTruncated bool
	for _, ev := range events {
		switch ev.Type {
		case aprotocol.EventLog:
			if ev.Payload["subtype"] == "init" && ev.Payload["cli_adapter"] == "opencode" && ev.Payload["sessionID"] == "oc_sess_77" {
				sawInitLog = true
			}
		case aprotocol.EventPlan:
			if ev.Payload["text"] == "Analyzing codebase" {
				sawPlan = true
			}
		case aprotocol.EventAssistantMessage:
			if ev.Payload["text"] == "Initial implementation ready." && ev.Payload["cli_adapter"] == "opencode" {
				sawMsg1 = true
			}
			if ev.Payload["text"] == "Follow-up applied cleanly." && ev.Payload["cli_adapter"] == "opencode" {
				sawMsg2 = true
			}
		case aprotocol.EventToolCall:
			if ev.Payload["id"] == "call_1" && ev.Payload["name"] == "litchi_screenshot" {
				sawToolCall = true
			}
		case aprotocol.EventToolResult:
			if ev.Payload["tool_use_id"] == "call_1" {
				if s, ok := ev.Payload["content"].(string); ok && strings.Contains(s, "truncated base64 image") && len(s) < 256 {
					sawTruncated = true
				}
			}
		}
	}
	if !sawInitLog || !sawPlan || !sawMsg1 || !sawMsg2 || !sawToolCall || !sawTruncated {
		t.Fatalf("missing expected opencode events: init=%v plan=%v msg1=%v msg2=%v toolCall=%v trunc=%v (all=%+v)",
			sawInitLog, sawPlan, sawMsg1, sawMsg2, sawToolCall, sawTruncated, events)
	}
}

func TestOpenCodeAdapterEnvOverrideAndError(t *testing.T) {
	tmp := t.TempDir()
	script := `#!/bin/sh
printf '{"type":"error","error":{"message":"model unavailable"}}\n'
exit 1
`
	fakeBin := filepath.Join(tmp, "fake-opencode-err.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Setenv("LITCHI_OPENCODE_BIN", fakeBin)

	rec := newTestRecorder()
	adapter := NewOpenCodeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-oc-err",
		Workspace: tmp,
		Prompt:    "Trigger error",
		DataDir:   tmp,
	}, rec.callbacks()); err != nil {
		t.Fatalf("opencode Start: %v", err)
	}
	defer func() { _ = adapter.Stop(context.Background()) }()

	rec.waitForState(t, aprotocol.RunStateFailed, 5*time.Second)

	events := rec.snapshotEvents()
	foundErr := false
	for _, ev := range events {
		if ev.Type == aprotocol.EventError && strings.Contains(stringField(ev.Payload, "message"), "model unavailable") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("expected error event with model unavailable, got %+v", events)
	}
}

func TestOpenCodeAdapterEnvironmentPromptInjection(t *testing.T) {
	tmp := t.TempDir()
	instrCopy := filepath.Join(tmp, "instr-copy.md")
	script := `#!/bin/sh
set -eu
if [ -n "${OPENCODE_CONFIG:-}" ] && [ -f "$OPENCODE_CONFIG" ]; then
  INSTR_PATH=$(sed -n 's/.*"instructions":[[:space:]]*\["\([^"]*\)".*/\1/p' "$OPENCODE_CONFIG" | head -n 1)
  if [ -z "$INSTR_PATH" ]; then
    INSTR_PATH=$(grep -o '/[^"]*litchi-opencode-instr-[^"]*\.md' "$OPENCODE_CONFIG" | head -n 1)
  fi
  if [ -n "$INSTR_PATH" ] && [ -f "$INSTR_PATH" ]; then
    cp "$INSTR_PATH" "` + instrCopy + `"
  fi
fi
printf '{"type":"step_finish","sessionID":"oc_env","part":{"reason":"stop"}}\n'
`
	fakeBin := filepath.Join(tmp, "fake-opencode-env.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode: %v", err)
	}

	rec := newTestRecorder()
	adapter := NewOpenCodeAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	envPrompt := "## Pre-Configured & Running Local Environment\n\n- web: http://127.0.0.1:3000 [status: READY] (logs: /tmp/litchi-service-web.log)"
	if err := adapter.Start(ctx, StartConfig{
		SessionID:         "sess-oc-env",
		Workspace:         tmp,
		Prompt:            "Inspect app",
		OpenCodeBin:       fakeBin,
		EnvironmentPrompt: envPrompt,
		DataDir:           tmp,
	}, rec.callbacks()); err != nil {
		t.Fatalf("opencode Start: %v", err)
	}

	rec.waitForState(t, aprotocol.RunStateReadyForReview, 5*time.Second)
	if err := adapter.Stop(ctx); err != nil {
		t.Fatalf("opencode Stop: %v", err)
	}

	gotBytes, err := os.ReadFile(instrCopy)
	if err != nil {
		t.Fatalf("read copied opencode instructions: %v", err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, DefaultLitchiSystemPrompt) {
		t.Errorf("expected default system prompt in opencode instructions file; got:\n%s", got)
	}
	if !strings.Contains(got, envPrompt) {
		t.Errorf("expected EnvironmentPrompt in opencode instructions file; got:\n%s", got)
	}
}
