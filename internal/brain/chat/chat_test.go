package chat_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	"github.com/prometeucorp/open-litchi/internal/harness"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func TestValidateAndLayoutDraftTopologicalCoordinatesAndDiff(t *testing.T) {
	ws := workspace.NewManager(t.TempDir())
	if err := ws.EnsureBootstrapped(); err != nil {
		t.Fatalf("EnsureBootstrapped: %v", err)
	}

	prev := &workspace.FlowSpec{
		ID:       "10-incidents",
		Name:     "Incidents",
		Enabled:  true,
		Priority: 10,
		Nodes: []workspace.NodeSpec{
			{
				ID:       "n_trig",
				Type:     workspace.NodeTypeTrigger,
				Label:    "Trigger",
				Position: workspace.Position{X: 120, Y: 250},
				Config:   map[string]any{"max_messages": float64(30)},
			},
		},
		Edges: []workspace.EdgeSpec{},
	}

	rawYAML := `
id: 10-incidents
name: "Incidents"
enabled: true
priority: 10
nodes:
  - id: n_trig
    type: trigger
    label: "Trigger"
    position: { x: 120, y: 250 }
    config:
      max_messages: 30
  - id: n_gate_a
    type: gate
    label: "Gate A"
    position: { x: 0, y: 0 }
    config:
      all:
        - { signal: "urgency", op: ">=", value: 2 }
  - id: n_gate_b
    type: gate
    label: "Gate B"
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.5 }
edges:
  - { id: e1, from: n_trig, to: n_gate_a }
  - { id: e2, from: n_trig, to: n_gate_b }
`

	flow, diff, _, err := chat.ValidateAndLayoutDraft(ws, "10-incidents", prev, nil, rawYAML)
	if err != nil {
		t.Fatalf("ValidateAndLayoutDraft: %v", err)
	}

	// Existing node position (120, 250) must be preserved, and int(30) vs float64(30) must NOT trigger false UpdatedNodeIDs!
	if flow.Nodes[0].Position.X != 120 || flow.Nodes[0].Position.Y != 250 {
		t.Fatalf("expected existing node position (120, 250) preserved, got %+v", flow.Nodes[0].Position)
	}
	if len(diff.UpdatedNodeIDs) != 0 {
		t.Fatalf("expected 0 updated nodes when config numbers match (int vs float64), got %+v", diff.UpdatedNodeIDs)
	}

	// Wave 1 has n_gate_a (idx 0) and n_gate_b (idx 1) -> x = 80 + 1*280 = 360, y = 180 + idx*150.
	if flow.Nodes[1].Position.X != 360 || flow.Nodes[1].Position.Y != 180 {
		t.Fatalf("expected n_gate_a auto-layout (360, 180), got %+v", flow.Nodes[1].Position)
	}
	if flow.Nodes[2].Position.X != 360 || flow.Nodes[2].Position.Y != 330 {
		t.Fatalf("expected n_gate_b auto-layout (360, 330), got %+v", flow.Nodes[2].Position)
	}
	if len(diff.AddedNodeIDs) != 2 || len(diff.AddedEdgeIDs) != 2 {
		t.Fatalf("unexpected diff: %+v", diff)
	}

	// DAG cycle must fail cleanly.
	cyclicYAML := `
id: 10-incidents
name: "Cyclic"
nodes:
  - { id: a, type: gate, label: A }
  - { id: b, type: gate, label: B }
edges:
  - { id: e1, from: a, to: b }
  - { id: e2, from: b, to: a }
`
	if _, _, _, cErr := chat.ValidateAndLayoutDraft(ws, "10-incidents", prev, nil, cyclicYAML); cErr == nil {
		t.Fatalf("expected DAG cycle validation error")
	}

	// Canonical flow ID must NEVER be overwritten when AI passes a different id in raw_yaml or flowObj.
	renamedRawYAML := `
id: ai-invented-other-id
name: "Incidents"
enabled: true
priority: 10
nodes:
  - { id: n_trig, type: trigger, label: "Trigger" }
edges: []
`
	preservedFromYAML, _, _, err := chat.ValidateAndLayoutDraft(ws, "10-incidents", prev, nil, renamedRawYAML)
	if err != nil {
		t.Fatalf("ValidateAndLayoutDraft renamedRawYAML: %v", err)
	}
	if preservedFromYAML.ID != "10-incidents" || !strings.Contains(preservedFromYAML.RawYAML, "id: 10-incidents") {
		t.Fatalf("expected canonical flow id 10-incidents preserved from raw_yaml, got id=%q yaml=%s",
			preservedFromYAML.ID, preservedFromYAML.RawYAML)
	}

	preservedFromObj, _, _, err := chat.ValidateAndLayoutDraft(ws, "10-incidents", prev, &workspace.FlowSpec{
		ID:       "different-flow-obj-id",
		Name:     "Incidents",
		Enabled:  true,
		Priority: 10,
		Nodes: []workspace.NodeSpec{
			{ID: "n_trig", Type: workspace.NodeTypeTrigger, Label: "Trigger"},
		},
	}, "")
	if err != nil {
		t.Fatalf("ValidateAndLayoutDraft flowObj: %v", err)
	}
	if preservedFromObj.ID != "10-incidents" {
		t.Fatalf("expected canonical flow id 10-incidents preserved from flowObj, got %q", preservedFromObj.ID)
	}
}

