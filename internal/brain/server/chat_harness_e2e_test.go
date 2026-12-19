package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	"github.com/prometeucorp/open-litchi/internal/harness"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func writeFakeClaudeE2EScript(t *testing.T, dir string, procSpawnLog string) string {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	script := fmt.Sprintf(
		"#!/bin/sh\nexport GO_WANT_BRAIN_CHAT_HARNESS_E2E_HELPER=1\nexport E2E_CLAUDE_SPAWN_LOG=%q\nexec %q -test.run=^TestBrainChatHarnessHelperProcess$ -- \"$@\"\n",
		procSpawnLog,
		testBin,
	)
	p := filepath.Join(dir, "mock-claude-e2e")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude script: %v", err)
	}
	return p
}

// TestBrainChatHarnessHelperProcess runs inside the child process spawned by
// internal/harness ClaudeDriver when GO_WANT_BRAIN_CHAT_HARNESS_E2E_HELPER=1.
// It speaks Claude Code's persistent stream-json stdio protocol and executes real
// loopback HTTP JSON-RPC 2.0 MCP calls against the litchi_workflow URL written to
// <workdir>/mcp.json.
func TestBrainChatHarnessHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_BRAIN_CHAT_HARNESS_E2E_HELPER") != "1" {
		return
	}

	var cliArgs []string
	for i, a := range os.Args {
		if a == "--" {
			cliArgs = os.Args[i+1:]
			break
		}
	}

	if spawnLog := os.Getenv("E2E_CLAUDE_SPAWN_LOG"); spawnLog != "" {
		f, err := os.OpenFile(spawnLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "SPAWN args=%s\n", strings.Join(cliArgs, " | "))
			_ = f.Close()
		}
	}

	emitJSON := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	failTurn := func(msg string) {
		emitJSON(map[string]any{
			"type":        "result",
			"subtype":     "error",
			"is_error":    true,
			"session_id":  "claude-e2e-sess-42",
			"result":      msg,
			"stop_reason": "error",
		})
		os.Exit(1)
	}

	// Verify host-safe CLI flags and locate --mcp-config <workdir>/mcp.json.
	var mcpConfigPath string
	var hasStrictMCP, hasDontAsk, hasAllowedTools bool
	for i := 0; i < len(cliArgs); i++ {
		arg := cliArgs[i]
		if strings.HasPrefix(arg, "--dangerously-") {
			failTurn("forbidden flag passed to claude: " + arg)
		}
		switch arg {
		case "--mcp-config":
			if i+1 < len(cliArgs) {
				mcpConfigPath = cliArgs[i+1]
			}
		case "--strict-mcp-config":
			hasStrictMCP = true
		case "--permission-mode":
			if i+1 < len(cliArgs) && cliArgs[i+1] == "dontAsk" {
				hasDontAsk = true
			}
		case "--allowedTools":
			if i+1 < len(cliArgs) && strings.Contains(cliArgs[i+1], "mcp__litchi_workflow__*") {
				hasAllowedTools = true
			}
		}
	}
	if !hasStrictMCP || !hasDontAsk || !hasAllowedTools {
		failTurn(fmt.Sprintf("missing expected host-safe flags (strict=%v dontAsk=%v allowed=%v): %v",
			hasStrictMCP, hasDontAsk, hasAllowedTools, cliArgs))
	}
	if mcpConfigPath == "" {
		mcpConfigPath = "mcp.json"
	}

	mcpRaw, err := os.ReadFile(mcpConfigPath)
	if err != nil {
		failTurn("read mcp.json: " + err.Error())
	}
	var mcpDoc struct {
		MCPServers map[string]struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpRaw, &mcpDoc); err != nil {
		failTurn("decode mcp.json: " + err.Error())
	}
	srvCfg, ok := mcpDoc.MCPServers[chat.MCPServerName]
	if !ok || srvCfg.Type != "http" || !strings.HasPrefix(srvCfg.URL, "http://127.0.0.1:") {
		failTurn(fmt.Sprintf("invalid litchi_workflow entry in mcp.json: %+v", mcpDoc))
	}
	mcpURL := srvCfg.URL

	httpClient := &http.Client{Timeout: 10 * time.Second}
	callRPC := func(method string, id any, params any) (map[string]any, error) {
		payload := map[string]any{
			"jsonrpc": "2.0",
			"method":  method,
		}
		if id != nil {
			payload["id"] = id
		}
		if params != nil {
			payload["params"] = params
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		resp, err := httpClient.Post(mcpURL, "application/json", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if id == nil {
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusAccepted || len(bytes.TrimSpace(raw)) != 0 {
				return nil, fmt.Errorf("notification %s status=%d body=%q, want 202 empty", method, resp.StatusCode, string(raw))
			}
			return map[string]any{}, nil
		}
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("RPC %s status=%d body=%s", method, resp.StatusCode, string(raw))
		}
		var decoded map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
			return nil, err
		}
		if rpcErr, hasErr := decoded["error"]; hasErr && rpcErr != nil {
			return nil, fmt.Errorf("RPC %s protocol error: %+v", method, rpcErr)
		}
		return decoded, nil
	}

	callTool := func(id int, name string, args map[string]any) (string, bool, error) {
		out, err := callRPC("tools/call", id, map[string]any{
			"name":      name,
			"arguments": args,
		})
		if err != nil {
			return "", true, err
		}
		resMap, _ := out["result"].(map[string]any)
		isErr, _ := resMap["isError"].(bool)
		var text string
		if contentArr, ok := resMap["content"].([]any); ok && len(contentArr) > 0 {
			if first, ok := contentArr[0].(map[string]any); ok {
				text, _ = first["text"].(string)
			}
		}
		return text, isErr, nil
	}

	emitJSON(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": "claude-e2e-sess-42",
		"model":      "claude-sonnet-4-20250514",
	})

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	turn := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var userEnv struct {
			Type    string `json:"type"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &userEnv); err != nil {
			failTurn("unmarshal stdin turn: " + err.Error())
		}
		turn++

		if turn == 1 {
			// 1. MCP Handshake + tools/list over loopback Streamable HTTP.
			initOut, err := callRPC("initialize", 1, map[string]any{
				"protocolVersion": "2025-03-26",
				"clientInfo":      map[string]any{"name": "claude-code-mock", "version": "1.0.0"},
			})
			if err != nil {
				failTurn("MCP initialize failed: " + err.Error())
			}
			initRes, _ := initOut["result"].(map[string]any)
			srvInfo, _ := initRes["serverInfo"].(map[string]any)
			if srvInfo["name"] != chat.MCPServerName {
				failTurn(fmt.Sprintf("unexpected MCP serverInfo: %+v", srvInfo))
			}

			if _, err := callRPC("notifications/initialized", nil, map[string]any{}); err != nil {
				failTurn("MCP notifications/initialized failed: " + err.Error())
			}

			listOut, err := callRPC("tools/list", 2, nil)
			if err != nil {
				failTurn("MCP tools/list failed: " + err.Error())
			}
			listRes, _ := listOut["result"].(map[string]any)
			toolsArr, _ := listRes["tools"].([]any)
			if len(toolsArr) != 8 {
				failTurn(fmt.Sprintf("expected 8 MCP tools from tools/list, got %d", len(toolsArr)))
			}

			// Stream thinking delta.
			emitJSON(map[string]any{
				"type": "stream_event",
				"event": map[string]any{
					"type": "content_block_delta",
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": "Lendo contexto do fluxo 10-incidents via MCP loopback...",
					},
				},
			})

			// 2. Call workflow_get_context.
			emitJSON(map[string]any{
				"type":       "assistant",
				"session_id": "claude-e2e-sess-42",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":  "tool_use",
							"id":    "toolu_ctx_1",
							"name":  "mcp__litchi_workflow__workflow_get_context",
							"input": map[string]any{},
						},
					},
				},
			})
			ctxText, isErr, err := callTool(3, "mcp__litchi_workflow__workflow_get_context", map[string]any{})
			if err != nil || isErr || !strings.Contains(ctxText, "10-incidents") {
				failTurn(fmt.Sprintf("workflow_get_context err=%v isErr=%v body=%s", err, isErr, ctxText))
			}
			emitJSON(map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":        "tool_result",
							"tool_use_id": "toolu_ctx_1",
							"content":     `{"flow_id":"10-incidents"}`,
							"is_error":    false,
						},
					},
				},
			})

			// 3. Call workflow_apply_draft (adds n_e2e_outbox at (0,0) for topological auto-layout).
			updatedYAML := `
id: 10-incidents
name: "Incidents & Engineering Escalation"
enabled: true
priority: 10
nodes:
  - id: n_trigger
    type: trigger
    label: "Incident Channels"
    position: { x: 80, y: 200 }
    config:
      workspaces: ["*"]
      channel_kinds: ["public_channel", "private_channel"]
      channels: ["#incidents", "#alerts"]
      require_mention: false
      ignore_self_last_message: true
  - id: n_gate_engage
    type: gate
    label: "Immediate Incident Gate"
    position: { x: 360, y: 200 }
    config:
      all: []
  - id: n_e2e_outbox
    type: outbox
    label: "E2E Auto-Layout Outbox"
    position: { x: 0, y: 0 }
    config:
      default_policy: "oversee"
edges:
  - { id: e1, from: n_trigger, to: n_gate_engage }
  - { id: e_e2e_out, from: n_gate_engage, to: n_e2e_outbox }
`
			emitJSON(map[string]any{
				"type":       "assistant",
				"session_id": "claude-e2e-sess-42",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":  "tool_use",
							"id":    "toolu_draft_2",
							"name":  "mcp__litchi_workflow__workflow_apply_draft",
							"input": map[string]any{"raw_yaml": updatedYAML},
						},
					},
				},
			})
			draftText, isErr, err := callTool(4, "mcp__litchi_workflow__workflow_apply_draft", map[string]any{
				"raw_yaml": updatedYAML,
			})
			if err != nil || isErr {
				failTurn(fmt.Sprintf("workflow_apply_draft err=%v isErr=%v body=%s", err, isErr, draftText))
			}
			emitJSON(map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":        "tool_result",
							"tool_use_id": "toolu_draft_2",
							"content":     draftText,
							"is_error":    false,
						},
					},
				},
			})

			// 4. Call workflow_simulate over loopback HTTP.
			simArgs := map[string]any{
				"test_input": map[string]any{
					"channel_name":  "incidents",
					"channel_kind":  "public_channel",
					"author_name":   "Marina",
					"text":          "P0 outage: 502 spike on checkout-api after deploy!",
					"mentions_self": true,
				},
				"run_agents": false,
			}
			emitJSON(map[string]any{
				"type":       "assistant",
				"session_id": "claude-e2e-sess-42",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":  "tool_use",
							"id":    "toolu_sim_3",
							"name":  "mcp__litchi_workflow__workflow_simulate",
							"input": simArgs,
						},
					},
				},
			})
			simText, isErr, err := callTool(5, "mcp__litchi_workflow__workflow_simulate", simArgs)
			if err != nil || isErr {
				failTurn(fmt.Sprintf("workflow_simulate err=%v isErr=%v body=%s", err, isErr, simText))
			}
			emitJSON(map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":        "tool_result",
							"tool_use_id": "toolu_sim_3",
							"content":     simText,
							"is_error":    false,
						},
					},
				},
			})

			// 5. Stream assistant text_delta chunks + full assistant block (verifying delta deduplication) + result.
			fullReply := "Fluxo atualizado com n_e2e_outbox e simulado com sucesso!"
			for _, chunk := range []string{"Fluxo atualizado ", "com n_e2e_outbox ", "e simulado com sucesso!"} {
				emitJSON(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type": "content_block_delta",
						"delta": map[string]any{
							"type": "text_delta",
							"text": chunk,
						},
					},
				})
			}
			emitJSON(map[string]any{
				"type":       "assistant",
				"session_id": "claude-e2e-sess-42",
				"message": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fullReply},
					},
				},
			})
			emitJSON(map[string]any{
				"type":        "result",
				"subtype":     "success",
				"is_error":    false,
				"session_id":  "claude-e2e-sess-42",
				"result":      fullReply,
				"stop_reason": "end_turn",
			})
		} else {
			// Turn 2: verify manual canvas edit note (<canvas_update>) and live draft sync over the same process.
			if !strings.Contains(userEnv.Message.Content, "<canvas_update>") {
				failTurn("expected <canvas_update> note in turn 2 prompt, got: " + userEnv.Message.Content)
			}
			ctxText, isErr, err := callTool(6, "workflow_get_context", map[string]any{})
			if err != nil || isErr || !strings.Contains(ctxText, "Manual User Rename") {
				failTurn(fmt.Sprintf("turn 2 workflow_get_context missing manual rename: err=%v isErr=%v body=%s", err, isErr, ctxText))
			}
			reply2 := "Confirmado: edição manual sincronizada no turno 2!"
			for _, chunk := range []string{"Confirmado: ", "edição manual sincronizada no turno 2!"} {
				emitJSON(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type": "content_block_delta",
						"delta": map[string]any{
							"type": "text_delta",
							"text": chunk,
						},
					},
				})
			}
			emitJSON(map[string]any{
				"type":        "result",
				"subtype":     "success",
				"is_error":    false,
				"session_id":  "claude-e2e-sess-42",
				"result":      reply2,
				"stop_reason": "end_turn",
			})
		}
	}
	os.Exit(0)
}

func TestBrainChatRealHarnessRegistryLoopbackMCPAndWebSocketE2E(t *testing.T) {
	tmpDir := t.TempDir()
	brainDir := filepath.Join(tmpDir, "brain-e2e")
	fakeHome := filepath.Join(tmpDir, "home")

	// Seed sentinel global host configs to prove internal/harness mutates zero global user files.
	sentinels := map[string]string{
		filepath.Join(fakeHome, ".codex", "config.toml"):                "# GLOBAL CODEX SENTINEL\n",
		filepath.Join(fakeHome, ".gemini", "AGENTS.md"):                 "# GLOBAL GEMINI AGENTS SENTINEL\n",
		filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json"): "{\"mcpServers\":{}}\n",
		filepath.Join(fakeHome, ".claude", ".credentials.json"):         "{\"claudeAiOauth\":{\"accessToken\":\"tok\"}}\n",
	}
	for p, content := range sentinels {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write sentinel %s: %v", p, err)
		}
	}
	defer func() {
		for p, want := range sentinels {
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read sentinel %s: %v", p, err)
			}
			if string(got) != want {
				t.Fatalf("global host file %s was mutated!\ngot:\n%s\nwant:\n%s", p, string(got), want)
			}
		}
	}()

	spawnLog := filepath.Join(tmpDir, "claude-spawn.log")
	fakeClaudeBin := writeFakeClaudeE2EScript(t, tmpDir, spawnLog)

	reg := harness.NewRegistry(nil)
	reg.HomeDir = fakeHome
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessClaude: fakeClaudeBin,
	}

	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)
	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin

	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        brainDir,
		WorkspaceBridge: &fakeServerWorkspaceBridge{},
		SlackClient:     slackCli,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
		ChatProvider:    chat.NewHarnessProvider(reg),
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	origFlowOnDisk, err := mod.Workspace().GetFlow("10-incidents")
	if err != nil {
		t.Fatalf("GetFlow(10-incidents): %v", err)
	}

	httpSrv := httptest.NewServer(h.Handler())
	defer httpSrv.Close()

	doHTTPJSON := func(method, path string, reqBody any, wantStatus int, dst any) {
		t.Helper()
		var body io.Reader
		if reqBody != nil {
			b, mErr := json.Marshal(reqBody)
			if mErr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, mErr)
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, httpSrv.URL+path, body)
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, path, err)
		}
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := httpSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s %s status=%d, want %d; body=%s", method, path, resp.StatusCode, wantStatus, string(raw))
		}
		if dst != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				t.Fatalf("decode %s %s (%s): %v", method, path, string(raw), err)
			}
		}
	}

	// 1. Verify GET /api/v1/brain/config surfaces harness.Registry detection via HarnessProvider.
	var cfgResp brainserver.BrainConfigResponse
	doHTTPJSON(http.MethodGet, "/api/v1/brain/config", nil, http.StatusOK, &cfgResp)
	var foundClaude *chat.HarnessInfo
	for i := range cfgResp.Harnesses {
		if cfgResp.Harnesses[i].ID == harness.HarnessClaude {
			foundClaude = &cfgResp.Harnesses[i]
			break
		}
	}
	if foundClaude == nil || !foundClaude.Installed || !foundClaude.Ready || foundClaude.Protocol != "stream-json" {
		t.Fatalf("expected ready stream-json claude harness in BrainConfigResponse, got: %+v", cfgResp.Harnesses)
	}

	// 2. Dial real WebSocket stream /ws/v1/brain/events.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws/v1/brain/events"
	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/v1/brain/events: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "")

	eventsCh := make(chan brainserver.BrainChatStreamEvent, 256)
	go func() {
		for {
			_, frame, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			var env brainserver.BrainStreamEnvelope
			if json.Unmarshal(frame, &env) == nil && env.Kind == "chat_event" && env.ChatEvent != nil {
				eventsCh <- *env.ChatEvent
			}
		}
	}()

	// 3. POST /api/v1/brain/chat/sessions -> 201 Created.
	var createResp struct {
		Session  brainstore.ChatSession   `json:"session"`
		Messages []brainstore.ChatMessage `json:"messages"`
	}
	doHTTPJSON(http.MethodPost, "/api/v1/brain/chat/sessions", map[string]any{
		"flow_id": "10-incidents",
		"title":   "Real Harness E2E",
		"harness": "claude",
		"model":   "claude-sonnet-4-20250514",
	}, http.StatusCreated, &createResp)
	sessID := createResp.Session.ID
	if sessID == "" || createResp.Session.Harness != "claude" {
		t.Fatalf("unexpected created session: %+v", createResp.Session)
	}

	// 4. POST /api/v1/brain/chat/sessions/{id}/messages -> 202 Accepted.
	doHTTPJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+sessID+"/messages",
		map[string]any{
			"content": "Adicione um outbox ao fluxo #incidents e valide com uma simulação P0.",
		},
		http.StatusAccepted,
		nil,
	)

	// 5. Collect live WebSocket events until turn_complete.
	var (
		sawTurnStarted bool
		sawThought     bool
		sawToolCall    bool
		sawToolResult  bool
		draftEv        *brainserver.BrainChatStreamEvent
		simEv          *brainserver.BrainChatStreamEvent
		completeEv     *brainserver.BrainChatStreamEvent
		deltaBuf       strings.Builder
	)
	for completeEv == nil {
		select {
		case ev := <-eventsCh:
			if ev.SessionID != sessID {
				continue
			}
			switch ev.Type {
			case "turn_started":
				sawTurnStarted = true
			case "thought_delta":
				if strings.Contains(ev.Delta, "10-incidents") {
					sawThought = true
				}
			case "tool_call":
				sawToolCall = true
			case "tool_result":
				sawToolResult = true
			case "draft_updated":
				evCopy := ev
				draftEv = &evCopy
			case "simulation_completed":
				evCopy := ev
				simEv = &evCopy
			case "assistant_delta":
				deltaBuf.WriteString(ev.Delta)
			case "error":
				t.Fatalf("unexpected chat_event error on turn 1: %s", ev.Error)
			case "turn_complete":
				evCopy := ev
				completeEv = &evCopy
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for turn 1 turn_complete over WebSocket")
		}
	}

	if !sawTurnStarted || !sawThought || !sawToolCall || !sawToolResult {
		t.Fatalf("missing expected WS events (started=%v thought=%v tool_call=%v tool_result=%v)",
			sawTurnStarted, sawThought, sawToolCall, sawToolResult)
	}
	if draftEv == nil || draftEv.DraftFlow == nil || draftEv.DraftDiff == nil {
		t.Fatalf("expected draft_updated WS event with DraftFlow & DraftDiff, got: %+v", draftEv)
	}
	foundAddedDiff := false
	for _, id := range draftEv.DraftDiff.AddedNodeIDs {
		if id == "n_e2e_outbox" {
			foundAddedDiff = true
			break
		}
	}
	if !foundAddedDiff {
		t.Fatalf("expected n_e2e_outbox in DraftDiff.AddedNodeIDs, got: %+v", draftEv.DraftDiff)
	}
	var addedOutbox *workspace.NodeSpec
	for i := range draftEv.DraftFlow.Nodes {
		if draftEv.DraftFlow.Nodes[i].ID == "n_e2e_outbox" {
			addedOutbox = &draftEv.DraftFlow.Nodes[i]
			break
		}
	}
	if addedOutbox == nil || (addedOutbox.Position.X == 0 && addedOutbox.Position.Y == 0) {
		t.Fatalf("expected n_e2e_outbox auto-positioned at non-zero coordinates, got: %+v", addedOutbox)
	}

	if simEv == nil || simEv.Simulation == nil || simEv.Simulation.Run == nil {
		t.Fatalf("expected simulation_completed WS event, got: %+v", simEv)
	}
	if simEv.Simulation.Run.Mode != brainstore.FlowRunModeDryRun || len(simEv.Simulation.Run.NodeTraces) != 3 {
		t.Fatalf("unexpected simulation run payload: %+v", simEv.Simulation.Run)
	}

	const wantTurn1Reply = "Fluxo atualizado com n_e2e_outbox e simulado com sucesso!"
	if got := deltaBuf.String(); got != wantTurn1Reply {
		t.Fatalf("WebSocket assistant_delta = %q, want non-duplicated %q", got, wantTurn1Reply)
	}
	if completeEv.Session == nil || completeEv.Session.ExternalSessionID != "claude-e2e-sess-42" {
		t.Fatalf("expected persisted ExternalSessionID=claude-e2e-sess-42, got: %+v", completeEv.Session)
	}

	// 6. Send Turn 2 with a manual user canvas edit over the same persistent Claude subprocess.
	manualDraft := *draftEv.DraftFlow
	manualDraft.Nodes = append([]workspace.NodeSpec(nil), draftEv.DraftFlow.Nodes...)
	for i := range manualDraft.Nodes {
		if manualDraft.Nodes[i].ID == "n_e2e_outbox" {
			manualDraft.Nodes[i].Label = "Manual User Rename"
		}
	}
	nextRev := completeEv.Session.DraftRev + 1

	doHTTPJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+sessID+"/messages",
		map[string]any{
			"content":    "Confirme o novo nome que editei manualmente no canvas.",
			"draft_flow": manualDraft,
			"draft_rev":  nextRev,
		},
		http.StatusAccepted,
		nil,
	)

	var (
		turn2Complete *brainserver.BrainChatStreamEvent
		turn2Deltas   strings.Builder
	)
	for turn2Complete == nil {
		select {
		case ev := <-eventsCh:
			if ev.SessionID != sessID {
				continue
			}
			switch ev.Type {
			case "assistant_delta":
				turn2Deltas.WriteString(ev.Delta)
			case "error":
				t.Fatalf("unexpected chat_event error on turn 2: %s", ev.Error)
			case "turn_complete":
				evCopy := ev
				turn2Complete = &evCopy
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for turn 2 turn_complete over WebSocket")
		}
	}
	if got := turn2Deltas.String(); got != "Confirmado: edição manual sincronizada no turno 2!" {
		t.Fatalf("unexpected turn 2 assistant text: %q", got)
	}

	// Verify only 1 Claude OS process was spawned across both turns (persistent stream-json session).
	spawnBytes, err := os.ReadFile(spawnLog)
	if err != nil {
		t.Fatalf("read spawnLog: %v", err)
	}
	if spawns := strings.Count(string(spawnBytes), "SPAWN "); spawns != 1 {
		t.Fatalf("expected persistent Claude process spawned once across 2 turns, got %d spawns:\n%s", spawns, string(spawnBytes))
	}

	// Verify production flow YAML on disk was NEVER overwritten by draft edits.
	afterFlowOnDisk, err := mod.Workspace().GetFlow("10-incidents")
	if err != nil {
		t.Fatalf("GetFlow(10-incidents) after chat turns: %v", err)
	}
	if afterFlowOnDisk.RawYAML != origFlowOnDisk.RawYAML {
		t.Fatalf("expected production 10-incidents.yaml on disk untouched by draft edits")
	}

	// Verify GET /api/v1/brain/chat/sessions/{id} persisted all 4 messages (2 user + 2 assistant).
	var detailResp struct {
		Session  brainstore.ChatSession   `json:"session"`
		Messages []brainstore.ChatMessage `json:"messages"`
	}
	doHTTPJSON(http.MethodGet, "/api/v1/brain/chat/sessions/"+sessID, nil, http.StatusOK, &detailResp)
	if len(detailResp.Messages) != 4 {
		t.Fatalf("expected 4 persisted messages, got %d", len(detailResp.Messages))
	}
	if len(detailResp.Messages[1].ToolCalls) < 3 || detailResp.Messages[1].DraftDiff == nil {
		t.Fatalf("expected persisted tool calls and DraftDiff on turn 1 assistant message, got: %+v", detailResp.Messages[1])
	}
}

func TestBrainServerDefaultAttachWiresHarnessRegistryWithVaultLookup(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)
	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin

	// Attach with ChatProvider == nil && AgentRunner == nil (exact production litchi-server path).
	if _, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:    filepath.Join(tmpDir, "brain-default"),
		SlackClient: slackCli,
	}); err != nil {
		t.Fatalf("attach brain server with default harness wiring: %v", err)
	}

	// Store ANTHROPIC_API_KEY in Hub Vault and verify harness.Registry discovers it via lookupSecretSync!
	secretBody, _ := json.Marshal(map[string]any{
		"key":   "ANTHROPIC_API_KEY",
		"value": "sk-ant-vault-default-wiring-test",
	})
	secReq := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", bytes.NewReader(secretBody))
	secReq.Header.Set("Content-Type", "application/json")
	secRec := httptest.NewRecorder()
	h.Handler().ServeHTTP(secRec, secReq)
	if secRec.Code != http.StatusCreated && secRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/secrets status=%d body=%s", secRec.Code, secRec.Body.String())
	}

	cfgReq := httptest.NewRequest(http.MethodGet, "/api/v1/brain/config", nil)
	cfgRec := httptest.NewRecorder()
	h.Handler().ServeHTTP(cfgRec, cfgReq)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/brain/config status=%d body=%s", cfgRec.Code, cfgRec.Body.String())
	}

	var cfgResp brainserver.BrainConfigResponse
	if err := json.Unmarshal(cfgRec.Body.Bytes(), &cfgResp); err != nil {
		t.Fatalf("decode BrainConfigResponse: %v", err)
	}

	seen := make(map[string]chat.HarnessInfo, len(cfgResp.Harnesses))
	for _, info := range cfgResp.Harnesses {
		seen[info.ID] = info
	}
	for _, mustID := range []string{
		harness.HarnessAgy,
		harness.HarnessClaude,
		harness.HarnessCodex,
		harness.HarnessOpenCode,
		harness.HarnessAnthropicAPI,
	} {
		if _, ok := seen[mustID]; !ok {
			t.Fatalf("expected harness %q in default BrainConfigResponse, got: %+v", mustID, cfgResp.Harnesses)
		}
	}
	antAPI := seen[harness.HarnessAnthropicAPI]
	if !antAPI.Ready || antAPI.Protocol != "http-api" || antAPI.AuthSource != "vault:ANTHROPIC_API_KEY" {
		t.Fatalf("expected anthropic_api ready from Vault, got: %+v", antAPI)
	}
}
