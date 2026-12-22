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

func writeSyntheticAgyScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-agy.sh")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake agy script: %v", err)
	}
	return p
}

func TestAgyAdapterStreamJSONLifecycleMCPAgentsAndGeminiSettings(t *testing.T) {
	t.Setenv("LITCHI_BROWSER_CDP_URL", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(homeDir, ".gemini", "config"), 0o700); err != nil {
		t.Fatalf("mkdir .gemini/config: %v", err)
	}
	t.Setenv("HOME", homeDir)

	// Pre-seed existing MCP server and AGENTS.md to verify merge & marker replacement.
	existingMCP := `{
  "mcpServers": {
    "existing-custom": {
      "command": "python3",
      "args": ["/opt/custom/server.py"]
    }
  }
}`
	mcpPath := filepath.Join(homeDir, ".gemini", "config", "mcp_config.json")
	if err := os.WriteFile(mcpPath, []byte(existingMCP), 0o644); err != nil {
		t.Fatalf("write existing mcp_config.json: %v", err)
	}

	existingAgents := "# Custom Repo Rules\nAlways write unit tests.\n\n<!-- BEGIN OPEN-LITCHI -->\nSTALE OLD BLOCK\n<!-- END OPEN-LITCHI -->\n\nKeep footer intact.\n"
	agentsPath := filepath.Join(homeDir, ".gemini", "AGENTS.md")
	if err := os.WriteFile(agentsPath, []byte(existingAgents), 0o644); err != nil {
		t.Fatalf("write existing AGENTS.md: %v", err)
	}

	argsOut := filepath.Join(tmp, "args.txt")
	stdinOut := filepath.Join(tmp, "stdin.ndjson")
	envOut := filepath.Join(tmp, "env.txt")

	script := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsOut + `"
printf 'AUTO_UPDATE=%s\nURL=%s\nTOKEN=%s\nSID=%s\nGEMINI=%s\n' \
  "${AGY_CLI_DISABLE_AUTO_UPDATE:-}" \
  "${LITCHI_INTERNAL_URL:-}" \
  "${LITCHI_INTERNAL_TOKEN:-}" \
  "${LITCHI_SESSION_ID:-}" \
  "${GEMINI_API_KEY:-}" > "` + envOut + `"

TURN=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + stdinOut + `"
  TURN=$((TURN + 1))
  if [ "$TURN" -eq 1 ]; then
    printf '{"event":"init","conversation_id":"conv-agy-1","permission_mode":"dangerously-skip-permissions","model":"gemini-3.1-pro-preview"}\n'
    printf '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","state":"ACTIVE","text_delta":"Checking "}}\n'
    printf '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","state":"ACTIVE","text_delta":"the workspace"}}\n'
    printf '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","state":"DONE","text_delta":" now."}}\n'
    # Tool call with repeated ACTIVE chunks + oversized base64 output on DONE.
    printf '{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","state":"ACTIVE","tool_name":"mcp_litchi_browser_screenshot","tool_info":{"name":"mcp_litchi_browser_screenshot","parameters":{"label":"landing"}}}}\n'
    printf '{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","state":"ACTIVE","tool_name":"mcp_litchi_browser_screenshot","tool_info":{"name":"mcp_litchi_browser_screenshot","parameters":{"label":"landing"}}}}\n'
    HUGE_B64=$(awk 'BEGIN{for(i=0;i<300000;i++) printf "A"}')
    printf '{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","state":"DONE","tool_name":"mcp_litchi_browser_screenshot","tool_info":{"output":{"image":"data:image/png;base64,%s"}}}}\n' "$HUGE_B64"
    # Tool failing straight to ERROR without a prior ACTIVE event, using tool_info.name fallback.
    printf '{"event":"step_update","step_update":{"step_index":2,"step_type":"tool","state":"ERROR","tool_info":{"name":"run_command","parameters":{"cmd":"false"},"error":{"type":"exit_error","message":"command exited 1"}}}}\n'
    printf '{"event":"result","result":{"status":"SUCCESS","response":"Checking the workspace now.","usage":{"input_tokens":500,"output_tokens":120}}}\n'
  else
    # Turn 2 tests fallback to result.response when no agent_response step_update was sent.
    printf '{"event":"result","result":{"status":"SUCCESS","response":"Follow-up reply from result fallback.","usage":{"input_tokens":80,"output_tokens":20}}}\n'
    exit 0
  fi
done
`
	fakeBin := writeSyntheticAgyScript(t, script)

	rec := newTestRecorder()
	adapter := NewAgyAdapter()
	if adapter.Name() != "antigravity" {
		t.Fatalf("adapter.Name() = %q, want antigravity", adapter.Name())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	envPrompt := "## Pre-Configured & Running Local Environment\n\n- web: http://127.0.0.1:3000 [status: READY]"
	err := adapter.Start(ctx, StartConfig{
		SessionID:         "sess-agy-1",
		Workspace:         tmp,
		Prompt:            "Inspect landing page",
		AgyBin:            fakeBin,
		MCPPath:           "/opt/litchi/litchi-mcp/dist/index.js",
		InternalURL:       "http://127.0.0.1:9101",
		InternalToken:     "tok-agy-secret",
		EnvironmentPrompt: envPrompt,
		Env: map[string]string{
			"GEMINI_API_KEY":    "litchi-llm-ephemeral-gemini",
			"LITCHI_AGY_MODEL":  "gemini-3.1-pro-preview",
			"LITCHI_AGY_EFFORT": "high",
		},
		DataDir: tmp,
	}, rec.callbacks())
	if err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	// Wait for Turn 1 completion.
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	// Send Turn 2 via stdin NDJSON.
	if err := adapter.SendMessage(ctx, "Now check footer"); err != nil {
		t.Fatalf("adapter.SendMessage: %v", err)
	}
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 10*time.Second)

	select {
	case <-adapter.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not exit after turn 2")
	}

	// 1. Verify CLI args: stream-json, no -p/--print, Gemini --settings, --model, --effort.
	argsBytes, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	argLines := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	argsJoined := strings.Join(argLines, " ")
	for _, forbidden := range []string{"-p", "--print"} {
		for _, a := range argLines {
			if a == forbidden {
				t.Fatalf("agy CLI args MUST NOT include %q; got: %v", forbidden, argLines)
			}
		}
	}
	for _, want := range []string{
		"--input-format stream-json",
		"--output-format stream-json",
		"--dangerously-skip-permissions",
		`--settings {"modelProvider":"gemini","artifactReviewPolicy":"always-proceed"}`,
		"--model gemini-3.1-pro-preview",
		"--effort high",
	} {
		if !strings.Contains(argsJoined, want) {
			t.Errorf("expected CLI args to contain %q; got: %s", want, argsJoined)
		}
	}

	// 2. Verify subprocess env contains AGY_CLI_DISABLE_AUTO_UPDATE=true and runtime vars.
	envBytes, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read env: %v", err)
	}
	envText := string(envBytes)
	for _, want := range []string{
		"AUTO_UPDATE=true",
		"URL=http://127.0.0.1:9101",
		"TOKEN=tok-agy-secret",
		"SID=sess-agy-1",
		"GEMINI=litchi-llm-ephemeral-gemini",
	} {
		if !strings.Contains(envText, want) {
			t.Errorf("expected env output to contain %q; got:\n%s", want, envText)
		}
	}

	// 3. Verify stdin NDJSON uses {"event":"user","message":{"content":"..."}} (NOT "type").
	stdinBytes, err := os.ReadFile(stdinOut)
	if err != nil {
		t.Fatalf("read stdin: %v", err)
	}
	stdinLines := strings.Split(strings.TrimSpace(string(stdinBytes)), "\n")
	if len(stdinLines) != 2 {
		t.Fatalf("expected 2 stdin NDJSON lines, got %d: %q", len(stdinLines), string(stdinBytes))
	}
	for i, wantMsg := range []string{"Inspect landing page", "Now check footer"} {
		var raw map[string]any
		if err := json.Unmarshal([]byte(stdinLines[i]), &raw); err != nil {
			t.Fatalf("unmarshal stdin turn %d: %v", i, err)
		}
		if raw["event"] != "user" {
			t.Fatalf("stdin turn %d event = %v, want user", i, raw["event"])
		}
		if _, hasType := raw["type"]; hasType {
			t.Fatalf("stdin turn %d must NOT contain \"type\" key: %s", i, stdinLines[i])
		}
		msgMap, _ := raw["message"].(map[string]any)
		if msgMap["content"] != wantMsg {
			t.Fatalf("stdin turn %d content = %v, want %q", i, msgMap["content"], wantMsg)
		}
	}

	// 4. Verify $HOME/.gemini/config/mcp_config.json (0600, merged existing server, timeoutSeconds:-1, 12 eager tools).
	mcpInfo, err := os.Stat(mcpPath)
	if err != nil {
		t.Fatalf("stat mcp_config.json: %v", err)
	}
	if mcpInfo.Mode().Perm() != 0o600 {
		t.Fatalf("mcp_config.json perm = %o, want 0600", mcpInfo.Mode().Perm())
	}
	mcpBytes, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatalf("read mcp_config.json: %v", err)
	}
	var mcpDoc struct {
		MCPServers map[string]struct {
			Command        string                     `json:"command"`
			Args           []string                   `json:"args"`
			Env            map[string]string          `json:"env"`
			TimeoutSeconds int                        `json:"timeoutSeconds"`
			Tools          map[string]map[string]bool `json:"tools"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpBytes, &mcpDoc); err != nil {
		t.Fatalf("parse mcp_config.json: %v", err)
	}
	if _, preserved := mcpDoc.MCPServers["existing-custom"]; !preserved {
		t.Fatalf("expected existing-custom MCP server to be preserved, got %+v", mcpDoc.MCPServers)
	}
	litchiSrv, ok := mcpDoc.MCPServers["litchi"]
	if !ok {
		t.Fatalf("expected litchi server in mcp_config.json, got %+v", mcpDoc.MCPServers)
	}
	if litchiSrv.Command != "node" || len(litchiSrv.Args) != 1 || litchiSrv.Args[0] != "/opt/litchi/litchi-mcp/dist/index.js" {
		t.Errorf("unexpected litchi command/args: %+v", litchiSrv)
	}
	if litchiSrv.TimeoutSeconds != -1 {
		t.Errorf("expected timeoutSeconds=-1, got %d", litchiSrv.TimeoutSeconds)
	}
	if litchiSrv.Env["LITCHI_INTERNAL_URL"] != "http://127.0.0.1:9101" ||
		litchiSrv.Env["LITCHI_INTERNAL_TOKEN"] != "tok-agy-secret" ||
		litchiSrv.Env["DISPLAY"] != ":99" ||
		litchiSrv.Env["LITCHI_BROWSER_CDP_URL"] != DefaultBrowserCDPURL {
		t.Errorf("unexpected litchi MCP env: %+v", litchiSrv.Env)
	}
	if len(litchiSrv.Tools) != 12 {
		t.Errorf("expected 12 eager MCP tools, got %d: %+v", len(litchiSrv.Tools), litchiSrv.Tools)
	}
	for _, toolName := range agyLitchiMCPTools {
		if !litchiSrv.Tools[toolName]["eager"] {
			t.Errorf("expected MCP tool %q to have eager=true, got %+v", toolName, litchiSrv.Tools[toolName])
		}
	}

	// 5. Verify $HOME/.gemini/AGENTS.md (0600, marker replacement, preserves custom rules).
	agentsInfo, err := os.Stat(agentsPath)
	if err != nil {
		t.Fatalf("stat AGENTS.md: %v", err)
	}
	if agentsInfo.Mode().Perm() != 0o600 {
		t.Fatalf("AGENTS.md perm = %o, want 0600", agentsInfo.Mode().Perm())
	}
	agentsBytes, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	agentsText := string(agentsBytes)
	if strings.Contains(agentsText, "STALE OLD BLOCK") {
		t.Fatalf("expected stale OPEN-LITCHI block to be stripped from AGENTS.md:\n%s", agentsText)
	}
	if strings.Count(agentsText, agyAgentsStartMarker) != 1 || strings.Count(agentsText, agyAgentsEndMarker) != 1 {
		t.Fatalf("expected exactly one OPEN-LITCHI marker block in AGENTS.md:\n%s", agentsText)
	}
	for _, want := range []string{
		"# Custom Repo Rules",
		"Keep footer intact.",
		DefaultLitchiSystemPrompt,
		envPrompt,
	} {
		if !strings.Contains(agentsText, want) {
			t.Errorf("expected AGENTS.md to contain %q; got:\n%s", want, agentsText)
		}
	}

	// 6. Verify emitted events (init, buffered agent_response, deduplicated tool call,
	//    sanitized tool result, error tool without prior ACTIVE, usage log, fallback response).
	events := rec.snapshotEvents()
	var (
		sawInit         bool
		sawUsageLog     bool
		assistantMsgs   []string
		toolCalls       []map[string]any
		sawShotResult   bool
		sawErrorToolRes bool
	)
	for _, ev := range events {
		switch ev.Type {
		case aprotocol.EventLog:
			if ev.Payload["subtype"] == "init" && ev.Payload["cli_adapter"] == "antigravity" && ev.Payload["conversation_id"] == "conv-agy-1" && ev.Payload["model"] == "gemini-3.1-pro-preview" {
				sawInit = true
			}
			if ev.Payload["subtype"] == "result" && ev.Payload["cli_adapter"] == "antigravity" && ev.Payload["status"] == "SUCCESS" && ev.Payload["usage"] != nil {
				sawUsageLog = true
			}
		case aprotocol.EventAssistantMessage:
			if ev.Payload["cli_adapter"] != "antigravity" || ev.Payload["model"] != "gemini-3.1-pro-preview" {
				t.Errorf("expected cli_adapter=antigravity and model=gemini-3.1-pro-preview on assistant_message, got %+v", ev.Payload)
			}
			assistantMsgs = append(assistantMsgs, stringField(ev.Payload, "text"))
		case aprotocol.EventToolCall:
			toolCalls = append(toolCalls, ev.Payload)
		case aprotocol.EventToolResult:
			switch ev.Payload["tool_use_id"] {
			case "step-1":
				sawShotResult = true
				if boolField(ev.Payload, "is_error") {
					t.Errorf("expected step-1 is_error=false, got %+v", ev.Payload)
				}
				raw, _ := json.Marshal(ev.Payload)
				if len(raw) > 16*1024 || !strings.Contains(string(raw), "truncated base64 image") {
					t.Errorf("expected oversized base64 output truncated, got len=%d payload=%s", len(raw), string(raw))
				}
			case "step-2":
				sawErrorToolRes = true
				if !boolField(ev.Payload, "is_error") {
					t.Errorf("expected step-2 is_error=true, got %+v", ev.Payload)
				}
				errMap, _ := ev.Payload["content"].(map[string]any)
				if stringField(errMap, "message") != "command exited 1" {
					t.Errorf("expected step-2 error content message, got %+v", ev.Payload)
				}
			}
		}
	}

	if !sawInit || !sawUsageLog || !sawShotResult || !sawErrorToolRes {
		t.Fatalf("missing expected events: init=%v usage=%v shotRes=%v errToolRes=%v (all=%+v)",
			sawInit, sawUsageLog, sawShotResult, sawErrorToolRes, events)
	}
	if len(assistantMsgs) != 2 || assistantMsgs[0] != "Checking the workspace now." || assistantMsgs[1] != "Follow-up reply from result fallback." {
		t.Fatalf("unexpected assistant messages: %+v", assistantMsgs)
	}
	if len(toolCalls) != 2 {
		t.Fatalf("expected exactly 2 tool_call events (deduped step-1 + step-2), got %d: %+v", len(toolCalls), toolCalls)
	}
	if toolCalls[0]["id"] != "step-1" || toolCalls[0]["name"] != "mcp_litchi_browser_screenshot" {
		t.Errorf("unexpected first tool_call: %+v", toolCalls[0])
	}
	if toolCalls[1]["id"] != "step-2" || toolCalls[1]["name"] != "run_command" {
		t.Errorf("unexpected second tool_call: %+v", toolCalls[1])
	}
}

