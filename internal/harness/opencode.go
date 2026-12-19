package harness

import (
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

type opencodeSession struct {
	bin          string
	workdir      string
	ownedWorkdir bool
	configPath   string
	instrPath    string
	childEnv     []string
	cfg          SessionConfig
	redactTokens []string

	mu           sync.Mutex
	sessionID    string
	inTurn       bool
	activeCmd    *exec.Cmd
	activeCancel context.CancelFunc
	interrupted  bool
	sawTextDelta bool

	closing   atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

func (r *Registry) startOpenCodeSession(ctx context.Context, cfg SessionConfig) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessOpenCode, home)
	if err != nil {
		return nil, err
	}

	workdir, ownedWD, err := prepareWorkdir(cfg.Workdir)
	if err != nil {
		return nil, err
	}

	cfgPath, instrPath, err := writeOpenCodeProjectConfig(workdir, cfg)
	if err != nil {
		if ownedWD {
			_ = os.RemoveAll(workdir)
		}
		return nil, fmt.Errorf("write opencode.json: %w", err)
	}

	childEnv := r.buildChildEnv(home, cfg, opencodeAllowedEnvKeys, map[string]string{
		"OPENCODE_CONFIG": cfgPath,
	})

	return &opencodeSession{
		bin:          bin,
		workdir:      workdir,
		ownedWorkdir: ownedWD,
		configPath:   cfgPath,
		instrPath:    instrPath,
		childEnv:     childEnv,
		cfg:          cfg,
		redactTokens: collectMCPRedactTokens(cfg.MCPServers),
		sessionID:    strings.TrimSpace(cfg.ResumeRef),
		done:         make(chan struct{}),
	}, nil
}

func writeOpenCodeProjectConfig(workdir string, cfg SessionConfig) (cfgPath string, instrPath string, err error) {
	instrPath = filepath.Join(workdir, "instructions.md")
	instrContent := strings.TrimSpace(cfg.SystemPrompt)
	if instrContent != "" {
		instrContent += "\n"
	}
	if err := os.WriteFile(instrPath, []byte(instrContent), 0o600); err != nil {
		return "", "", fmt.Errorf("write instructions.md: %w", err)
	}
	if absInstr, absErr := filepath.Abs(instrPath); absErr == nil {
		instrPath = absInstr
	}

	mcpServers := make(map[string]any, len(cfg.MCPServers))
	for _, srv := range cfg.MCPServers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		if httpURL := strings.TrimSpace(srv.HTTPURL); httpURL != "" {
			entry := map[string]any{
				"type":    "remote",
				"url":     httpURL,
				"enabled": true,
			}
			if tok := strings.TrimSpace(srv.BearerToken); tok != "" {
				entry["headers"] = map[string]string{
					"Authorization": "Bearer " + tok,
				}
			}
			mcpServers[name] = entry
			continue
		}
		if cmd := strings.TrimSpace(srv.Command); cmd != "" {
			cmdList := append([]string{cmd}, srv.Args...)
			entry := map[string]any{
				"type":    "local",
				"command": cmdList,
				"enabled": true,
			}
			if len(srv.Env) > 0 {
				entry["environment"] = srv.Env
			}
			mcpServers[name] = entry
		}
	}

	permissions := map[string]string{
		"bash": "deny",
		"edit": "deny",
	}
	if matchesAllowedToolPattern("bash", cfg.AllowedTools) {
		permissions["bash"] = "allow"
	}
	if matchesAllowedToolPattern("edit", cfg.AllowedTools) {
		permissions["edit"] = "allow"
	}

	doc := map[string]any{
		"$schema":      "https://opencode.ai/config.json",
		"instructions": []string{instrPath},
		"mcp":          mcpServers,
		"permission":   permissions,
	}

	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", "", err
	}
	b = append(b, '\n')

	cfgPath = filepath.Join(workdir, "opencode.json")
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		return "", "", err
	}
	if absCfg, absErr := filepath.Abs(cfgPath); absErr == nil {
		cfgPath = absCfg
	}
	return cfgPath, instrPath, nil
}

func (s *opencodeSession) Harness() string {
	return HarnessOpenCode
}

func (s *opencodeSession) ExternalID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *opencodeSession) Done() <-chan struct{} {
	return s.done
}

