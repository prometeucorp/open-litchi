package chat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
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