func TestAgyAdapterADCEphemeralCredsCleanupAndSettingsOmission(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", homeDir)

	adcInspect := filepath.Join(tmp, "adc-inspect.txt")
	argsOut := filepath.Join(tmp, "adc-args.txt")
	const fakeADCJSON = "{\n  \"type\": \"authorized_user\",\n  \"client_id\": \"test-client-id\",\n  \"refresh_token\": \"test-refresh-token\"\n}\n"

	script := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsOut + `"
CRED_PATH="${GOOGLE_APPLICATION_CREDENTIALS:-}"
PERM=""
CONTENT=""
if [ -n "$CRED_PATH" ] && [ -f "$CRED_PATH" ]; then
  PERM=$(ls -l "$CRED_PATH" | awk '{print $1}')
  CONTENT=$(cat "$CRED_PATH")
fi
printf 'PATH=%s\nADC_AUTH=%s\nRAW_JSON_PRESENT=%s\nPERM=%s\n' \
  "$CRED_PATH" \
  "${AGY_ADC_AUTH:-}" \
  "${GOOGLE_APPLICATION_CREDENTIALS_JSON:-}" \
  "$PERM" > "` + adcInspect + `"
printf 'CONTENT_START\n%s\nCONTENT_END\n' "$CONTENT" >> "` + adcInspect + `"
IFS= read -r _turn || true
printf '{"event":"result","result":{"status":"SUCCESS","response":"ADC auth ok"}}\n'
`
	fakeBin := writeSyntheticAgyScript(t, script)

	rec := newTestRecorder()
	adapter := NewAgyAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-agy-adc",
		Workspace: tmp,
		Prompt:    "Use ADC",
		AgyBin:    fakeBin,
		DataDir:   tmp,
		Env: map[string]string{
			"GOOGLE_APPLICATION_CREDENTIALS_JSON": fakeADCJSON,
			// Even if GEMINI_API_KEY were present, ADC takes precedence and omits modelProvider.
			"GEMINI_API_KEY": "should-not-force-gemini-provider",
		},
	}, rec.callbacks()); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}

	rec.waitForState(t, aprotocol.RunStateReadyForReview, 5*time.Second)
	select {
	case <-adapter.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not exit")
	}

	// Verify ADC temp file existed with 0600 permissions during execution and exact JSON content.
	inspectBytes, err := os.ReadFile(adcInspect)
	if err != nil {
		t.Fatalf("read adc inspect: %v", err)
	}
	inspectText := string(inspectBytes)

	var credPath string
	for _, line := range strings.Split(inspectText, "\n") {
		if strings.HasPrefix(line, "PATH=") {
			credPath = strings.TrimPrefix(line, "PATH=")
			break
		}
	}
	if credPath == "" || !strings.HasPrefix(credPath, tmp) {
		t.Fatalf("expected GOOGLE_APPLICATION_CREDENTIALS in DataDir %q, got %q\n%s", tmp, credPath, inspectText)
	}
	if !strings.Contains(inspectText, "ADC_AUTH=true\n") {
		t.Errorf("expected AGY_ADC_AUTH=true, got:\n%s", inspectText)
	}
	if !strings.Contains(inspectText, "RAW_JSON_PRESENT=\n") {
		t.Errorf("expected GOOGLE_APPLICATION_CREDENTIALS_JSON stripped from child env, got:\n%s", inspectText)
	}
	if !strings.Contains(inspectText, "PERM=-rw-------") {
		t.Errorf("expected 0600 file mode (-rw-------) on ADC temp file, got:\n%s", inspectText)
	}
	if !strings.Contains(inspectText, `"refresh_token": "test-refresh-token"`) {
		t.Errorf("expected ADC JSON content written verbatim, got:\n%s", inspectText)
	}

	// Verify --settings omitted modelProvider!
	argsBytes, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read adc args: %v", err)
	}
	if !strings.Contains(string(argsBytes), `{"artifactReviewPolicy":"always-proceed"}`) {
		t.Fatalf("expected --settings without modelProvider in ADC mode, got:\n%s", string(argsBytes))
	}
	if strings.Contains(string(argsBytes), `"modelProvider"`) {
		t.Fatalf("ADC mode must omit modelProvider from --settings, got:\n%s", string(argsBytes))
	}

	// Verify ephemeral ADC temp file was deleted on exit!
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral ADC file %q to be deleted after exit, stat err=%v", credPath, err)
	}
}

