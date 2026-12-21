package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// MCPServerName is the canonical MCP server name registered in CLI coding agents.
	MCPServerName = "litchi_workflow"

	defaultMCPProtocolVersion = "2025-03-26"
	maxMCPBodyBytes           = 8 * 1024 * 1024
)

// Canonical Workflow Copilot MCP tool names.
const (
	ToolWorkflowGetContext       = "workflow_get_context"
	ToolWorkflowInspectRun       = "workflow_inspect_run"
	ToolWorkflowApplyDraft       = "workflow_apply_draft"
	ToolWorkflowSimulate         = "workflow_simulate"
	ToolWorkflowGetAgent         = "workflow_get_agent"
	ToolWorkflowUpsertAgent      = "workflow_upsert_agent"
	ToolWorkflowGetContextDoc    = "workflow_get_context_doc"
	ToolWorkflowUpsertContextDoc = "workflow_upsert_context_doc"
)

// NormalizeToolName strips MCP server prefixes (e.g. "mcp__litchi_workflow__",
// "litchi_workflow/", "litchi_workflow.") to produce the canonical tool name.
func NormalizeToolName(raw string) string {
	name := strings.TrimSpace(raw)
	for _, prefix := range []string{
		"mcp__" + MCPServerName + "__",
		"mcp_" + MCPServerName + "_",
		MCPServerName + "__",
		MCPServerName + "_",
		MCPServerName + "/",
		MCPServerName + ".",
		MCPServerName + ":",
	} {
		if strings.HasPrefix(name, prefix) {
			return strings.TrimPrefix(name, prefix)
		}
	}
	return name
}

// MCPServer is an in-process loopback JSON-RPC 2.0 Streamable HTTP MCP server
// bound to 127.0.0.1:0, multiplexing per-session tool scopes via /mcp/{session_token}.
type MCPServer struct {
	ln     net.Listener
	srv    *http.Server
	addr   string
	tools  []ToolSpec
	mu     sync.RWMutex
	scopes map[string]DirectToolHandler
	closed bool
}

// NewMCPServer binds 127.0.0.1:0 and starts serving /mcp/{session_token} immediately.
func NewMCPServer() (*MCPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind loopback MCP listener: %w", err)
	}

	m := &MCPServer{
		ln:     ln,
		addr:   ln.Addr().String(),
		tools:  WorkflowToolSpecs(),
		scopes: make(map[string]DirectToolHandler),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp/{session_token}", m.handleMCP)

	m.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = m.srv.Serve(ln)
	}()

	return m, nil
}

// Addr returns the bound loopback "127.0.0.1:<port>" address.
func (m *MCPServer) Addr() string {
	if m == nil {
		return ""
	}
	return m.addr
}

// SessionURL returns the full Streamable HTTP MCP endpoint for token.
func (m *MCPServer) SessionURL(token string) string {
	return fmt.Sprintf("http://%s/mcp/%s", m.addr, strings.TrimSpace(token))
}

// RegisterSession binds token to handler on the loopback MCP server.
func (m *MCPServer) RegisterSession(token string, handler DirectToolHandler) {
	token = strings.TrimSpace(token)
	if m == nil || token == "" || handler == nil {
		return
	}
	m.mu.Lock()
	m.scopes[token] = handler
	m.mu.Unlock()
}

// UnregisterSession removes token from the loopback MCP server.
func (m *MCPServer) UnregisterSession(token string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	delete(m.scopes, strings.TrimSpace(token))
	m.mu.Unlock()
}

