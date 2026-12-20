package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func (r *Registry) startCodexSession(ctx context.Context, cfg SessionConfig) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessCodex, home)
	if err != nil {
		return nil, err
	}

	workdir, ownedWD, err := prepareWorkdir(cfg.Workdir)
	if err != nil {
		return nil, err
	}

	ephemeralCodexHome, extraEnv, err := r.prepareCodexAuthEnv(home, cfg)
	if err != nil {
		if ownedWD {
			_ = os.RemoveAll(workdir)
		}
		return nil, err
	}

	configArgs, tokenEnv := buildCodexConfigArgs(cfg)
	for k, v := range tokenEnv {
		extraEnv[k] = v
	}
	childEnv := r.buildChildEnv(home, cfg, codexAllowedEnvKeys, extraEnv)

	// 1. Try persistent `codex app-server` over stdio JSON-RPC 2.0 first.
	appSess, appErr := startCodexAppServerSession(
		ctx,
		bin,
		workdir,
		ownedWD,
		ephemeralCodexHome,
		configArgs,
		childEnv,
		cfg,
	)
	if appErr == nil {
		return appSess, nil
	}
	if err := ctx.Err(); err != nil {
		if ephemeralCodexHome != "" {
			_ = os.RemoveAll(ephemeralCodexHome)
		}
		if ownedWD {
			_ = os.RemoveAll(workdir)
		}
		return nil, err
	}

	// 2. Automatic fallback to per-turn `codex exec --json` + `codex exec resume`.
	return newCodexExecSession(
		bin,
		workdir,
		ownedWD,
		ephemeralCodexHome,
		configArgs,
		childEnv,
		cfg,
	), nil
}

func (r *Registry) prepareCodexAuthEnv(home string, cfg SessionConfig) (ephemeralCodexHome string, extraEnv map[string]string, err error) {
	extraEnv = make(map[string]string)

	codexAuthJSON := r.resolveSessionSecret(cfg, "CODEX_AUTH_JSON")
	hostCodexHome := strings.TrimSpace(cfg.EnvOverrides["CODEX_HOME"])
	if hostCodexHome == "" && (r == nil || !r.DisableHostPath) {
		hostCodexHome = strings.TrimSpace(os.Getenv("CODEX_HOME"))
	}
	if hostCodexHome == "" && home != "" {
		hostCodexHome = filepath.Join(home, ".codex")
	}
	hasHostAuth := hostCodexHome != "" && fileExists(filepath.Join(hostCodexHome, "auth.json"))

	if !hasHostAuth && codexAuthJSON != "" {
		tmpDir, mkErr := os.MkdirTemp("", "litchi-codex-home-*")
		if mkErr != nil {
			return "", nil, fmt.Errorf("create ephemeral CODEX_HOME: %w", mkErr)
		}
		if chErr := os.Chmod(tmpDir, 0o700); chErr != nil {
			_ = os.RemoveAll(tmpDir)
			return "", nil, fmt.Errorf("chmod ephemeral CODEX_HOME: %w", chErr)
		}
		authFile := filepath.Join(tmpDir, "auth.json")
		if wErr := os.WriteFile(authFile, []byte(codexAuthJSON), 0o600); wErr != nil {
			_ = os.RemoveAll(tmpDir)
			return "", nil, fmt.Errorf("write ephemeral codex auth.json: %w", wErr)
		}
		ephemeralCodexHome = tmpDir
		extraEnv["CODEX_HOME"] = tmpDir
	}
	return ephemeralCodexHome, extraEnv, nil
}

// buildCodexConfigArgs builds `-c` CLI config flags for Codex without ever mutating
// global `$HOME/.codex/config.toml`.
func buildCodexConfigArgs(cfg SessionConfig) (args []string, tokenEnv map[string]string) {
	tokenEnv = make(map[string]string)
	if len(cfg.MCPServers) == 0 {
		args = append(args, "-c", "mcp_servers={}")
		return args, tokenEnv
	}

	for _, srv := range cfg.MCPServers {
		name := sanitizeCodexMCPName(srv.Name)
		if name == "" {
			continue
		}
		if httpURL := strings.TrimSpace(srv.HTTPURL); httpURL != "" {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.url=%s", name, jsonQuote(httpURL)))
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.default_tools_approval_mode=%s", name, jsonQuote("approve")))
			if tok := strings.TrimSpace(srv.BearerToken); tok != "" {
				envVar := "LITCHI_MCP_BEARER_" + sanitizeEnvVarSuffix(name)
				tokenEnv[envVar] = tok
				args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.bearer_token_env_var=%s", name, jsonQuote(envVar)))
			}
			continue
		}
		if cmd := strings.TrimSpace(srv.Command); cmd != "" {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.command=%s", name, jsonQuote(cmd)))
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.default_tools_approval_mode=%s", name, jsonQuote("approve")))
			if len(srv.Args) > 0 {
				args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.args=%s", name, tomlStringArray(srv.Args)))
			}
		}
	}
	return args, tokenEnv
}