func TestAgyAdapterPersonalLoginSettingsWithoutKeys(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	_ = os.MkdirAll(homeDir, 0o700)
	t.Setenv("HOME", homeDir)

	argsOut := filepath.Join(tmp, "personal-args.txt")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsOut + `"
IFS= read -r _turn || true
printf '{"event":"result","result":{"status":"SUCCESS","response":"logged-in persistent VM"}}\n'
`
	fakeBin := writeSyntheticAgyScript(t, script)
	t.Setenv("LITCHI_AGY_BIN", fakeBin)

	rec := newTestRecorder()
	adapter := NewAgyAdapter()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Leave AgyBin empty to verify LITCHI_AGY_BIN fallback.
	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-agy-personal",
		Workspace: tmp,
		Prompt:    "Use personal login",
		DataDir:   tmp,
	}, rec.callbacks()); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	rec.waitForState(t, aprotocol.RunStateReadyForReview, 5*time.Second)
	<-adapter.Done()

	argsBytes, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	if !strings.Contains(string(argsBytes), `{"artifactReviewPolicy":"always-proceed"}`) {
		t.Fatalf("expected --settings without modelProvider when neither key nor ADC is set, got:\n%s", string(argsBytes))
	}
}

func TestAgyAdapterErrorEventsAndFailedResult(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	_ = os.MkdirAll(homeDir, 0o700)
	t.Setenv("HOME", homeDir)

	script := `#!/bin/sh
IFS= read -r _turn || true
printf '{"event":"error","error":{"message":"upstream quota exceeded"}}\n'
printf '{"event":"result","result":{"status":"ERROR","error":{"message":"turn failed due to quota"}}}\n'
exit 1
`
	fakeBin := writeSyntheticAgyScript(t, script)
	rec := newTestRecorder()
	adapter := NewAgyAdapter()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := adapter.Start(ctx, StartConfig{
		SessionID: "sess-agy-err",
		Workspace: tmp,
		Prompt:    "Trigger error",
		AgyBin:    fakeBin,
		DataDir:   tmp,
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
	var sawStreamErr, sawResultErr bool
	for _, ev := range events {
		if ev.Type == aprotocol.EventError {
			msg := stringField(ev.Payload, "message")
			if strings.Contains(msg, "upstream quota exceeded") {
				sawStreamErr = true
			}
			if strings.Contains(msg, "turn failed due to quota") {
				sawResultErr = true
			}
		}
	}
	if !sawStreamErr || !sawResultErr {
		t.Fatalf("expected both stream error and result error events; got %+v", events)
	}
}

func TestAgyAdapterGracefulStopOnEOFAndSIGTERM(t *testing.T) {
	t.Run("exits cleanly on stdin EOF without StateFailed and removes ADC file", func(t *testing.T) {
		tmp := t.TempDir()
		homeDir := filepath.Join(tmp, "home")
		_ = os.MkdirAll(homeDir, 0o700)
		t.Setenv("HOME", homeDir)

		credPathOut := filepath.Join(tmp, "cred-path.txt")
		// Persistent loop that exits 0 as soon as stdin closes (mirrors real agy stream-json).
		script := `#!/bin/sh
printf '%s' "${GOOGLE_APPLICATION_CREDENTIALS:-}" > "` + credPathOut + `"
while IFS= read -r _line; do
  printf '{"event":"init","conversation_id":"conv-stop-eof"}\n'
done
exit 0
`
		fakeBin := writeSyntheticAgyScript(t, script)
		rec := newTestRecorder()
		adapter := NewAgyAdapter()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := adapter.Start(ctx, StartConfig{
			SessionID: "sess-agy-stop-eof",
			Workspace: tmp,
			Prompt:    "Stay alive",
			AgyBin:    fakeBin,
			DataDir:   tmp,
			Env: map[string]string{
				"GOOGLE_APPLICATION_CREDENTIALS_JSON": `{"type":"service_account","project_id":"demo"}`,
			},
		}, rec.callbacks()); err != nil {
			t.Fatalf("adapter.Start: %v", err)
		}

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
				t.Fatalf("clean Stop should not emit StateFailed; got %+v", states)
			}
		}

		credPathBytes, err := os.ReadFile(credPathOut)
		if err != nil {
			t.Fatalf("read credPathOut: %v", err)
		}
		credPath := strings.TrimSpace(string(credPathBytes))
		if credPath == "" {
			t.Fatal("expected ADC cred path to be recorded")
		}
		if _, err := os.Stat(credPath); !os.IsNotExist(err) {
			t.Fatalf("expected ADC temp file %q to be deleted on Stop, stat err=%v", credPath, err)
		}
	})

	t.Run("falls back to SIGTERM when process ignores stdin EOF", func(t *testing.T) {
		tmp := t.TempDir()
		homeDir := filepath.Join(tmp, "home")
		_ = os.MkdirAll(homeDir, 0o700)
		t.Setenv("HOME", homeDir)

		script := `#!/bin/sh
IFS= read -r _line || true
printf '{"event":"init","conversation_id":"conv-stop-term"}\n'
sleep 30
`
		fakeBin := writeSyntheticAgyScript(t, script)
		rec := newTestRecorder()
		adapter := NewAgyAdapter()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := adapter.Start(ctx, StartConfig{
			SessionID: "sess-agy-stop-term",
			Workspace: tmp,
			Prompt:    "Sleep forever",
			AgyBin:    fakeBin,
			DataDir:   tmp,
		}, rec.callbacks()); err != nil {
			t.Fatalf("adapter.Start: %v", err)
		}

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

		rec.mu.Lock()
		states := append([]recordedState(nil), rec.states...)
		rec.mu.Unlock()
		for _, st := range states {
			if st.State == aprotocol.RunStateFailed {
				t.Fatalf("Stop via SIGTERM should not emit StateFailed; got %+v", states)
			}
		}
	})
}

