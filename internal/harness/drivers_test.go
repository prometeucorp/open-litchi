package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/harness"
)

type eventCollector struct {
	mu     sync.Mutex
	events []harness.Event
}

func (c *eventCollector) record(ev harness.Event) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *eventCollector) snapshot() []harness.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]harness.Event, len(c.events))
	copy(out, c.events)
	return out
}

func (c *eventCollector) reset() {
	c.mu.Lock()
	c.events = nil
	c.mu.Unlock()
}

func (c *eventCollector) combinedAssistantText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var sb strings.Builder
	for _, ev := range c.events {
		if ev.Kind == harness.EventAssistantDelta || ev.Kind == harness.EventAssistantMessage {
			sb.WriteString(ev.Text)
		}
	}
	return sb.String()
}

// seedHomeSentinels writes sentinel global files in fakeHome so tests can assert
// zero mutation of $HOME/.codex/config.toml, $HOME/.gemini/AGENTS.md, and
// $HOME/.gemini/config/mcp_config.json.
func seedHomeSentinels(t *testing.T, home string) (verifyUnchanged func()) {
	t.Helper()
	sentinels := map[string]string{
		filepath.Join(home, ".codex", "config.toml"):                "# USER GLOBAL CODEX CONFIG\nmodel = \"o3\"\n",
		filepath.Join(home, ".gemini", "AGENTS.md"):                 "# USER GLOBAL AGENTS MD\nDo not touch.\n",
		filepath.Join(home, ".gemini", "config", "mcp_config.json"): "{\"mcpServers\":{\"user_global\":{\"url\":\"http://localhost:9999/mcp\"}}}\n",
	}
	for p, content := range sentinels {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write sentinel %s: %v", p, err)
		}
	}
	return func() {
		t.Helper()
		for p, want := range sentinels {
			gotBytes, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read sentinel %s: %v", p, err)
			}
			if string(gotBytes) != want {
				t.Fatalf("HOST SAFETY VIOLATION: global file %s was mutated!\ngot:\n%s\nwant:\n%s", p, string(gotBytes), want)
			}
		}
	}
}

