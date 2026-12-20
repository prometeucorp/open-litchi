package harness_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/harness"
)

func sampleWorkflowTools() []harness.ToolSpec {
	return []harness.ToolSpec{
		{
			Name:        "workflow_get_context",
			Description: "Returns current draft workflow and available agents.",
			InputSchema: map[string]any{
				"$schema":              "https://json-schema.org/draft/2020-12/schema",
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"include_runs": map[string]any{
						"type":    "boolean",
						"default": true,
					},
				},
			},
		},
		{
			Name:        "workflow_apply_draft",
			Description: "Validates and updates the live canvas draft.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"raw_yaml": map[string]any{"type": "string"},
				},
				"required": []any{"raw_yaml"},
			},
		},
	}
}

func TestHTTPAPIDriverAnthropicMultiTurnAndToolLoop(t *testing.T) {
	var callNum atomic.Int32
	var lastReqMessages []any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-api-key") != "sk-ant-test" {
			http.Error(w, `{"error":{"message":"invalid x-api-key"}}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if msgs, ok := payload["messages"].([]any); ok {
			lastReqMessages = msgs
		}

		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Turn 1, Round 1: thinking + tool_use
			_, _ = w.Write([]byte(`{
				"stop_reason": "tool_use",
				"content": [
					{"type": "thinking", "thinking": "Fetching workflow context first."},
					{"type": "tool_use", "id": "toolu_ctx", "name": "workflow_get_context", "input": {"include_runs": true}}
				]
			}`))
		case 2:
			// Turn 1, Round 2: final response after tool_result
			_, _ = w.Write([]byte(`{
				"stop_reason": "end_turn",
				"content": [
					{"type": "text", "text": "Your workflow currently has 3 nodes."}
				]
			}`))
		case 3:
			// Turn 2: verifies multi-turn history was preserved!
			_, _ = w.Write([]byte(`{
				"stop_reason": "end_turn",
				"content": [
					{"type": "text", "text": "Added the outbox node onto the 3-node workflow."}
				]
			}`))
		}
	}))
	defer srv.Close()

	reg := harness.NewRegistry(func(key string) (string, bool) {
		if key == "ANTHROPIC_API_KEY" {
			return "sk-ant-test", true
		}
		return "", false
	})
	reg.DisableHostPath = true
	reg.AnthropicBaseURL = srv.URL

	var toolCallsExecuted []string
	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessAnthropicAPI,
		SystemPrompt: "You are a workflow architect.",
		DirectTools:  sampleWorkflowTools(),
		DirectToolExec: func(_ context.Context, name string, args map[string]any) (any, bool, error) {
			toolCallsExecuted = append(toolCallsExecuted, name)
			return map[string]any{"node_count": 3, "include_runs": args["include_runs"]}, false, nil
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(anthropic_api): %v", err)
	}
	defer sess.Close(context.Background())

	if err := sess.SendTurn(context.Background(), "How many nodes are in my flow?"); err != nil {
		t.Fatalf("Anthropic Turn 1: %v", err)
	}
	if len(toolCallsExecuted) != 1 || toolCallsExecuted[0] != "workflow_get_context" {
		t.Fatalf("expected workflow_get_context executed once, got: %v", toolCallsExecuted)
	}
	if got := col.combinedAssistantText(); got != "Your workflow currently has 3 nodes." {
		t.Fatalf("unexpected Turn 1 text: %q", got)
	}

	col.reset()
	if err := sess.SendTurn(context.Background(), "Now add an outbox node"); err != nil {
		t.Fatalf("Anthropic Turn 2: %v", err)
	}
	if got := col.combinedAssistantText(); got != "Added the outbox node onto the 3-node workflow." {
		t.Fatalf("unexpected Turn 2 text: %q", got)
	}
	// History on Turn 2 must contain: Turn1 user, Turn1 assistant(tool_use), Turn1 user(tool_result), Turn1 assistant(text), Turn2 user = 5 messages!
	if len(lastReqMessages) != 5 {
		t.Fatalf("expected 5 messages in multi-turn Anthropic history, got %d", len(lastReqMessages))
	}
}

func TestHTTPAPIDriverOpenAIMultiTurnAndToolLoop(t *testing.T) {
	var callNum atomic.Int32
	var lastReqMessages []any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-openai-test" {
			http.Error(w, `{"error":{"message":"unauthorized"}}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if msgs, ok := payload["messages"].([]any); ok {
			lastReqMessages = msgs
		}

		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_, _ = w.Write([]byte(`{
				"choices": [{
					"finish_reason": "tool_calls",
					"message": {
						"role": "assistant",
						"reasoning_content": "Validating YAML first.",
						"tool_calls": [{
							"id": "call_apply_1",
							"type": "function",
							"function": {
								"name": "workflow_apply_draft",
								"arguments": "{\"raw_yaml\":\"id: bad_cycle\"}"
							}
						}]
					}
				}]
			}`))
		case 2:
			// Simulate self-correction after receiving isError=true tool result!
			_, _ = w.Write([]byte(`{
				"choices": [{
					"finish_reason": "stop",
					"message": {
						"role": "assistant",
						"content": "Fixed the cycle and updated the draft."
					}
				}]
			}`))
		case 3:
			_, _ = w.Write([]byte(`{
				"choices": [{
					"finish_reason": "stop",
					"message": {
						"role": "assistant",
						"content": "Follow-up turn works with preserved OpenAI history."
					}
				}]
			}`))
		}
	}))
	defer srv.Close()

	reg := harness.NewRegistry(func(key string) (string, bool) {
		if key == "OPENAI_API_KEY" {
			return "sk-openai-test", true
		}
		return "", false
	})
	reg.DisableHostPath = true
	reg.OpenAIBaseURL = srv.URL

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessOpenAIAPI,
		SystemPrompt: "Validate DAG cycles.",
		DirectTools:  sampleWorkflowTools(),
		DirectToolExec: func(_ context.Context, name string, _ map[string]any) (any, bool, error) {
			return "DAG cycle detected: a -> b -> a", true, nil
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(openai_api): %v", err)
	}
	defer sess.Close(context.Background())

	if err := sess.SendTurn(context.Background(), "Apply draft"); err != nil {
		t.Fatalf("OpenAI Turn 1: %v", err)
	}
	if got := col.combinedAssistantText(); got != "Fixed the cycle and updated the draft." {
		t.Fatalf("unexpected OpenAI Turn 1 text: %q", got)
	}
	var sawErrToolResult bool
	for _, ev := range col.snapshot() {
		if ev.Kind == harness.EventToolResult && ev.CallID == "call_apply_1" && ev.IsError {
			sawErrToolResult = true
		}
	}
	if !sawErrToolResult {
		t.Fatalf("expected EventToolResult with IsError=true, got: %+v", col.snapshot())
	}

	col.reset()
	if err := sess.SendTurn(context.Background(), "Follow up"); err != nil {
		t.Fatalf("OpenAI Turn 2: %v", err)
	}
	// System + User1 + Assistant(tool_calls) + Tool + Assistant + User2 = 6 messages.
	if len(lastReqMessages) != 6 {
		t.Fatalf("expected 6 messages in OpenAI Turn 2 request, got %d", len(lastReqMessages))
	}
}

