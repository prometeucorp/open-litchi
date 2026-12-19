package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type acpSession struct {
	harnessID    string
	cfg          SessionConfig
	workdir      string
	ownedWorkdir bool
	redactTokens []string

	cmd  *exec.Cmd
	rpc  *jsonrpcConn
	done chan struct{}

	mu              sync.Mutex
	sessionID       string
	sentFirstPrompt bool
	inTurn          bool
	toolNamesByCall map[string]string
	toolCallEmitted map[string]bool
	toolResEmitted  map[string]bool

	closing   atomic.Bool
	closeOnce sync.Once
}

func (r *Registry) startACPSession(
	ctx context.Context,
	cfg SessionConfig,
	explicitBin string,
	explicitArgs []string,
	harnessID string,
) (Session, error) {
	home := r.resolveHomeDir()
	bin := explicitBin
	args := explicitArgs
	if bin == "" {
		var err error
		bin, args, _, _, err = r.resolveACPCommand(cfg, home)
		if err != nil {
			return nil, err
		}
	}
	if harnessID == "" {
		harnessID = HarnessACP
	}

	workdir, ownedWD, err := prepareWorkdir(cfg.Workdir)
	if err != nil {
		return nil, err
	}

	cleanupOnErr := func() {
		if ownedWD {
			_ = os.RemoveAll(workdir)
		}
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = workdir
	cmd.Env = r.buildChildEnv(home, cfg, acpAllowedEnvKeys, map[string]string{
		"AGY_CLI_DISABLE_AUTO_UPDATE": "true",
	})
	configureChildProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("acp stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("start acp (%s): %w", bin, err)
	}

	s := &acpSession{
		harnessID:       harnessID,
		cfg:             cfg,
		workdir:         workdir,
		ownedWorkdir:    ownedWD,
		redactTokens:    collectMCPRedactTokens(cfg.MCPServers),
		cmd:             cmd,
		done:            make(chan struct{}),
		toolNamesByCall: make(map[string]string),
		toolCallEmitted: make(map[string]bool),
		toolResEmitted:  make(map[string]bool),
	}
	s.rpc = newJSONRPCConn(
		stdin,
		s.handleNotification,
		s.handleServerRequest,
		func(line string) {
			s.emit(Event{
				Kind:    EventLog,
				Text:    line,
				Content: map[string]any{"stream": "stdout", "text": line},
			})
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
			s.emit(Event{
				Kind:    EventLog,
				Text:    line,
				Content: map[string]any{"stream": "stderr", "text": line},
			})
		})
	}()

	go func() {
		defer close(s.done)
		defer func() {
			if s.ownedWorkdir && s.workdir != "" {
				_ = os.RemoveAll(s.workdir)
			}
		}()
		readersWG.Wait()
		waitErr := cmd.Wait()
		if waitErr != nil {
			s.rpc.FailAll(fmt.Errorf("acp process exited: %w", waitErr))
		} else {
			s.rpc.FailAll(errors.New("acp process exited"))
		}
	}()

	initCtx, initCancel := context.WithTimeout(ctx, 15*time.Second)
	defer initCancel()

	initParams := map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
		"clientInfo": map[string]any{
			"name":    "open-litchi",
			"version": "2.0.0",
		},
	}
	var initResp map[string]any
	if err := s.rpc.Call(initCtx, "initialize", initParams, &initResp); err != nil {
		_ = s.Close(context.Background())
		return nil, fmt.Errorf("acp initialize failed: %w", err)
	}

	mcpServers := buildACPMCPServers(cfg.MCPServers)
	sessionID := ""

	if resumeRef := strings.TrimSpace(cfg.ResumeRef); resumeRef != "" {
		loadParams := map[string]any{
			"sessionId":  resumeRef,
			"cwd":        workdir,
			"mcpServers": mcpServers,
		}
		var loadResp map[string]any
		if err := s.rpc.Call(initCtx, "session/load", loadParams, &loadResp); err == nil {
			sessionID = firstNonEmpty(stringField(loadResp, "sessionId"), stringField(loadResp, "session_id"), resumeRef)
			s.sentFirstPrompt = true
		}
	}

	if sessionID == "" {
		newParams := map[string]any{
			"cwd":        workdir,
			"mcpServers": mcpServers,
		}
		if sys := strings.TrimSpace(cfg.SystemPrompt); sys != "" {
			newParams["systemPrompt"] = sys
		}
		if model := strings.TrimSpace(cfg.Model); model != "" {
			newParams["model"] = model
		}
		var newResp map[string]any
		if err := s.rpc.Call(initCtx, "session/new", newParams, &newResp); err != nil {
			_ = s.Close(context.Background())
			return nil, fmt.Errorf("acp session/new failed: %w", err)
		}
		sessionID = firstNonEmpty(stringField(newResp, "sessionId"), stringField(newResp, "session_id"))
	}

	if model := strings.TrimSpace(cfg.Model); model != "" && sessionID != "" {
		// Best-effort model selection if supported by the ACP server.
		_ = s.rpc.Call(initCtx, "session/set_model", map[string]any{
			"sessionId": sessionID,
			"modelId":   model,
		}, nil)
	}

	s.mu.Lock()
	s.sessionID = sessionID
	s.mu.Unlock()

	return s, nil
}