func TestACPDriverMultiTurnPermissionsAndInterrupt(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workdir := filepath.Join(tmp, "workdir")
	verifyHome := seedHomeSentinels(t, home)
	defer verifyHome()

	permLog := filepath.Join(tmp, "acp-perms.json")
	acpBin := writeHelperScript(t, tmp, "mock-acp", "acp", map[string]string{
		"HARNESS_PERM_LOG": permLog,
	})

	reg := harness.NewRegistry(nil)
	reg.HomeDir = home
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessACP: acpBin,
	}

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessACP,
		Model:        "claude-sonnet-4-20250514",
		Workdir:      workdir,
		SystemPrompt: "You are the Workflow Copilot.",
		MCPServers: []harness.MCPServerConfig{
			{
				Name:        "litchi_workflow",
				HTTPURL:     "http://127.0.0.1:43123/mcp/tok_secret",
				BearerToken: "bearer_secret_123",
			},
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(acp): %v", err)
	}
	defer sess.Close(context.Background())

	if sess.Harness() != harness.HarnessACP {
		t.Fatalf("Harness() = %q, want %q", sess.Harness(), harness.HarnessACP)
	}
	if sess.ExternalID() != "acp-sess-9001" {
		t.Fatalf("ExternalID() = %q, want acp-sess-9001", sess.ExternalID())
	}

	if err := sess.SendTurn(context.Background(), "Add a classifier node"); err != nil {
		t.Fatalf("SendTurn 1: %v", err)
	}

	if got := col.combinedAssistantText(); got != "Applied draft on turn 1!" {
		t.Fatalf("unexpected assistant text: %q", got)
	}

	// Verify permission decisions recorded by the ACP server:
	// litchi_workflow approved, destructive bash rejected, /etc/hosts write rejected!
	permBytes, err := os.ReadFile(permLog)
	if err != nil {
		t.Fatalf("read permLog: %v", err)
	}
	var perms struct {
		MCP     map[string]any `json:"mcp"`
		Shell   map[string]any `json:"shell"`
		Outside map[string]any `json:"outside"`
	}
	if err := json.Unmarshal(permBytes, &perms); err != nil {
		t.Fatalf("unmarshal permLog: %v", err)
	}
	if perms.MCP["approved"] != true || perms.MCP["optionId"] != "allow-once" {
		t.Fatalf("expected litchi_workflow MCP permission approved, got: %+v", perms.MCP)
	}
	if perms.Shell["approved"] != false || perms.Shell["optionId"] != "reject-once" {
		t.Fatalf("expected destructive shell permission rejected, got: %+v", perms.Shell)
	}
	if perms.Outside["approved"] != false || perms.Outside["optionId"] != "reject-once" {
		t.Fatalf("expected outside-workdir write permission rejected, got: %+v", perms.Outside)
	}

	// Verify events emitted: thought, tool_call, tool_result, assistant_delta, turn_complete.
	var sawThought, sawToolCall, sawToolRes, sawComplete bool
	for _, ev := range col.snapshot() {
		switch ev.Kind {
		case harness.EventThought:
			sawThought = strings.Contains(ev.Text, "Inspecting workflow DAG")
		case harness.EventToolCall:
			sawToolCall = ev.CallID == "tc-1"
		case harness.EventToolResult:
			sawToolRes = ev.CallID == "tc-1" && !ev.IsError
		case harness.EventTurnComplete:
			sawComplete = ev.StopReason == "end_turn" && ev.SessionRef == "acp-sess-9001"
		}
	}
	if !sawThought || !sawToolCall || !sawToolRes || !sawComplete {
		t.Fatalf("missing expected ACP events (thought=%v call=%v res=%v complete=%v): %+v",
			sawThought, sawToolCall, sawToolRes, sawComplete, col.snapshot())
	}

	// Test Interrupt() sending session/cancel mid-turn.
	col.reset()
	turnDone := make(chan error, 1)
	go func() {
		turnDone <- sess.SendTurn(context.Background(), "WAIT_FOR_CANCEL")
	}()
	time.Sleep(120 * time.Millisecond)
	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case err := <-turnDone:
		if err != nil {
			t.Fatalf("cancelled turn returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ACP session/cancel to finish turn")
	}

	var sawCancelReason bool
	for _, ev := range col.snapshot() {
		if ev.Kind == harness.EventTurnComplete && ev.StopReason == "cancelled" {
			sawCancelReason = true
		}
	}
	if !sawCancelReason {
		t.Fatalf("expected turn_complete with stop_reason=cancelled, got: %+v", col.snapshot())
	}
}