func sanitizeCodexMCPName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var sb strings.Builder
	for _, ch := range trimmed {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			sb.WriteRune(ch)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func sanitizeEnvVarSuffix(raw string) string {
	var sb strings.Builder
	for _, ch := range strings.ToUpper(raw) {
		if (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			sb.WriteRune(ch)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func tomlStringArray(items []string) string {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, s := range items {
		if i > 0 {
			buf.WriteString(", ")
		}
		buf.WriteString(jsonQuote(s))
	}
	buf.WriteByte(']')
	return buf.String()
}

// ---------------------------------------------------------------------------
// Mode 1: Persistent `codex app-server` (JSON-RPC 2.0 over stdio)
// ---------------------------------------------------------------------------

type codexAppServerSession struct {
	cfg                SessionConfig
	workdir            string
	ownedWorkdir       bool
	ephemeralCodexHome string
	redactTokens       []string

	cmd  *exec.Cmd
	rpc  *jsonrpcConn
	done chan struct{}

	startupPhase atomic.Bool

	mu                sync.Mutex
	threadID          string
	activeTurnID      string
	inTurn            bool
	activeTurnCh      chan error
	turnSawAssistant  bool
	sawMessageDelta   map[string]bool
	sawReasoningDelta map[string]bool
	toolCallsSeen     map[string]bool
	toolResultsSeen   map[string]bool

	closing   atomic.Bool
	closeOnce sync.Once
}

func startCodexAppServerSession(
	ctx context.Context,
	bin string,
	workdir string,
	ownedWorkdir bool,
	ephemeralCodexHome string,
	configArgs []string,
	childEnv []string,
	cfg SessionConfig,
) (*codexAppServerSession, error) {
	args := make([]string, 0, len(configArgs)+5)
	args = append(args, "app-server")
	args = append(args, configArgs...)
	if sys := strings.TrimSpace(cfg.SystemPrompt); sys != "" {
		args = append(args, "-c", fmt.Sprintf("developer_instructions=%s", jsonQuote(sys)))
	}
	if model := strings.TrimSpace(cfg.Model); model != "" {
		args = append(args, "-c", fmt.Sprintf("model=%s", jsonQuote(model)))
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = workdir
	cmd.Env = childEnv
	configureChildProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	s := &codexAppServerSession{
		cfg:                cfg,
		workdir:            workdir,
		ownedWorkdir:       ownedWorkdir,
		ephemeralCodexHome: ephemeralCodexHome,
		redactTokens:       collectMCPRedactTokens(cfg.MCPServers),
		cmd:                cmd,
		done:               make(chan struct{}),
		sawMessageDelta:    make(map[string]bool),
		sawReasoningDelta:  make(map[string]bool),
		toolCallsSeen:      make(map[string]bool),
		toolResultsSeen:    make(map[string]bool),
	}
	s.startupPhase.Store(true)

	s.rpc = newJSONRPCConn(
		stdin,
		s.handleNotification,
		s.handleServerRequest,
		func(line string) {
			if !s.startupPhase.Load() {
				s.emit(Event{
					Kind:    EventLog,
					Text:    line,
					Content: map[string]any{"stream": "stdout", "text": line},
				})
			}
		},
	)

	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		s.rpc.ReadLoop(stdout)
	}()
	go func() {
		defer readersWG.Done()
		readLinesBounded(stderr, maxStreamLineBytes, func(line string) {
			if !s.startupPhase.Load() {
				s.emit(Event{
					Kind:    EventLog,
					Text:    line,
					Content: map[string]any{"stream": "stderr", "text": line},
				})
			}
		})
	}()

	go func() {
		defer close(s.done)
		defer func() {
			// Only remove shared session dirs if startup succeeded and this session owns them.
			if !s.startupPhase.Load() {
				if s.ephemeralCodexHome != "" {
					_ = os.RemoveAll(s.ephemeralCodexHome)
				}
				if s.ownedWorkdir && s.workdir != "" {
					_ = os.RemoveAll(s.workdir)
				}
			}
		}()

		readersWG.Wait()
		waitErr := cmd.Wait()
		exitErr := errors.New("codex app-server exited")
		if waitErr != nil {
			exitErr = fmt.Errorf("codex app-server exited: %w", waitErr)
		}
		s.rpc.FailAll(exitErr)

		s.mu.Lock()
		turnCh := s.activeTurnCh
		s.activeTurnCh = nil
		tid := s.threadID
		s.mu.Unlock()

		if turnCh != nil {
			if s.closing.Load() {
				turnCh <- ErrSessionClosed
			} else {
				s.emit(Event{
					Kind:         EventError,
					Text:         exitErr.Error(),
					IsError:      true,
					AuthRequired: isAuthRequiredMessage(exitErr.Error()),
					SessionRef:   tid,
				})
				turnCh <- exitErr
			}
		}
	}()

	initCtx, initCancel := context.WithTimeout(ctx, 8*time.Second)
	defer initCancel()

	var initResp map[string]any
	if err := s.rpc.Call(initCtx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "open-litchi",
			"title":   "Open Litchi",
			"version": "2.0.0",
		},
	}, &initResp); err != nil {
		_ = s.abortStartup()
		return nil, fmt.Errorf("codex app-server initialize: %w", err)
	}

	if err := s.rpc.Notify("initialized", map[string]any{}); err != nil {
		_ = s.abortStartup()
		return nil, fmt.Errorf("codex app-server initialized: %w", err)
	}

	var threadResp map[string]any
	if resume := strings.TrimSpace(cfg.ResumeRef); resume != "" {
		resumeParams := map[string]any{
			"threadId":       resume,
			"cwd":            workdir,
			"sandbox":        "read-only",
			"approvalPolicy": "untrusted",
		}
		if model := strings.TrimSpace(cfg.Model); model != "" {
			resumeParams["model"] = model
		}
		if err := s.rpc.Call(initCtx, "thread/resume", resumeParams, &threadResp); err != nil {
			_ = s.abortStartup()
			return nil, fmt.Errorf("codex app-server thread/resume: %w", err)
		}
	} else {
		startParams := map[string]any{
			"cwd":            workdir,
			"sandbox":        "read-only",
			"approvalPolicy": "untrusted",
		}
		if model := strings.TrimSpace(cfg.Model); model != "" {
			startParams["model"] = model
		}
		if sys := strings.TrimSpace(cfg.SystemPrompt); sys != "" {
			startParams["developerInstructions"] = sys
		}
		if err := s.rpc.Call(initCtx, "thread/start", startParams, &threadResp); err != nil {
			_ = s.abortStartup()
			return nil, fmt.Errorf("codex app-server thread/start: %w", err)
		}
	}

	threadID := extractCodexThreadID(threadResp)
	if threadID == "" {
		threadID = strings.TrimSpace(cfg.ResumeRef)
	}

	s.mu.Lock()
	if s.threadID == "" {
		s.threadID = threadID
	}
	s.mu.Unlock()

	s.startupPhase.Store(false)
	return s, nil
}

func extractCodexThreadID(m map[string]any) string {
	if m == nil {
		return ""
	}
	if threadObj, ok := m["thread"].(map[string]any); ok {
		if id := stringField(threadObj, "id"); id != "" {
			return id
		}
	}
	return firstNonEmpty(
		stringField(m, "threadId"),
		stringField(m, "thread_id"),
		stringField(m, "id"),
	)
}

func extractCodexTurnID(m map[string]any) string {
	if m == nil {
		return ""
	}
	if turnObj, ok := m["turn"].(map[string]any); ok {
		if id := stringField(turnObj, "id"); id != "" {
			return id
		}
	}
	return firstNonEmpty(
		stringField(m, "turnId"),
		stringField(m, "turn_id"),
		stringField(m, "id"),
	)
}

func (s *codexAppServerSession) abortStartup() error {
	s.closing.Store(true)
	s.rpc.CloseStdin()
	terminateProcessGroup(s.cmd)
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
		killProcessGroup(s.cmd)
		<-s.done
	}
	return nil
}

func (s *codexAppServerSession) Harness() string {
	return HarnessCodex
}

func (s *codexAppServerSession) ExternalID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadID
}