func buildACPMCPServers(servers []MCPServerConfig) []map[string]any {
	out := make([]map[string]any, 0, len(servers))
	for _, srv := range servers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		if httpURL := strings.TrimSpace(srv.HTTPURL); httpURL != "" {
			headers := make([]map[string]string, 0, 1)
			if tok := strings.TrimSpace(srv.BearerToken); tok != "" {
				headers = append(headers, map[string]string{
					"name":  "Authorization",
					"value": "Bearer " + tok,
				})
			}
			out = append(out, map[string]any{
				"type":    "http",
				"name":    name,
				"url":     httpURL,
				"headers": headers,
			})
			continue
		}
		if cmd := strings.TrimSpace(srv.Command); cmd != "" {
			envList := make([]map[string]string, 0, len(srv.Env))
			for k, v := range srv.Env {
				envList = append(envList, map[string]string{
					"name":  k,
					"value": v,
				})
			}
			args := srv.Args
			if args == nil {
				args = []string{}
			}
			out = append(out, map[string]any{
				"name":    name,
				"command": cmd,
				"args":    args,
				"env":     envList,
			})
		}
	}
	return out
}

func (s *acpSession) Harness() string {
	return s.harnessID
}

func (s *acpSession) ExternalID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *acpSession) Done() <-chan struct{} {
	return s.done
}

func (s *acpSession) SendTurn(ctx context.Context, prompt string) error {
	if s.closing.Load() {
		return ErrSessionClosed
	}
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
	}

	s.mu.Lock()
	if s.inTurn {
		s.mu.Unlock()
		return ErrTurnInProgress
	}
	s.inTurn = true
	sid := s.sessionID
	firstPrompt := !s.sentFirstPrompt
	s.sentFirstPrompt = true
	s.toolNamesByCall = make(map[string]string)
	s.toolCallEmitted = make(map[string]bool)
	s.toolResEmitted = make(map[string]bool)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		s.mu.Unlock()
	}()

	effectivePrompt := prompt
	if firstPrompt {
		if sys := strings.TrimSpace(s.cfg.SystemPrompt); sys != "" {
			effectivePrompt = "<system_instructions>\n" + sys + "\n</system_instructions>\n\n" + prompt
		}
	}

	// Automatically send session/cancel if caller's turn ctx cancels mid-flight.
	callDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			if sid != "" && !s.closing.Load() {
				_ = s.rpc.Notify("session/cancel", map[string]any{"sessionId": sid})
			}
		case <-callDone:
		}
	}()

	params := map[string]any{
		"sessionId": sid,
		"prompt": []map[string]any{
			{
				"type": "text",
				"text": effectivePrompt,
			},
		},
	}

	var resp map[string]any
	err := s.rpc.Call(ctx, "session/prompt", params, &resp)
	close(callDone)

	if err != nil {
		if s.closing.Load() {
			return ErrSessionClosed
		}
		errText := err.Error()
		s.emit(Event{
			Kind:         EventError,
			Text:         errText,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(errText),
			SessionRef:   sid,
		})
		return err
	}

	stopReason := firstNonEmpty(
		stringField(resp, "stopReason"),
		stringField(resp, "stop_reason"),
		"end_turn",
	)
	s.emit(Event{
		Kind:       EventTurnComplete,
		SessionRef: sid,
		StopReason: stopReason,
	})
	return nil
}

