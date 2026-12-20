package harness_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeHelperScript(t *testing.T, dir, name, mode string, extraEnv map[string]string) string {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	var envLines strings.Builder
	envLines.WriteString("export GO_WANT_HARNESS_HELPER_PROCESS=1\n")
	envLines.WriteString(fmt.Sprintf("export HARNESS_HELPER_MODE=%q\n", mode))
	for k, v := range extraEnv {
		envLines.WriteString(fmt.Sprintf("export %s=%q\n", k, v))
	}

	script := fmt.Sprintf("#!/bin/sh\n%sexec %q -test.run=^TestHarnessHelperProcess$ -- \"$@\"\n", envLines.String(), testBin)
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write helper script %s: %v", p, err)
	}
	return p
}

func TestHarnessHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HARNESS_HELPER_PROCESS") != "1" {
		return
	}

	mode := os.Getenv("HARNESS_HELPER_MODE")
	var cliArgs []string
	for i, a := range os.Args {
		if a == "--" {
			cliArgs = os.Args[i+1:]
			break
		}
	}

	if argsLog := os.Getenv("HARNESS_ARGS_LOG"); argsLog != "" {
		f, err := os.OpenFile(argsLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "ARGS=%s\nPWD=%s\nOPENCODE_CONFIG=%s\nCODEX_HOME=%s\n",
				strings.Join(cliArgs, " | "),
				mustGetwd(),
				os.Getenv("OPENCODE_CONFIG"),
				os.Getenv("CODEX_HOME"),
			)
			_ = f.Close()
		}
	}

	switch mode {
	case "acp":
		runACPHelper(cliArgs)
	case "claude":
		runClaudeHelper(cliArgs)
	case "agy":
		runAgyHelper(cliArgs)
	case "agy-auth-error":
		runAgyAuthErrorHelper()
	case "codex-app-server":
		runCodexAppServerHelper(cliArgs)
	case "codex-exec-only":
		runCodexExecOnlyHelper(cliArgs)
	case "opencode":
		runOpenCodeHelper(cliArgs)
	default:
		fmt.Fprintf(os.Stderr, "unknown HARNESS_HELPER_MODE=%s\n", mode)
		os.Exit(2)
	}
	os.Exit(0)
}

func mustGetwd() string {
	wd, _ := os.Getwd()
	return wd
}

func helperWriteJSON(v any) {
	b, _ := json.Marshal(v)
	os.Stdout.Write(append(b, '\n'))
}

// ---------------------------------------------------------------------------
// Mock ACP Server (JSON-RPC 2.0 over stdio)
// ---------------------------------------------------------------------------