func (s *codexAppServerSession) Done() <-chan struct{} {
	return s.done
}

func (s *codexAppServerSession) SendTurn(ctx context.Context, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closing.Load() {
		return ErrSessionClosed
	}
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
	}

	turnCh := make(chan error, 1)

	s.mu.Lock()
	if s.inTurn {
		s.mu.Unlock()
		return ErrTurnInProgress
	}
	s.inTurn = true
	s.activeTurnCh = turnCh
	s.activeTurnID = ""
	s.turnSawAssistant = false
	s.sawMessageDelta = make(map[string]bool)
	s.sawReasoningDelta = make(map[string]bool)
	s.toolCallsSeen = make(map[string]bool)
	s.toolResultsSeen = make(map[string]bool)
	tid := s.threadID
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		s.activeTurnID = ""
		if s.activeTurnCh == turnCh {
			s.activeTurnCh = nil
		}
		s.mu.Unlock()
	}()

	params := map[string]any{
		"threadId": tid,
		"cwd":      s.workdir,
		"input": []map[string]any{
			{
				"type": "text",
				"text": prompt,
			},
		},
	}
	if model := strings.TrimSpace(s.cfg.Model); model != "" {
		params["model"] = model
	}

	var turnResp map[string]any
	if err := s.rpc.Call(ctx, "turn/start", params, &turnResp); err != nil {
		if s.closing.Load() {
			return ErrSessionClosed
		}
		s.emit(Event{
			Kind:         EventError,
			Text:         err.Error(),
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(err.Error()),
			SessionRef:   tid,
		})
		return err
	}

	if turnID := extractCodexTurnID(turnResp); turnID != "" {
		s.mu.Lock()
		if s.activeTurnID == "" {
			s.activeTurnID = turnID
		}
		s.mu.Unlock()
	}

	select {
	case turnErr := <-turnCh:
		return turnErr
	case <-ctx.Done():
		_ = s.Interrupt(context.Background())
		return ctx.Err()
	}
}

