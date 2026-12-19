package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type scriptedTurnFunc func(ctx context.Context, sess *scriptedHarnessSession, prompt string) error

type scriptedChatProvider struct {
	mu              sync.Mutex
	harnesses       []chat.HarnessInfo
	startedConfigs  []chat.SessionConfig
	startedSessions []*scriptedHarnessSession
	onTurn          scriptedTurnFunc
}

func (p *scriptedChatProvider) Detect(_ context.Context) []chat.HarnessInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.harnesses) > 0 {
		out := make([]chat.HarnessInfo, len(p.harnesses))
		copy(out, p.harnesses)
		return out
	}
	return []chat.HarnessInfo{
		{
			ID:         chat.HarnessClaude,
			Label:      "Claude Code",
			Protocol:   "stream-json",
			Installed:  true,
			BinaryPath: "/usr/local/bin/claude",
			AuthSource: "host:~/.claude",
			Ready:      true,
			Models:     []string{"claude-sonnet-4-20250514"},
		},
		{
			ID:         chat.HarnessCodex,
			Label:      "Codex",
			Protocol:   "app-server",
			Installed:  true,
			BinaryPath: "/usr/local/bin/codex",
			AuthSource: "host:~/.codex/auth.json",
			Ready:      true,
			Models:     []string{"gpt-5-codex"},
		},
		{
			ID:         chat.HarnessAgy,
			Label:      "Antigravity",
			Protocol:   "stream-json",
			Installed:  true,
			BinaryPath: "/usr/local/bin/agy",
			AuthSource: "host:~/.gemini",
			Ready:      true,
			Models:     []string{"gemini-2.5-pro"},
		},
	}
}

func (p *scriptedChatProvider) StartSession(_ context.Context, cfg chat.SessionConfig) (chat.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := len(p.startedSessions) + 1
	s := &scriptedHarnessSession{
		provider: p,
		cfg:      cfg,
		extID:    fmt.Sprintf("ext_%s_%d", cfg.Harness, idx),
		doneCh:   make(chan struct{}),
	}
	p.startedConfigs = append(p.startedConfigs, cfg)
	p.startedSessions = append(p.startedSessions, s)
	return s, nil
}

type scriptedHarnessSession struct {
	provider *scriptedChatProvider
	cfg      chat.SessionConfig
	extID    string

	mu          sync.Mutex
	prompts     []string
	interrupted bool
	closed      bool
	turnCancel  context.CancelFunc
	closeOnce   sync.Once
	doneCh      chan struct{}
}

func (s *scriptedHarnessSession) Harness() string        { return s.cfg.Harness }
func (s *scriptedHarnessSession) ExternalID() string     { return s.extID }
func (s *scriptedHarnessSession) Done() <-chan struct{}  { return s.doneCh }
func (s *scriptedHarnessSession) WasClosed() bool        { s.mu.Lock(); defer s.mu.Unlock(); return s.closed }
func (s *scriptedHarnessSession) WasInterrupted() bool   { s.mu.Lock(); defer s.mu.Unlock(); return s.interrupted }
func (s *scriptedHarnessSession) Prompts() []string      { s.mu.Lock(); defer s.mu.Unlock(); return append([]string(nil), s.prompts...) }

func (s *scriptedHarnessSession) SendTurn(ctx context.Context, prompt string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("scripted session closed")
	}
	tCtx, cancel := context.WithCancel(ctx)
	s.turnCancel = cancel
	s.prompts = append(s.prompts, prompt)
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		s.turnCancel = nil
		s.mu.Unlock()
	}()

	s.provider.mu.Lock()
	fn := s.provider.onTurn
	s.provider.mu.Unlock()
	if fn == nil {
		if s.cfg.OnEvent != nil {
			s.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantDelta, Text: "ok", SessionRef: s.extID})
			s.cfg.OnEvent(chat.Event{Kind: chat.EventTurnComplete, SessionRef: s.extID, StopReason: "end_turn"})
		}
		return nil
	}
	return fn(tCtx, s, prompt)
}

func (s *scriptedHarnessSession) Interrupt(_ context.Context) error {
	s.mu.Lock()
	s.interrupted = true
	cancel := s.turnCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *scriptedHarnessSession) Close(ctx context.Context) error {
	_ = s.Interrupt(ctx)
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.closeOnce.Do(func() {
		close(s.doneCh)
	})
	return nil
}

func mcpPostJSONRPC(t *testing.T, mcpURL string, method string, id any, params any) map[string]any {
	t.Helper()
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if id != nil {
		reqObj["id"] = id
	}
	if params != nil {
		reqObj["params"] = params
	}
	body, err := json.Marshal(reqObj)
	if err != nil {
		t.Fatalf("marshal rpc %s: %v", method, err)
	}
	resp, err := http.Post(mcpURL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s (%s): %v", mcpURL, method, err)
	}
	defer resp.Body.Close()
	if id == nil {
		notifBody, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusAccepted || len(bytes.TrimSpace(notifBody)) != 0 {
			t.Fatalf("MCP notification %s HTTP status=%d body=%q, want 202 with empty body", method, resp.StatusCode, string(notifBody))
		}
		return map[string]any{}
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("MCP %s HTTP status=%d, want 200", method, resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode MCP %s response: %v", method, err)
	}
	return out
}

func mcpCallToolOverHTTP(t *testing.T, mcpURL string, name string, args map[string]any) (text string, isErr bool) {
	t.Helper()
	out := mcpPostJSONRPC(t, mcpURL, "tools/call", 42, map[string]any{
		"name":      name,
		"arguments": args,
	})
	if rpcErr, hasErr := out["error"]; hasErr && rpcErr != nil {
		t.Fatalf("unexpected JSON-RPC protocol error calling %s: %+v", name, rpcErr)
	}
	resMap, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result in tools/call %s: %+v", name, out)
	}
	isErr, _ = resMap["isError"].(bool)
	contentArr, _ := resMap["content"].([]any)
	if len(contentArr) > 0 {
		if first, ok := contentArr[0].(map[string]any); ok {
			text, _ = first["text"].(string)
		}
	}
	return text, isErr
}

