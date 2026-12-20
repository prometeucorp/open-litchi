package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type claudeSession struct {
	cfg          SessionConfig
	workdir      string
	ownedWorkdir bool
	mcpPath      string
	redactTokens []string

	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdinMu sync.Mutex
	done    chan struct{}

	mu                  sync.Mutex
	sessionID           string
	inTurn              bool
	activeTurnCh        chan error
	stepSawTextDelta    bool
	stepSawThoughtDelta bool
	turnSawAssistant    bool
	toolCallsSeen       map[string]bool
	toolResultsSeen     map[string]bool
	exitErr             error

	closing     atomic.Bool
	interrupted atomic.Bool
	closeOnce   sync.Once
}

type claudeUserTurnEnvelope struct {
	Type    string                `json:"type"`
	Message claudeUserTurnMessage `json:"message"`
}

type claudeUserTurnMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (r *Registry) startClaudeSession(ctx context.Context, cfg SessionConfig) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessClaude, home)
	if err != nil {
		return nil, err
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

	mcpConfigPath, err := writeClaudeMCPConfig(workdir, cfg.MCPServers)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("write claude mcp.json: %w", err)
	}

	allowedTools := buildClaudeAllowedTools(cfg)

	args := []string{
		"-p",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--mcp-config", mcpConfigPath,
		"--strict-mcp-config",
		"--permission-mode", "dontAsk",
	}
	if len(allowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(allowedTools, ","))
	} else {
		args = append(args, "--tools", "")
	}
	if model := strings.TrimSpace(cfg.Model); model != "" {
		args = append(args, "--model", model)
	}
	if sys := strings.TrimSpace(cfg.SystemPrompt); sys != "" {
		args = append(args, "--append-system-prompt", sys)
	}
	if resume := strings.TrimSpace(cfg.ResumeRef); resume != "" {
		args = append(args, "--resume", resume)
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = workdir
	cmd.Env = r.buildChildEnv(home, cfg, claudeAllowedEnvKeys, nil)
	configureChildProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("claude stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("claude stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("claude stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("start claude (%s): %w", bin, err)
	}

	s := &claudeSession{
		cfg:             cfg,
		workdir:         workdir,
		ownedWorkdir:    ownedWD,
		mcpPath:         mcpConfigPath,
		redactTokens:    collectMCPRedactTokens(cfg.MCPServers),
		cmd:             cmd,
		stdin:           stdin,
		done:            make(chan struct{}),
		sessionID:       strings.TrimSpace(cfg.ResumeRef),
		toolCallsSeen:   make(map[string]bool),
		toolResultsSeen: make(map[string]bool),
	}

	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		readLinesBounded(stdout, maxStreamLineBytes, s.handleStdoutLine)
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

		s.mu.Lock()
		if waitErr != nil {
			s.exitErr = fmt.Errorf("claude process exited: %w", waitErr)
		} else {
			s.exitErr = errors.New("claude process exited")
		}
		turnCh := s.activeTurnCh
		s.activeTurnCh = nil
		sid := s.sessionID
		s.mu.Unlock()

		if turnCh != nil {
			if s.closing.Load() {
				turnCh <- ErrSessionClosed
			} else if s.interrupted.Load() {
				s.emit(Event{
					Kind:       EventTurnComplete,
					SessionRef: sid,
					StopReason: "cancelled",
				})
				turnCh <- nil
			} else if waitErr != nil {
				errMsg := fmt.Sprintf("claude process exited: %v", waitErr)
				s.emit(Event{
					Kind:         EventError,
					Text:         errMsg,
					IsError:      true,
					AuthRequired: isAuthRequiredMessage(errMsg),
					SessionRef:   sid,
				})
				turnCh <- s.exitErr
			} else {
				// Clean EOF after finishing output without an explicit result envelope.
				s.emit(Event{
					Kind:       EventTurnComplete,
					SessionRef: sid,
					StopReason: "end_turn",
				})
				turnCh <- nil
			}
		}
	}()

	return s, nil
}