func (s *codexAppServerSession) Interrupt(ctx context.Context) error {
	if s.closing.Load() {
		return nil
	}
	s.mu.Lock()
	tid := s.threadID
	turnID := s.activeTurnID
	s.mu.Unlock()

	if tid == "" {
		return nil
	}
	params := map[string]any{
		"threadId": tid,
	}
	if turnID != "" {
		params["turnId"] = turnID
	}

	intCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = s.rpc.Call(intCtx, "turn/interrupt", params, nil)
	return nil
}

func (s *codexAppServerSession) Close(ctx context.Context) error {
	s.closing.Store(true)
	s.closeOnce.Do(func() {
		s.rpc.CloseStdin()
	})

	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}

	grace := time.NewTimer(200 * time.Millisecond)
	select {
	case <-s.done:
		grace.Stop()
		return nil
	case <-grace.C:
	case <-ctx.Done():
		grace.Stop()
	}

	terminateProcessGroup(s.cmd)
	termTimer := time.NewTimer(2 * time.Second)
	defer termTimer.Stop()
	select {
	case <-s.done:
		return nil
	case <-termTimer.C:
		killProcessGroup(s.cmd)
		<-s.done
		return nil
	case <-ctx.Done():
		killProcessGroup(s.cmd)
		<-s.done
		return ctx.Err()
	}
}

func (s *codexAppServerSession) handleNotification(method string, rawParams json.RawMessage) {
	var params map[string]any
	_ = json.Unmarshal(rawParams, &params)

	if tid := extractCodexThreadID(params); tid != "" && (method == "thread/started" || stringField(params, "threadId") != "" || stringField(params, "thread_id") != "") {
		s.mu.Lock()
		if s.threadID == "" || method == "thread/started" {
			s.threadID = tid
		}
		s.mu.Unlock()
	}

	switch method {
	case "thread/started":
		s.emit(Event{
			Kind:       EventLog,
			Content:    params,
			SessionRef: s.ExternalID(),
		})

	case "turn/started":
		if turnID := extractCodexTurnID(params); turnID != "" {
			s.mu.Lock()
			s.activeTurnID = turnID
			s.mu.Unlock()
		}

	case "item/agentMessage/delta":
		delta := firstNonEmpty(stringField(params, "delta"), stringField(params, "text"))
		// Preserve whitespace-only deltas when stringField returns non-empty.
		if rawDelta, ok := params["delta"].(string); ok && rawDelta != "" {
			delta = rawDelta
		}
		if delta != "" {
			itemID := firstNonEmpty(stringField(params, "itemId"), stringField(params, "item_id"), "_default")
			s.mu.Lock()
			s.sawMessageDelta[itemID] = true
			s.turnSawAssistant = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventAssistantDelta,
				Text: delta,
			})
		}

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		delta := ""
		if rawDelta, ok := params["delta"].(string); ok && rawDelta != "" {
			delta = rawDelta
		} else {
			delta = stringField(params, "text")
		}
		if delta != "" {
			itemID := firstNonEmpty(stringField(params, "itemId"), stringField(params, "item_id"), "_default")
			s.mu.Lock()
			s.sawReasoningDelta[itemID] = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventThought,
				Text: delta,
			})
		}

	case "item/started":
		if item, ok := params["item"].(map[string]any); ok {
			s.handleAppServerItem(false, item)
		}

	case "item/completed":
		if item, ok := params["item"].(map[string]any); ok {
			s.handleAppServerItem(true, item)
		}

	case "turn/completed":
		s.handleAppServerTurnCompleted(params)

	case "error":
		msg := extractErrorMessage(params)
		s.emit(Event{
			Kind:         EventError,
			Text:         msg,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(msg),
			SessionRef:   s.ExternalID(),
		})

	default:
		if !s.startupPhase.Load() {
			s.emit(Event{
				Kind:    EventLog,
				Content: map[string]any{"method": method, "params": params},
			})
		}
	}
}