func TestHTTPAPIDriverGeminiMultiTurnSchemaCleaningAndToolLoop(t *testing.T) {
	var callNum atomic.Int32
	var rawFirstReq string
	var lastContentsLen int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":generateContent") {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-goog-api-key") != "AIza-gemini-test" {
			http.Error(w, `{"error":{"message":"API key invalid"}}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		n := callNum.Add(1)
		if n == 1 {
			rawFirstReq = string(body)
		}
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if contents, ok := payload["contents"].([]any); ok {
			lastContentsLen = len(contents)
		}

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_, _ = w.Write([]byte(`{
				"candidates": [{
					"finishReason": "STOP",
					"content": {
						"role": "model",
						"parts": [
							{"thought": true, "text": "Checking current context via functionCall."},
							{"functionCall": {"name": "workflow_get_context", "args": {"include_runs": false}}}
						]
					}
				}]
			}`))
		case 2:
			_, _ = w.Write([]byte(`{
				"candidates": [{
					"finishReason": "STOP",
					"content": {
						"role": "model",
						"parts": [
							{"text": "Gemini inspected the context cleanly."}
						]
					}
				}]
			}`))
		case 3:
			_, _ = w.Write([]byte(`{
				"candidates": [{
					"finishReason": "STOP",
					"content": {
						"role": "model",
						"parts": [
							{"text": "Gemini turn 2 complete."}
						]
					}
				}]
			}`))
		}
	}))
	defer srv.Close()

	reg := harness.NewRegistry(func(key string) (string, bool) {
		if key == "GEMINI_API_KEY" {
			return "AIza-gemini-test", true
		}
		return "", false
	})
	reg.DisableHostPath = true
	reg.GeminiBaseURL = srv.URL

	col := &eventCollector{}
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		Harness:      harness.HarnessGeminiAPI,
		Model:        "models/gemini-2.5-pro",
		SystemPrompt: "Gemini system prompt.",
		DirectTools:  sampleWorkflowTools(),
		DirectToolExec: func(_ context.Context, name string, _ map[string]any) (any, bool, error) {
			return map[string]any{"tool": name, "status": "ok"}, false, nil
		},
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(gemini_api): %v", err)
	}
	defer sess.Close(context.Background())

	if err := sess.SendTurn(context.Background(), "Inspect flow"); err != nil {
		t.Fatalf("Gemini Turn 1: %v", err)
	}
	if got := col.combinedAssistantText(); got != "Gemini inspected the context cleanly." {
		t.Fatalf("unexpected Gemini Turn 1 text: %q", got)
	}
	// Verify unsupported JSON Schema meta-keywords ($schema, additionalProperties, default) were stripped for Gemini!
	for _, forbidden := range []string{"$schema", "additionalProperties", `"default"`} {
		if strings.Contains(rawFirstReq, forbidden) {
			t.Fatalf("expected Gemini tool schema to strip %s, got:\n%s", forbidden, rawFirstReq)
		}
	}

	col.reset()
	if err := sess.SendTurn(context.Background(), "Turn 2"); err != nil {
		t.Fatalf("Gemini Turn 2: %v", err)
	}
	if lastContentsLen != 5 {
		t.Fatalf("expected 5 contents entries on Gemini Turn 2, got %d", lastContentsLen)
	}
}

func TestHTTPAPIDriverAutoSelectionAuthRequiredAndSecretRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid key sk-super-secret-leak"}}`))
	}))
	defer srv.Close()

	reg := harness.NewRegistry(func(key string) (string, bool) {
		if key == "OPENAI_API_KEY" {
			return "sk-super-secret-leak", true
		}
		return "", false
	})
	reg.DisableHostPath = true
	reg.OpenAIBaseURL = srv.URL

	col := &eventCollector{}
	// Empty Harness -> auto-selects ready openai_api fallback!
	sess, err := reg.StartSession(context.Background(), harness.SessionConfig{
		OnEvent: col.record,
	})
	if err != nil {
		t.Fatalf("StartSession(auto): %v", err)
	}
	defer sess.Close(context.Background())

	if sess.Harness() != harness.HarnessOpenAIAPI {
		t.Fatalf("expected auto-selected Harness()=%q, got %q", harness.HarnessOpenAIAPI, sess.Harness())
	}

	if err := sess.SendTurn(context.Background(), "hello"); err == nil {
		t.Fatal("expected HTTP 401 error")
	}

	var sawAuthErr bool
	for _, ev := range col.snapshot() {
		if strings.Contains(ev.Text, "sk-super-secret-leak") {
			t.Fatalf("SECRET LEAKED in emitted Event: %+v", ev)
		}
		if ev.Kind == harness.EventError && ev.AuthRequired && strings.Contains(ev.Text, "[REDACTED]") {
			sawAuthErr = true
		}
	}
	if !sawAuthErr {
		t.Fatalf("expected redacted EventError with AuthRequired=true, got: %+v", col.snapshot())
	}
}