func runACPHelper(_ []string) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	msgCh := make(chan map[string]any, 32)
	go func() {
		defer close(msgCh)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				msgCh <- m
			}
		}
	}()

	turnCount := 0
	for msg := range msgCh {
		method, _ := msg["method"].(string)
		id := msg["id"]
		params, _ := msg["params"].(map[string]any)

		switch method {
		case "initialize":
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion":   1,
					"agentCapabilities": map[string]any{},
				},
			})

		case "session/load":
			sid, _ := params["sessionId"].(string)
			if sid == "" {
				sid = "acp-loaded-sess"
			}
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId": sid,
				},
			})

		case "session/new":
			mcpServers, _ := params["mcpServers"].([]any)
			if permLog := os.Getenv("HARNESS_PERM_LOG"); permLog != "" {
				b, _ := json.Marshal(mcpServers)
				_ = os.WriteFile(permLog+".mcp", b, 0o600)
			}
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId": "acp-sess-9001",
				},
			})

		case "session/set_model":
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{},
			})

		case "session/prompt":
			turnCount++
			promptText := ""
			if arr, ok := params["prompt"].([]any); ok && len(arr) > 0 {
				if p0, ok := arr[0].(map[string]any); ok {
					promptText, _ = p0["text"].(string)
				}
			}

			// Slow turn for testing session/cancel via Interrupt().
			if strings.Contains(promptText, "WAIT_FOR_CANCEL") {
				helperWriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-sess-9001",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "Working..."},
						},
					},
				})
				canceled := false
				timeout := time.After(5 * time.Second)
			waitLoop:
				for {
					select {
					case next, ok := <-msgCh:
						if !ok {
							break waitLoop
						}
						if next["method"] == "session/cancel" {
							canceled = true
							break waitLoop
						}
					case <-timeout:
						break waitLoop
					}
				}
				reason := "end_turn"
				if canceled {
					reason = "cancelled"
				}
				helperWriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  map[string]any{"stopReason": reason},
				})
				continue
			}

			// 1. Request permission for litchi_workflow MCP tool -> must be APPROVED!
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      "perm-mcp-1",
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "acp-sess-9001",
					"toolCall": map[string]any{
						"toolCallId": "tc-1",
						"name":       "mcp__litchi_workflow__workflow_apply_draft",
						"kind":       "other",
						"rawInput":   map[string]any{"raw_yaml": "id: triage"},
					},
					"options": []map[string]any{
						{"optionId": "allow-once", "kind": "allow_once"},
						{"optionId": "reject-once", "kind": "reject_once"},
					},
				},
			})
			mcpReply := <-msgCh

			// 2. Request permission for destructive shell command -> must be REJECTED!
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      "perm-shell-2",
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "acp-sess-9001",
					"toolCall": map[string]any{
						"toolCallId": "tc-2",
						"name":       "bash",
						"kind":       "execute",
						"rawInput":   map[string]any{"command": "rm -rf /tmp/critical"},
					},
					"options": []map[string]any{
						{"optionId": "allow-once", "kind": "allow_once"},
						{"optionId": "reject-once", "kind": "reject_once"},
					},
				},
			})
			shellReply := <-msgCh

			// 3. Request permission for file write outside Workdir -> must be REJECTED!
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      "perm-outside-3",
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "acp-sess-9001",
					"toolCall": map[string]any{
						"toolCallId": "tc-3",
						"name":       "write_file",
						"kind":       "edit",
						"locations":  []map[string]any{{"path": "/etc/hosts"}},
						"rawInput":   map[string]any{"path": "/etc/hosts"},
					},
					"options": []map[string]any{
						{"optionId": "allow-once", "kind": "allow_once"},
						{"optionId": "reject-once", "kind": "reject_once"},
					},
				},
			})
			outsideReply := <-msgCh

			if permLog := os.Getenv("HARNESS_PERM_LOG"); permLog != "" {
				b, _ := json.Marshal(map[string]any{
					"mcp":     mcpReply["result"],
					"shell":   shellReply["result"],
					"outside": outsideReply["result"],
				})
				_ = os.WriteFile(permLog, b, 0o600)
			}

			// Emit thought chunk, tool call, tool result, and assistant message chunks.
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "acp-sess-9001",
					"update": map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": "Inspecting workflow DAG..."},
					},
				},
			})
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "acp-sess-9001",
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-1",
						"name":          "litchi_workflow/workflow_apply_draft",
						"status":        "in_progress",
						"rawInput":      map[string]any{"flow_id": "triage"},
					},
				},
			})
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "acp-sess-9001",
					"update": map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "tc-1",
						"status":        "completed",
						"rawOutput":     map[string]any{"applied": true},
					},
				},
			})
			for _, chunk := range []string{"Applied ", fmt.Sprintf("draft on turn %d!", turnCount)} {
				helperWriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "acp-sess-9001",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": chunk},
						},
					},
				})
			}

			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"stopReason": "end_turn",
				},
			})
		}
	}
}

// ---------------------------------------------------------------------------
// Mock Claude CLI (--input-format stream-json --output-format stream-json)
// ---------------------------------------------------------------------------