func TestClaudeDriverStreamJSONDeduplicationAndScopedMCP(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workdir := filepath.Join(tmp, "claude-wd")
	argsLog := filepath.Join(tmp, "claude-args.log")
	verifyHome := seedHomeSentinels(t, home)
	defer verifyHome()

	claudeBin := writeHelperScript(t, tmp, "mock-claude", "claude", map[string]string{
		"HARNESS_ARGS_LOG": argsLog,
	})

	reg := harness.NewRegistry(nil)
	reg.HomeDir = home
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessClaude: claudeBin,
	}

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessClaude,
		Model:        "claude-sonnet-4-20250514",
		Workdir:      workdir,
		SystemPrompt: "Follow DAG schema strictly.",
		ResumeRef:    "resume-prev-1",
		MCPServers: []harness.MCPServerConfig{
			{
				Name:        "litchi_workflow",
				HTTPURL:     "http://127.0.0.1:54321/mcp/tok1",
				BearerToken: "claude_mcp_secret",
			},
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(claude): %v", err)
	}
	defer sess.Close(context.Background())

	// Verify <workdir>/mcp.json was created with HTTP MCP config and Bearer header.
	mcpBytes, err := os.ReadFile(filepath.Join(workdir, "mcp.json"))
	if err != nil {
		t.Fatalf("read <workdir>/mcp.json: %v", err)
	}
	var mcpDoc map[string]map[string]any
	if err := json.Unmarshal(mcpBytes, &mcpDoc); err != nil {
		t.Fatalf("unmarshal mcp.json: %v", err)
	}
	srvEntry, ok := mcpDoc["mcpServers"]["litchi_workflow"].(map[string]any)
	if !ok || srvEntry["type"] != "http" || srvEntry["url"] != "http://127.0.0.1:54321/mcp/tok1" {
		t.Fatalf("unexpected mcp.json entry: %+v", srvEntry)
	}
	headers, _ := srvEntry["headers"].(map[string]any)
	if headers["Authorization"] != "Bearer claude_mcp_secret" {
		t.Fatalf("expected Authorization Bearer header in mcp.json, got: %+v", headers)
	}

	// Turn 1: streams partial text_delta + assistant + result -> text MUST NOT be duplicated!
	if err := sess.SendTurn(context.Background(), "Inspect support flow"); err != nil {
		t.Fatalf("Claude SendTurn 1: %v", err)
	}
	if sess.ExternalID() != "claude-sess-77" {
		t.Fatalf("ExternalID() = %q, want claude-sess-77", sess.ExternalID())
	}
	if got := col.combinedAssistantText(); got != "Hello from Claude!" {
		t.Fatalf("expected deduplicated text %q, got %q (events=%+v)", "Hello from Claude!", got, col.snapshot())
	}

	// Verify CLI flags never include --dangerously-* and include --strict-mcp-config, --permission-mode dontAsk, --allowedTools, --resume.
	argsRaw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read argsLog: %v", err)
	}
	argsStr := string(argsRaw)
	if strings.Contains(argsStr, "--dangerously-") {
		t.Fatalf("HOST SAFETY VIOLATION: claude invoked with --dangerously-* flag:\n%s", argsStr)
	}
	for _, must := range []string{
		"--input-format | stream-json",
		"--output-format | stream-json",
		"--include-partial-messages",
		"--strict-mcp-config",
		"--permission-mode | dontAsk",
		"--allowedTools | mcp__litchi_workflow__*",
		"--append-system-prompt | Follow DAG schema strictly.",
		"--resume | resume-prev-1",
	} {
		if !strings.Contains(argsStr, must) {
			t.Fatalf("claude CLI args missing %q:\n%s", must, argsStr)
		}
	}

	// Turn 2: emits assistant message without stream_event deltas -> EventAssistantMessage fallback!
	col.reset()
	if err := sess.SendTurn(context.Background(), "Second turn"); err != nil {
		t.Fatalf("Claude SendTurn 2: %v", err)
	}
	if got := col.combinedAssistantText(); got != "Second turn without partial deltas." {
		t.Fatalf("unexpected Turn 2 text: %q", got)
	}
}

