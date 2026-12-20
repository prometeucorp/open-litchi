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

type agySession struct {
	cfg          SessionConfig
	workdir      string
	ownedWorkdir bool
	adcCredsPath string
	redactTokens []string

	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdinMu sync.Mutex
	done    chan struct{}

	mu               sync.Mutex
	conversationID   string
	inTurn           bool
	activeTurnCh     chan error
	turnSawAssistant bool
	stepSawDelta     map[int]bool
	stepSawThought   map[int]bool
	toolCallsSeen    map[int]bool
	toolResultsSeen  map[int]bool
	exitErr          error

	closing     atomic.Bool
	interrupted atomic.Bool
	closeOnce   sync.Once
}

type agyUserTurnEnvelope struct {
	Event   string             `json:"event"`
	Message agyUserTurnMessage `json:"message"`
}

type agyUserTurnMessage struct {
	Content string `json:"content"`
}

func (r *Registry) startAgySession(ctx context.Context, cfg SessionConfig) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessAgy, home)
	if err != nil {
		// Cleanly fall back to HTTPAPIDriver (gemini_api) when agy CLI is absent
		// and GEMINI_API_KEY (or GOOGLE_API_KEY) is available.
		if r.resolveSessionSecret(cfg, "GEMINI_API_KEY", "GOOGLE_API_KEY") != "" {
			return r.startHTTPAPISession(ctx, HarnessGeminiAPI, cfg)
		}
		return nil, err
	}

	workdir, ownedWD, err := prepareWorkdir(cfg.Workdir)
	if err != nil {
		return nil, err
	}
	cleanupOnErr := func(adcPath string) {
		if adcPath != "" {
			_ = os.Remove(adcPath)
		}
		if ownedWD {
			_ = os.RemoveAll(workdir)
		}
	}

	// Write project-local <workdir>/.agents/mcp_config.json and <workdir>/AGENTS.md,
	// plus an inert .git boundary when workdir is outside a Git repo so agy stops
	// rule/customization discovery at workdir.
	// NEVER mutate global $HOME/.gemini/AGENTS.md or $HOME/.gemini/config/mcp_config.json!
	if err := writeAgyProjectFiles(workdir, cfg); err != nil {
		cleanupOnErr("")
		return nil, err
	}

	extraEnv := map[string]string{
		"AGY_CLI_DISABLE_AUTO_UPDATE": "true",
	}
	var adcCredsPath string
	useADC := false

	if adcJSON := r.resolveSessionSecret(cfg, "GOOGLE_APPLICATION_CREDENTIALS_JSON"); adcJSON != "" {
		p, wErr := writeSecretTempFile("", "litchi-agy-adc-*.json", adcJSON)
		if wErr != nil {
			cleanupOnErr("")
			return nil, fmt.Errorf("write ephemeral ADC credentials: %w", wErr)
		}
		adcCredsPath = p
		extraEnv["GOOGLE_APPLICATION_CREDENTIALS"] = p
		extraEnv["AGY_ADC_AUTH"] = "true"
		useADC = true
	} else if r.resolveSessionSecret(cfg, "GOOGLE_APPLICATION_CREDENTIALS") != "" ||
		strings.EqualFold(r.resolveSessionSecret(cfg, "AGY_ADC_AUTH"), "true") {
		useADC = true
	}

	geminiKey := r.resolveSessionSecret(cfg, "GEMINI_API_KEY", "GOOGLE_API_KEY")
	settings := buildAgySettings(workdir, home, cfg, useADC, geminiKey)
	if !useADC && geminiKey != "" {
		extraEnv["GEMINI_API_KEY"] = geminiKey
	}
	settingsBytes, err := json.Marshal(settings)
	if err != nil {
		cleanupOnErr(adcCredsPath)
		return nil, fmt.Errorf("marshal agy settings: %w", err)
	}

	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--sandbox",
		"--settings", string(settingsBytes),
	}
	if model := strings.TrimSpace(cfg.Model); model != "" {
		args = append(args, "--model", model)
	}
	if resume := strings.TrimSpace(cfg.ResumeRef); resume != "" {
		args = append(args, "--resume", resume)
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = workdir
	cmd.Env = r.buildChildEnv(home, cfg, agyAllowedEnvKeys, extraEnv)
	configureChildProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupOnErr(adcCredsPath)
		return nil, fmt.Errorf("agy stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cleanupOnErr(adcCredsPath)
		return nil, fmt.Errorf("agy stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cleanupOnErr(adcCredsPath)
		return nil, fmt.Errorf("agy stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cleanupOnErr(adcCredsPath)
		return nil, fmt.Errorf("start agy (%s): %w", bin, err)
	}

	s := &agySession{
		cfg:             cfg,
		workdir:         workdir,
		ownedWorkdir:    ownedWD,
		adcCredsPath:    adcCredsPath,
		redactTokens:    collectMCPRedactTokens(cfg.MCPServers),
		cmd:             cmd,
		stdin:           stdin,
		done:            make(chan struct{}),
		conversationID:  strings.TrimSpace(cfg.ResumeRef),
		stepSawDelta:    make(map[int]bool),
		stepSawThought:  make(map[int]bool),
		toolCallsSeen:   make(map[int]bool),
		toolResultsSeen: make(map[int]bool),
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
			if isAuthRequiredMessage(line) {
				s.emit(Event{
					Kind:         EventError,
					Text:         line,
					IsError:      true,
					AuthRequired: true,
					SessionRef:   s.ExternalID(),
				})
			}
		})
	}()

	go func() {
		defer close(s.done)
		defer func() {
			if s.adcCredsPath != "" {
				_ = os.Remove(s.adcCredsPath)
			}
			if s.ownedWorkdir && s.workdir != "" {
				_ = os.RemoveAll(s.workdir)
			}
		}()

		readersWG.Wait()
		waitErr := cmd.Wait()

		s.mu.Lock()
		if waitErr != nil {
			s.exitErr = fmt.Errorf("agy process exited: %w", waitErr)
		} else {
			s.exitErr = errors.New("agy process exited")
		}
		turnCh := s.activeTurnCh
		s.activeTurnCh = nil
		cid := s.conversationID
		s.mu.Unlock()

		if turnCh != nil {
			if s.closing.Load() {
				turnCh <- ErrSessionClosed
			} else if s.interrupted.Load() {
				s.emit(Event{
					Kind:       EventTurnComplete,
					SessionRef: cid,
					StopReason: "cancelled",
				})
				turnCh <- nil
			} else if waitErr != nil {
				errMsg := fmt.Sprintf("agy process exited: %v", waitErr)
				s.emit(Event{
					Kind:         EventError,
					Text:         errMsg,
					IsError:      true,
					AuthRequired: isAuthRequiredMessage(errMsg),
					SessionRef:   cid,
				})
				turnCh <- s.exitErr
			} else {
				s.emit(Event{
					Kind:       EventTurnComplete,
					SessionRef: cid,
					StopReason: "end_turn",
				})
				turnCh <- nil
			}
		}
	}()

	return s, nil
}