func runClaudeHelper(_ []string) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	helperWriteJSON(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": "claude-sess-77",
		"model":      "claude-sonnet-4-20250514",
	})

	turn := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		turn++

		if turn == 1 {
			// Turn 1: emits stream_event deltas + full assistant + user tool_result + result.
			// Driver MUST NOT duplicate text when deltas were already streamed!
			helperWriteJSON(map[string]any{
				"type": "stream_event",
				"event": map[string]any{
					"type": "content_block_delta",
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": "Checking workflow context...",
					},
				},
			})
			for _, d := range []string{"Hello ", "from Claude!"} {
				helperWriteJSON(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type": "content_block_delta",
						"delta": map[string]any{
							"type": "text_delta",
							"text": d,
						},
					},
				})
			}
			helperWriteJSON(map[string]any{
				"type":       "assistant",
				"session_id": "claude-sess-77",
				"message": map[string]any{
					"content": []map[string]any{
						{"type": "thinking", "thinking": "Checking workflow context..."},
						{"type": "text", "text": "Hello from Claude!"},
						{
							"type":  "tool_use",
							"id":    "toolu_01",
							"name":  "mcp__litchi_workflow__workflow_get_context",
							"input": map[string]any{"include_runs": true},
						},
					},
				},
			})
			helperWriteJSON(map[string]any{
				"type": "user",
				"message": map[string]any{
					"content": []map[string]any{
						{
							"type":        "tool_result",
							"tool_use_id": "toolu_01",
							"content":     `{"flow_id":"support"}`,
							"is_error":    false,
						},
					},
				},
			})
			helperWriteJSON(map[string]any{
				"type":        "result",
				"subtype":     "success",
				"is_error":    false,
				"session_id":  "claude-sess-77",
				"result":      "Hello from Claude!",
				"stop_reason": "end_turn",
			})
		} else {
			// Turn 2: emits assistant message WITHOUT prior stream_event deltas -> EventAssistantMessage!
			helperWriteJSON(map[string]any{
				"type":       "assistant",
				"session_id": "claude-sess-77",
				"message": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": "Second turn without partial deltas."},
					},
				},
			})
			helperWriteJSON(map[string]any{
				"type":        "result",
				"subtype":     "success",
				"is_error":    false,
				"session_id":  "claude-sess-77",
				"result":      "Second turn without partial deltas.",
				"stop_reason": "end_turn",
			})
		}
	}
}

// ---------------------------------------------------------------------------
// Mock Antigravity `agy` CLI (--input-format stream-json --output-format stream-json)
// ---------------------------------------------------------------------------

func runAgyHelper(_ []string) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	helperWriteJSON(map[string]any{
		"event":           "init",
		"conversation_id": "agy-conv-303",
		"model":           "gemini-2.5-pro",
	})

	turn := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		turn++

		helperWriteJSON(map[string]any{
			"event": "step_update",
			"step_update": map[string]any{
				"step_index": 0,
				"step_type":  "thought",
				"state":      "ACTIVE",
				"text_delta": "Analyzing DAG edges...",
			},
		})
		helperWriteJSON(map[string]any{
			"event": "step_update",
			"step_update": map[string]any{
				"step_index": 1,
				"step_type":  "tool",
				"state":      "ACTIVE",
				"tool_name":  "call_mcp_tool",
				"tool_info": map[string]any{
					"name": "call_mcp_tool",
					"parameters": map[string]any{
						"ServerName": "litchi_workflow",
						"ToolName":   "workflow_simulate",
						"Arguments":  map[string]any{"run_agents": false},
					},
				},
			},
		})
		helperWriteJSON(map[string]any{
			"event": "step_update",
			"step_update": map[string]any{
				"step_index": 1,
				"step_type":  "tool",
				"state":      "DONE",
				"tool_name":  "call_mcp_tool",
				"tool_info": map[string]any{
					"name": "call_mcp_tool",
					"parameters": map[string]any{
						"ServerName": "litchi_workflow",
						"ToolName":   "workflow_simulate",
						"Arguments":  map[string]any{"run_agents": false},
					},
					"output": map[string]any{"status": "completed"},
				},
			},
		})
		for _, chunk := range []string{"Simulation ", fmt.Sprintf("passed on turn %d.", turn)} {
			helperWriteJSON(map[string]any{
				"event": "step_update",
				"step_update": map[string]any{
					"step_index": 2,
					"step_type":  "agent_response",
					"state":      "ACTIVE",
					"text_delta": chunk,
				},
			})
		}
		helperWriteJSON(map[string]any{
			"event": "step_update",
			"step_update": map[string]any{
				"step_index": 2,
				"step_type":  "agent_response",
				"state":      "DONE",
			},
		})
		helperWriteJSON(map[string]any{
			"event": "result",
			"result": map[string]any{
				"status":   "SUCCESS",
				"response": fmt.Sprintf("Simulation passed on turn %d.", turn),
			},
		})
	}
}

func runAgyAuthErrorHelper() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		helperWriteJSON(map[string]any{
			"event": "result",
			"result": map[string]any{
				"status":  "ERROR",
				"message": "Authentication expired: please run agy login",
			},
		})
	}
}