func (s *codexAppServerSession) handleAppServerItem(completed bool, item map[string]any) {
	itemType := stringField(item, "type")
	itemID := stringField(item, "id")

	switch itemType {
	case "agentMessage", "agent_message", "message":
		if !completed {
			return
		}
		s.mu.Lock()
		alreadyStreamed := s.sawMessageDelta[itemID] || (itemID == "" && s.sawMessageDelta["_default"])
		s.mu.Unlock()
		if alreadyStreamed {
			return
		}
		txt := extractCodexItemText(item)
		if strings.TrimSpace(txt) != "" {
			s.mu.Lock()
			s.turnSawAssistant = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventAssistantMessage,
				Text: txt,
			})
		}

	case "reasoning":
		if !completed {
			return
		}
		s.mu.Lock()
		alreadyStreamed := s.sawReasoningDelta[itemID] || (itemID == "" && s.sawReasoningDelta["_default"])
		s.mu.Unlock()
		if alreadyStreamed {
			return
		}
		txt := extractCodexReasoningText(item)
		if strings.TrimSpace(txt) != "" {
			s.emit(Event{
				Kind: EventThought,
				Text: txt,
			})
		}

	case "mcpToolCall", "mcp_tool_call":
		toolName := firstNonEmpty(stringField(item, "tool"), stringField(item, "name"))
		if srv := stringField(item, "server"); srv != "" && toolName != "" && !strings.Contains(toolName, ".") && !strings.HasPrefix(toolName, "mcp__") {
			toolName = srv + "." + toolName
		}
		argsVal := firstNonNil(item["arguments"], item["input"])

		s.mu.Lock()
		emitCall := !s.toolCallsSeen[itemID] || itemID == ""
		if itemID != "" {
			s.toolCallsSeen[itemID] = true
		}
		emitRes := completed && (!s.toolResultsSeen[itemID] || itemID == "")
		if completed && itemID != "" {
			s.toolResultsSeen[itemID] = true
		}
		s.mu.Unlock()

		if emitCall {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   itemID,
				ToolName: toolName,
				Input:    argsVal,
			})
		}
		if emitRes {
			status := strings.ToLower(stringField(item, "status"))
			isErr := status == "failed" || status == "error" || status == "declined" || item["error"] != nil
			content := firstNonNil(item["result"], item["output"], item["error"])
			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   itemID,
				ToolName: toolName,
				Content:  content,
				IsError:  isErr,
			})
		}

	case "commandExecution", "command_execution":
		cmdText := extractCommandString(item)
		s.mu.Lock()
		emitCall := !s.toolCallsSeen[itemID] || itemID == ""
		if itemID != "" {
			s.toolCallsSeen[itemID] = true
		}
		emitRes := completed && (!s.toolResultsSeen[itemID] || itemID == "")
		if completed && itemID != "" {
			s.toolResultsSeen[itemID] = true
		}
		s.mu.Unlock()

		if emitCall {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   itemID,
				ToolName: "bash",
				Input:    map[string]any{"command": cmdText},
			})
		}
		if emitRes {
			status := strings.ToLower(stringField(item, "status"))
			exitCode := 0
			if _, hasCode := item["exitCode"]; hasCode {
				exitCode = intField(item, "exitCode")
			} else if _, hasCode := item["exit_code"]; hasCode {
				exitCode = intField(item, "exit_code")
			}
			isErr := exitCode != 0 || status == "failed" || status == "declined" || status == "error"
			out := firstNonEmpty(
				stringField(item, "aggregatedOutput"),
				stringField(item, "aggregated_output"),
				stringField(item, "output"),
			)
			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   itemID,
				ToolName: "bash",
				Content:  out,
				IsError:  isErr,
			})
		}
	}
}

func extractCodexItemText(item map[string]any) string {
	if txt := stringField(item, "text"); txt != "" {
		return txt
	}
	if txt, ok := item["content"].(string); ok && txt != "" {
		return txt
	}
	if arr, ok := item["content"].([]any); ok {
		var sb strings.Builder
		for _, elem := range arr {
			if m, ok := elem.(map[string]any); ok {
				sb.WriteString(stringField(m, "text"))
			}
		}
		return sb.String()
	}
	return ""
}

func extractCodexReasoningText(item map[string]any) string {
	if txt := stringField(item, "text"); txt != "" {
		return txt
	}
	if summary, ok := item["summary"].([]any); ok {
		var parts []string
		for _, elem := range summary {
			switch v := elem.(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					parts = append(parts, v)
				}
			case map[string]any:
				if t := stringField(v, "text"); strings.TrimSpace(t) != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func (s *codexAppServerSession) handleAppServerTurnCompleted(params map[string]any) {
	turnObj, _ := params["turn"].(map[string]any)
	status := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		stringField(turnObj, "status"),
		stringField(params, "status"),
		"completed",
	)))

	s.mu.Lock()
	tid := s.threadID
	turnCh := s.activeTurnCh
	s.activeTurnCh = nil
	s.mu.Unlock()

	if status == "failed" || status == "error" {
		msg := "codex turn failed"
		if turnObj != nil {
			if m := extractErrorMessage(turnObj); m != "" && m != "unknown error" {
				msg = m
			}
		}
		if msg == "codex turn failed" {
			if m := extractErrorMessage(params); m != "" && m != "unknown error" {
				msg = m
			}
		}
		s.emit(Event{
			Kind:         EventError,
			Text:         msg,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(msg),
			SessionRef:   tid,
			StopReason:   "error",
		})
		if turnCh != nil {
			turnCh <- errors.New(msg)
		}
		return
	}

	stopReason := "end_turn"
	if status == "interrupted" || status == "cancelled" || status == "canceled" {
		stopReason = "cancelled"
	}
	s.emit(Event{
		Kind:       EventTurnComplete,
		SessionRef: tid,
		StopReason: stopReason,
	})
	if turnCh != nil {
		turnCh <- nil
	}
}