var defaultLitchiWorkflowTools = []string{
	"workflow_get_context",
	"workflow_inspect_run",
	"workflow_apply_draft",
	"workflow_simulate",
	"workflow_get_agent",
	"workflow_upsert_agent",
	"workflow_get_context_doc",
	"workflow_upsert_context_doc",
}

func buildAgySettings(workdir, home string, cfg SessionConfig, useADC bool, geminiKey string) map[string]any {
	allowSet := make(map[string]struct{})
	var allowList []string
	addAllow := func(rule string) {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			return
		}
		if _, exists := allowSet[rule]; exists {
			return
		}
		allowSet[rule] = struct{}{}
		allowList = append(allowList, rule)
	}

	if strings.TrimSpace(workdir) != "" {
		addAllow(fmt.Sprintf("read_file(%s)", filepath.ToSlash(workdir)))
	}

	for _, srv := range cfg.MCPServers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		addAllow(fmt.Sprintf("mcp(%s/*)", name))
		if strings.TrimSpace(home) != "" {
			mcpSchemaDir := filepath.Join(home, ".gemini", "antigravity-cli", "mcp", name)
			addAllow(fmt.Sprintf("read_file(%s)", filepath.ToSlash(mcpSchemaDir)))
		}
	}

	for _, raw := range cfg.AllowedTools {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "mcp(") && strings.HasSuffix(pat, ")") {
			addAllow(pat)
			continue
		}
		if strings.HasPrefix(pat, "mcp__") {
			rest := strings.TrimPrefix(pat, "mcp__")
			if srv, tool, ok := strings.Cut(rest, "__"); ok && srv != "" {
				if tool == "" || tool == "*" {
					addAllow(fmt.Sprintf("mcp(%s/*)", srv))
				} else {
					addAllow(fmt.Sprintf("mcp(%s/%s)", srv, tool))
				}
			} else if rest != "" && rest != "*" {
				addAllow(fmt.Sprintf("mcp(%s/*)", strings.TrimSuffix(rest, "*")))
			}
		}
	}

	var denyList []string
	if !matchesAllowedToolPattern("bash", cfg.AllowedTools) &&
		!matchesAllowedToolPattern("run_command", cfg.AllowedTools) &&
		!matchesAllowedToolPattern("command", cfg.AllowedTools) {
		denyList = append(denyList, "command(*)")
	}

	perms := map[string]any{}
	if len(allowList) > 0 {
		perms["allow"] = allowList
	}
	if len(denyList) > 0 {
		perms["deny"] = denyList
	}

	settings := map[string]any{
		"artifactReviewPolicy": "always-proceed",
		"disableSlashCommands": true,
	}
	if strings.TrimSpace(workdir) != "" {
		settings["trustedWorkspaces"] = []string{workdir}
	}
	if len(perms) > 0 {
		settings["permissions"] = perms
	}
	if !useADC && geminiKey != "" {
		settings["modelProvider"] = "gemini"
	}
	return settings
}