func (s *opencodeSession) SendTurn(ctx context.Context, prompt string) error {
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
	s.sawTextDelta = false
	s.activeCancel = turnCancel
	sid := s.sessionID
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		s.activeCmd = nil
		s.activeCancel = nil
		s.mu.Unlock()
	}()

	args := []string{"run", "--format", "json"}
	if model := strings.TrimSpace(s.cfg.Model); model != "" {
		args = append(args, "--model", model)
	}
	if sid != "" {
		args = append(args, "--session", sid)
	}
	args = append(args, prompt)

	cmd := exec.Command(s.bin, args...)
	cmd.Dir = s.workdir
	cmd.Env = s.childEnv
	configureChildProcessGroup(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("opencode stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		return fmt.Errorf("opencode stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start opencode (%s): %w", s.bin, err)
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
			s.handleStdoutLine(line, &sawTerminal, setStreamErr)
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
	curSID := s.sessionID
	s.mu.Unlock()

	if wasInterrupted {
		if !sawTerminal.Load() {
			s.emit(Event{
				Kind:       EventTurnComplete,
				SessionRef: curSID,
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
			detail = fmt.Sprintf("opencode exited: %v", waitErr)
		}
		if !sawTerminal.Load() {
			s.emit(Event{
				Kind:         EventError,
				Text:         detail,
				IsError:      true,
				AuthRequired: isAuthRequiredMessage(detail),
				SessionRef:   curSID,
			})
		}
		return errors.New(detail)
	}

	if !sawTerminal.Load() {
		s.emit(Event{
			Kind:       EventTurnComplete,
			SessionRef: curSID,
			StopReason: "end_turn",
		})
	}
	return nil
}

func (s *opencodeSession) handleStdoutLine(line string, sawTerminal *atomic.Bool, setStreamErr func(error)) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		s.emit(Event{
			Kind:    EventLog,
			Text:    line,
			Content: map[string]any{"stream": "stdout", "text": line},
		})
		return
	}

	part, _ := raw["part"].(map[string]any)
	if sid := firstNonEmpty(
		stringField(raw, "sessionID"),
		stringField(raw, "session_id"),
		stringField(part, "sessionID"),
		stringField(part, "session_id"),
	); sid != "" {
		s.mu.Lock()
		s.sessionID = sid
		s.mu.Unlock()
	}

	typ := stringField(raw, "type")
	switch typ {
	case "text_delta":
		delta := stringField(raw, "delta")
		if delta == "" && part != nil {
			delta = stringField(part, "delta")
		}
		if delta != "" {
			s.mu.Lock()
			s.sawTextDelta = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventAssistantDelta,
				Text: delta,
			})
		}

	case "text", "assistant":
		s.mu.Lock()
		alreadyDelta := s.sawTextDelta
		s.sawTextDelta = false
		s.mu.Unlock()
		if alreadyDelta {
			return
		}
		txt := stringField(raw, "text")
		if txt == "" && part != nil {
			txt = stringField(part, "text")
		}
		if strings.TrimSpace(txt) != "" {
			s.emit(Event{
				Kind: EventAssistantMessage,
				Text: txt,
			})
		}

	case "reasoning":
		txt := stringField(raw, "text")
		if txt == "" && part != nil {
			txt = stringField(part, "text")
		}
		if strings.TrimSpace(txt) != "" {
			s.emit(Event{
				Kind: EventThought,
				Text: txt,
			})
		}

	case "tool_use", "tool_call":
		if part != nil {
			callID := firstNonEmpty(stringField(part, "callID"), stringField(part, "id"))
			toolName := firstNonEmpty(stringField(part, "tool"), stringField(part, "name"))
			stateMap, _ := part["state"].(map[string]any)
			var input any
			if stateMap != nil {
				input = stateMap["input"]
			}
			if input == nil {
				input = part["input"]
			}
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   callID,
				ToolName: toolName,
				Input:    input,
			})
			if stateMap != nil {
				status := strings.ToLower(stringField(stateMap, "status"))
				if status == "completed" || status == "error" || stateMap["output"] != nil || stateMap["error"] != nil {
					content := firstNonNil(stateMap["output"], stateMap["error"])
					s.emit(Event{
						Kind:     EventToolResult,
						CallID:   callID,
						ToolName: toolName,
						Content:  content,
						IsError:  status == "error" || stateMap["error"] != nil,
					})
				}
			}
			return
		}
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

	case "step_finish":
		meta := map[string]any{"subtype": "step_finish"}
		if part != nil {
			if reason := stringField(part, "reason"); reason != "" {
				meta["reason"] = reason
			}
			if cost, ok := part["cost"]; ok {
				meta["cost"] = cost
			}
		}
		s.emit(Event{
			Kind:    EventLog,
			Content: meta,
		})

	case "error":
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

	case "result":
		if boolField(raw, "is_error") {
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
			return
		}
		sawTerminal.Store(true)
		s.emit(Event{
			Kind:       EventTurnComplete,
			SessionRef: s.ExternalID(),
			StopReason: firstNonEmpty(stringField(raw, "stop_reason"), "end_turn"),
		})

	default:
		s.emit(Event{
			Kind:    EventLog,
			Content: raw,
		})
	}
}

func (s *opencodeSession) Interrupt(_ context.Context) error {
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

func (s *opencodeSession) Close(_ context.Context) error {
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
		if s.ownedWorkdir && s.workdir != "" {
			_ = os.RemoveAll(s.workdir)
		}
		close(s.done)
	})
	return nil
}

func (s *opencodeSession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.redactTokens...)
}