func writeClaudeMCPConfig(workdir string, servers []MCPServerConfig) (string, error) {
	mcpMap := make(map[string]any, len(servers))
	for _, srv := range servers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		if httpURL := strings.TrimSpace(srv.HTTPURL); httpURL != "" {
			entry := map[string]any{
				"type": "http",
				"url":  httpURL,
			}
			if tok := strings.TrimSpace(srv.BearerToken); tok != "" {
				entry["headers"] = map[string]string{
					"Authorization": "Bearer " + tok,
				}
			}
			mcpMap[name] = entry
			continue
		}
		if cmd := strings.TrimSpace(srv.Command); cmd != "" {
			entry := map[string]any{
				"type":    "stdio",
				"command": cmd,
			}
			if len(srv.Args) > 0 {
				entry["args"] = srv.Args
			}
			if len(srv.Env) > 0 {
				entry["env"] = srv.Env
			}
			mcpMap[name] = entry
		}
	}

	doc := map[string]any{
		"mcpServers": mcpMap,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')

	path := filepath.Join(workdir, "mcp.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func buildClaudeAllowedTools(cfg SessionConfig) []string {
	if len(cfg.AllowedTools) > 0 {
		out := make([]string, 0, len(cfg.AllowedTools))
		for _, t := range cfg.AllowedTools {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	out := make([]string, 0, len(cfg.MCPServers))
	for _, srv := range cfg.MCPServers {
		if name := strings.TrimSpace(srv.Name); name != "" {
			out = append(out, fmt.Sprintf("mcp__%s__*", name))
		}
	}
	return out
}

func (s *claudeSession) Harness() string {
	return HarnessClaude
}

func (s *claudeSession) ExternalID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *claudeSession) Done() <-chan struct{} {
	return s.done
}

func (s *claudeSession) SendTurn(ctx context.Context, prompt string) error {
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
	if s.exitErr != nil {
		err := s.exitErr
		s.mu.Unlock()
		return err
	}
	s.inTurn = true
	s.interrupted.Store(false)
	s.activeTurnCh = turnCh
	s.stepSawTextDelta = false
	s.stepSawThoughtDelta = false
	s.turnSawAssistant = false
	s.toolCallsSeen = make(map[string]bool)
	s.toolResultsSeen = make(map[string]bool)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		if s.activeTurnCh == turnCh {
			s.activeTurnCh = nil
		}
		s.mu.Unlock()
	}()

	payload := claudeUserTurnEnvelope{
		Type: "user",
		Message: claudeUserTurnMessage{
			Role:    "user",
			Content: prompt,
		},
	}
	line, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal claude user turn: %w", err)
	}
	line = append(line, '\n')

	s.stdinMu.Lock()
	_, writeErr := s.stdin.Write(line)
	s.stdinMu.Unlock()
	if writeErr != nil {
		return fmt.Errorf("write claude stdin: %w", writeErr)
	}

	select {
	case turnErr := <-turnCh:
		return turnErr
	case <-ctx.Done():
		_ = s.Interrupt(context.Background())
		return ctx.Err()
	}
}

func (s *claudeSession) Interrupt(_ context.Context) error {
	if s.closing.Load() {
		return nil
	}
	s.interrupted.Store(true)
	interruptProcessGroup(s.cmd)
	return nil
}