func resolveAgyEagerToolsForServer(serverName string, cfg SessionConfig) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || strings.Contains(name, "*") {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}

	prefix := "mcp__" + serverName + "__"
	for _, raw := range cfg.AllowedTools {
		pat := strings.TrimSpace(raw)
		if strings.HasPrefix(pat, prefix) {
			add(strings.TrimPrefix(pat, prefix))
		}
	}
	if len(cfg.MCPServers) == 1 || serverName == "litchi_workflow" {
		for _, dt := range cfg.DirectTools {
			add(dt.Name)
		}
	}
	if serverName == "litchi_workflow" && len(out) == 0 {
		for _, dt := range defaultLitchiWorkflowTools {
			add(dt)
		}
	}
	return out
}

func writeAgyProjectFiles(workdir string, cfg SessionConfig) error {
	_ = ensureGitRepoBoundary(workdir)

	agentsDir := filepath.Join(workdir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return fmt.Errorf("create .agents dir: %w", err)
	}

	servers := cfg.MCPServers
	mcpMap := make(map[string]any, len(servers))
	for _, srv := range servers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		eagerNames := resolveAgyEagerToolsForServer(name, cfg)
		var toolsBlock map[string]any
		if len(eagerNames) > 0 {
			toolsBlock = make(map[string]any, len(eagerNames))
			for _, tn := range eagerNames {
				toolsBlock[tn] = map[string]any{"eager": true}
			}
		}

		if httpURL := strings.TrimSpace(srv.HTTPURL); httpURL != "" {
			entry := map[string]any{
				"url": httpURL,
			}
			if tok := strings.TrimSpace(srv.BearerToken); tok != "" {
				entry["headers"] = map[string]string{
					"Authorization": "Bearer " + tok,
				}
			}
			if len(toolsBlock) > 0 {
				entry["tools"] = toolsBlock
			}
			mcpMap[name] = entry
			continue
		}
		if cmd := strings.TrimSpace(srv.Command); cmd != "" {
			entry := map[string]any{
				"command": cmd,
			}
			if len(srv.Args) > 0 {
				entry["args"] = srv.Args
			}
			if len(srv.Env) > 0 {
				entry["env"] = srv.Env
			}
			if len(toolsBlock) > 0 {
				entry["tools"] = toolsBlock
			}
			mcpMap[name] = entry
		}
	}

	mcpDoc := map[string]any{
		"mcpServers": mcpMap,
	}
	mcpBytes, err := json.MarshalIndent(mcpDoc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal .agents/mcp_config.json: %w", err)
	}
	mcpBytes = append(mcpBytes, '\n')
	if err := os.WriteFile(filepath.Join(agentsDir, "mcp_config.json"), mcpBytes, 0o600); err != nil {
		return fmt.Errorf("write .agents/mcp_config.json: %w", err)
	}

	if len(mcpMap) > 0 {
		pluginDir := filepath.Join(agentsDir, "plugins", "litchi-workflow")
		if err := os.MkdirAll(pluginDir, 0o700); err != nil {
			return fmt.Errorf("create .agents/plugins/litchi-workflow dir: %w", err)
		}
		pluginManifest := []byte("{\n  \"name\": \"litchi-workflow\"\n}\n")
		if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), pluginManifest, 0o600); err != nil {
			return fmt.Errorf("write .agents/plugins/litchi-workflow/plugin.json: %w", err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, "mcp_config.json"), mcpBytes, 0o600); err != nil {
			return fmt.Errorf("write .agents/plugins/litchi-workflow/mcp_config.json: %w", err)
		}
	}

	agentsContent := strings.TrimSpace(cfg.SystemPrompt)
	if agentsContent != "" {
		agentsContent += "\n"
	}
	if err := os.WriteFile(filepath.Join(workdir, "AGENTS.md"), []byte(agentsContent), 0o600); err != nil {
		return fmt.Errorf("write AGENTS.md: %w", err)
	}
	return nil
}