func TestAgyDriverProjectLocalFilesLiveDeltasAuthAndGeminiFallback(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workdir := filepath.Join(tmp, "agy-wd")
	argsLog := filepath.Join(tmp, "agy-args.log")
	verifyHome := seedHomeSentinels(t, home)
	defer verifyHome()

	agyBin := writeHelperScript(t, tmp, "mock-agy", "agy", map[string]string{
		"HARNESS_ARGS_LOG": argsLog,
	})

	reg := harness.NewRegistry(nil)
	reg.HomeDir = home
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessAgy: agyBin,
	}

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessAgy,
		Model:        "gemini-2.5-pro",
		Workdir:      workdir,
		SystemPrompt: "Use workflow_simulate before applying drafts.",
		MCPServers: []harness.MCPServerConfig{
			{
				Name:    "litchi_workflow",
				HTTPURL: "http://127.0.0.1:51111/mcp/agy_tok",
			},
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(agy): %v", err)
	}

	// Verify project-local <workdir>/.agents/mcp_config.json, plugin bundle, and <workdir>/AGENTS.md exist!
	localMCP, err := os.ReadFile(filepath.Join(workdir, ".agents", "mcp_config.json"))
	if err != nil {
		t.Fatalf("read <workdir>/.agents/mcp_config.json: %v", err)
	}
	if !strings.Contains(string(localMCP), "http://127.0.0.1:51111/mcp/agy_tok") {
		t.Fatalf("unexpected .agents/mcp_config.json: %s", string(localMCP))
	}
	var parsedAgyMCP struct {
		MCPServers map[string]struct {
			URL   string                    `json:"url"`
			Tools map[string]map[string]any `json:"tools"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(localMCP, &parsedAgyMCP); err != nil {
		t.Fatalf("unmarshal .agents/mcp_config.json: %v", err)
	}
	lwTools := parsedAgyMCP.MCPServers["litchi_workflow"].Tools
	if len(lwTools) != 8 || lwTools["workflow_get_context"]["eager"] != true || lwTools["workflow_apply_draft"]["eager"] != true {
		t.Fatalf("expected all 8 litchi_workflow tools marked eager:true in .agents/mcp_config.json, got: %+v", lwTools)
	}
	if _, err := os.Stat(filepath.Join(workdir, ".git", "HEAD")); err != nil {
		t.Fatalf("expected inert .git/HEAD boundary in isolated agy workdir: %v", err)
	}
	pluginManifest, err := os.ReadFile(filepath.Join(workdir, ".agents", "plugins", "litchi-workflow", "plugin.json"))
	if err != nil {
		t.Fatalf("read <workdir>/.agents/plugins/litchi-workflow/plugin.json: %v", err)
	}
	if !strings.Contains(string(pluginManifest), `"litchi-workflow"`) {
		t.Fatalf("unexpected plugin.json: %s", string(pluginManifest))
	}
	pluginMCP, err := os.ReadFile(filepath.Join(workdir, ".agents", "plugins", "litchi-workflow", "mcp_config.json"))
	if err != nil {
		t.Fatalf("read <workdir>/.agents/plugins/litchi-workflow/mcp_config.json: %v", err)
	}
	if string(pluginMCP) != string(localMCP) {
		t.Fatalf("expected plugin mcp_config.json to match .agents/mcp_config.json:\ngot:\n%s\nwant:\n%s", string(pluginMCP), string(localMCP))
	}
	localAgentsMD, err := os.ReadFile(filepath.Join(workdir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read <workdir>/AGENTS.md: %v", err)
	}
	if strings.TrimSpace(string(localAgentsMD)) != "Use workflow_simulate before applying drafts." {
		t.Fatalf("unexpected <workdir>/AGENTS.md: %q", string(localAgentsMD))
	}

	// Verify global $HOME/.gemini files were NOT touched!
	verifyHome()

	if err := sess.SendTurn(context.Background(), "Simulate dry run"); err != nil {
		t.Fatalf("Agy SendTurn 1: %v", err)
	}
	if sess.ExternalID() != "agy-conv-303" {
		t.Fatalf("ExternalID() = %q, want agy-conv-303", sess.ExternalID())
	}
	if got := col.combinedAssistantText(); got != "Simulation passed on turn 1." {
		t.Fatalf("unexpected agy streamed text: %q", got)
	}

	argsBytes, _ := os.ReadFile(argsLog)
	argsText := string(argsBytes)
	if strings.Contains(argsText, "--dangerously-skip-permissions") {
		t.Fatalf("HOST SAFETY VIOLATION: agy invoked with --dangerously-skip-permissions:\n%s", argsText)
	}
	if !strings.Contains(argsText, `"mcp(litchi_workflow/*)"`) {
		t.Fatalf("expected --settings permissions.allow to authorize mcp(litchi_workflow/*), got:\n%s", argsText)
	}
	if !strings.Contains(argsText, `"command(*)"`) {
		t.Fatalf("expected --settings permissions.deny to block command(*) when bash is not allowed, got:\n%s", argsText)
	}
	if !strings.Contains(argsText, `"trustedWorkspaces"`) {
		t.Fatalf("expected --settings to include session-scoped trustedWorkspaces, got:\n%s", argsText)
	}

	var unwrappedCall, unwrappedResult bool
	for _, ev := range col.snapshot() {
		if ev.Kind == harness.EventToolCall && ev.ToolName == "litchi_workflow/workflow_simulate" {
			if m, ok := ev.Input.(map[string]any); ok && m["run_agents"] == false {
				unwrappedCall = true
			}
		}
		if ev.Kind == harness.EventToolResult && ev.ToolName == "litchi_workflow/workflow_simulate" && !ev.IsError {
			unwrappedResult = true
		}
	}
	if !unwrappedCall || !unwrappedResult {
		t.Fatalf("expected call_mcp_tool unwrapped into litchi_workflow/workflow_simulate (call=%v result=%v): %+v",
			unwrappedCall, unwrappedResult, col.snapshot())
	}

	_ = sess.Close(context.Background())
	<-sess.Done()

	// Subtest 2: AuthRequired flag on OAuth expiration.
	authAgyBin := writeHelperScript(t, tmp, "mock-agy-auth", "agy-auth-error", nil)
	reg.BinaryPaths[harness.HarnessAgy] = authAgyBin
	authCol := &eventCollector{}
	authSess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness: harness.HarnessAgy,
		Workdir: filepath.Join(tmp, "agy-auth-wd"),
		OnEvent: authCol.record,
	})
	if err != nil {
		t.Fatalf("StartSession(agy-auth): %v", err)
	}
	defer authSess.Close(context.Background())
	if err := authSess.SendTurn(context.Background(), "hello"); err == nil {
		t.Fatal("expected error on expired agy auth")
	}
	var sawAuthReq bool
	for _, ev := range authCol.snapshot() {
		if ev.Kind == harness.EventError && ev.AuthRequired {
			sawAuthReq = true
		}
	}
	if !sawAuthReq {
		t.Fatalf("expected EventError with AuthRequired=true, got: %+v", authCol.snapshot())
	}

	// Subtest 3: Clean fallback to Gemini HTTP API when agy binary is absent and GEMINI_API_KEY exists!
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "AIza-fallback-secret" {
			http.Error(w, "bad api key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"Gemini HTTP fallback response!"}]}}]}`))
	}))
	defer geminiSrv.Close()

	fallbackReg := harness.NewRegistry(func(key string) (string, bool) {
		if key == "GEMINI_API_KEY" {
			return "AIza-fallback-secret", true
		}
		return "", false
	})
	fallbackReg.HomeDir = home
	fallbackReg.DisableHostPath = true
	fallbackReg.GeminiBaseURL = geminiSrv.URL
	fallbackReg.BinaryPaths = map[string]string{
		harness.HarnessAgy: "",
	}

	fbCol := &eventCollector{}
	fbSess, err := fallbackReg.StartSession(context.Background(), harness.SessionConfig{
		Harness: harness.HarnessAgy,
		OnEvent: fbCol.record,
	})
	if err != nil {
		t.Fatalf("StartSession(agy fallback to gemini_api): %v", err)
	}
	defer fbSess.Close(context.Background())

	if fbSess.Harness() != harness.HarnessGeminiAPI {
		t.Fatalf("expected fallback session Harness()=%q, got %q", harness.HarnessGeminiAPI, fbSess.Harness())
	}
	if err := fbSess.SendTurn(context.Background(), "Hi fallback"); err != nil {
		t.Fatalf("fallback SendTurn: %v", err)
	}
	if got := fbCol.combinedAssistantText(); got != "Gemini HTTP fallback response!" {
		t.Fatalf("unexpected fallback text: %q", got)
	}
}