func (s *claudeSession) Close(ctx context.Context) error {
	s.closing.Store(true)
	s.closeOnce.Do(func() {
		s.stdinMu.Lock()
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		s.stdinMu.Unlock()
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

func (s *claudeSession) handleStdoutLine(line string) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		s.emit(Event{
			Kind:    EventLog,
			Text:    line,
			Content: map[string]any{"stream": "stdout", "text": line},
		})
		return
	}

	if sid := stringField(raw, "session_id"); sid != "" {
		s.mu.Lock()
		s.sessionID = sid
		s.mu.Unlock()
	}

	typ := stringField(raw, "type")
	switch typ {
	case "system":
		meta := map[string]any{"subtype": raw["subtype"]}
		if model, ok := raw["model"]; ok {
			meta["model"] = model
		}
		sid := stringField(raw, "session_id")
		if sid != "" {
			meta["session_id"] = sid
		}
		s.emit(Event{
			Kind:       EventLog,
			Content:    meta,
			SessionRef: sid,
		})

	case "stream_event":
		s.handleStreamEvent(raw)

	case "assistant":
		s.handleAssistantEnvelope(raw)

	case "user":
		s.handleUserEnvelope(raw)

	case "tool_use", "tool_call":
		s.emitToolCallOnce(
			firstNonEmpty(stringField(raw, "id"), stringField(raw, "call_id")),
			stringField(raw, "name"),
			raw["input"],
		)

	case "tool_result":
		s.emitToolResultOnce(
			firstNonEmpty(stringField(raw, "tool_use_id"), stringField(raw, "call_id"), stringField(raw, "id")),
			stringField(raw, "name"),
			raw["content"],
			boolField(raw, "is_error"),
		)

	case "error":
		msg := extractErrorMessage(raw)
		s.emit(Event{
			Kind:         EventError,
			Text:         msg,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(msg),
			SessionRef:   s.ExternalID(),
		})

	case "result":
		s.handleResultEnvelope(raw)

	default:
		s.emit(Event{
			Kind:    EventLog,
			Content: raw,
		})
	}
}

func (s *claudeSession) handleStreamEvent(raw map[string]any) {
	ev, ok := raw["event"].(map[string]any)
	if !ok || ev == nil {
		return
	}
	switch stringField(ev, "type") {
	case "content_block_delta":
		delta, ok := ev["delta"].(map[string]any)
		if !ok || delta == nil {
			return
		}
		switch stringField(delta, "type") {
		case "text_delta":
			txt := stringField(delta, "text")
			if txt != "" {
				s.mu.Lock()
				s.stepSawTextDelta = true
				s.turnSawAssistant = true
				s.mu.Unlock()
				s.emit(Event{
					Kind: EventAssistantDelta,
					Text: txt,
				})
			}
		case "thinking_delta":
			th := stringField(delta, "thinking")
			if th != "" {
				s.mu.Lock()
				s.stepSawThoughtDelta = true
				s.mu.Unlock()
				s.emit(Event{
					Kind: EventThought,
					Text: th,
				})
			}
		}
	}
}

func (s *claudeSession) handleAssistantEnvelope(raw map[string]any) {
	s.mu.Lock()
	sawTextDelta := s.stepSawTextDelta
	sawThoughtDelta := s.stepSawThoughtDelta
	// Reset per-message delta flags so subsequent assistant turns after tool_result
	// stream or emit cleanly.
	s.stepSawTextDelta = false
	s.stepSawThoughtDelta = false
	s.mu.Unlock()

	if msgMap, ok := raw["message"].(map[string]any); ok {
		if content, ok := msgMap["content"]; ok {
			switch c := content.(type) {
			case string:
				if !sawTextDelta && strings.TrimSpace(c) != "" {
					s.mu.Lock()
					s.turnSawAssistant = true
					s.mu.Unlock()
					s.emit(Event{
						Kind: EventAssistantMessage,
						Text: c,
					})
				}
			case []any:
				for _, item := range c {
					block, ok := item.(map[string]any)
					if !ok {
						continue
					}
					s.handleContentBlock(block, sawTextDelta, sawThoughtDelta)
				}
			}
			return
		}
	}

	if txt := firstNonEmpty(stringField(raw, "text"), stringField(raw, "content")); txt != "" && !sawTextDelta {
		s.mu.Lock()
		s.turnSawAssistant = true
		s.mu.Unlock()
		s.emit(Event{
			Kind: EventAssistantMessage,
			Text: txt,
		})
	}
}

func (s *claudeSession) handleContentBlock(block map[string]any, sawTextDelta, sawThoughtDelta bool) {
	switch stringField(block, "type") {
	case "text":
		txt := stringField(block, "text")
		if !sawTextDelta && strings.TrimSpace(txt) != "" {
			s.mu.Lock()
			s.turnSawAssistant = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventAssistantMessage,
				Text: txt,
			})
		}
	case "thinking":
		th := stringField(block, "thinking")
		if !sawThoughtDelta && strings.TrimSpace(th) != "" {
			s.emit(Event{
				Kind: EventThought,
				Text: th,
			})
		}
	case "tool_use":
		s.emitToolCallOnce(
			stringField(block, "id"),
			stringField(block, "name"),
			block["input"],
		)
	case "tool_result":
		s.emitToolResultOnce(
			stringField(block, "tool_use_id"),
			stringField(block, "name"),
			block["content"],
			boolField(block, "is_error"),
		)
	}
}