func (s *agySession) Harness() string {
	return HarnessAgy
}

func (s *agySession) ExternalID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversationID
}

func (s *agySession) Done() <-chan struct{} {
	return s.done
}

func (s *agySession) SendTurn(ctx context.Context, prompt string) error {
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
	s.turnSawAssistant = false
	s.stepSawDelta = make(map[int]bool)
	s.stepSawThought = make(map[int]bool)
	s.toolCallsSeen = make(map[int]bool)
	s.toolResultsSeen = make(map[int]bool)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		if s.activeTurnCh == turnCh {
			s.activeTurnCh = nil
		}
		s.mu.Unlock()
	}()

	payload := agyUserTurnEnvelope{
		Event: "user",
		Message: agyUserTurnMessage{
			Content: prompt,
		},
	}
	line, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal agy user turn: %w", err)
	}
	line = append(line, '\n')

	s.stdinMu.Lock()
	_, writeErr := s.stdin.Write(line)
	s.stdinMu.Unlock()
	if writeErr != nil {
		return fmt.Errorf("write agy stdin: %w", writeErr)
	}

	select {
	case turnErr := <-turnCh:
		return turnErr
	case <-ctx.Done():
		_ = s.Interrupt(context.Background())
		return ctx.Err()
	}
}

func (s *agySession) Interrupt(_ context.Context) error {
	if s.closing.Load() {
		return nil
	}
	s.interrupted.Store(true)
	interruptProcessGroup(s.cmd)
	return nil
}