func (s *codexAppServerSession) handleServerRequest(id json.RawMessage, method string, rawParams json.RawMessage) {
	var params map[string]any
	_ = json.Unmarshal(rawParams, &params)

	lowerMethod := strings.ToLower(method)
	if lowerMethod == "mcpserver/elicitation/request" {
		_ = s.rpc.Respond(id, map[string]any{"action": "decline"})
		return
	}
	if lowerMethod == "item/tool/requestuserinput" {
		_ = s.rpc.Respond(id, map[string]any{"answers": map[string]any{}})
		return
	}
	if !strings.Contains(lowerMethod, "approval") && !strings.Contains(lowerMethod, "permission") {
		_ = s.rpc.RespondError(id, -32601, fmt.Sprintf("unsupported client request %s", method))
		return
	}

	item, _ := params["item"].(map[string]any)
	mcpObj, _ := params["mcpToolCall"].(map[string]any)

	serverName := firstNonEmpty(
		stringField(params, "server"),
		stringField(params, "serverName"),
		stringField(item, "server"),
		stringField(mcpObj, "server"),
	)
	toolName := firstNonEmpty(
		stringField(params, "tool"),
		stringField(params, "toolName"),
		stringField(params, "name"),
		stringField(item, "tool"),
		stringField(mcpObj, "tool"),
	)
	kind := stringField(params, "kind")
	if strings.Contains(lowerMethod, "commandexecution") || strings.Contains(lowerMethod, "execcommand") {
		kind = "execute"
		if toolName == "" {
			toolName = "bash"
		}
	} else if strings.Contains(lowerMethod, "filechange") || strings.Contains(lowerMethod, "applypatch") {
		kind = "edit"
	}

	rawInput := firstNonNil(params["arguments"], params["input"], item, mcpObj, params)
	locations := extractCandidatePaths(params)
	if item != nil {
		locations = append(locations, extractCandidatePaths(item)...)
	}

	approved := evaluateToolPermission(
		s.workdir,
		s.cfg.MCPServers,
		s.cfg.AllowedTools,
		serverName,
		toolName,
		kind,
		rawInput,
		locations,
	)

	decision := "decline"
	if approved {
		decision = "accept"
	}
	if lowerMethod == "item/permissions/requestapproval" {
		granted := map[string]any{}
		if approved {
			if reqPerms, ok := params["permissions"].(map[string]any); ok && reqPerms != nil {
				granted = reqPerms
			}
		}
		_ = s.rpc.Respond(id, map[string]any{
			"permissions": granted,
			"decision":    decision,
			"approved":    approved,
		})
		return
	}
	if lowerMethod == "applypatchapproval" || lowerMethod == "execcommandapproval" {
		var v1Decision any = map[string]any{
			"denied": map[string]any{"rejection": "declined by host policy"},
		}
		if approved {
			v1Decision = "approved"
		}
		_ = s.rpc.Respond(id, map[string]any{
			"decision": v1Decision,
			"approved": approved,
		})
		return
	}
	_ = s.rpc.Respond(id, map[string]any{
		"decision": decision,
		"approved": approved,
	})
}

func (s *codexAppServerSession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.redactTokens...)
}

// ---------------------------------------------------------------------------
// Mode 2: Automatic fallback to per-turn `codex exec --json` + `codex exec resume`
// ---------------------------------------------------------------------------

type codexExecSession struct {
	bin                string
	workdir            string
	ownedWorkdir       bool
	ephemeralCodexHome string
	configArgs         []string
	childEnv           []string
	cfg                SessionConfig
	redactTokens       []string

	mu           sync.Mutex
	threadID     string
	inTurn       bool
	activeCmd    *exec.Cmd
	activeCancel context.CancelFunc
	interrupted  bool

	closing   atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

func newCodexExecSession(
	bin string,
	workdir string,
	ownedWorkdir bool,
	ephemeralCodexHome string,
	configArgs []string,
	childEnv []string,
	cfg SessionConfig,
) *codexExecSession {
	return &codexExecSession{
		bin:                bin,
		workdir:            workdir,
		ownedWorkdir:       ownedWorkdir,
		ephemeralCodexHome: ephemeralCodexHome,
		configArgs:         configArgs,
		childEnv:           childEnv,
		cfg:                cfg,
		redactTokens:       collectMCPRedactTokens(cfg.MCPServers),
		threadID:           strings.TrimSpace(cfg.ResumeRef),
		done:               make(chan struct{}),
	}
}

func (s *codexExecSession) Harness() string {
	return HarnessCodex
}

func (s *codexExecSession) ExternalID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadID
}

