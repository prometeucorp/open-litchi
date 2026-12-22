package adapters

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

func TestCodexAdapterMultiTurnMCPAndSanitization(t *testing.T) {
	t.Setenv("LITCHI_BROWSER_CDP_URL", "")
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", homeDir)

	argsLog := filepath.Join(tmp, "codex-args.log")
	turnCountFile := filepath.Join(tmp, "turn-count")

	script := `#!/bin/sh
set -eu
printf 'CALL: %s\n' "$*" >> "` + argsLog + `"
COUNT=0
if [ -f "` + turnCountFile + `" ]; then
  COUNT=$(cat "` + turnCountFile + `")
fi
COUNT=$((COUNT + 1))
printf '%s' "$COUNT" > "` + turnCountFile + `"

if [ "$COUNT" -eq 1 ]; then
  printf '{"type":"thread.started","thread_id":"thr_abc123"}\n'
  printf '{"type":"turn.started"}\n'
  printf '{"type":"item.completed","item":{"id":"r1","type":"reasoning","text":"Checking repo layout"}}\n'
  printf '{"type":"item.started","item":{"id":"c1","type":"command_execution","command":"go test ./..." }}\n'
  printf '{"type":"item.completed","item":{"id":"c1","type":"command_execution","aggregated_output":"ok all tests","exit_code":0}}\n'
  HUGE_B64=$(awk 'BEGIN{for(i=0;i<300000;i++) printf "A"}')
  printf '{"type":"item.started","item":{"id":"m1","type":"mcp_tool_call","server":"litchi","tool":"browser_screenshot","arguments":{"label":"landing"}}}\n'
  printf '{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"litchi","tool":"browser_screenshot","status":"completed","result":{"data":"data:image/png;base64,%s"}}}\n' "$HUGE_B64"
  printf '{"type":"item.completed","item":{"id":"a1","type":"agent_message","text":"Implemented feature and verified tests."}}\n'
  printf '{"type":"turn.completed","usage":{"input_tokens":120,"output_tokens":45}}\n'
else
  printf '{"type":"turn.started"}\n'
  printf '{"type":"item.completed","item":{"id":"a2","type":"agent_message","text":"Updated PR after review."}}\n'
  printf '{"type":"turn.completed","usage":{"input_tokens":50,"output_tokens":20}}\n'
fi
`
	fakeBin := filepath.Join(tmp, "fake-codex.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	rec := newTestRecorder()
	adapter := NewCodexAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID:     "sess-codex-1",
		Workspace:     tmp,
		Prompt:        "Fix login bug",
		CodexBin:      fakeBin,
		MCPPath:       "/opt/litchi/litchi-mcp/dist/index.js",
		InternalURL:   "http://127.0.0.1:9101",
		InternalToken: "tok-codex",
	}, rec.callbacks()); err != nil {
		t.Fatalf("codex Start: %v", err)
	}
	defer func() { _ = adapter.Stop(context.Background()) }()

	// Wait for Turn 1 completion.
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	// Send Turn 2 (should resume thread thr_abc123).
	if err := adapter.SendMessage(ctx, "Address review feedback"); err != nil {
		t.Fatalf("codex SendMessage: %v", err)
	}
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	// Verify ~/.codex/config.toml MCP config was written cleanly.
	cfgBytes, err := os.ReadFile(filepath.Join(homeDir, ".codex", "config.toml"))
	if err != nil {
		t.Fatalf("read codex config.toml: %v", err)
	}
	cfgText := string(cfgBytes)
	for _, want := range []string{
		"[mcp_servers.litchi]",
		`command = "node"`,
		`"/opt/litchi/litchi-mcp/dist/index.js"`,
		`LITCHI_INTERNAL_URL = "http://127.0.0.1:9101"`,
		`LITCHI_INTERNAL_TOKEN = "tok-codex"`,
		`LITCHI_BROWSER_CDP_URL = "http://127.0.0.1:9222"`,
	} {
		if !strings.Contains(cfgText, want) {
			t.Errorf("expected codex config.toml to contain %q, got:\n%s", want, cfgText)
		}
	}

	// Verify Turn 2 passed `exec resume ... thr_abc123`.
	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	argsLines := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	if len(argsLines) != 2 {
		t.Fatalf("expected 2 codex invocations, got %d:\n%s", len(argsLines), string(argsBytes))
	}
	if !strings.Contains(argsLines[0], "exec --json") {
		t.Errorf("turn 1 should invoke codex exec --json, got: %s", argsLines[0])
	}
	if !strings.Contains(argsLines[1], "exec resume --json") || !strings.Contains(argsLines[1], "thr_abc123") {
		t.Errorf("turn 2 should invoke codex exec resume with thread ID, got: %s", argsLines[1])
	}

	// Verify canonical events, cli_adapter metadata, and oversized base64 truncation.
	events := rec.snapshotEvents()
	var sawThreadInit, sawPlan, sawMsg1, sawMsg2, sawBashCall, sawMCPCall, sawTruncated bool
	for _, ev := range events {
		switch ev.Type {
		case aprotocol.EventLog:
			if ev.Payload["subtype"] == "thread.started" && ev.Payload["cli_adapter"] == "codex" && ev.Payload["thread_id"] == "thr_abc123" {
				sawThreadInit = true
			}
		case aprotocol.EventPlan:
			if ev.Payload["text"] == "Checking repo layout" {
				sawPlan = true
			}
		case aprotocol.EventAssistantMessage:
			if ev.Payload["text"] == "Implemented feature and verified tests." && ev.Payload["cli_adapter"] == "codex" {
				sawMsg1 = true
			}
			if ev.Payload["text"] == "Updated PR after review." && ev.Payload["cli_adapter"] == "codex" {
				sawMsg2 = true
			}
		case aprotocol.EventToolCall:
			if ev.Payload["name"] == "bash" {
				sawBashCall = true
			}
			if ev.Payload["name"] == "litchi.browser_screenshot" {
				sawMCPCall = true
			}
		case aprotocol.EventToolResult:
			if ev.Payload["tool_use_id"] == "m1" {
				if m, ok := ev.Payload["content"].(map[string]any); ok {
					if data, _ := m["data"].(string); strings.Contains(data, "truncated base64 image") && len(data) < 256 {
						sawTruncated = true
					}
				}
			}
		}
	}
	if !sawThreadInit || !sawPlan || !sawMsg1 || !sawMsg2 || !sawBashCall || !sawMCPCall || !sawTruncated {
		t.Fatalf("missing expected codex events: init=%v plan=%v msg1=%v msg2=%v bash=%v mcp=%v trunc=%v (all=%+v)",
			sawThreadInit, sawPlan, sawMsg1, sawMsg2, sawBashCall, sawMCPCall, sawTruncated, events)
	}
}