func (s *acpSession) Interrupt(_ context.Context) error {
	if s.closing.Load() {
		return nil
	}
	sid := s.ExternalID()
	if sid == "" {
		return nil
	}
	return s.rpc.Notify("session/cancel", map[string]any{
		"sessionId": sid,
	})
}

func (s *acpSession) Close(ctx context.Context) error {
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

func (s *acpSession) handleNotification(method string, rawParams json.RawMessage) {
	if method != "session/update" {
		var generic any
		_ = json.Unmarshal(rawParams, &generic)
		s.emit(Event{
			Kind:    EventLog,
			Content: map[string]any{"method": method, "params": generic},
		})
		return
	}

	var params map[string]any
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return
	}
	if sid := firstNonEmpty(stringField(params, "sessionId"), stringField(params, "session_id")); sid != "" {
		s.mu.Lock()
		if s.sessionID == "" {
			s.sessionID = sid
		}
		s.mu.Unlock()
	}

	update, _ := params["update"].(map[string]any)
	if update == nil {
		update = params
	}

	updateKind := firstNonEmpty(
		stringField(update, "sessionUpdate"),
		stringField(update, "type"),
	)

	switch updateKind {
	case "agent_message_chunk":
		if txt := extractACPTextChunk(update); txt != "" {
			s.emit(Event{
				Kind: EventAssistantDelta,
				Text: txt,
			})
		}

	case "agent_thought_chunk":
		if txt := extractACPTextChunk(update); txt != "" {
			s.emit(Event{
				Kind: EventThought,
				Text: txt,
			})
		}

	case "tool_call":
		s.handleACPToolUpdate(update, false)

	case "tool_call_update":
		s.handleACPToolUpdate(update, true)

	default:
		s.emit(Event{
			Kind:    EventLog,
			Content: update,
		})
	}
}

func (s *acpSession) handleACPToolUpdate(update map[string]any, isUpdate bool) {
	callID := firstNonEmpty(
		stringField(update, "toolCallId"),
		stringField(update, "callId"),
		stringField(update, "id"),
	)
	toolName := firstNonEmpty(
		stringField(update, "name"),
		stringField(update, "toolName"),
		stringField(update, "title"),
	)
	rawInput := firstNonNil(update["rawInput"], update["input"], update["arguments"])
	status := strings.ToLower(strings.TrimSpace(stringField(update, "status")))

	var shouldEmitCall, shouldEmitResult bool
	s.mu.Lock()
	if callID != "" && toolName != "" {
		s.toolNamesByCall[callID] = toolName
	} else if callID != "" && toolName == "" {
		toolName = s.toolNamesByCall[callID]
	}

	if !isUpdate || (callID != "" && !s.toolCallEmitted[callID] && toolName != "") {
		if callID == "" || !s.toolCallEmitted[callID] {
			if callID != "" {
				s.toolCallEmitted[callID] = true
			}
			shouldEmitCall = true
		}
	}

	isTerminal := status == "completed" || status == "failed" || status == "error" || status == "cancelled" || status == "canceled"
	if isTerminal || (isUpdate && (update["rawOutput"] != nil || update["output"] != nil || update["error"] != nil)) {
		if callID == "" || !s.toolResEmitted[callID] {
			if callID != "" {
				s.toolResEmitted[callID] = true
			}
			shouldEmitResult = true
		}
	}
	s.mu.Unlock()

	if shouldEmitCall {
		s.emit(Event{
			Kind:     EventToolCall,
			CallID:   callID,
			ToolName: toolName,
			Input:    rawInput,
		})
	}

	if shouldEmitResult {
		isErr := status == "failed" || status == "error" || boolField(update, "isError") || update["error"] != nil
		output := extractACPToolOutput(update)
		s.emit(Event{
			Kind:     EventToolResult,
			CallID:   callID,
			ToolName: toolName,
			Content:  output,
			IsError:  isErr,
		})
	}
}