// ---------------------------------------------------------------------------
// Mock Codex CLI (`app-server` JSON-RPC 2.0 + `exec` / `exec resume` fallback)
// ---------------------------------------------------------------------------

func runCodexAppServerHelper(args []string) {
	if len(args) == 0 || args[0] != "app-server" {
		fmt.Fprintf(os.Stderr, "expected app-server subcommand, got %v\n", args)
		os.Exit(2)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	msgCh := make(chan map[string]any, 32)
	go func() {
		defer close(msgCh)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				msgCh <- m
			}
		}
	}()

	threadID := "codex-thread-501"
	turnSeq := 0

	for msg := range msgCh {
		method, _ := msg["method"].(string)
		id := msg["id"]
		params, _ := msg["params"].(map[string]any)

		switch method {
		case "initialize":
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"userAgent": "mock-codex"},
			})

		case "initialized":
			// Notification, no response.

		case "thread/start":
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"thread": map[string]any{"id": threadID},
				},
			})

		case "thread/resume":
			if tid, _ := params["threadId"].(string); tid != "" {
				threadID = tid
			}
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"thread": map[string]any{"id": threadID},
				},
			})

		case "turn/start":
			turnSeq++
			turnID := fmt.Sprintf("turn-%d", turnSeq)
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"turn": map[string]any{"id": turnID, "status": "inProgress"},
				},
			})

			promptText := ""
			if inputArr, ok := params["input"].([]any); ok && len(inputArr) > 0 {
				if in0, ok := inputArr[0].(map[string]any); ok {
					promptText, _ = in0["text"].(string)
				}
			}

			if strings.Contains(promptText, "WAIT_FOR_INTERRUPT") {
				helperWriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "item/agentMessage/delta",
					"params": map[string]any{
						"itemId": "msg-int",
						"delta":  "Starting long turn...",
					},
				})
				status := "completed"
				timeout := time.After(5 * time.Second)
			waitInt:
				for {
					select {
					case next, ok := <-msgCh:
						if !ok {
							break waitInt
						}
						if next["method"] == "turn/interrupt" {
							helperWriteJSON(map[string]any{
								"jsonrpc": "2.0",
								"id":      next["id"],
								"result":  map[string]any{},
							})
							status = "interrupted"
							break waitInt
						}
					case <-timeout:
						break waitInt
					}
				}
				helperWriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "turn/completed",
					"params": map[string]any{
						"threadId": threadID,
						"turn":     map[string]any{"id": turnID, "status": status},
					},
				})
				continue
			}

			// 1. Test MCP tool approval for litchi_workflow -> MUST accept!
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      "codex-perm-1",
				"method":  "item/mcpToolCall/requestApproval",
				"params": map[string]any{
					"server":    "litchi_workflow",
					"tool":      "workflow_upsert_agent",
					"arguments": map[string]any{"id": "responder"},
				},
			})
			mcpDecision := <-msgCh

			// 2. Test command execution approval for unsafe shell -> MUST decline!
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      "codex-perm-2",
				"method":  "item/commandExecution/requestApproval",
				"params": map[string]any{
					"command": "rm -rf ~/.codex/config.toml",
				},
			})
			cmdDecision := <-msgCh

			if permLog := os.Getenv("HARNESS_PERM_LOG"); permLog != "" {
				b, _ := json.Marshal(map[string]any{
					"mcp": mcpDecision["result"],
					"cmd": cmdDecision["result"],
				})
				_ = os.WriteFile(permLog, b, 0o600)
			}

			// Emit reasoning delta, mcpToolCall started/completed, agentMessage deltas, turn/completed.
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "item/reasoning/summaryTextDelta",
				"params": map[string]any{
					"itemId": "reas-1",
					"delta":  "Updating responder agent YAML...",
				},
			})
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "item/started",
				"params": map[string]any{
					"item": map[string]any{
						"id":        "item-mcp-1",
						"type":      "mcpToolCall",
						"server":    "litchi_workflow",
						"tool":      "workflow_upsert_agent",
						"arguments": map[string]any{"id": "responder"},
					},
				},
			})
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "item/completed",
				"params": map[string]any{
					"item": map[string]any{
						"id":     "item-mcp-1",
						"type":   "mcpToolCall",
						"server": "litchi_workflow",
						"tool":   "workflow_upsert_agent",
						"status": "completed",
						"result": map[string]any{"ok": true},
					},
				},
			})
			for _, d := range []string{"Codex ", fmt.Sprintf("completed turn %d.", turnSeq)} {
				helperWriteJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "item/agentMessage/delta",
					"params": map[string]any{
						"itemId": "msg-1",
						"delta":  d,
					},
				})
			}
			// Also emit item/completed for msg-1 to prove driver doesn't duplicate text after deltas!
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "item/completed",
				"params": map[string]any{
					"item": map[string]any{
						"id":   "msg-1",
						"type": "agentMessage",
						"text": fmt.Sprintf("Codex completed turn %d.", turnSeq),
					},
				},
			})
			helperWriteJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "turn/completed",
				"params": map[string]any{
					"threadId": threadID,
					"turn":     map[string]any{"id": turnID, "status": "completed"},
				},
			})
		}
	}
}