func (s *codexExecSession) Done() <-chan struct{} {
	return s.done
}

func (s *codexExecSession) SendTurn(ctx context.Context, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closing.Load() {
		return ErrSessionClosed
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	defer turnCancel()

	s.mu.Lock()
	if s.inTurn {
		s.mu.Unlock()
		return ErrTurnInProgress
	}
	s.inTurn = true
	s.interrupted = false
	s.activeCancel = turnCancel
	tid := s.threadID
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		s.activeCmd = nil
		s.activeCancel = nil
		s.mu.Unlock()
	}()

	var args []string
	if tid != "" {
		args = append(args, "exec", "resume", "--json", "--skip-git-repo-check")
		args = append(args, s.configArgs...)
		if model := strings.TrimSpace(s.cfg.Model); model != "" {
			args = append(args, "-m", model)
		}
		args = append(args, tid, prompt)
	} else {
		args = append(args,
			"exec",
			"--json",
			"--skip-git-repo-check",
			"--sandbox", "read-only",
			"-C", s.workdir,
		)
		args = append(args, s.configArgs...)
		if model := strings.TrimSpace(s.cfg.Model); model != "" {
			args = append(args, "-m", model)
		}
		if sys := strings.TrimSpace(s.cfg.SystemPrompt); sys != "" {
			args = append(args, "-c", fmt.Sprintf("developer_instructions=%s", jsonQuote(sys)))
		}
		args = append(args, prompt)
	}

	cmd := exec.Command(s.bin, args...)
	cmd.Dir = s.workdir
	cmd.Env = s.childEnv
	configureChildProcessGroup(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("codex exec stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		return fmt.Errorf("codex exec stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start codex exec (%s): %w", s.bin, err)
	}

	s.mu.Lock()
	s.activeCmd = cmd
	s.mu.Unlock()

	var sawTerminal atomic.Bool
	var turnErrMu sync.Mutex
	var streamErr error

	setStreamErr := func(e error) {
		turnErrMu.Lock()
		if streamErr == nil {
			streamErr = e
		}
		turnErrMu.Unlock()
	}

	var stderrBuf strings.Builder
	var stderrMu sync.Mutex

	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		readLinesBounded(stdout, maxStreamLineBytes, func(line string) {
			s.handleExecStdoutLine(line, &sawTerminal, setStreamErr)
		})
	}()
	go func() {
		defer readersWG.Done()
		readLinesBounded(stderr, maxStreamLineBytes, func(line string) {
			stderrMu.Lock()
			if stderrBuf.Len() < 4096 {
				stderrBuf.WriteString(line)
				stderrBuf.WriteByte('\n')
			}
			stderrMu.Unlock()
			s.emit(Event{
				Kind:    EventLog,
				Text:    line,
				Content: map[string]any{"stream": "stderr", "text": line},
			})
		})
	}()

	procDone := make(chan struct{})
	go func() {
		select {
		case <-turnCtx.Done():
			terminateProcessGroup(cmd)
			killTimer := time.NewTimer(1 * time.Second)
			defer killTimer.Stop()
			select {
			case <-procDone:
			case <-killTimer.C:
				killProcessGroup(cmd)
			}
		case <-procDone:
		}
	}()

	readersWG.Wait()
	waitErr := cmd.Wait()
	close(procDone)

	if s.closing.Load() {
		return ErrSessionClosed
	}

	s.mu.Lock()
	wasInterrupted := s.interrupted
	curTID := s.threadID
	s.mu.Unlock()

	if wasInterrupted {
		if !sawTerminal.Load() {
			s.emit(Event{
				Kind:       EventTurnComplete,
				SessionRef: curTID,
				StopReason: "cancelled",
			})
		}
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	turnErrMu.Lock()
	sErr := streamErr
	turnErrMu.Unlock()
	if sErr != nil {
		return sErr
	}

	if waitErr != nil {
		stderrMu.Lock()
		detail := strings.TrimSpace(stderrBuf.String())
		stderrMu.Unlock()
		if detail == "" {
			detail = fmt.Sprintf("codex exec failed: %v", waitErr)
		}
		if !sawTerminal.Load() {
			s.emit(Event{
				Kind:         EventError,
				Text:         detail,
				IsError:      true,
				AuthRequired: isAuthRequiredMessage(detail),
				SessionRef:   curTID,
			})
		}
		return errors.New(detail)
	}

	if !sawTerminal.Load() {
		s.emit(Event{
			Kind:       EventTurnComplete,
			SessionRef: curTID,
			StopReason: "end_turn",
		})
	}
	return nil
}

func (s *codexExecSession) handleExecStdoutLine(line string, sawTerminal *atomic.Bool, setStreamErr func(error)) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		s.emit(Event{
			Kind:    EventLog,
			Text:    line,
			Content: map[string]any{"stream": "stdout", "text": line},
		})
		return
	}

	if tid := firstNonEmpty(stringField(raw, "thread_id"), stringField(raw, "threadId")); tid != "" {
		s.mu.Lock()
		s.threadID = tid
		s.mu.Unlock()
	}

	typ := stringField(raw, "type")
	switch typ {
	case "thread.started":
		s.emit(Event{
			Kind:       EventLog,
			Content:    raw,
			SessionRef: s.ExternalID(),
		})

	case "item.started":
		if item, ok := raw["item"].(map[string]any); ok {
			s.handleExecItem(false, item)
		}

	case "item.updated", "item.completed":
		if item, ok := raw["item"].(map[string]any); ok {
			s.handleExecItem(true, item)
		}

	case "turn.completed":
		sawTerminal.Store(true)
		s.emit(Event{
			Kind:       EventTurnComplete,
			SessionRef: s.ExternalID(),
			StopReason: "end_turn",
		})

	case "turn.failed", "error":
		msg := extractErrorMessage(raw)
		sawTerminal.Store(true)
		s.emit(Event{
			Kind:         EventError,
			Text:         msg,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(msg),
			SessionRef:   s.ExternalID(),
		})
		setStreamErr(errors.New(msg))

	case "assistant":
		if txt := stringField(raw, "text"); strings.TrimSpace(txt) != "" {
			s.emit(Event{
				Kind: EventAssistantMessage,
				Text: txt,
			})
		}

	case "tool_call", "tool_use":
		s.emit(Event{
			Kind:     EventToolCall,
			CallID:   stringField(raw, "id"),
			ToolName: stringField(raw, "name"),
			Input:    raw["input"],
		})

	case "tool_result":
		s.emit(Event{
			Kind:     EventToolResult,
			CallID:   firstNonEmpty(stringField(raw, "tool_use_id"), stringField(raw, "call_id")),
			ToolName: stringField(raw, "name"),
			Content:  raw["content"],
			IsError:  boolField(raw, "is_error"),
		})

	default:
		s.emit(Event{
			Kind:    EventLog,
			Content: raw,
		})
	}
}