func TestBrainWorkflowCopilotEndToEndMCPStreamingSimulateMutationsAndSwitch(t *testing.T) {
	tmpDir := t.TempDir()
	brainDir := tmpDir + "/brain-copilot"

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

	provider := &scriptedChatProvider{}
	bridge := &fakeServerWorkspaceBridge{}
	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)
	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin

	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        brainDir,
		WorkspaceBridge: bridge,
		SlackClient:     slackCli,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
		ChatProvider:    provider,
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	httpSrv := httptest.NewServer(h.Handler())
	defer httpSrv.Close()

	serveJSON := func(method, path string, reqBody any, wantStatus int, dst any) {
		t.Helper()
		var body *bytes.Reader
		if reqBody != nil {
			b, mErr := json.Marshal(reqBody)
			if mErr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, mErr)
			}
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, body)
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.Handler().ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s status=%d, want %d; body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		if dst != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("decode %s %s (%s): %v", method, path, rec.Body.String(), err)
			}
		}
	}

	// 1. Verify GET /api/v1/brain/config exposes extended chat.HarnessInfo fields.
	var cfgResp brainserver.BrainConfigResponse
	serveJSON(http.MethodGet, "/api/v1/brain/config", nil, http.StatusOK, &cfgResp)
	if len(cfgResp.Harnesses) != 3 || cfgResp.Harnesses[0].Label != "Claude Code" || cfgResp.Harnesses[0].Protocol != "stream-json" {
		t.Fatalf("unexpected BrainConfigResponse.Harnesses: %+v", cfgResp.Harnesses)
	}

	// Seed a Slack workspace + followed channel + historical thread + dry-run FlowRun in SQLite.
	ctx := context.Background()
	_, err = mod.Store().UpsertWorkspaceConfig(ctx, brainstore.WorkspaceConfig{
		Profile:       "acme",
		WorkspaceID:   "T_ACME",
		WorkspaceName: "Acme Eng",
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("UpsertWorkspaceConfig: %v", err)
	}
	followedTrue := true
	if err := mod.Store().ReplaceWorkspaceCatalog(ctx, "acme", []brainstore.Channel{
		{
			Profile:     "acme",
			ChannelID:   "C_INC",
			WorkspaceID: "T_ACME",
			Name:        "incidents",
			DisplayName: "#incidents",
			Kind:        brainstore.ChannelKindPublic,
			Followed:    &followedTrue,
		},
	}); err != nil {
		t.Fatalf("ReplaceWorkspaceCatalog: %v", err)
	}

	now := time.Now().UTC()
	upsertRes, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "acme",
		WorkspaceID:    "T_ACME",
		WorkspaceName:  "Acme Eng",
		ChannelID:      "C_INC",
		ChannelName:    "incidents",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734500000.000100",
		IsActualThread: true,
		CaptureReason:  "followed_channel",
		MentionsSelf:   true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1734500000.000100",
				ThreadTS:     "1734500000.000100",
				AuthorID:     "U_ONCALL",
				AuthorName:   "Marina",
				RawText:      "P0 outage: 502 Bad Gateway spiking on payment-gateway after deploy!",
				RenderedText: "P0 outage: 502 Bad Gateway spiking on payment-gateway after deploy!",
				Source:       "ws",
				MessageTime:  now,
			},
		},
	})
	if err != nil {
		t.Fatalf("UpsertThreadWithMessages: %v", err)
	}
	seededThread := upsertRes.Thread

	historicalRun, err := mod.Store().InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:      seededThread.ID,
		MessageTS:     "1734500000.000100",
		FlowID:        "10-incidents",
		FlowName:      "Incidents & Engineering Escalation",
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: "simulate",
		Status:        "completed",
		Signals: map[string]any{
			"is_relevant":  0.92,
			"needs_engage": 0.40,
		},
		NodeTraces: []brainstore.NodeTrace{
			{
				NodeID:     "n_gate_engage",
				NodeType:   workspace.NodeTypeGate,
				Label:      "Active Incident Response",
				Status:     brainstore.NodeStatusInhibited,
				DurationMs: 1,
				Summary:    "Inhibited: no any-condition matched (needs_engage=0.40 >= 0.45)",
			},
			{
				NodeID:     "n_outbox",
				NodeType:   workspace.NodeTypeOutbox,
				Label:      "Incident Oversee Gate",
				Status:     brainstore.NodeStatusActivated,
				DurationMs: 1,
				Output: map[string]any{
					"dispatched_actions": []map[string]any{
						{
							"kind":           brainstore.ActionKindSlackReaction,
							"policy":         brainstore.ActionPolicyOversee,
							"source_node_id": "n_synth",
							"title":          "React 👀",
							"confidence":     0.88,
							"payload":        map[string]any{"emoji": "eyes"},
						},
					},
				},
			},
		},
		DurationMs: 18,
	})
	if err != nil {
		t.Fatalf("InsertFlowRun: %v", err)
	}

	// Snapshot original disk files so we can verify workflow_apply_draft doesn't overwrite flows/*.yaml
	// and revert-mutation restores agents/*.yaml and context/*.md byte-for-byte!
	origDiskFlow, err := mod.Workspace().GetFlow("10-incidents")
	if err != nil {
		t.Fatalf("GetFlow 10-incidents: %v", err)
	}
	origPlanner, err := mod.Workspace().GetAgent("planner")
	if err != nil {
		t.Fatalf("GetAgent planner: %v", err)
	}
	origCalRules, err := mod.Workspace().GetContextDoc("calibration_rules.md")
	if err != nil {
		t.Fatalf("GetContextDoc calibration_rules.md: %v", err)
	}

	// Connect real WebSocket client to /ws/v1/brain/events.
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws/v1/brain/events"
	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial brain events WS: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "")

	chatEventsCh := make(chan brainserver.BrainChatStreamEvent, 256)
	wsDone := make(chan struct{})
	go func() {
		defer close(wsDone)
		for {
			_, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			var env brainserver.BrainStreamEnvelope
			if json.Unmarshal(data, &env) == nil && env.Kind == "chat_event" && env.ChatEvent != nil {
				chatEventsCh <- *env.ChatEvent
			}
		}
	}()

	// 2. Session CRUD: Create two sessions, filter by flow_id, get, delete one.
	var createResp1 struct {
		Session  brainstore.ChatSession   `json:"session"`
		Messages []brainstore.ChatMessage `json:"messages"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions", map[string]any{
		"flow_id":     "10-incidents",
		"flow_run_id": historicalRun.ID,
		"harness":     "claude",
		"model":       "claude-sonnet-4-20250514",
	}, http.StatusCreated, &createResp1)
	if createResp1.Session.ID == "" || createResp1.Session.DraftFlow == nil || createResp1.Session.DraftFlow.ID != "10-incidents" {
		t.Fatalf("unexpected created session 1: %+v", createResp1.Session)
	}

	var createResp2 struct {
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions", map[string]any{
		"flow_id": "90-default-triage",
		"harness": "codex",
	}, http.StatusCreated, &createResp2)

	var listFiltered struct {
		Sessions []brainstore.ChatSession `json:"sessions"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/chat/sessions?flow_id=10-incidents&limit=10", nil, http.StatusOK, &listFiltered)
	if len(listFiltered.Sessions) != 1 || listFiltered.Sessions[0].ID != createResp1.Session.ID {
		t.Fatalf("expected 1 session for flow_id=10-incidents, got %+v", listFiltered.Sessions)
	}

	var delResp1, delResp2 struct {
		OK bool `json:"ok"`
	}
	serveJSON(http.MethodDelete, "/api/v1/brain/chat/sessions/"+createResp2.Session.ID, nil, http.StatusOK, &delResp1)
	if !delResp1.OK {
		t.Fatalf("expected ok=true on first delete of session %s", createResp2.Session.ID)
	}
	// Verify DELETE is idempotent: deleting the same session ID a second time returns 200 OK {"ok": true}!
	serveJSON(http.MethodDelete, "/api/v1/brain/chat/sessions/"+createResp2.Session.ID, nil, http.StatusOK, &delResp2)
	if !delResp2.OK {
		t.Fatalf("expected ok=true on idempotent second delete of session %s", createResp2.Session.ID)
	}
	serveJSON(http.MethodGet, "/api/v1/brain/chat/sessions/"+createResp2.Session.ID, nil, http.StatusNotFound, nil)

	// Verify WebSocket received "session_deleted" broadcast for createResp2.Session.ID.
	sawSessionDeleted := false
	delDeadline := time.After(2 * time.Second)
	for !sawSessionDeleted {
		select {
		case ev := <-chatEventsCh:
			if ev.Type == "session_deleted" && ev.SessionID == createResp2.Session.ID {
				if ev.FlowID != "90-default-triage" {
					t.Fatalf("expected session_deleted flow_id=90-default-triage, got %q", ev.FlowID)
				}
				sawSessionDeleted = true
			}
		case <-delDeadline:
			t.Fatalf("timed out waiting for session_deleted WS event for %s", createResp2.Session.ID)
		}
	}

	// 3. Turn 1 (on claude): Full Loopback HTTP MCP JSON-RPC roundtrip exercising all 8 MCP tools!
	provider.onTurn = func(tCtx context.Context, sess *scriptedHarnessSession, prompt string) error {
		if len(sess.cfg.MCPServers) != 1 || sess.cfg.MCPServers[0].Name != chat.MCPServerName {
			return fmt.Errorf("expected %s MCP server config, got %+v", chat.MCPServerName, sess.cfg.MCPServers)
		}
		mcpURL := sess.cfg.MCPServers[0].HTTPURL

		// Verify GET returns 405 Method Not Allowed per MCP Streamable HTTP spec.
		getResp, gErr := http.Get(mcpURL)
		if gErr != nil {
			return gErr
		}
		_ = getResp.Body.Close()
		if getResp.StatusCode != http.StatusMethodNotAllowed {
			return fmt.Errorf("expected 405 on GET %s, got %d", mcpURL, getResp.StatusCode)
		}

		// MCP JSON-RPC handshake + discovery.
		_ = mcpPostJSONRPC(t, mcpURL, "initialize", 1, map[string]any{"protocolVersion": "2025-03-26"})
		_ = mcpPostJSONRPC(t, mcpURL, "notifications/initialized", nil, nil)
		_ = mcpPostJSONRPC(t, mcpURL, "ping", 2, nil)
		toolsOut := mcpPostJSONRPC(t, mcpURL, "tools/list", 3, nil)
		resObj, _ := toolsOut["result"].(map[string]any)
		toolsArr, _ := resObj["tools"].([]any)
		if len(toolsArr) != 8 {
			return fmt.Errorf("expected 8 MCP tools, got %d", len(toolsArr))
		}

		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventThought,
			Text:       "Inspecionando contexto, execução histórica e ajustando o DAG...",
			SessionRef: sess.extID,
		})

		// (a) workflow_get_context
		ctxText, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowGetContext, map[string]any{})
		if isErr {
			return fmt.Errorf("workflow_get_context failed: %s", ctxText)
		}
		if !strings.Contains(ctxText, "litchi-core") || !strings.Contains(ctxText, "#incidents") || !strings.Contains(ctxText, "n_gate_engage") {
			return fmt.Errorf("workflow_get_context missing expected project/channel/node metadata: %s", ctxText)
		}

		// (b) workflow_inspect_run (omitting run_id -> defaults to active_run_id!)
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventToolCall,
			CallID:     "call_inspect",
			ToolName:   "mcp__litchi_workflow__workflow_inspect_run",
			Input:      map[string]any{},
			SessionRef: sess.extID,
		})
		runText, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowInspectRun, map[string]any{})
		if isErr {
			return fmt.Errorf("workflow_inspect_run failed: %s", runText)
		}
		if !strings.Contains(runText, "502 Bad Gateway") || !strings.Contains(runText, "React 👀") {
			return fmt.Errorf("workflow_inspect_run missing thread message or reconstructed dry-run action: %s", runText)
		}
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventToolResult,
			CallID:     "call_inspect",
			ToolName:   "mcp__litchi_workflow__workflow_inspect_run",
			Content:    map[string]any{"inspected": historicalRun.ID},
			SessionRef: sess.extID,
		})

		// (c) workflow_apply_draft: first test DAG cycle error -> self-correct in same turn!
		cyclicYAML := `
id: 10-incidents
name: "Broken Cycle"
nodes:
  - { id: n1, type: gate, label: "N1" }
  - { id: n2, type: gate, label: "N2" }
edges:
  - { id: e1, from: n1, to: n2 }
  - { id: e2, from: n2, to: n1 }
`
		errText, isCyclicErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowApplyDraft, map[string]any{
			"raw_yaml": cyclicYAML,
		})
		if !isCyclicErr || !strings.Contains(strings.ToLower(errText), "cycle") {
			return fmt.Errorf("expected cycle diagnostic with isError=true, got isErr=%v text=%s", isCyclicErr, errText)
		}

		// Now apply valid updated draft (passing a DIFFERENT top-level id to verify canonical flow_id 10-incidents is preserved,
		// preserving n_trig at (80, 200), editing n_gate, adding n_outbox at (0,0) -> auto-layout!).
		validYAML := `
id: ai-invented-renamed-id
name: "Incidents & Engineering Escalation"
enabled: true
priority: 10
nodes:
  - id: n_trigger
    type: trigger
    label: "Incident & Eng Channels"
    position: { x: 80, y: 200 }
    config:
      workspaces: ["*"]
      channel_kinds: ["public_channel", "private_channel"]
      channels: ["#incidents", "#alerts", "#eng-prod", "#infra-prod"]
      require_mention: false
      ignore_self_last_message: true
  - id: n_gate_engage
    type: gate
    label: "Lowered Threshold Gate"
    position: { x: 360, y: 200 }
    config:
      all: []
  - id: n_new_outbox
    type: outbox
    label: "Auto-Laid-Out Outbox"
    position: { x: 0, y: 0 }
    config:
      default_policy: "oversee"
edges:
  - { id: e1, from: n_trigger, to: n_gate_engage }
  - { id: e_new, from: n_gate_engage, to: n_new_outbox }
`
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventToolCall,
			CallID:     "call_draft",
			ToolName:   "mcp__litchi_workflow__workflow_apply_draft",
			Input:      map[string]any{"raw_yaml": validYAML},
			SessionRef: sess.extID,
		})
		draftText, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowApplyDraft, map[string]any{
			"raw_yaml": validYAML,
		})
		if isErr {
			return fmt.Errorf("workflow_apply_draft valid YAML failed: %s", draftText)
		}
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventToolResult,
			CallID:     "call_draft",
			ToolName:   "mcp__litchi_workflow__workflow_apply_draft",
			Content:    map[string]any{"applied": true},
			SessionRef: sess.extID,
		})

		// (d) workflow_simulate without thread_id -> must default to historicalRun's thread_id!
		simText, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowSimulate, map[string]any{})
		if isErr {
			return fmt.Errorf("workflow_simulate failed: %s", simText)
		}
		if !strings.Contains(simText, seededThread.ID) {
			return fmt.Errorf("expected simulation to replay on inspected run thread %s, got: %s", seededThread.ID, simText)
		}

		// (e) workflow_get_agent & workflow_upsert_agent (1 created + 1 updated)
		if agText, agErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowGetAgent, map[string]any{"id": "planner"}); agErr || !strings.Contains(agText, "planner") {
			return fmt.Errorf("workflow_get_agent failed: %v %s", agErr, agText)
		}
		if upText, upErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertAgent, map[string]any{
			"id":            "sre-triage",
			"name":          "SRE Triage Bot",
			"harness":       "claude",
			"system_prompt": "Investigate 502 incidents rapidly.",
		}); upErr {
			return fmt.Errorf("workflow_upsert_agent create failed: %s", upText)
		}
		if upText, upErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertAgent, map[string]any{
			"id":            "planner",
			"name":          "Updated Planner Name",
			"harness":       "claude",
			"system_prompt": "Updated system prompt for planner.",
		}); upErr {
			return fmt.Errorf("workflow_upsert_agent update failed: %s", upText)
		}

		// (f) workflow_get_context_doc & workflow_upsert_context_doc (append_bullet on existing + replace creating new)
		if docText, docErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowGetContextDoc, map[string]any{"filename": "calibration_rules.md"}); docErr || !strings.Contains(docText, "Oversee") {
			return fmt.Errorf("workflow_get_context_doc failed: %v %s", docErr, docText)
		}
		if upDocText, upDocErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "calibration_rules.md",
			"mode":     "append_bullet",
			"content":  "Sempre priorizar erros 502 do payment-gateway como P0.",
		}); upDocErr {
			return fmt.Errorf("workflow_upsert_context_doc append_bullet failed: %s", upDocText)
		}
		if upDocText, upDocErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "incident_playbook.md",
			"mode":     "replace",
			"content":  "# Incident Playbook\n\n- Check gateway upstream health.\n",
		}); upDocErr {
			return fmt.Errorf("workflow_upsert_context_doc replace create failed: %s", upDocText)
		}

		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventAssistantDelta,
			Text:       "Ajustei o gate, simulei na thread histórica e atualizei agentes e regras!",
			SessionRef: sess.extID,
		})
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventTurnComplete,
			SessionRef: sess.extID,
			StopReason: "end_turn",
		})
		return nil
	}

	var sendResp1 struct {
		Session     brainstore.ChatSession `json:"session"`
		UserMessage brainstore.ChatMessage `json:"user_message"`
	}
	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/messages",
		map[string]any{
			"content":          "Por que o n_gate_engage foi inibido? Ajuste o workflow, re-simule e salve a regra.",
			"active_run_id":    historicalRun.ID,
			"selected_node_id": "n_gate_engage",
		},
		http.StatusAccepted,
		&sendResp1,
	)
	if sendResp1.UserMessage.Role != brainstore.ChatRoleUser {
		t.Fatalf("expected user_message role=user, got %+v", sendResp1.UserMessage)
	}

	// Collect WebSocket chat_event stream until turn_complete!
	seenTypes := make(map[string]int)
	var completedEvent *brainserver.BrainChatStreamEvent
	var draftEvent *brainserver.BrainChatStreamEvent
	var simEvent *brainserver.BrainChatStreamEvent
	var normalizedToolNames []string

	deadline := time.After(5 * time.Second)
	for completedEvent == nil {
		select {
		case ev := <-chatEventsCh:
			if ev.SessionID != createResp1.Session.ID {
				continue
			}
			seenTypes[ev.Type]++
			switch ev.Type {
			case "tool_call":
				if ev.ToolCall != nil {
					normalizedToolNames = append(normalizedToolNames, ev.ToolCall.Name)
				}
			case "draft_updated":
				cp := ev
				draftEvent = &cp
			case "simulation_completed":
				cp := ev
				simEvent = &cp
			case "turn_complete":
				cp := ev
				completedEvent = &cp
			case "error":
				t.Fatalf("unexpected turn error event: %s", ev.Error)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_complete WS event; seenTypes=%+v", seenTypes)
		}
	}

	for _, requiredType := range []string{
		"turn_started",
		"thought_delta",
		"tool_call",
		"tool_result",
		"draft_updated",
		"simulation_completed",
		"workspace_mutated",
		"assistant_delta",
		"turn_complete",
	} {
		if seenTypes[requiredType] == 0 {
			t.Fatalf("missing expected WS chat_event type %q; seen=%+v", requiredType, seenTypes)
		}
	}

	// Verify MCP prefix was stripped from streamed tool_call names!
	for _, tn := range normalizedToolNames {
		if strings.HasPrefix(tn, "mcp__") {
			t.Fatalf("expected canonical stripped tool name, got %q", tn)
		}
	}

	// Verify draft_updated layout coordinates & diff, and verify production disk flow was NOT overwritten!
	if draftEvent == nil || draftEvent.DraftFlow == nil || draftEvent.DraftDiff == nil {
		t.Fatalf("missing draft_flow or draft_diff on draft_updated event: %+v", draftEvent)
	}
	if draftEvent.DraftFlow.ID != "10-incidents" || draftEvent.FlowID != "10-incidents" {
		t.Fatalf("expected canonical flow_id 10-incidents preserved on draft_updated, got draft_flow.id=%q flow_id=%q",
			draftEvent.DraftFlow.ID, draftEvent.FlowID)
	}
	var newOutboxNode *workspace.NodeSpec
	var trigNode *workspace.NodeSpec
	for i := range draftEvent.DraftFlow.Nodes {
		n := &draftEvent.DraftFlow.Nodes[i]
		if n.ID == "n_new_outbox" {
			newOutboxNode = n
		}
		if n.ID == "n_trigger" {
			trigNode = n
		}
	}
	if trigNode == nil || trigNode.Position.X != 80 || trigNode.Position.Y != 200 {
		t.Fatalf("expected n_trigger position (80, 200) preserved, got %+v", trigNode)
	}
	// n_new_outbox is in wave 2, idx 0 -> x = 80 + 2*280 = 640, y = 180 + 0*150 = 180.
	if newOutboxNode == nil || newOutboxNode.Position.X != 640 || newOutboxNode.Position.Y != 180 {
		t.Fatalf("expected n_new_outbox auto-layout (640, 180), got %+v", newOutboxNode)
	}
	if len(draftEvent.DraftDiff.AddedNodeIDs) != 1 || draftEvent.DraftDiff.AddedNodeIDs[0] != "n_new_outbox" {
		t.Fatalf("unexpected DraftDiff.AddedNodeIDs: %+v", draftEvent.DraftDiff)
	}
	if len(draftEvent.DraftDiff.UpdatedNodeIDs) != 1 || draftEvent.DraftDiff.UpdatedNodeIDs[0] != "n_gate_engage" {
		t.Fatalf("unexpected DraftDiff.UpdatedNodeIDs: %+v", draftEvent.DraftDiff)
	}

	diskFlowNow, err := mod.Workspace().GetFlow("10-incidents")
	if err != nil {
		t.Fatalf("GetFlow after draft update: %v", err)
	}
	if len(diskFlowNow.Nodes) != len(origDiskFlow.Nodes) {
		t.Fatalf("workflow_apply_draft must NOT overwrite disk flows/*.yaml! disk nodes=%d, want %d", len(diskFlowNow.Nodes), len(origDiskFlow.Nodes))
	}

	// Verify simulation_completed event replayed against seededThread.ID.
	if simEvent == nil || simEvent.Simulation == nil || simEvent.Simulation.Run == nil {
		t.Fatalf("missing simulation payload on simulation_completed event")
	}
	if simEvent.Simulation.Run.ThreadID != seededThread.ID {
		t.Fatalf("expected simulation run thread_id=%q, got %q", seededThread.ID, simEvent.Simulation.Run.ThreadID)
	}

	// 4. Verify persisted messages & 1-click revert-mutation for created & updated agents and context docs!
	var detailResp struct {
		Session  brainstore.ChatSession   `json:"session"`
		Messages []brainstore.ChatMessage `json:"messages"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/chat/sessions/"+createResp1.Session.ID, nil, http.StatusOK, &detailResp)
	if detailResp.Session.Status != brainstore.ChatSessionStatusIdle {
		t.Fatalf("expected idle session after turn_complete, got %q", detailResp.Session.Status)
	}
	if len(detailResp.Messages) != 2 {
		t.Fatalf("expected 2 persisted messages (user + assistant), got %d", len(detailResp.Messages))
	}
	assistantMsg := detailResp.Messages[1]
	if len(assistantMsg.WorkspaceMutations) != 4 {
		t.Fatalf("expected 4 workspace mutations recorded on assistant message, got %+v", assistantMsg.WorkspaceMutations)
	}

	// Revert newly created agent (sre-triage) -> must be deleted!
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/revert-mutation", map[string]any{
		"message_id": assistantMsg.ID,
		"kind":       "agent",
		"target_id":  "sre-triage",
	}, http.StatusOK, nil)
	if _, err := mod.Workspace().GetAgent("sre-triage"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected newly created agent sre-triage to be deleted on revert, got err=%v", err)
	}

	// Revert updated agent (planner) -> must restore original RawYAML!
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/revert-mutation", map[string]any{
		"message_id": assistantMsg.ID,
		"kind":       "agent",
		"target_id":  "planner",
	}, http.StatusOK, nil)
	restoredPlanner, err := mod.Workspace().GetAgent("planner")
	if err != nil || restoredPlanner.RawYAML != origPlanner.RawYAML {
		t.Fatalf("expected planner RawYAML restored on revert; err=%v, got=%q, want=%q", err, restoredPlanner.RawYAML, origPlanner.RawYAML)
	}

	// Revert newly created context doc (incident_playbook.md) -> must be deleted!
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/revert-mutation", map[string]any{
		"message_id": assistantMsg.ID,
		"kind":       "context",
		"target_id":  "incident_playbook.md",
	}, http.StatusOK, nil)
	if _, err := mod.Workspace().GetContextDoc("incident_playbook.md"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected newly created incident_playbook.md to be deleted on revert, got err=%v", err)
	}

	// Revert updated context doc (calibration_rules.md) -> must restore exact previous content!
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/revert-mutation", map[string]any{
		"message_id": assistantMsg.ID,
		"kind":       "context",
		"target_id":  "calibration_rules.md",
	}, http.StatusOK, nil)
	restoredCalRules, err := mod.Workspace().GetContextDoc("calibration_rules.md")
	if err != nil || restoredCalRules.Content != origCalRules.Content {
		t.Fatalf("expected calibration_rules.md restored on revert; err=%v, got=%q, want=%q", err, restoredCalRules.Content, origCalRules.Content)
	}

	// 5. Turn 2: Manual canvas edit (<canvas_update>) + Mid-session harness switch (claude -> codex)!
	manualEditedFlow := *detailResp.Session.DraftFlow
	manualEditedFlow.Nodes = append(manualEditedFlow.Nodes, workspace.NodeSpec{
		ID:       "n_user_manual",
		Type:     workspace.NodeTypeContext,
		Label:    "Manual User Context Node",
		Position: workspace.Position{X: 220, Y: 420},
		Config:   map[string]any{"files": []any{"identity.md"}},
	})

	provider.onTurn = func(tCtx context.Context, sess *scriptedHarnessSession, prompt string) error {
		if sess.Harness() != chat.HarnessCodex {
			return fmt.Errorf("expected switched harness=codex, got %q", sess.Harness())
		}
		if !strings.Contains(sess.cfg.SystemPrompt, "<conversation_history>") ||
			!strings.Contains(sess.cfg.SystemPrompt, "Ajustei o gate, simulei na thread histórica") {
			return fmt.Errorf("expected switched session SystemPrompt to contain prior conversation transcript, got: %s", sess.cfg.SystemPrompt)
		}
		if !strings.Contains(prompt, "<canvas_update>") {
			return fmt.Errorf("expected <canvas_update> prepended when user manually edited canvas, got prompt: %s", prompt)
		}

		// Confirm workflow_get_context sees the user's manual node!
		ctxText, isErr := mcpCallToolOverHTTP(t, sess.cfg.MCPServers[0].HTTPURL, chat.ToolWorkflowGetContext, map[string]any{})
		if isErr || !strings.Contains(ctxText, "n_user_manual") {
			return fmt.Errorf("expected workflow_get_context to include n_user_manual: %v %s", isErr, ctxText)
		}

		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventAssistantDelta,
			Text:       "Vi sua edição manual n_user_manual no Codex!",
			SessionRef: sess.extID,
		})
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventTurnComplete,
			SessionRef: sess.extID,
			StopReason: "end_turn",
		})
		return nil
	}

	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/messages",
		map[string]any{
			"content":    "Continue no Codex preservando o nó que adicionei na mão.",
			"harness":    "codex",
			"model":      "gpt-5-codex",
			"draft_flow": manualEditedFlow,
			"draft_rev":  2,
		},
		http.StatusAccepted,
		nil,
	)

	// Wait for Turn 2 turn_complete.
	turn2Done := false
	deadline2 := time.After(5 * time.Second)
	for !turn2Done {
		select {
		case ev := <-chatEventsCh:
			if ev.SessionID != createResp1.Session.ID {
				continue
			}
			if ev.Type == "error" {
				t.Fatalf("Turn 2 failed with error: %s", ev.Error)
			}
			if ev.Type == "turn_complete" {
				turn2Done = true
			}
		case <-deadline2:
			t.Fatalf("timed out waiting for Turn 2 turn_complete")
		}
	}

	provider.mu.Lock()
	if len(provider.startedSessions) != 2 {
		provider.mu.Unlock()
		t.Fatalf("expected 2 live sessions started across claude->codex switch, got %d", len(provider.startedSessions))
	}
	firstLive := provider.startedSessions[0]
	secondLive := provider.startedSessions[1]
	provider.mu.Unlock()

	if !firstLive.WasClosed() {
		t.Fatalf("expected previous claude live Session to be cleanly closed on mid-session harness switch")
	}
	if secondLive.Harness() != chat.HarnessCodex {
		t.Fatalf("expected second live Session harness=codex, got %q", secondLive.Harness())
	}

	// 6. Turn 3: Test POST /stop interrupting a long-running turn cleanly!
	turn3Started := make(chan struct{})
	provider.onTurn = func(tCtx context.Context, sess *scriptedHarnessSession, _ string) error {
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventAssistantDelta,
			Text:       "Gerando resposta longa...",
			SessionRef: sess.extID,
		})
		close(turn3Started)
		<-tCtx.Done()
		return tCtx.Err()
	}

	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/messages",
		map[string]any{"content": "Faça uma análise longa que vou interromper."},
		http.StatusAccepted,
		nil,
	)

	select {
	case <-turn3Started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Turn 3 to start")
	}

	// Sending another message while running must return 409 Conflict!
	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/messages",
		map[string]any{"content": "Mensagem concorrente"},
		http.StatusConflict,
		nil,
	)

	var stopResp struct {
		OK      bool                   `json:"ok"`
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/stop",
		nil,
		http.StatusOK,
		&stopResp,
	)
	if !stopResp.OK || stopResp.Session.Status != brainstore.ChatSessionStatusIdle {
		t.Fatalf("expected ok=true and status=idle after stop, got %+v", stopResp)
	}
	if !secondLive.WasInterrupted() || !secondLive.WasClosed() {
		t.Fatalf("expected stopped persistent live Session to be interrupted AND closed (interrupted=%v closed=%v)", secondLive.WasInterrupted(), secondLive.WasClosed())
	}

	// Drain Turn 3's turn_complete event after stop, then verify concurrent POST /messages burst
	// reserves startingTurn atomically (exactly 1 wins 202 Accepted, all contenders get 409 Conflict)
	// and launches a fresh clean live Session (#3) without leftover frames from stopped Session #2!
	turn3Drained := false
	drainDeadline := time.After(3 * time.Second)
	for !turn3Drained {
		select {
		case ev := <-chatEventsCh:
			if ev.SessionID == createResp1.Session.ID && ev.Type == "turn_complete" {
				turn3Drained = true
			}
		case <-drainDeadline:
			t.Fatalf("timed out waiting for stopped Turn 3 turn_complete")
		}
	}

	provider.onTurn = func(_ context.Context, sess *scriptedHarnessSession, _ string) error {
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventAssistantDelta,
			Text:       "Nova sessão limpa após stop!",
			SessionRef: sess.extID,
		})
		sess.cfg.OnEvent(chat.Event{
			Kind:       chat.EventTurnComplete,
			SessionRef: sess.extID,
			StopReason: "end_turn",
		})
		return nil
	}

	const burstN = 5
	codes := make([]int, burstN)
	var burstWG sync.WaitGroup
	startGate := make(chan struct{})
	for i := 0; i < burstN; i++ {
		i := i
		burstWG.Add(1)
		go func() {
			defer burstWG.Done()
			<-startGate
			b, _ := json.Marshal(map[string]any{"content": fmt.Sprintf("Burst message %d", i)})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/brain/chat/sessions/"+createResp1.Session.ID+"/messages", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.Handler().ServeHTTP(rec, req)
			codes[i] = rec.Code
		}()
	}
	close(startGate)
	burstWG.Wait()

	acceptedCount, conflictCount := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusAccepted:
			acceptedCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("unexpected HTTP status in concurrent POST /messages burst: %d (all=%v)", code, codes)
		}
	}
	if acceptedCount != 1 || conflictCount != burstN-1 {
		t.Fatalf("expected 1x 202 and %dx 409 in concurrent burst, got codes=%v", burstN-1, codes)
	}

	turn4Done := false
	deadline4 := time.After(4 * time.Second)
	for !turn4Done {
		select {
		case ev := <-chatEventsCh:
			if ev.SessionID == createResp1.Session.ID && ev.Type == "turn_complete" {
				turn4Done = true
			}
		case <-deadline4:
			t.Fatalf("timed out waiting for Turn 4 turn_complete")
		}
	}

	provider.mu.Lock()
	totalLiveSessions := len(provider.startedSessions)
	provider.mu.Unlock()
	if totalLiveSessions != 3 {
		t.Fatalf("expected 3rd clean live Session started after stopped Turn 3 closed Session #2, got %d", totalLiveSessions)
	}

	_ = wsConn.Close(websocket.StatusNormalClosure, "")
	<-wsDone
}

func TestBrainWorkflowCopilotFallbackProviderStructuredFlowTestInputAndErrorRecovery(t *testing.T) {
	tmpDir := t.TempDir()
	brainDir := tmpDir + "/brain-fallback"

	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	// Mock OpenAI HTTP endpoint driving RunnerFallbackProvider's DirectTools loop!
	callNum := 0
	var callMu sync.Mutex
	failNext := false

	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callMu.Lock()
		if failNext {
			failNext = false
			callMu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		callNum++
		step := callNum
		callMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		var reply string
		switch step {
		case 1:
			// Apply draft via structured `flow` JSON object (not raw_yaml).
			reply = `<tool_call>{"name":"workflow_apply_draft","arguments":{"flow":{"id":"custom-dm-flow","name":"DM Escalation","enabled":true,"priority":20,"nodes":[{"id":"n_dm_trig","type":"trigger","label":"DMs","position":{"x":0,"y":0},"config":{"channel_kinds":["dm"]}},{"id":"n_dm_out","type":"outbox","label":"Oversee","position":{"x":0,"y":0},"config":{"default_policy":"oversee"}}],"edges":[{"id":"e1","from":"n_dm_trig","to":"n_dm_out"}]}}}</tool_call>`
		case 2:
			// Simulate using synthetic `test_input`.
			reply = `<tool_call>{"name":"workflow_simulate","arguments":{"test_input":{"channel_name":"dm-ceo","channel_kind":"dm","author_name":"CEO","text":"Precisamos revisar o incidente agora!","mentions_self":true}}}</tool_call>`
		case 3:
			// Create a brand-new context doc and then append a bullet to it in the SAME turn (coalesced mutation!).
			reply = `<tool_call>{"name":"workflow_upsert_context_doc","arguments":{"filename":"dm_rules","mode":"replace","content":"# DM Rules\n\n- Respond quickly to leadership DMs.\n"}}</tool_call>`
		case 4:
			reply = `<tool_call>{"name":"workflow_upsert_context_doc","arguments":{"filename":"dm_rules.md","mode":"append_bullet","content":"Never auto-send without Oversee."}}</tool_call>`
		default:
			reply = "Fluxo DM criado, simulado com test_input e regras salvas!"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": reply}},
			},
		})
	}))
	defer openAISrv.Close()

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
		BrainDir:    brainDir,
		SlackClient: slackCli,
		// Omit ChatProvider to exercise default RunnerFallbackProvider wiring!
		AgentRunner: &agents.Runner{
			DisableHostPath: true,
			OpenAIBaseURL:   openAISrv.URL,
			LookupSecret: func(key string) (string, bool) {
				if key == "OPENAI_API_KEY" {
					return "sk-fallback-test", true
				}
				return "", false
			},
		},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	subCh, unsub := mod.Broker().Subscribe()
	defer unsub()

	serveJSON := func(method, path string, reqBody any, wantStatus int, dst any) {
		t.Helper()
		var body *bytes.Reader
		if reqBody != nil {
			b, _ := json.Marshal(reqBody)
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, body)
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.Handler().ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s status=%d, want %d; body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		if dst != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("decode %s %s: %v", method, path, err)
			}
		}
	}

	// Validation & 404 / idempotent DELETE checks.
	serveJSON(http.MethodGet, "/api/v1/brain/chat/sessions/cs_nonexistent", nil, http.StatusNotFound, nil)
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/cs_nonexistent/stop", nil, http.StatusNotFound, nil)
	serveJSON(http.MethodDelete, "/api/v1/brain/chat/sessions/cs_nonexistent", nil, http.StatusOK, nil)

	var created struct {
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions", map[string]any{
		"harness": "openai_api",
		"model":   "gpt-4.1",
	}, http.StatusCreated, &created)

	// Empty message content -> 400 Bad Request.
	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+created.Session.ID+"/messages",
		map[string]any{"content": "   "},
		http.StatusBadRequest,
		nil,
	)

	// 1. Trigger a failing turn first and verify error event + session recovery.
	callMu.Lock()
	failNext = true
	callMu.Unlock()

	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+created.Session.ID+"/messages",
		map[string]any{"content": "Teste de falha inicial"},
		http.StatusAccepted,
		nil,
	)

	sawErrEvent := false
	errDeadline := time.After(4 * time.Second)
	for !sawErrEvent {
		select {
		case env := <-subCh:
			if env.Kind == "chat_event" && env.ChatEvent != nil && env.ChatEvent.SessionID == created.Session.ID {
				if env.ChatEvent.Type == "error" {
					sawErrEvent = true
				}
			}
		case <-errDeadline:
			t.Fatalf("timed out waiting for error chat_event")
		}
	}

	var afterErr struct {
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(http.MethodGet, "/api/v1/brain/chat/sessions/"+created.Session.ID, nil, http.StatusOK, &afterErr)
	if afterErr.Session.Status != brainstore.ChatSessionStatusError {
		t.Fatalf("expected session status=error after failed turn, got %q", afterErr.Session.Status)
	}

	// 2. Follow-up turn succeeds via RunnerFallbackProvider DirectTools loop!
	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+created.Session.ID+"/messages",
		map[string]any{"content": "Crie um fluxo de DMs, simule com test_input e crie dm_rules.md."},
		http.StatusAccepted,
		nil,
	)

	var completedMsg *brainstore.ChatMessage
	sawSimCustom := false
	okDeadline := time.After(5 * time.Second)
	for completedMsg == nil {
		select {
		case env := <-subCh:
			if env.Kind != "chat_event" || env.ChatEvent == nil || env.ChatEvent.SessionID != created.Session.ID {
				continue
			}
			switch env.ChatEvent.Type {
			case "simulation_completed":
				if env.ChatEvent.Simulation != nil &&
					env.ChatEvent.Simulation.Run != nil &&
					env.ChatEvent.Simulation.Run.ThreadID == "sim_custom_input" {
					sawSimCustom = true
				}
			case "error":
				t.Fatalf("unexpected error on recovery turn: %s", env.ChatEvent.Error)
			case "turn_complete":
				completedMsg = env.ChatEvent.Message
			}
		case <-okDeadline:
			t.Fatalf("timed out waiting for recovery turn_complete")
		}
	}

	if !sawSimCustom {
		t.Fatalf("expected simulation_completed with sim_custom_input thread")
	}
	if len(completedMsg.WorkspaceMutations) != 1 || completedMsg.WorkspaceMutations[0].Action != brainstore.MutationActionCreated {
		t.Fatalf("expected coalesced mutation to preserve action=created, got %+v", completedMsg.WorkspaceMutations)
	}

	// Reverting coalesced created+appended doc must delete dm_rules.md completely!
	serveJSON(
		http.MethodPost,
		"/api/v1/brain/chat/sessions/"+created.Session.ID+"/revert-mutation",
		map[string]any{
			"message_id": completedMsg.ID,
			"kind":       "context",
			"target_id":  "dm_rules.md",
		},
		http.StatusOK,
		nil,
	)
	if _, err := mod.Workspace().GetContextDoc("dm_rules.md"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected dm_rules.md deleted after revert of coalesced created mutation, got %v", err)
	}
}

func TestBrainChatRevertConflictsRequiredContentEmptyDocsModelRunResetAndMultiBlockMessages(t *testing.T) {
	tmpDir := t.TempDir()
	brainDir := tmpDir + "/brain-copilot-regressions"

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

	provider := &scriptedChatProvider{}
	bridge := &fakeServerWorkspaceBridge{}
	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)
	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin

	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        brainDir,
		WorkspaceBridge: bridge,
		SlackClient:     slackCli,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
		ChatProvider:    provider,
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	httpSrv := httptest.NewServer(h.Handler())
	defer httpSrv.Close()

	serveJSON := func(method, path string, reqBody any, wantStatus int, dst any) {
		t.Helper()
		var body *bytes.Reader
		if reqBody != nil {
			b, mErr := json.Marshal(reqBody)
			if mErr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, mErr)
			}
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, body)
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.Handler().ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s status=%d, want %d; body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		if dst != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("decode %s %s (%s): %v", method, path, rec.Body.String(), err)
			}
		}
	}

	ctx := context.Background()
	now := time.Now().UTC()

	// Seed two distinct Slack threads + historical runs so we can verify active_run_id
	// switching and clearing resets lastInspectedThreadID!
	th1Res, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "acme",
		WorkspaceID:    "T_ACME",
		WorkspaceName:  "Acme Eng",
		ChannelID:      "C_INC",
		ChannelName:    "incidents",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734600001.000100",
		IsActualThread: true,
		CaptureReason:  "followed_channel",
		MentionsSelf:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734600001.000100",
			ThreadTS:     "1734600001.000100",
			AuthorID:     "U_1",
			AuthorName:   "Alice",
			RawText:      "Thread 1 incident payload",
			RenderedText: "Thread 1 incident payload",
			Source:       "sync",
			MessageTime:  now,
		}},
	})
	if err != nil {
		t.Fatalf("UpsertThreadWithMessages th1: %v", err)
	}
	th2Res, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Profile:        "acme",
		WorkspaceID:    "T_ACME",
		WorkspaceName:  "Acme Eng",
		ChannelID:      "C_INC",
		ChannelName:    "incidents",
		ChannelKind:    "public_channel",
		ThreadTS:       "1734600002.000200",
		IsActualThread: true,
		CaptureReason:  "followed_channel",
		MentionsSelf:   true,
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    "1734600002.000200",
			ThreadTS:     "1734600002.000200",
			AuthorID:     "U_2",
			AuthorName:   "Bob",
			RawText:      "Thread 2 release question",
			RenderedText: "Thread 2 release question",
			Source:       "sync",
			MessageTime:  now,
		}},
	})
	if err != nil {
		t.Fatalf("UpsertThreadWithMessages th2: %v", err)
	}

	run1, err := mod.Store().InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:  th1Res.Thread.ID,
		MessageTS: "1734600001.000100",
		FlowID:    "90-default-triage",
		FlowName:  "Default Triage",
		Mode:      brainstore.FlowRunModeLive,
		Status:    "completed",
	})
	if err != nil {
		t.Fatalf("InsertFlowRun run1: %v", err)
	}
	run2, err := mod.Store().InsertFlowRun(ctx, brainstore.FlowRun{
		ThreadID:  th2Res.Thread.ID,
		MessageTS: "1734600002.000200",
		FlowID:    "90-default-triage",
		FlowName:  "Default Triage",
		Mode:      brainstore.FlowRunModeLive,
		Status:    "completed",
	})
	if err != nil {
		t.Fatalf("InsertFlowRun run2: %v", err)
	}

	// Seed an existing EMPTY context document on disk (`empty_notes.md`).
	if _, err := mod.Workspace().PutContextDoc("empty_notes.md", ""); err != nil {
		t.Fatalf("PutContextDoc empty_notes.md: %v", err)
	}
	origIdentity, err := mod.Workspace().GetContextDoc("identity.md")
	if err != nil {
		t.Fatalf("GetContextDoc identity.md: %v", err)
	}

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws/v1/brain/events"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "done")

	eventsCh := make(chan brainserver.BrainStreamEnvelope, 128)
	go func() {
		for {
			_, data, rErr := wsConn.Read(wsCtx)
			if rErr != nil {
				return
			}
			var env brainserver.BrainStreamEnvelope
			if json.Unmarshal(data, &env) == nil {
				eventsCh <- env
			}
		}
	}()

	waitForTurnComplete := func(sessionID string) (*brainstore.ChatMessage, string) {
		t.Helper()
		var streamed strings.Builder
		deadline := time.After(8 * time.Second)
		for {
			select {
			case env := <-eventsCh:
				if env.Kind != "chat_event" || env.ChatEvent == nil || env.ChatEvent.SessionID != sessionID {
					continue
				}
				switch env.ChatEvent.Type {
				case "assistant_delta":
					streamed.WriteString(env.ChatEvent.Delta)
				case "error":
					t.Fatalf("unexpected chat_event error: %s", env.ChatEvent.Error)
				case "turn_complete":
					return env.ChatEvent.Message, streamed.String()
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn_complete on %s", sessionID)
			}
		}
	}

	var created struct {
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions", map[string]any{
		"flow_id":     "90-default-triage",
		"flow_run_id": run1.ID,
		"harness":     chat.HarnessClaude,
		"model":       "claude-opus-4-5",
	}, http.StatusCreated, &created)

	// Turn 1:
	// - Verify missing/non-string `content` on workflow_upsert_context_doc returns tool error without erasing identity.md
	// - Create `shared_doc.md`, update empty `empty_notes.md`, inspect `run1` (caching th1)
	// - Emit multiple discrete EventAssistantMessage blocks (including same-prefix block 2!)
	provider.onTurn = func(_ context.Context, sess *scriptedHarnessSession, _ string) error {
		var mcpURL string
		for _, srv := range sess.cfg.MCPServers {
			if srv.Name == chat.MCPServerName {
				mcpURL = srv.HTTPURL
			}
		}

		// Missing content must be rejected without touching identity.md.
		errTxt1, isErr1 := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "identity.md",
		})
		if !isErr1 || !strings.Contains(errTxt1, "content") {
			return fmt.Errorf("expected missing content to fail, got isErr=%v text=%s", isErr1, errTxt1)
		}
		// Non-string content must also be rejected.
		errTxt2, isErr2 := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "identity.md",
			"content":  12345,
		})
		if !isErr2 || !strings.Contains(errTxt2, "string") {
			return fmt.Errorf("expected non-string content to fail, got isErr=%v text=%s", isErr2, errTxt2)
		}

		// Inspect run1 -> caches th1 in lastInspectedThreadID.
		if txt, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowInspectRun, map[string]any{}); isErr {
			return fmt.Errorf("inspect run1 failed: %s", txt)
		}

		// Create shared_doc.md (v1).
		if txt, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "shared_doc.md",
			"content":  "# Shared v1\nCreated in turn 1.\n",
		}); isErr {
			return fmt.Errorf("create shared_doc.md failed: %s", txt)
		}

		// Update pre-existing empty_notes.md.
		if txt, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "empty_notes.md",
			"content":  "Filled during turn 1",
		}); isErr {
			return fmt.Errorf("update empty_notes.md failed: %s", txt)
		}

		// Emit three separate EventAssistantMessage blocks (including block 2 sharing prefix with block 1)
		// plus a Snapshot=true duplicate at the end to verify multi-block preservation + snapshot dedup!
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantMessage, Text: "Bloco 1 concluído."})
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantMessage, Text: "Bloco 1 concluído. Agora segue o bloco 2."})
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantMessage, Text: "Bloco 3 final."})
		expectedFull := "Bloco 1 concluído.\n\nBloco 1 concluído. Agora segue o bloco 2.\n\nBloco 3 final."
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantMessage, Text: expectedFull, Snapshot: true})
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventTurnComplete, SessionRef: sess.extID, StopReason: "end_turn"})
		return nil
	}

	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/messages", map[string]any{
		"content":       "Execute turn 1 checks",
		"harness":       chat.HarnessClaude,
		"active_run_id": run1.ID,
	}, http.StatusAccepted, nil)

	turn1Msg, turn1Streamed := waitForTurnComplete(created.Session.ID)
	wantMultiBlock := "Bloco 1 concluído.\n\nBloco 1 concluído. Agora segue o bloco 2.\n\nBloco 3 final."
	if turn1Msg == nil || turn1Msg.Content != wantMultiBlock || turn1Streamed != wantMultiBlock {
		t.Fatalf("multi-block EventAssistantMessage mismatch:\npersisted=%q\nstreamed =%q\nwant     =%q",
			turn1Msg.Content, turn1Streamed, wantMultiBlock)
	}

	// Verify identity.md was untouched on disk!
	afterIdentity, err := mod.Workspace().GetContextDoc("identity.md")
	if err != nil || afterIdentity.Content != origIdentity.Content {
		t.Fatalf("identity.md should be untouched after incomplete tool calls; err=%v got=%q", err, afterIdentity.Content)
	}

	// Reverting update to existing empty_notes.md MUST restore it as an empty file (NOT delete it!).
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/revert-mutation", map[string]any{
		"message_id": turn1Msg.ID,
		"kind":       "context",
		"target_id":  "empty_notes.md",
	}, http.StatusOK, nil)
	restoredEmpty, err := mod.Workspace().GetContextDoc("empty_notes.md")
	if err != nil {
		t.Fatalf("expected empty_notes.md to still exist after revert, got err=%v", err)
	}
	if restoredEmpty.Content != "" {
		t.Fatalf("expected empty_notes.md content restored to empty string, got %q", restoredEmpty.Content)
	}

	// Turn 2:
	// - Select default model (`"model": ""`) -> must clear saved model on same harness!
	// - Switch `active_run_id` to `run2.ID` -> must reset cached `th1` so `workflow_simulate` runs on `th2`!
	// - Update `shared_doc.md` to v2 (creating a newer mutation on `shared_doc.md`).
	var simThreadInTurn2 string
	var modelInTurn2 string
	provider.onTurn = func(_ context.Context, sess *scriptedHarnessSession, _ string) error {
		modelInTurn2 = sess.cfg.Model
		var mcpURL string
		for _, srv := range sess.cfg.MCPServers {
			if srv.Name == chat.MCPServerName {
				mcpURL = srv.HTTPURL
			}
		}

		// Simulate WITHOUT calling workflow_inspect_run first: must simulate on run2's thread (th2), NOT stale th1!
		simTxt, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowSimulate, map[string]any{})
		if isErr {
			return fmt.Errorf("simulate on run2 failed: %s", simTxt)
		}
		var simPayload struct {
			Run brainstore.FlowRun `json:"run"`
		}
		if err := json.Unmarshal([]byte(simTxt), &simPayload); err != nil {
			return err
		}
		simThreadInTurn2 = simPayload.Run.ThreadID

		// Update shared_doc.md to v2.
		if txt, uErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "shared_doc.md",
			"content":  "# Shared v2\nUpdated in turn 2.\n",
		}); uErr {
			return fmt.Errorf("update shared_doc.md v2 failed: %s", txt)
		}

		sess.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantDelta, Text: "Turn 2 ok"})
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventTurnComplete, SessionRef: sess.extID, StopReason: "end_turn"})
		return nil
	}

	var send2Resp struct {
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/messages", map[string]any{
		"content":       "Switch to default model and run2",
		"harness":       chat.HarnessClaude,
		"model":         "",
		"active_run_id": run2.ID,
	}, http.StatusAccepted, &send2Resp)

	if send2Resp.Session.Model != "" {
		t.Fatalf("expected model=\"\" to clear saved session model, got %q", send2Resp.Session.Model)
	}
	if send2Resp.Session.FlowRunID != run2.ID {
		t.Fatalf("expected session FlowRunID=%q, got %q", run2.ID, send2Resp.Session.FlowRunID)
	}

	turn2Msg, _ := waitForTurnComplete(created.Session.ID)
	if modelInTurn2 != "" {
		t.Fatalf("expected live session in turn 2 to run with cleared default model \"\", got %q", modelInTurn2)
	}
	if simThreadInTurn2 != th2Res.Thread.ID {
		t.Fatalf("expected simulate after switching active_run_id to use th2 (%q), got %q (th1=%q)",
			th2Res.Thread.ID, simThreadInTurn2, th1Res.Thread.ID)
	}

	// Attempting to revert Turn 1's older creation of shared_doc.md while v2 is on disk MUST return 409 Conflict
	// and preserve v2 on disk!
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/revert-mutation", map[string]any{
		"message_id": turn1Msg.ID,
		"kind":       "context",
		"target_id":  "shared_doc.md",
	}, http.StatusConflict, nil)

	stillV2, err := mod.Workspace().GetContextDoc("shared_doc.md")
	if err != nil || !strings.Contains(stillV2.Content, "Shared v2") {
		t.Fatalf("expected shared_doc.md v2 preserved after conflicting old revert; err=%v content=%q", err, stillV2.Content)
	}

	// Reverting Turn 2's latest mutation first restores v1, and then reverting Turn 1's creation cleanly deletes it!
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/revert-mutation", map[string]any{
		"message_id": turn2Msg.ID,
		"kind":       "context",
		"target_id":  "shared_doc.md",
	}, http.StatusOK, nil)
	backToV1, err := mod.Workspace().GetContextDoc("shared_doc.md")
	if err != nil || !strings.Contains(backToV1.Content, "Shared v1") {
		t.Fatalf("expected shared_doc.md restored to v1 after reverting turn 2; err=%v content=%q", err, backToV1.Content)
	}

	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/revert-mutation", map[string]any{
		"message_id": turn1Msg.ID,
		"kind":       "context",
		"target_id":  "shared_doc.md",
	}, http.StatusOK, nil)
	if _, err := mod.Workspace().GetContextDoc("shared_doc.md"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("expected shared_doc.md deleted after reverting turn 1 creation in reverse order, got err=%v", err)
	}

	// Turn 3: Removing pinned run chip (`"active_run_id": ""`) must clear FlowRunID & active_run_id on server,
	// and explicitly clearing a context doc via `"content": ""` in replace mode must still succeed!
	var activeRunInTurn3 string
	provider.onTurn = func(_ context.Context, sess *scriptedHarnessSession, _ string) error {
		var mcpURL string
		for _, srv := range sess.cfg.MCPServers {
			if srv.Name == chat.MCPServerName {
				mcpURL = srv.HTTPURL
			}
		}
		ctxTxt, isErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowGetContext, map[string]any{})
		if isErr {
			return fmt.Errorf("get_context failed: %s", ctxTxt)
		}
		var ctxPayload struct {
			ActiveRunID string `json:"active_run_id"`
		}
		if err := json.Unmarshal([]byte(ctxTxt), &ctxPayload); err != nil {
			return err
		}
		activeRunInTurn3 = ctxPayload.ActiveRunID

		// Explicit empty string in replace mode intentionally clears the file.
		if _, err := mod.Workspace().PutContextDoc("clearable.md", "Non-empty before clear"); err != nil {
			return err
		}
		if txt, cErr := mcpCallToolOverHTTP(t, mcpURL, chat.ToolWorkflowUpsertContextDoc, map[string]any{
			"filename": "clearable.md",
			"mode":     "replace",
			"content":  "",
		}); cErr {
			return fmt.Errorf("explicit empty content replace failed: %s", txt)
		}

		sess.cfg.OnEvent(chat.Event{Kind: chat.EventAssistantDelta, Text: "Turn 3 ok"})
		sess.cfg.OnEvent(chat.Event{Kind: chat.EventTurnComplete, SessionRef: sess.extID, StopReason: "end_turn"})
		return nil
	}

	var send3Resp struct {
		Session brainstore.ChatSession `json:"session"`
	}
	serveJSON(http.MethodPost, "/api/v1/brain/chat/sessions/"+created.Session.ID+"/messages", map[string]any{
		"content":       "Clear pinned run and clear scratch doc",
		"harness":       chat.HarnessClaude,
		"model":         "",
		"active_run_id": "",
	}, http.StatusAccepted, &send3Resp)

	if send3Resp.Session.FlowRunID != "" {
		t.Fatalf("expected active_run_id=\"\" to clear FlowRunID on session, got %q", send3Resp.Session.FlowRunID)
	}
	_, _ = waitForTurnComplete(created.Session.ID)
	if activeRunInTurn3 != "" {
		t.Fatalf("expected workflow_get_context active_run_id=\"\" after clearing pinned run, got %q", activeRunInTurn3)
	}
	clearedDoc, err := mod.Workspace().GetContextDoc("clearable.md")
	if err != nil || clearedDoc.Content != "" {
		t.Fatalf("expected explicit empty string to clear clearable.md; err=%v content=%q", err, clearedDoc.Content)
	}
}