func runCodexExecOnlyHelper(args []string) {
	if len(args) > 0 && args[0] == "app-server" {
		fmt.Fprintln(os.Stderr, "error: unknown subcommand 'app-server'")
		os.Exit(2)
	}
	if len(args) == 0 || args[0] != "exec" {
		fmt.Fprintf(os.Stderr, "unexpected args: %v\n", args)
		os.Exit(2)
	}

	if authCopy := os.Getenv("HARNESS_RECORD_CODEX_AUTH"); authCopy != "" {
		if ch := os.Getenv("CODEX_HOME"); ch != "" {
			if b, err := os.ReadFile(filepath.Join(ch, "auth.json")); err == nil {
				_ = os.WriteFile(authCopy, b, 0o600)
			}
			_ = os.WriteFile(authCopy+".dir", []byte(ch), 0o600)
		}
	}

	isResume := len(args) > 1 && args[1] == "resume"
	threadID := "exec-thread-888"
	replyText := "Codex exec turn 1 response."
	if isResume {
		replyText = "Codex exec resumed turn 2 response."
	}

	helperWriteJSON(map[string]any{
		"type":      "thread.started",
		"thread_id": threadID,
	})
	helperWriteJSON(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":   "item-r1",
			"type": "reasoning",
			"text": "Thinking in exec fallback...",
		},
	})
	helperWriteJSON(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"id":        "item-t1",
			"type":      "mcp_tool_call",
			"server":    "litchi_workflow",
			"tool":      "workflow_get_context",
			"arguments": map[string]any{},
		},
	})
	helperWriteJSON(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":     "item-t1",
			"type":   "mcp_tool_call",
			"server": "litchi_workflow",
			"tool":   "workflow_get_context",
			"status": "completed",
			"result": map[string]any{"nodes": 4},
		},
	})
	helperWriteJSON(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":   "item-m1",
			"type": "agent_message",
			"text": replyText,
		},
	})
	helperWriteJSON(map[string]any{
		"type": "turn.completed",
	})
}

// ---------------------------------------------------------------------------
// Mock OpenCode CLI (`opencode run --format json [--session <id>] <prompt>`)
// ---------------------------------------------------------------------------

func runOpenCodeHelper(args []string) {
	isResumed := false
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--session" && args[i+1] == "oc-sess-42" {
			isResumed = true
		}
	}

	helperWriteJSON(map[string]any{
		"type":      "reasoning",
		"sessionID": "oc-sess-42",
		"part": map[string]any{
			"sessionID": "oc-sess-42",
			"text":      "Evaluating OpenCode workflow draft...",
		},
	})
	helperWriteJSON(map[string]any{
		"type":      "tool_use",
		"sessionID": "oc-sess-42",
		"part": map[string]any{
			"callID": "oc-call-1",
			"tool":   "litchi_workflow_workflow_get_context",
			"state": map[string]any{
				"status": "completed",
				"input":  map[string]any{"flow_id": "alerts"},
				"output": map[string]any{"ok": true},
			},
		},
	})

	msg := "OpenCode turn 1 complete."
	if isResumed {
		msg = "OpenCode resumed turn 2 complete."
	}
	helperWriteJSON(map[string]any{
		"type":      "text",
		"sessionID": "oc-sess-42",
		"part": map[string]any{
			"text": msg,
		},
	})
	helperWriteJSON(map[string]any{
		"type":      "step_finish",
		"sessionID": "oc-sess-42",
		"part": map[string]any{
			"reason": "stop",
		},
	})
}