// Close cleanly shuts down the loopback HTTP server and closes its TCP listener.
func (m *MCPServer) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.scopes = make(map[string]DirectToolHandler)
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := m.srv.Shutdown(ctx)
	_ = m.ln.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type mcpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallToolResult struct {
	Content []mcpContentBlock `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

func (m *MCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	// Per MCP Streamable HTTP specification, when server-initiated SSE streaming is not
	// offered, GET must return 405 Method Not Allowed.
	if r.Method == http.MethodGet {
		w.Header().Set("Allow", http.MethodPost)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": "GET SSE stream not supported; use POST JSON-RPC 2.0",
		})
		return
	}
	if r.Method == http.MethodDelete {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	token := strings.TrimSpace(r.PathValue("session_token"))
	m.mu.RLock()
	handler, ok := m.scopes[token]
	m.mu.RUnlock()
	if !ok || handler == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(jsonRPCResponse{
			JSONRPC: "2.0",
			Error: &jsonRPCError{
				Code:    -32001,
				Message: "invalid or expired MCP session token",
			},
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes))
	if err != nil {
		writeJSONRPC(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32700, Message: "failed to read request body"},
		})
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeJSONRPC(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32700, Message: "empty JSON-RPC payload"},
		})
		return
	}

	if trimmed[0] == '[' {
		var batch []jsonRPCRequest
		if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 {
			writeJSONRPC(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: -32700, Message: "invalid JSON-RPC batch"},
			})
			return
		}
		responses := make([]jsonRPCResponse, 0, len(batch))
		for _, req := range batch {
			resp, include := m.dispatchSingleRPC(r.Context(), handler, req)
			if include {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(responses)
		return
	}

	var req jsonRPCRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeJSONRPC(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32700, Message: "parse error: " + err.Error()},
		})
		return
	}

	resp, include := m.dispatchSingleRPC(r.Context(), handler, req)
	if !include {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSONRPC(w, http.StatusOK, resp)
}

func (m *MCPServer) dispatchSingleRPC(
	ctx context.Context,
	handler DirectToolHandler,
	req jsonRPCRequest,
) (resp jsonRPCResponse, hasID bool) {
	hasID = len(bytes.TrimSpace(req.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(req.ID), []byte("null"))
	method := strings.TrimSpace(req.Method)

	switch {
	case method == "initialize":
		protoVer := negotiateMCPProtocolVersion(req.Params)
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    MCPServerName,
					"version": "1.0.0",
				},
			},
		}, true

	case method == "notifications/initialized" || strings.HasPrefix(method, "notifications/"):
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, hasID

	case method == "ping":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, true

	case method == "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": m.tools,
			},
		}, true

	case method == "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(bytes.TrimSpace(req.Params)) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &jsonRPCError{Code: -32602, Message: "invalid tools/call params: " + err.Error()},
				}, true
			}
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		toolName := NormalizeToolName(params.Name)
		if toolName == "" {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32602, Message: "tools/call name is required"},
			}, true
		}

		res, isErr, execErr := handler(ctx, toolName, params.Arguments)
		if execErr != nil {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: mcpCallToolResult{
					Content: []mcpContentBlock{{Type: "text", Text: execErr.Error()}},
					IsError: true,
				},
			}, true
		}
		text := formatMCPResultText(res)
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: mcpCallToolResult{
				Content: []mcpContentBlock{{Type: "text", Text: text}},
				IsError: isErr,
			},
		}, true

	default:
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &jsonRPCError{
				Code:    -32601,
				Message: fmt.Sprintf("Method not found: %s", method),
			},
		}, hasID
	}
}

func negotiateMCPProtocolVersion(rawParams json.RawMessage) string {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return defaultMCPProtocolVersion
	}
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(rawParams, &p) == nil {
		switch strings.TrimSpace(p.ProtocolVersion) {
		case "2024-11-05", "2025-03-26", "2025-06-18":
			return strings.TrimSpace(p.ProtocolVersion)
		}
	}
	return defaultMCPProtocolVersion
}

func formatMCPResultText(res any) string {
	if res == nil {
		return "{}"
	}
	if s, ok := res.(string); ok {
		return s
	}
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Sprint(res)
	}
	return string(b)
}

func writeJSONRPC(w http.ResponseWriter, status int, resp jsonRPCResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// WorkflowToolSpecs returns the canonical ToolSpec catalog exposed identically over
// loopback HTTP MCP (tools/list) and DirectTools (HTTP API / fallback sessions).
func WorkflowToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name: ToolWorkflowGetContext,
			Description: "Returns the live workflow canvas draft_flow (including unsaved manual edits), " +
				"complete node-type and signal schema reference, existing agents/*.yaml, context/*.md docs, " +
				"Slack workspaces & followed channels, Open Litchi projects, active_run_id, and selected_node_id.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name: ToolWorkflowInspectRun,
			Description: "Inspects a historical or dry-run FlowRun (defaults to the session's active_run_id), " +
				"returning its signals, per-node traces, Slack IncomingThread + ThreadMessages, and proposed/persisted ActionItems.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{
						"type":        "string",
						"description": "FlowRun ID to inspect. Omit to inspect the session's active_run_id.",
					},
				},
			},
		},
		{
			Name: ToolWorkflowApplyDraft,
			Description: "Validates a FlowSpec (via raw_yaml or flow object) including DAG acyclicity, " +
				"auto-layouts any nodes at (0, 0) while preserving existing node coordinates, computes DraftDiff, " +
				"and updates the live canvas draft_flow in real time without overwriting production flows/*.yaml on disk.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"raw_yaml": map[string]any{
						"type":        "string",
						"description": "Complete YAML specification of the updated workflow draft.",
					},
					"flow": map[string]any{
						"type":        "object",
						"description": "Structured FlowSpec object (alternative to raw_yaml).",
					},
				},
			},
		},
		{
			Name: ToolWorkflowSimulate,
			Description: "Executes a dry-run simulation of the session's current draft_flow against an existing Slack or GitHub thread " +
				"(defaulting to the inspected run's thread_id if present), a calibration_case_id, or synthetic test_input, " +
				"lighting up the live canvas with per-node traces, signals, and proposed actions.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"thread_id": map[string]any{
						"type":        "string",
						"description": "Slack or GitHub thread ID to replay against. Defaults to the inspected run's thread_id when available.",
					},
					"calibration_case_id": map[string]any{
						"type":        "string",
						"description": "Optional CalibrationCase ID to replay against.",
					},
					"test_input": map[string]any{
						"type":        "object",
						"description": "Optional synthetic Slack or GitHub thread input when testing custom scenarios.",
						"properties": map[string]any{
							"source":        map[string]any{"type": "string", "enum": []string{"slack", "github"}},
							"channel_name":  map[string]any{"type": "string"},
							"channel_kind":  map[string]any{"type": "string", "enum": []string{"public_channel", "private_channel", "dm", "mpim", "github_pr", "github_issue", "github_branch"}},
							"author_name":   map[string]any{"type": "string"},
							"text":          map[string]any{"type": "string"},
							"mentions_self": map[string]any{"type": "boolean"},
						},
					},
					"run_agents": map[string]any{
						"type":        "boolean",
						"description": "Set true to execute downstream System 2 CLI/API agent nodes during dry-run (defaults to false).",
					},
				},
			},
		},
		{
			Name:        ToolWorkflowGetAgent,
			Description: "Reads an existing System 2 agent definition from <brain-dir>/agents/<id>.yaml.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Agent ID (e.g. 'planner', 'slack-twin').",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			Name: ToolWorkflowUpsertAgent,
			Description: "Creates or updates <brain-dir>/agents/<id>.yaml with reversible WorkspaceMutation tracking " +
				"(1-click Revert in UI). Accepts either raw_yaml or structured agent fields.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Safe agent ID (alphanumeric, '-', '_', '.').",
					},
					"name": map[string]any{
						"type":        "string",
						"description": "Human-readable agent display name.",
					},
					"harness": map[string]any{
						"type":        "string",
						"description": "Execution harness ('claude', 'codex', 'agy', 'anthropic_api', 'openai_api', 'gemini_api').",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model override.",
					},
					"workdir": map[string]any{
						"type":        "string",
						"description": "Optional working directory.",
					},
					"max_turns": map[string]any{
						"type":        "integer",
						"description": "Optional maximum turns.",
					},
					"timeout_sec": map[string]any{
						"type":        "integer",
						"description": "Optional execution timeout in seconds.",
					},
					"context_files": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Markdown filenames from context/*.md injected into this agent.",
					},
					"system_prompt": map[string]any{
						"type":        "string",
						"description": "System prompt instructions for this agent.",
					},
					"raw_yaml": map[string]any{
						"type":        "string",
						"description": "Optional full YAML string for the agent (alternative to structured fields).",
					},
				},
			},
		},
		{
			Name:        ToolWorkflowGetContextDoc,
			Description: "Reads a Markdown context document from <brain-dir>/context/<filename>.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type":        "string",
						"description": "Markdown filename (e.g. 'identity.md', 'calibration_rules.md').",
					},
				},
				"required": []string{"filename"},
			},
		},
		{
			Name: ToolWorkflowUpsertContextDoc,
			Description: "Creates, replaces, or appends a bullet rule to <brain-dir>/context/<filename> " +
				"with reversible WorkspaceMutation tracking (1-click Revert in UI).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type":        "string",
						"description": "Markdown filename under context/ (e.g. 'calibration_rules.md').",
					},
					"mode": map[string]any{
						"type":        "string",
						"enum":        []string{"replace", "append_bullet"},
						"description": "'replace' overwrites full Markdown content; 'append_bullet' appends a '- <content>' bullet.",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Full Markdown document (for 'replace') or single bullet text (for 'append_bullet').",
					},
				},
				"required": []string{"filename", "content"},
			},
		},
	}
}

// WorkflowSchemaReference returns a complete reference describing all 7 circuit DAG
// node types, classifier question kinds (noul/choice/score), gate operators (all/any),
// and output ActionItem kinds for coding agents building or debugging workflows.
func WorkflowSchemaReference() map[string]any {
	return map[string]any{
		"flow_fields": map[string]any{
			"id":          "Safe flow slug (e.g. '10-incidents', '35-github-prs')",
			"name":        "Human-readable workflow title",
			"description": "Short workflow purpose",
			"enabled":     "bool — whether Live Brain auto-evaluates incoming Slack/GitHub threads against this flow",
			"priority":    "int — ascending priority order (lower number runs first, e.g. 10 before 35 before 90)",
			"nodes":       "[]NodeSpec — { id, type, label, position: { x, y }, config }",
			"edges":       "[]EdgeSpec — { id, from, to, label? } forming an acyclic DAG",
		},
		"node_types": map[string]any{
			"trigger": map[string]any{
				"description": "Entry filter matching incoming Slack or GitHub threads.",
				"config": map[string]any{
					"sources":                  "[]string — ['slack'], ['github'], or ['*'] (optional; empty matches all sources)",
					"workspaces":               "[]string — ['*'] or specific Slack/GitHub profile / workspace_id / workspace_name",
					"channel_kinds":            "[]string — subset of ['public_channel', 'private_channel', 'dm', 'mpim', 'github_pr', 'github_issue', 'github_branch', 'github'] ('github' matches any github_* kind)",
					"channels":                 "[]string — Slack channel names (e.g. ['#incidents', '#alerts']) / channel IDs, or GitHub 'owner/repo' / 'repo'; empty matches all",
					"repos":                    "[]string — GitHub repository filter matching 'owner/repo', 'owner/*', or short 'repo' name; empty matches all",
					"only_authored_by_me":      "bool — GitHub only: when true, only activates on PRs/Issues/Branches authored by the authenticated GitHub user",
					"github_events":            "[]string — GitHub only: subset of ['ci_failure', 'ci_success', 'changes_requested', 'approved', 'review_comment', 'pr_comment', 'review_requested', 'mention', 'branch_push']; empty matches any GitHub activity",
					"require_mention":          "bool — when true, only activates if thread mentions operator",
					"ignore_self_last_message": "bool — when true, inhibits if latest message was sent by operator",
				},
			},
			"context": map[string]any{
				"description": "Loads Markdown docs from context/*.md, open actions, and Open Litchi projects into downstream nodes.",
				"config": map[string]any{
					"files":                   "[]string — filenames from context/*.md (e.g. ['identity.md', 'okrs.md', 'calibration_rules.md'])",
					"include_open_actions":    "bool — include pending/watching ActionItems for this thread",
					"include_litchi_projects": "bool — include registered Open Litchi repositories/projects",
					"max_messages":            "int — maximum recent Slack/GitHub thread messages to include (default 25)",
				},
			},
			"classifier": map[string]any{
				"description": "System 1 (TypeSafe Jev or fallback CLI agent) parallel signal extractor.",
				"config": map[string]any{
					"provider":          "'jev' (falls back automatically to fallback_agent_id or heuristic in dry-run when key is absent)",
					"fallback_agent_id": "Agent ID from agents/*.yaml (e.g. 'planner')",
					"model":             "Model name (e.g. 'jev-latest')",
					"questions": map[string]any{
						"<signal_name>": map[string]any{
							"noul":   "{ type: 'noul', instructions: '...' } -> emits float64 probability 0.0..1.0",
							"choice": "{ type: 'choice', instructions: '...', criteria: { '<option_key>': '<description>' } } -> emits winning string key",
							"score":  "{ type: 'score', instructions: '...', criteria: ['<level_0>', '<level_1>', ...] } -> emits numeric rubric score",
						},
					},
				},
			},
			"gate": map[string]any{
				"description": "Boolean synapse filter evaluating upstream classifier signals; inhibits downstream nodes when false.",
				"config": map[string]any{
					"all": "[]GateCondition — conjunction (every condition must pass)",
					"any": "[]GateCondition — disjunction (at least one condition must pass when non-empty)",
					"condition_schema": map[string]any{
						"signal": "Signal key produced by an upstream classifier question",
						"op":     "One of '>=', '>', '<=', '<', '==', '!='",
						"value":  "number, string, or boolean threshold",
					},
				},
			},
			"agent": map[string]any{
				"description": "System 2 agent node synthesizing structured cognitive actions (Slack replies/reactions, GitHub PR/Issue comments via github_comment, memory facts, follow-ups, resolutions).",
				"config": map[string]any{
					"agent_id":            "Agent ID from agents/*.yaml (e.g. 'slack-twin')",
					"extra_context_files": "[]string — additional context/*.md files (e.g. ['voice.md'])",
					"output_mode":         "'structured_actions' | 'reply_only'",
				},
			},
			"litchi_workspace": map[string]any{
				"description": "Plans or launches a 1:1 isolated Open Litchi code workspace & coding-agent run (checking out the exact PR/branch on GitHub threads).",
				"config": map[string]any{
					"agent_id":               "Planner agent ID from agents/*.yaml (e.g. 'planner')",
					"project_slug":           "'auto' (auto-matches GitHub owner/repo or transcript) or explicit Open Litchi project slug",
					"run_mode":               "'agent_run' | 'environment_only'",
					"cli_adapter":            "'claude' | 'codex' | 'agy'",
					"reuse_thread_workspace": "bool — reuse existing 1:1 thread workspace on follow-ups",
					"execution_policy":       "'oversee' | 'auto'",
				},
			},
			"outbox": map[string]any{
				"description": "Final governance gate routing proposed actions to Oversee review or automatic execution.",
				"config": map[string]any{
					"default_policy": "'oversee' | 'auto'",
					"auto_rule": map[string]any{
						"min_confidence":   "float64 (0.0..1.0) minimum confidence required for auto-execution",
						"max_blast_radius": "float64 maximum blast_radius score allowed for auto-execution",
					},
				},
			},
		},
		"action_kinds": map[string]any{
			"slack_reply":      "Post a Slack thread reply (payload: { text, reaction?, channel_id?, thread_ts? })",
			"slack_reaction":   "Add an emoji reaction on Slack (payload: { emoji, channel_id?, timestamp? })",
			"slack_outreach":   "Post an outreach message to a Slack channel (payload: { channel, text })",
			"github_comment":   "Post a comment on a GitHub PR or Issue (payload: { text, repo?, number?, in_reply_to_comment_id? })",
			"litchi_workspace": "Launch or follow up in a 1:1 Open Litchi workspace (payload: { project_slug, title, prompt, cli_adapter, run_mode, repo_url?, branch?, pr_url? })",
			"memory_fact":      "Append a durable bullet to context/learned_memory.md (payload: { fact })",
			"followup_watch":   "Track a promised follow-up with due_at reminder (payload: { summary, due_at })",
			"resolve_items":    "Resolve open pending/watching ActionItems on the thread (payload: { reason })",
			"organize":         "Record a structured engineering task/note (payload: { summary })",
		},
		"layout_hint": "Keep existing node (x, y) positions when updating existing nodes; set position: { x: 0, y: 0 } (or omit position) on newly added nodes so workflow_apply_draft auto-assigns clean topological wave coordinates.",
	}
}