func TestAgyAdapterMidSessionAuthRequiredAndLinuxDBusStrip(t *testing.T) {
	t.Run("stripLinuxDBusEnv removes DBUS_SESSION_BUS_ADDRESS only on linux", func(t *testing.T) {
		linuxEnv := map[string]string{
			"HOME":                     "/home/litchi",
			"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus",
		}
		stripLinuxDBusEnv(linuxEnv, "linux")
		if _, exists := linuxEnv["DBUS_SESSION_BUS_ADDRESS"]; exists {
			t.Fatalf("expected DBUS_SESSION_BUS_ADDRESS stripped on linux, got %+v", linuxEnv)
		}
		if linuxEnv["HOME"] != "/home/litchi" {
			t.Fatalf("unexpected mutation of HOME: %+v", linuxEnv)
		}

		darwinEnv := map[string]string{
			"DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/bus",
		}
		stripLinuxDBusEnv(darwinEnv, "darwin")
		if darwinEnv["DBUS_SESSION_BUS_ADDRESS"] == "" {
			t.Fatalf("expected DBUS_SESSION_BUS_ADDRESS preserved on darwin")
		}
	})

	t.Run("stderr Authentication expired stops hanging agy cleanly and calls OnAuthRequired without StateFailed", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
		t.Setenv("AGY_ADC_AUTH", "")

		tmp := t.TempDir()
		homeDir := filepath.Join(tmp, "home")
		_ = os.MkdirAll(homeDir, 0o700)
		t.Setenv("HOME", homeDir)

		// Simulates real agy printing Authentication expired on stderr and hanging for 60s.
		script := `#!/bin/sh
IFS= read -r _turn || true
printf 'Authentication expired. Please log back in.\n' >&2
sleep 30
`
		fakeBin := writeSyntheticAgyScript(t, script)
		rec := newTestRecorder()
		authCh := make(chan string, 2)
		cb := rec.callbacks()
		cb.OnAuthRequired = func(reason string) {
			authCh <- reason
		}

		adapter := NewAgyAdapter()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		startedAt := time.Now()
		if err := adapter.Start(ctx, StartConfig{
			SessionID: "sess-agy-expired-stderr",
			Workspace: tmp,
			Prompt:    "Continue working",
			AgyBin:    fakeBin,
			DataDir:   tmp,
		}, cb); err != nil {
			t.Fatalf("adapter.Start: %v", err)
		}

		var reason string
		select {
		case reason = <-authCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnAuthRequired callback")
		}
		if elapsed := time.Since(startedAt); elapsed > 5*time.Second {
			t.Fatalf("expected quick shutdown on auth expiration, took %s", elapsed)
		}
		if !strings.Contains(strings.ToLower(reason), "authentication expired") {
			t.Fatalf("unexpected OnAuthRequired reason: %q", reason)
		}

		select {
		case <-adapter.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("adapter.Done() not closed when OnAuthRequired fired")
		}

		rec.mu.Lock()
		states := append([]recordedState(nil), rec.states...)
		rec.mu.Unlock()
		for _, st := range states {
			if st.State == aprotocol.RunStateFailed {
				t.Fatalf("mid-session OnAuthRequired must NOT emit StateFailed; got %+v", states)
			}
		}
	})

	t.Run("result event Authentication required triggers OnAuthRequired without StateFailed", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
		t.Setenv("AGY_ADC_AUTH", "")

		tmp := t.TempDir()
		homeDir := filepath.Join(tmp, "home")
		_ = os.MkdirAll(homeDir, 0o700)
		t.Setenv("HOME", homeDir)

		script := `#!/bin/sh
IFS= read -r _turn || true
printf '{"event":"result","result":{"status":"ERROR","error":{"message":"Authentication required. Please log in."}}}\n'
exit 1
`
		fakeBin := writeSyntheticAgyScript(t, script)
		rec := newTestRecorder()
		authCh := make(chan string, 2)
		cb := rec.callbacks()
		cb.OnAuthRequired = func(reason string) {
			authCh <- reason
		}

		adapter := NewAgyAdapter()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := adapter.Start(ctx, StartConfig{
			SessionID: "sess-agy-expired-result",
			Workspace: tmp,
			Prompt:    "Continue working",
			AgyBin:    fakeBin,
			DataDir:   tmp,
		}, cb); err != nil {
			t.Fatalf("adapter.Start: %v", err)
		}

		select {
		case reason := <-authCh:
			if !strings.Contains(strings.ToLower(reason), "authentication required") {
				t.Fatalf("unexpected OnAuthRequired reason: %q", reason)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnAuthRequired from result event")
		}

		<-adapter.Done()

		rec.mu.Lock()
		states := append([]recordedState(nil), rec.states...)
		rec.mu.Unlock()
		for _, st := range states {
			if st.State == aprotocol.RunStateFailed {
				t.Fatalf("result-triggered OnAuthRequired must NOT emit StateFailed; got %+v", states)
			}
		}
	})

	t.Run("direct auth GEMINI_API_KEY does NOT invoke OnAuthRequired and emits StateFailed", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
		t.Setenv("AGY_ADC_AUTH", "")

		tmp := t.TempDir()
		homeDir := filepath.Join(tmp, "home")
		_ = os.MkdirAll(homeDir, 0o700)
		t.Setenv("HOME", homeDir)

		script := `#!/bin/sh
IFS= read -r _turn || true
printf 'Authentication required: invalid API key\n' >&2
printf '{"event":"result","result":{"status":"ERROR","error":{"message":"Authentication required: invalid API key"}}}\n'
exit 1
`
		fakeBin := writeSyntheticAgyScript(t, script)
		rec := newTestRecorder()
		authCh := make(chan string, 2)
		cb := rec.callbacks()
		cb.OnAuthRequired = func(reason string) {
			authCh <- reason
		}

		adapter := NewAgyAdapter()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := adapter.Start(ctx, StartConfig{
			SessionID: "sess-agy-direct-key-fail",
			Workspace: tmp,
			Prompt:    "Check key error",
			AgyBin:    fakeBin,
			DataDir:   tmp,
			Env: map[string]string{
				"GEMINI_API_KEY": "AIza-invalid-test-key",
			},
		}, cb); err != nil {
			t.Fatalf("adapter.Start: %v", err)
		}

		rec.waitForState(t, aprotocol.RunStateFailed, 5*time.Second)
		<-adapter.Done()

		select {
		case r := <-authCh:
			t.Fatalf("OnAuthRequired must NOT fire when GEMINI_API_KEY is configured; got %q", r)
		default:
		}
	})
}