func (s *agySession) Close(ctx context.Context) error {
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

	grace := time.NewTimer(300 * time.Millisecond)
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

func (s *agySession) handleStdoutLine(line string) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		s.emit(Event{
			Kind:    EventLog,
			Text:    line,
			Content: map[string]any{"stream": "stdout", "text": line},
		})
		return
	}

	eventName := stringField(raw, "event")
	switch eventName {
	case "init":
		cid := stringField(raw, "conversation_id")
		if cid != "" {
			s.mu.Lock()
			s.conversationID = cid
			s.mu.Unlock()
		}
		meta := map[string]any{"subtype": "init"}
		if cid != "" {
			meta["conversation_id"] = cid
		}
		if model := stringField(raw, "model"); model != "" {
			meta["model"] = model
		}
		s.emit(Event{
			Kind:       EventLog,
			Content:    meta,
			SessionRef: cid,
		})

	case "step_update":
		s.handleStepUpdate(raw)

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
		s.handleResultEvent(raw)

	default:
		s.emit(Event{
			Kind:    EventLog,
			Content: raw,
		})
	}
}

func (s *agySession) handleStepUpdate(raw map[string]any) {
	stepUpdate, ok := raw["step_update"].(map[string]any)
	if !ok || stepUpdate == nil {
		s.emit(Event{Kind: EventLog, Content: raw})
		return
	}

	stepIndex := intField(stepUpdate, "step_index")
	stepType := stringField(stepUpdate, "step_type")
	state := strings.ToUpper(strings.TrimSpace(stringField(stepUpdate, "state")))

	switch stepType {
	case "agent_response":
		delta := stringField(stepUpdate, "text_delta")
		if delta != "" {
			s.mu.Lock()
			s.stepSawDelta[stepIndex] = true
			s.turnSawAssistant = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventAssistantDelta,
				Text: delta,
			})
			return
		}
		if state == "DONE" {
			s.mu.Lock()
			alreadyStreamed := s.stepSawDelta[stepIndex]
			if !alreadyStreamed {
				if fullText := stringField(stepUpdate, "text"); strings.TrimSpace(fullText) != "" {
					s.turnSawAssistant = true
					s.mu.Unlock()
					s.emit(Event{
						Kind: EventAssistantMessage,
						Text: fullText,
					})
					return
				}
			}
			s.mu.Unlock()
		}

	case "thought", "thinking":
		delta := stringField(stepUpdate, "text_delta")
		if delta != "" {
			s.mu.Lock()
			s.stepSawThought[stepIndex] = true
			s.mu.Unlock()
			s.emit(Event{
				Kind: EventThought,
				Text: delta,
			})
			return
		}
		if state == "DONE" {
			s.mu.Lock()
			alreadyStreamed := s.stepSawThought[stepIndex]
			s.mu.Unlock()
			if !alreadyStreamed {
				if fullThought := stringField(stepUpdate, "text"); strings.TrimSpace(fullThought) != "" {
					s.emit(Event{
						Kind: EventThought,
						Text: fullThought,
					})
				}
			}
		}

	case "tool":
		toolInfo, _ := stepUpdate["tool_info"].(map[string]any)
		callID := firstNonEmpty(
			stringField(stepUpdate, "call_id"),
			stringField(toolInfo, "id"),
			fmt.Sprintf("step-%d", stepIndex),
		)
		toolName := firstNonEmpty(
			stringField(stepUpdate, "tool_name"),
			stringField(toolInfo, "name"),
		)
		var params any
		if toolInfo != nil {
			params = firstNonNil(toolInfo["parameters"], toolInfo["input"], toolInfo["arguments"])
		}
		// Unwrap Antigravity's lazy MCP invocation wrapper `call_mcp_tool` into
		// `<ServerName>/<ToolName>` with inner `Arguments` so downstream callers
		// and UI cards display the actual MCP tool cleanly.
		if strings.EqualFold(toolName, "call_mcp_tool") {
			if pm, ok := params.(map[string]any); ok && pm != nil {
				srvName := firstNonEmpty(stringField(pm, "ServerName"), stringField(pm, "serverName"), stringField(pm, "server_name"), stringField(pm, "server"))
				innerTool := firstNonEmpty(stringField(pm, "ToolName"), stringField(pm, "toolName"), stringField(pm, "tool_name"), stringField(pm, "tool"))
				if innerTool != "" {
					if srvName != "" {
						toolName = srvName + "/" + innerTool
					} else {
						toolName = innerTool
					}
					if innerArgs, hasArgs := pm["Arguments"]; hasArgs {
						params = innerArgs
					} else if innerArgs, hasArgs := pm["arguments"]; hasArgs {
						params = innerArgs
					}
				}
			}
		}

		isTerminal := state == "DONE" || state == "ERROR" || state == "CANCELED" || state == "CANCELLED"
		var shouldEmitCall, shouldEmitResult bool

		s.mu.Lock()
		if state == "ACTIVE" || isTerminal {
			if !s.toolCallsSeen[stepIndex] {
				s.toolCallsSeen[stepIndex] = true
				shouldEmitCall = true
			}
		}
		if isTerminal && !s.toolResultsSeen[stepIndex] {
			s.toolResultsSeen[stepIndex] = true
			shouldEmitResult = true
		}
		s.mu.Unlock()

		if shouldEmitCall {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   callID,
				ToolName: toolName,
				Input:    params,
			})
		}
		if shouldEmitResult {
			isErr := state == "ERROR" || (toolInfo != nil && toolInfo["error"] != nil)
			var content any
			if toolInfo != nil {
				switch {
				case isErr && toolInfo["error"] != nil:
					content = toolInfo["error"]
				case toolInfo["output"] != nil:
					content = toolInfo["output"]
				case toolInfo["result"] != nil:
					content = toolInfo["result"]
				case toolInfo["error"] != nil:
					content = toolInfo["error"]
				}
			}
			if content == nil && (state == "CANCELED" || state == "CANCELLED") {
				content = "tool execution canceled"
			}
			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   callID,
				ToolName: toolName,
				Content:  content,
				IsError:  isErr,
			})
		}
	}
}