func TestCodexDriverAppServerAndExecFallbackZeroGlobalConfigMutation(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workdir := filepath.Join(tmp, "codex-wd")
	argsLog := filepath.Join(tmp, "codex-args.log")
	permLog := filepath.Join(tmp, "codex-perms.json")
	verifyHome := seedHomeSentinels(t, home)
	defer verifyHome()

	// Part 1: Persistent `codex app-server` mode
	codexAppBin := writeHelperScript(t, tmp, "mock-codex-app", "codex-app-server", map[string]string{
		"HARNESS_ARGS_LOG": argsLog,
		"HARNESS_PERM_LOG": permLog,
	})

	reg := harness.NewRegistry(nil)
	reg.HomeDir = home
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessCodex: codexAppBin,
	}

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessCodex,
		Model:        "gpt-5-codex",
		Workdir:      workdir,
		SystemPrompt: "Keep existing node coordinates.",
		MCPServers: []harness.MCPServerConfig{
			{
				Name:    "litchi_workflow",
				HTTPURL: "http://127.0.0.1:52222/mcp/codex_tok",
			},
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(codex app-server): %v", err)
	}

	// Verify ~/.codex/config.toml was NEVER modified!
	verifyHome()

	if sess.ExternalID() != "codex-thread-501" {
		t.Fatalf("ExternalID() = %q, want codex-thread-501", sess.ExternalID())
	}

	if err := sess.SendTurn(context.Background(), "Upsert responder agent"); err != nil {
		t.Fatalf("Codex app-server SendTurn 1: %v", err)
	}
	if got := col.combinedAssistantText(); got != "Codex completed turn 1." {
		t.Fatalf("expected deduplicated delta text %q, got %q", "Codex completed turn 1.", got)
	}

	// Verify CLI `-c mcp_servers.litchi_workflow.url="..."` was passed via flags.
	argsRaw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read codex argsLog: %v", err)
	}
	if !strings.Contains(string(argsRaw), `mcp_servers.litchi_workflow.url="http://127.0.0.1:52222/mcp/codex_tok"`) {
		t.Fatalf("expected -c mcp_servers.litchi_workflow.url CLI flag, got:\n%s", string(argsRaw))
	}
	if !strings.Contains(string(argsRaw), `mcp_servers.litchi_workflow.default_tools_approval_mode="approve"`) {
		t.Fatalf("expected -c mcp_servers.litchi_workflow.default_tools_approval_mode=\"approve\" CLI flag, got:\n%s", string(argsRaw))
	}

	// Verify litchi_workflow MCP approval accepted and unsafe shell command declined!
	permBytes, err := os.ReadFile(permLog)
	if err != nil {
		t.Fatalf("read codex permLog: %v", err)
	}
	var perms struct {
		MCP map[string]any `json:"mcp"`
		Cmd map[string]any `json:"cmd"`
	}
	if err := json.Unmarshal(permBytes, &perms); err != nil {
		t.Fatalf("unmarshal codex permLog: %v", err)
	}
	if perms.MCP["decision"] != "accept" || perms.MCP["approved"] != true {
		t.Fatalf("expected litchi_workflow approval accepted, got: %+v", perms.MCP)
	}
	if perms.Cmd["decision"] != "decline" || perms.Cmd["approved"] != false {
		t.Fatalf("expected unsafe shell command declined, got: %+v", perms.Cmd)
	}

	// Test turn/interrupt on codex app-server.
	col.reset()
	intDone := make(chan error, 1)
	go func() {
		intDone <- sess.SendTurn(context.Background(), "WAIT_FOR_INTERRUPT")
	}()
	time.Sleep(120 * time.Millisecond)
	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatalf("Codex Interrupt: %v", err)
	}
	select {
	case err := <-intDone:
		if err != nil {
			t.Fatalf("interrupted codex turn returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for codex turn/interrupt")
	}
	_ = sess.Close(context.Background())

	// Part 2: Automatic fallback to `codex exec --json` + `codex exec resume <thread_id>`
	// when `codex app-server` fails on startup, plus ephemeral CODEX_HOME cleanup!
	execArgsLog := filepath.Join(tmp, "codex-exec-args.log")
	recordedAuth := filepath.Join(tmp, "codex-recorded-auth.json")
	codexExecBin := writeHelperScript(t, tmp, "mock-codex-exec", "codex-exec-only", map[string]string{
		"HARNESS_ARGS_LOG":          execArgsLog,
		"HARNESS_RECORD_CODEX_AUTH": recordedAuth,
	})
	reg.BinaryPaths[harness.HarnessCodex] = codexExecBin

	execCol := &eventCollector{}
	execSess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessCodex,
		Workdir:      filepath.Join(tmp, "codex-exec-wd"),
		SystemPrompt: "Fallback instructions.",
		MCPServers: []harness.MCPServerConfig{
			{
				Name:    "litchi_workflow",
				HTTPURL: "http://127.0.0.1:52222/mcp/exec_tok",
			},
		},
		EnvOverrides: map[string]string{
			"CODEX_AUTH_JSON": `{"OPENAI_API_KEY":"sk-ephemeral-test"}`,
		},
		OnEvent: execCol.record,
	})
	if err != nil {
		t.Fatalf("StartSession(codex exec fallback): %v", err)
	}

	if err := execSess.SendTurn(context.Background(), "First exec turn"); err != nil {
		t.Fatalf("codex exec Turn 1: %v", err)
	}
	if execSess.ExternalID() != "exec-thread-888" {
		t.Fatalf("ExternalID() = %q, want exec-thread-888", execSess.ExternalID())
	}
	if got := execCol.combinedAssistantText(); got != "Codex exec turn 1 response." {
		t.Fatalf("unexpected Turn 1 exec text: %q", got)
	}

	execCol.reset()
	if err := execSess.SendTurn(context.Background(), "Second exec turn"); err != nil {
		t.Fatalf("codex exec Turn 2 (resume): %v", err)
	}
	if got := execCol.combinedAssistantText(); got != "Codex exec resumed turn 2 response." {
		t.Fatalf("unexpected Turn 2 exec text: %q", got)
	}

	execArgsBytes, _ := os.ReadFile(execArgsLog)
	execArgsStr := string(execArgsBytes)
	if strings.Contains(execArgsStr, "--dangerously-") {
		t.Fatalf("HOST SAFETY VIOLATION: codex exec used --dangerously-*:\n%s", execArgsStr)
	}
	for _, must := range []string{
		"exec | --json | --skip-git-repo-check | --sandbox | read-only",
		`mcp_servers.litchi_workflow.url="http://127.0.0.1:52222/mcp/exec_tok"`,
		"exec | resume | --json | --skip-git-repo-check",
		"exec-thread-888 | Second exec turn",
	} {
		if !strings.Contains(execArgsStr, must) {
			t.Fatalf("codex exec invocations missing %q:\n%s", must, execArgsStr)
		}
	}

	// Verify ephemeral CODEX_HOME/auth.json was materialized and gets removed on Close().
	authContent, err := os.ReadFile(recordedAuth)
	if err != nil || !strings.Contains(string(authContent), "sk-ephemeral-test") {
		t.Fatalf("expected ephemeral CODEX_HOME/auth.json materialized, got %q (err=%v)", string(authContent), err)
	}
	ephemeralDirBytes, _ := os.ReadFile(recordedAuth + ".dir")
	ephemeralDir := strings.TrimSpace(string(ephemeralDirBytes))
	if err := execSess.Close(context.Background()); err != nil {
		t.Fatalf("execSess.Close: %v", err)
	}
	if ephemeralDir == "" {
		t.Fatal("expected ephemeral CODEX_HOME path recorded")
	}
	if _, statErr := os.Stat(ephemeralDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected ephemeral CODEX_HOME %s removed on Close(), statErr=%v", ephemeralDir, statErr)
	}

	verifyHome()
}