func extractACPTextChunk(update map[string]any) string {
	switch c := update["content"].(type) {
	case string:
		return c
	case map[string]any:
		if txt, ok := c["text"].(string); ok {
			return txt
		}
	case []any:
		var sb strings.Builder
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	if txt, ok := update["text"].(string); ok {
		return txt
	}
	return ""
}

func extractACPToolOutput(update map[string]any) any {
	if out := firstNonNil(update["rawOutput"], update["output"], update["error"]); out != nil {
		return out
	}
	if contentArr, ok := update["content"].([]any); ok && len(contentArr) > 0 {
		var texts []string
		for _, item := range contentArr {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if inner, ok := m["content"].(map[string]any); ok {
				if txt, ok := inner["text"].(string); ok && txt != "" {
					texts = append(texts, txt)
					continue
				}
			}
			if txt, ok := m["text"].(string); ok && txt != "" {
				texts = append(texts, txt)
			}
		}
		if len(texts) == 1 {
			return texts[0]
		}
		if len(texts) > 1 {
			return strings.Join(texts, "\n")
		}
		return contentArr
	}
	return update["content"]
}

func (s *acpSession) handleServerRequest(id json.RawMessage, method string, rawParams json.RawMessage) {
	switch method {
	case "session/request_permission":
		var params map[string]any
		_ = json.Unmarshal(rawParams, &params)
		resp := s.evaluateACPPermission(params)
		_ = s.rpc.Respond(id, resp)
	default:
		// Host-safe default: deny unadvertised fs/terminal callbacks on the host.
		_ = s.rpc.RespondError(id, -32601, fmt.Sprintf("method %s is disabled by host policy", method))
	}
}

func (s *acpSession) evaluateACPPermission(params map[string]any) map[string]any {
	toolCall, _ := params["toolCall"].(map[string]any)
	if toolCall == nil {
		toolCall = params
	}

	serverName := firstNonEmpty(
		stringField(toolCall, "server"),
		stringField(toolCall, "mcpServer"),
		stringField(params, "server"),
	)
	toolName := firstNonEmpty(
		stringField(toolCall, "name"),
		stringField(toolCall, "toolName"),
		stringField(toolCall, "title"),
	)
	kind := stringField(toolCall, "kind")
	rawInput := firstNonNil(toolCall["rawInput"], toolCall["input"], toolCall["arguments"])

	var locations []string
	if locs, ok := toolCall["locations"].([]any); ok {
		for _, item := range locs {
			switch v := item.(type) {
			case string:
				locations = append(locations, v)
			case map[string]any:
				if p := stringField(v, "path"); p != "" {
					locations = append(locations, p)
				}
			}
		}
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

	allowOptionID := "allow-once"
	rejectOptionID := "reject-once"
	hasAllow := false
	hasReject := false

	if opts, ok := params["options"].([]any); ok {
		for _, item := range opts {
			opt, ok := item.(map[string]any)
			if !ok {
				continue
			}
			optID := firstNonEmpty(stringField(opt, "optionId"), stringField(opt, "id"))
			optKind := strings.ToLower(strings.TrimSpace(stringField(opt, "kind")))
			lowerID := strings.ToLower(optID)
			if optID == "" {
				continue
			}
			if !hasAllow && (optKind == "allow_once" || optKind == "allow_always" || strings.Contains(optKind, "allow") || strings.Contains(lowerID, "allow")) {
				allowOptionID = optID
				hasAllow = true
			}
			if !hasReject && (optKind == "reject_once" || optKind == "reject_always" || strings.Contains(optKind, "reject") || strings.Contains(optKind, "deny") || strings.Contains(lowerID, "reject") || strings.Contains(lowerID, "deny")) {
				rejectOptionID = optID
				hasReject = true
			}
		}
	}

	chosenID := rejectOptionID
	if approved {
		chosenID = allowOptionID
	}

	return map[string]any{
		"outcome": map[string]any{
			"outcome":  "selected",
			"optionId": chosenID,
		},
		"optionId": chosenID,
		"approved": approved,
	}
}

func (s *acpSession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.redactTokens...)
}