func (s *agySession) handleResultEvent(raw map[string]any) {
	resMap, _ := raw["result"].(map[string]any)
	status := strings.ToUpper(strings.TrimSpace(firstNonEmpty(
		stringField(resMap, "status"),
		stringField(raw, "status"),
	)))
	if cid := firstNonEmpty(stringField(resMap, "conversation_id"), stringField(raw, "conversation_id")); cid != "" {
		s.mu.Lock()
		s.conversationID = cid
		s.mu.Unlock()
	}

	s.mu.Lock()
	cid := s.conversationID
	sawAssistant := s.turnSawAssistant
	turnCh := s.activeTurnCh
	s.activeTurnCh = nil
	s.mu.Unlock()

	if status != "" && status != "SUCCESS" {
		msg := extractAgyError(resMap, raw, status)
		s.emit(Event{
			Kind:         EventError,
			Text:         msg,
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(msg),
			SessionRef:   cid,
			StopReason:   strings.ToLower(status),
		})
		if turnCh != nil {
			turnCh <- errors.New(msg)
		}
		return
	}

	if !sawAssistant {
		respText := firstNonEmpty(stringField(resMap, "response"), stringField(raw, "response"))
		if strings.TrimSpace(respText) != "" {
			s.emit(Event{
				Kind:     EventAssistantMessage,
				Text:     respText,
				Snapshot: true,
			})
		}
	}

	s.emit(Event{
		Kind:       EventTurnComplete,
		SessionRef: cid,
		StopReason: "end_turn",
	})
	if turnCh != nil {
		turnCh <- nil
	}
}

func extractAgyError(resMap, raw map[string]any, status string) string {
	if resMap != nil {
		if msg := extractErrorMessage(resMap); msg != "" && msg != "unknown error" {
			return msg
		}
		if resp := stringField(resMap, "response"); strings.TrimSpace(resp) != "" {
			return resp
		}
	}
	if msg := extractErrorMessage(raw); msg != "" && msg != "unknown error" {
		return msg
	}
	if status != "" {
		return fmt.Sprintf("antigravity execution failed (%s)", status)
	}
	return "antigravity execution failed"
}

func (s *agySession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.redactTokens...)
}