func (s *codexExecSession) handleExecItem(completed bool, item map[string]any) {
	itemType := stringField(item, "type")
	itemID := stringField(item, "id")

	switch itemType {
	case "agent_message", "agentMessage", "message":
		if !completed {
			return
		}
		txt := extractCodexItemText(item)
		if strings.TrimSpace(txt) != "" {
			s.emit(Event{
				Kind: EventAssistantMessage,
				Text: txt,
			})
		}

	case "reasoning":
		if !completed {
			return
		}
		txt := extractCodexReasoningText(item)
		if strings.TrimSpace(txt) != "" {
			s.emit(Event{
				Kind: EventThought,
				Text: txt,
			})
		}

	case "mcp_tool_call", "mcpToolCall":
		toolName := firstNonEmpty(stringField(item, "tool"), stringField(item, "name"))
		if srv := stringField(item, "server"); srv != "" && toolName != "" {
			toolName = srv + "." + toolName
		}
		if !completed {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   itemID,
				ToolName: toolName,
				Input:    firstNonNil(item["arguments"], item["input"]),
			})
		} else {
			isErr := stringField(item, "status") == "failed" || item["error"] != nil
			content := firstNonNil(item["result"], item["output"], item["error"])
			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   itemID,
				ToolName: toolName,
				Content:  content,
				IsError:  isErr,
			})
		}

	case "command_execution", "commandExecution":
		if !completed {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   itemID,
				ToolName: "bash",
				Input:    map[string]any{"command": stringField(item, "command")},
			})
		} else {
			isErr := intField(item, "exit_code") != 0 || intField(item, "exitCode") != 0
			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   itemID,
				ToolName: "bash",
				Content:  firstNonEmpty(stringField(item, "aggregated_output"), stringField(item, "aggregatedOutput")),
				IsError:  isErr,
			})
		}
	}
}

func (s *codexExecSession) Interrupt(_ context.Context) error {
	s.mu.Lock()
	s.interrupted = true
	cancel := s.activeCancel
	cmd := s.activeCmd
	s.mu.Unlock()

	if cmd != nil {
		interruptProcessGroup(cmd)
	}
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *codexExecSession) Close(_ context.Context) error {
	s.closing.Store(true)
	s.closeOnce.Do(func() {
		s.mu.Lock()
		cancel := s.activeCancel
		cmd := s.activeCmd
		s.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if cmd != nil {
			killProcessGroup(cmd)
		}
		if s.ephemeralCodexHome != "" {
			_ = os.RemoveAll(s.ephemeralCodexHome)
		}
		if s.ownedWorkdir && s.workdir != "" {
			_ = os.RemoveAll(s.workdir)
		}
		close(s.done)
	})
	return nil
}

func (s *codexExecSession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.redactTokens...)
}