func (s *claudeSession) handleUserEnvelope(raw map[string]any) {
	msgMap, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}
	blocks, ok := msgMap["content"].([]any)
	if !ok {
		return
	}
	for _, item := range blocks {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if stringField(block, "type") == "tool_result" {
			s.emitToolResultOnce(
				stringField(block, "tool_use_id"),
				stringField(block, "name"),
				block["content"],
				boolField(block, "is_error"),
			)
		}
	}
}

func (s *claudeSession) emitToolCallOnce(callID, toolName string, input any) {
	s.mu.Lock()
	if callID != "" {
		if s.toolCallsSeen[callID] {
			s.mu.Unlock()
			return
		}
		s.toolCallsSeen[callID] = true
	}
	s.mu.Unlock()

	s.emit(Event{
		Kind:     EventToolCall,
		CallID:   callID,
		ToolName: toolName,
		Input:    input,
	})
}

func (s *claudeSession) emitToolResultOnce(callID, toolName string, content any, isErr bool) {
	s.mu.Lock()
	if callID != "" {
		if s.toolResultsSeen[callID] {
			s.mu.Unlock()
			return
		}
		s.toolResultsSeen[callID] = true
	}
	s.mu.Unlock()

	s.emit(Event{
		Kind:     EventToolResult,
		CallID:   callID,
		ToolName: toolName,
		Content:  content,
		IsError:  isErr,
	})
}

func (s *claudeSession) handleResultEnvelope(raw map[string]any) {
	subtype := stringField(raw, "subtype")
	isErr := boolField(raw, "is_error") || strings.HasPrefix(strings.ToLower(subtype), "error")
	resultText := stringField(raw, "result")
	stopReason := firstNonEmpty(stringField(raw, "stop_reason"), subtype, "end_turn")

	s.mu.Lock()
	sid := s.sessionID
	sawAssistant := s.turnSawAssistant
	turnCh := s.activeTurnCh
	s.activeTurnCh = nil
	s.mu.Unlock()

	if isErr {
		msg := resultText
		if strings.TrimSpace(msg) == "" {
			msg = extractErrorMessage(raw)
		}
		if strings.TrimSpace(msg) == "" || msg == "unknown error" {
			msg = "claude execution failed"
		}
		s.emit(Event{
			Kind:         EventError,
			Text:         msg,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(msg),
			SessionRef:   sid,
			StopReason:   stopReason,
		})
		if turnCh != nil {
			turnCh <- errors.New(msg)
		}
		return
	}

	if !sawAssistant && strings.TrimSpace(resultText) != "" {
		s.emit(Event{
			Kind:     EventAssistantMessage,
			Text:     resultText,
			Snapshot: true,
		})
	}

	s.emit(Event{
		Kind:       EventTurnComplete,
		SessionRef: sid,
		StopReason: stopReason,
	})
	if turnCh != nil {
		turnCh <- nil
	}
}

func (s *claudeSession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.redactTokens...)
}