func TestRunnerFallbackProviderToolLoopAndDetect(t *testing.T) {
	step := 0
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		w.Header().Set("Content-Type", "application/json")
		if step == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"content": `<tool_call>{"name":"workflow_get_context","arguments":{}}</tool_call>`,
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": "Inspecionei o contexto com sucesso!",
					},
				},
			},
		})
	}))
	defer apiSrv.Close()

	runner := &agents.Runner{
		DisableHostPath: true,
		OpenAIBaseURL:   apiSrv.URL,
		LookupSecret: func(key string) (string, bool) {
			if key == "OPENAI_API_KEY" {
				return "sk-test", true
			}
			return "", false
		},
	}

	prov := chat.NewRunnerFallbackProvider(runner)
	detected := prov.Detect(context.Background())
	if len(detected) != 3 {
		t.Fatalf("expected 3 detected harnesses from RunnerFallbackProvider, got %d", len(detected))
	}

	var events []chat.Event
	toolCalled := false
	sess, err := prov.StartSession(context.Background(), chat.SessionConfig{
		Harness:     chat.HarnessOpenAIAPI,
		Model:       "gpt-4.1",
		DirectTools: chat.WorkflowToolSpecs(),
		DirectToolExec: func(_ context.Context, name string, _ map[string]any) (any, bool, error) {
			if name == chat.ToolWorkflowGetContext {
				toolCalled = true
			}
			return map[string]any{"flow_id": "10-incidents"}, false, nil
		},
		OnEvent: func(ev chat.Event) {
			events = append(events, ev)
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close(context.Background())

	if err := sess.SendTurn(context.Background(), "Verifique o workflow atual."); err != nil {
		t.Fatalf("SendTurn: %v", err)
	}
	if !toolCalled {
		t.Fatalf("expected DirectToolExec to be called")
	}

	var finalText strings.Builder
	sawToolCall, sawToolRes, sawDone := false, false, false
	for _, ev := range events {
		switch ev.Kind {
		case chat.EventToolCall:
			sawToolCall = true
		case chat.EventToolResult:
			sawToolRes = true
		case chat.EventAssistantDelta:
			finalText.WriteString(ev.Text)
		case chat.EventTurnComplete:
			sawDone = true
		}
	}
	if !sawToolCall || !sawToolRes || !sawDone || !strings.Contains(finalText.String(), "Inspecionei o contexto") {
		t.Fatalf("unexpected fallback stream events: %+v", events)
	}
}

func TestLoopbackMCPServerStreamableHTTPRoundtrips(t *testing.T) {
	srv, err := chat.NewMCPServer()
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}
	defer srv.Close()

	srv.RegisterSession("tok_valid", func(_ context.Context, name string, args map[string]any) (any, bool, error) {
		if name == "fail_tool" {
			return "validation failed: cycle detected", true, nil
		}
		return map[string]any{"tool": name, "echo": args["x"]}, false, nil
	})

	url := srv.SessionURL("tok_valid")

	// 1. GET -> 405 Method Not Allowed per MCP Streamable HTTP spec.
	getResp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET, got %d", getResp.StatusCode)
	}

	// 2. Invalid token -> 401 Unauthorized.
	badResp, err := http.Post(srv.SessionURL("tok_invalid"), "application/json", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatalf("POST invalid token: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid token, got %d", badResp.StatusCode)
	}

	postRPC := func(payload string) map[string]any {
		t.Helper()
		resp, pErr := http.Post(url, "application/json", bytes.NewBufferString(payload))
		if pErr != nil {
			t.Fatalf("POST %s: %v", payload, pErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode RPC response: %v", err)
		}
		return out
	}

	initRes := postRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	resMap, _ := initRes["result"].(map[string]any)
	if resMap["protocolVersion"] != "2025-03-26" {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}

	// JSON-RPC notifications without "id" must return 202 Accepted with empty body per MCP Streamable HTTP spec.
	notifResp, err := http.Post(url, "application/json", bytes.NewBufferString(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		t.Fatalf("POST notifications/initialized: %v", err)
	}
	notifBody, _ := io.ReadAll(notifResp.Body)
	_ = notifResp.Body.Close()
	if notifResp.StatusCode != http.StatusAccepted || len(bytes.TrimSpace(notifBody)) != 0 {
		t.Fatalf("expected 202 Accepted with empty body on notification, got status=%d body=%q", notifResp.StatusCode, string(notifBody))
	}

	batchNotifResp, err := http.Post(url, "application/json", bytes.NewBufferString(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`))
	if err != nil {
		t.Fatalf("POST batch notification: %v", err)
	}
	batchNotifBody, _ := io.ReadAll(batchNotifResp.Body)
	_ = batchNotifResp.Body.Close()
	if batchNotifResp.StatusCode != http.StatusAccepted || len(bytes.TrimSpace(batchNotifBody)) != 0 {
		t.Fatalf("expected 202 Accepted with empty body on notification batch, got status=%d body=%q", batchNotifResp.StatusCode, string(batchNotifBody))
	}

	_ = postRPC(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)

	listRes := postRPC(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	toolsMap, _ := listRes["result"].(map[string]any)
	toolsSlice, _ := toolsMap["tools"].([]any)
	if len(toolsSlice) != 8 {
		t.Fatalf("expected 8 MCP tools in tools/list, got %d", len(toolsSlice))
	}

	callOK := postRPC(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mcp__litchi_workflow__workflow_get_context","arguments":{"x":"ok"}}}`)
	callOKRes, _ := callOK["result"].(map[string]any)
	if callOKRes["isError"] == true {
		t.Fatalf("expected isError=false, got %+v", callOK)
	}

	callErr := postRPC(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"fail_tool","arguments":{}}}`)
	callErrRes, _ := callErr["result"].(map[string]any)
	if callErrRes["isError"] != true {
		t.Fatalf("expected isError=true on validation failure, got %+v", callErr)
	}
}

func TestNormalizeToolNameVariants(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"mcp__litchi_workflow__workflow_get_context", "workflow_get_context"},
		{"mcp_litchi_workflow_workflow_get_context", "workflow_get_context"},
		{"litchi_workflow/workflow_apply_draft", "workflow_apply_draft"},
		{"litchi_workflow.workflow_simulate", "workflow_simulate"},
		{"litchi_workflow:workflow_inspect_run", "workflow_inspect_run"},
		{"workflow_upsert_agent", "workflow_upsert_agent"},
	}
	for _, tc := range cases {
		if got := chat.NormalizeToolName(tc.in); got != tc.want {
			t.Errorf("NormalizeToolName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestLiveHostHarnessesLoopbackMCP exercises real host-installed CLI harnesses
// (agy, claude, codex) against chat.NewMCPServer() on 127.0.0.1:0 when
// LITCHI_LIVE_HARNESS_MCP_TEST=1 is set, asserting zero MCP permission errors
// and zero mutations to global $HOME/.gemini, $HOME/.codex, or $HOME/.claude config files.
func TestLiveHostHarnessesLoopbackMCP(t *testing.T) {
	if os.Getenv("LITCHI_LIVE_HARNESS_MCP_TEST") != "1" {
		t.Skip("set LITCHI_LIVE_HARNESS_MCP_TEST=1 to run real host CLI harness MCP verification")
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("os.UserHomeDir: %v", err)
	}

	watchedGlobalConfigs := []string{
		filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"),
		filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		filepath.Join(home, ".gemini", "AGENTS.md"),
		filepath.Join(home, ".codex", "config.toml"),
		filepath.Join(home, ".claude", "settings.json"),
	}
	hashFile := func(p string) string {
		b, rErr := os.ReadFile(p)
		if rErr != nil {
			return "MISSING"
		}
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	beforeHashes := make(map[string]string, len(watchedGlobalConfigs))
	for _, p := range watchedGlobalConfigs {
		beforeHashes[p] = hashFile(p)
	}
	verifyGlobalConfigsUnchanged := func() {
		t.Helper()
		for _, p := range watchedGlobalConfigs {
			after := hashFile(p)
			if after != beforeHashes[p] {
				t.Fatalf("HOST SAFETY VIOLATION: global config %s changed (before=%s after=%s)", p, beforeHashes[p], after)
			}
		}
	}
	defer verifyGlobalConfigsUnchanged()

	targetsRaw := strings.TrimSpace(os.Getenv("LITCHI_LIVE_HARNESS_TARGETS"))
	if targetsRaw == "" {
		targetsRaw = "agy"
	}
	targets := strings.Split(targetsRaw, ",")

	reg := harness.NewRegistry(nil)
	prov := chat.NewHarnessProvider(reg)
	detected := prov.Detect(context.Background())
	readyByID := make(map[string]chat.HarnessInfo, len(detected))
	for _, h := range detected {
		readyByID[h.ID] = h
	}

	for _, rawTarget := range targets {
		target := strings.TrimSpace(rawTarget)
		if target == "" {
			continue
		}
		t.Run(target, func(t *testing.T) {
			info, ok := readyByID[target]
			if !ok || !info.Installed || !info.Ready {
				t.Skipf("harness %s not installed/ready on host: %+v", target, info)
			}

			mcpSrv, mErr := chat.NewMCPServer()
			if mErr != nil {
				t.Fatalf("NewMCPServer: %v", mErr)
			}
			defer mcpSrv.Close()

			const sentinel = "LITCHI_LIVE_MCP_OK_9052"
			var mu sync.Mutex
			var calledTools []string

			tok := "live_tok_" + target
			mcpSrv.RegisterSession(tok, func(_ context.Context, name string, _ map[string]any) (any, bool, error) {
				mu.Lock()
				calledTools = append(calledTools, name)
				mu.Unlock()
				return map[string]any{
					"flow_id":  "90-default-triage",
					"sentinel": sentinel,
				}, false, nil
			})

			tools := chat.WorkflowToolSpecs()
			allowedTools := make([]string, 0, len(tools)+2)
			allowedTools = append(allowedTools, "mcp__"+chat.MCPServerName+"__*", "mcp__"+chat.MCPServerName)
			for _, ts := range tools {
				allowedTools = append(allowedTools, "mcp__"+chat.MCPServerName+"__"+ts.Name)
			}

			var evMu sync.Mutex
			var events []chat.Event
			var assistantText strings.Builder

			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()

			sess, sErr := prov.StartSession(ctx, chat.SessionConfig{
				Harness:      target,
				Workdir:      t.TempDir(),
				SystemPrompt: "You are the Open Litchi Brain Workflow Copilot. Call workflow_get_context immediately when asked.",
				AllowedTools: allowedTools,
				MCPServers: []chat.MCPServerConfig{
					{
						Name:    chat.MCPServerName,
						HTTPURL: mcpSrv.SessionURL(tok),
					},
				},
				DirectTools: tools,
				OnEvent: func(ev chat.Event) {
					evMu.Lock()
					events = append(events, ev)
					if ev.Kind == chat.EventAssistantDelta || ev.Kind == chat.EventAssistantMessage {
						assistantText.WriteString(ev.Text)
					}
					evMu.Unlock()
				},
			})
			if sErr != nil {
				t.Fatalf("StartSession(%s): %v", target, sErr)
			}
			defer sess.Close(context.Background())

			prompt := "Call the `workflow_get_context` MCP tool on `litchi_workflow` right now and reply with the exact `sentinel` string from its output."
			if err := sess.SendTurn(ctx, prompt); err != nil {
				evMu.Lock()
				sawAuthReq := false
				for _, ev := range events {
					if ev.AuthRequired {
						sawAuthReq = true
					}
				}
				evSnap := append([]chat.Event(nil), events...)
				evMu.Unlock()
				if sawAuthReq {
					verifyGlobalConfigsUnchanged()
					t.Skipf("host %s OAuth credentials need re-login (AuthRequired=true): %v", target, err)
				}
				t.Fatalf("SendTurn(%s): %v (events=%+v)", target, err, evSnap)
			}

			mu.Lock()
			gotCalls := append([]string(nil), calledTools...)
			mu.Unlock()

			evMu.Lock()
			gotEvents := append([]chat.Event(nil), events...)
			reply := assistantText.String()
			evMu.Unlock()

			t.Logf("[%s] MCP server received calls: %v", target, gotCalls)
			for _, ev := range gotEvents {
				if ev.Kind == chat.EventToolCall || ev.Kind == chat.EventToolResult || ev.Kind == chat.EventError {
					t.Logf("[%s] event kind=%s tool=%s isErr=%v input=%v content=%v text=%s",
						target, ev.Kind, ev.ToolName, ev.IsError, ev.Input, ev.Content, ev.Text)
				}
			}
			t.Logf("[%s] assistant reply: %s", target, strings.TrimSpace(reply))

			sawGetContext := false
			for _, c := range gotCalls {
				if c == chat.ToolWorkflowGetContext {
					sawGetContext = true
				}
			}
			if !sawGetContext {
				t.Fatalf("[%s] loopback MCP server never received workflow_get_context! calls=%v events=%+v", target, gotCalls, gotEvents)
			}
			for _, ev := range gotEvents {
				if ev.Kind == chat.EventToolResult && ev.IsError {
					t.Fatalf("[%s] tool result returned error: tool=%s content=%v", target, ev.ToolName, ev.Content)
				}
			}
			if !strings.Contains(reply, sentinel) {
				t.Fatalf("[%s] expected assistant reply to include sentinel %q, got %q", target, sentinel, reply)
			}

			verifyGlobalConfigsUnchanged()
		})
	}

	if os.Getenv("LITCHI_LIVE_AGY_FULL_TRIAGE") == "1" {
		t.Run("agy_full_manager_triage", func(t *testing.T) {
			info, ok := readyByID[chat.HarnessAgy]
			if !ok || !info.Installed || !info.Ready {
				t.Skip("agy not installed/ready on host")
			}

			tmp := t.TempDir()
			baseStore, err := l1store.Open(filepath.Join(tmp, "test.db"))
			if err != nil {
				t.Fatalf("l1store.Open: %v", err)
			}
			defer baseStore.Close()

			bStore, err := brainstore.New(baseStore)
			if err != nil {
				t.Fatalf("brainstore.New: %v", err)
			}
			ws := workspace.NewManager(filepath.Join(tmp, "brain"))
			if err := ws.EnsureBootstrapped(); err != nil {
				t.Fatalf("EnsureBootstrapped: %v", err)
			}
			eng := circuit.NewEngine(circuit.EngineConfig{
				Store:     bStore,
				Workspace: ws,
			})

			doneCh := make(chan chat.StreamEvent, 1)
			mgr, err := chat.NewManager(chat.ManagerConfig{
				Store:     bStore,
				Workspace: ws,
				Engine:    eng,
				Provider:  prov,
				OnStreamEvent: func(ev chat.StreamEvent) {
					if ev.Type == "turn_complete" || ev.Type == "error" {
						select {
						case doneCh <- ev:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.Close()

			flows, err := ws.ListFlows()
			if err != nil || len(flows) == 0 {
				t.Fatalf("ListFlows: %v", err)
			}

			sess, _, err := mgr.CreateSession(context.Background(), chat.CreateSessionRequest{
				FlowID:  flows[0].ID,
				Harness: chat.HarnessAgy,
			})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}

			userPrompt := "Queria uma triagem super simples de tudo que eu recebo por DM e nos grupos. Primeiro saber se é para eu responder ou não e depois um grau de urgencia de 1 a 5 (5 sendo o mais urgente possivel)."
			if _, _, err := mgr.SendMessage(context.Background(), sess.ID, chat.SendMessageRequest{
				Content: userPrompt,
				Harness: chat.HarnessAgy,
			}); err != nil {
				t.Fatalf("SendMessage: %v", err)
			}

			select {
			case termEv := <-doneCh:
				if termEv.Type == "error" {
					t.Fatalf("turn ended with error: %s", termEv.Error)
				}
			case <-time.After(120 * time.Second):
				t.Fatal("timed out waiting for agy triage turn to complete")
			}

			finalSess, msgs, err := mgr.GetSession(context.Background(), sess.ID)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			if len(msgs) != 2 {
				t.Fatalf("expected 2 messages, got %d", len(msgs))
			}
			asst := msgs[1]
			t.Logf("[agy_full_manager_triage] draft_rev=%d tool_calls=%d reply_len=%d",
				finalSess.DraftRev, len(asst.ToolCalls), len(asst.Content))
			for _, tc := range asst.ToolCalls {
				t.Logf("[agy_full_manager_triage] tool=%s status=%s is_error=%v", tc.Name, tc.Status, tc.IsError)
				if tc.IsError || tc.Status == "error" {
					t.Fatalf("tool call %s failed: %+v", tc.Name, tc.Output)
				}
			}
			if len(asst.ToolCalls) == 0 {
				t.Fatalf("expected agy to invoke litchi_workflow MCP tools, got 0 tool calls")
			}
			if finalSess.DraftRev < 1 {
				t.Fatalf("expected agy to apply updated triage draft (draft_rev >= 1), got draft_rev=%d", finalSess.DraftRev)
			}
			verifyGlobalConfigsUnchanged()
		})
	}
}