func TestOpenCodeDriverConfigAndSessionResume(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workdir := filepath.Join(tmp, "opencode-wd")
	argsLog := filepath.Join(tmp, "opencode-args.log")
	verifyHome := seedHomeSentinels(t, home)
	defer verifyHome()

	ocBin := writeHelperScript(t, tmp, "mock-opencode", "opencode", map[string]string{
		"HARNESS_ARGS_LOG": argsLog,
	})

	reg := harness.NewRegistry(nil)
	reg.HomeDir = home
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessOpenCode: ocBin,
	}

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessOpenCode,
		Model:        "anthropic/claude-sonnet-4-20250514",
		Workdir:      workdir,
		SystemPrompt: "OpenCode workflow instructions.",
		MCPServers: []harness.MCPServerConfig{
			{
				Name:        "litchi_workflow",
				HTTPURL:     "http://127.0.0.1:53333/mcp/oc_tok",
				BearerToken: "oc_bearer_secret",
			},
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(opencode): %v", err)
	}
	defer sess.Close(context.Background())

	// Verify <workdir>/opencode.json and <workdir>/instructions.md
	cfgBytes, err := os.ReadFile(filepath.Join(workdir, "opencode.json"))
	if err != nil {
		t.Fatalf("read <workdir>/opencode.json: %v", err)
	}
	var ocDoc struct {
		Instructions []string                  `json:"instructions"`
		MCP          map[string]map[string]any `json:"mcp"`
		Permission   map[string]string         `json:"permission"`
	}
	if err := json.Unmarshal(cfgBytes, &ocDoc); err != nil {
		t.Fatalf("unmarshal opencode.json: %v", err)
	}
	wantInstr := filepath.Join(workdir, "instructions.md")
	if len(ocDoc.Instructions) != 1 || ocDoc.Instructions[0] != wantInstr {
		t.Fatalf("instructions = %+v, want [%s]", ocDoc.Instructions, wantInstr)
	}
	mcpEntry := ocDoc.MCP["litchi_workflow"]
	if mcpEntry["type"] != "remote" || mcpEntry["url"] != "http://127.0.0.1:53333/mcp/oc_tok" {
		t.Fatalf("unexpected opencode mcp entry: %+v", mcpEntry)
	}
	if ocDoc.Permission["bash"] != "deny" || ocDoc.Permission["edit"] != "deny" {
		t.Fatalf("expected host bash/edit denied in opencode.json, got: %+v", ocDoc.Permission)
	}

	if err := sess.SendTurn(context.Background(), "Turn 1"); err != nil {
		t.Fatalf("OpenCode Turn 1: %v", err)
	}
	if sess.ExternalID() != "oc-sess-42" {
		t.Fatalf("ExternalID() = %q, want oc-sess-42", sess.ExternalID())
	}
	if got := col.combinedAssistantText(); got != "OpenCode turn 1 complete." {
		t.Fatalf("unexpected Turn 1 text: %q", got)
	}

	col.reset()
	if err := sess.SendTurn(context.Background(), "Turn 2"); err != nil {
		t.Fatalf("OpenCode Turn 2: %v", err)
	}
	if got := col.combinedAssistantText(); got != "OpenCode resumed turn 2 complete." {
		t.Fatalf("unexpected Turn 2 text: %q", got)
	}

	argsBytes, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(argsBytes), "OPENCODE_CONFIG="+filepath.Join(workdir, "opencode.json")) {
		t.Fatalf("expected OPENCODE_CONFIG pointing to <workdir>/opencode.json, got:\n%s", string(argsBytes))
	}
	if !strings.Contains(string(argsBytes), "--session | oc-sess-42 | Turn 2") {
		t.Fatalf("expected --session oc-sess-42 on Turn 2, got:\n%s", string(argsBytes))
	}
}