func TestCodexAdapterEnvOverrideAndErrorHandling(t *testing.T) {
	tmp := t.TempDir()
	script := `#!/bin/sh
printf '{"type":"turn.failed","error":{"message":"quota exhausted"}}\n'
exit 1
`
	fakeBin := filepath.Join(tmp, "fake-codex-err.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Setenv("LITCHI_CODEX_BIN", fakeBin)

	rec := newTestRecorder()
	adapter := NewCodexAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-codex-err",
		Workspace: tmp,
		Prompt:    "Fail turn",
	}, rec.callbacks()); err != nil {
		t.Fatalf("codex Start: %v", err)
	}
	defer func() { _ = adapter.Stop(context.Background()) }()

	rec.waitForState(t, aprotocol.RunStateFailed, 5*time.Second)

	events := rec.snapshotEvents()
	foundErr := false
	for _, ev := range events {
		if ev.Type == aprotocol.EventError && strings.Contains(stringField(ev.Payload, "message"), "quota exhausted") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("expected error event with quota exhausted, got %+v", events)
	}
}

func TestCodexAdapterEnvironmentPromptInjection(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", homeDir)

	argsOut := filepath.Join(tmp, "codex-env-args.txt")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsOut + `"
printf '{"type":"thread.started","thread_id":"thr_env"}\n'
printf '{"type":"turn.completed"}\n'
`
	fakeBin := filepath.Join(tmp, "fake-codex-env.sh")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	rec := newTestRecorder()
	adapter := NewCodexAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	envPrompt := "## Pre-Configured & Running Local Environment\n\n- web: http://127.0.0.1:3000 [status: READY] (logs: /tmp/litchi-service-web.log)\nUse http://127.0.0.1:3000 -> /health && /backoffice"
	if err := adapter.Start(ctx, StartConfig{
		SessionID:         "sess-codex-env",
		Workspace:         tmp,
		Prompt:            "Verify local health",
		CodexBin:          fakeBin,
		EnvironmentPrompt: envPrompt,
	}, rec.callbacks()); err != nil {
		t.Fatalf("codex Start: %v", err)
	}
	defer func() { _ = adapter.Stop(context.Background()) }()

	rec.waitForState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

	argsBytes, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	got := string(argsBytes)
	for _, want := range []string{
		"developer_instructions=",
		"Pre-Configured & Running Local Environment",
		"http://127.0.0.1:3000 [status: READY]",
		"-> /health && /backoffice",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected codex args to contain %q; got:\n%s", want, got)
		}
	}
}
