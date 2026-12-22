package adapters

import (
	"bufio"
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
	"syscall"
	"time"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

var _ Adapter = (*OpenCodeAdapter)(nil)

// OpenCodeAdapter runs OpenCode CLI (`opencode run --format json`) in multi-turn mode,
// injecting an ephemeral `opencode.json` MCP config via OPENCODE_CONFIG and resuming via `--session`.
type OpenCodeAdapter struct {
	mu               sync.Mutex
	cfg              StartConfig
	cb               Callbacks
	bin              string
	started          bool
	sessionID        string
	model            string
	emittedInit      bool
	activeCmd        *exec.Cmd
	turnCh           chan string
	cancel           context.CancelFunc
	stopping         atomic.Bool
	done             chan struct{}
	configPath       string
	instructionsPath string
}

// NewOpenCodeAdapter constructs a new OpenCode CLI adapter instance.
func NewOpenCodeAdapter() *OpenCodeAdapter {
	return &OpenCodeAdapter{
		done: make(chan struct{}),
	}
}

func (a *OpenCodeAdapter) Name() string {
	return "opencode"
}

func (a *OpenCodeAdapter) Done() <-chan struct{} {
	return a.done
}

func (a *OpenCodeAdapter) Start(ctx context.Context, cfg StartConfig, cb Callbacks) error {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return errors.New("opencode adapter already started")
	}

	bin := strings.TrimSpace(cfg.OpenCodeBin)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("LITCHI_OPENCODE_BIN"))
	}
	if bin == "" {
		bin = "opencode"
	}

	cfgPath, instrPath, err := writeOpenCodeConfig(cfg)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("write opencode config: %w", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	a.cfg = cfg
	a.cb = cb
	a.bin = bin
	a.configPath = cfgPath
	a.instructionsPath = instrPath
	a.turnCh = make(chan string, 16)
	a.cancel = cancel
	a.started = true
	a.mu.Unlock()

	go a.turnWorker(runCtx)

	if strings.TrimSpace(cfg.Prompt) != "" {
		if err := a.SendMessage(ctx, cfg.Prompt); err != nil {
			_ = a.Stop(context.Background())
			return err
		}
	}
	return nil
}

func (a *OpenCodeAdapter) SendMessage(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	started := a.started
	ch := a.turnCh
	a.mu.Unlock()
	if !started || ch == nil {
		return errors.New("opencode adapter is not running")
	}

	select {
	case <-a.done:
		return errors.New("opencode adapter has stopped")
	case ch <- message:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *OpenCodeAdapter) Stop(ctx context.Context) error {
	a.stopping.Store(true)

	a.mu.Lock()
	started := a.started
	cancel := a.cancel
	cmd := a.activeCmd
	a.mu.Unlock()

	if !started {
		return nil
	}
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-a.done:
		return nil
	case <-timer.C:
		a.mu.Lock()
		cmd = a.activeCmd
		a.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
		<-a.done
		return nil
	case <-ctx.Done():
		a.mu.Lock()
		cmd = a.activeCmd
		a.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
		<-a.done
		return ctx.Err()
	}
}

func (a *OpenCodeAdapter) turnWorker(ctx context.Context) {
	defer func() {
		a.mu.Lock()
		cfgPath := a.configPath
		instrPath := a.instructionsPath
		a.mu.Unlock()
		if cfgPath != "" {
			_ = os.Remove(cfgPath)
		}
		if instrPath != "" {
			_ = os.Remove(instrPath)
		}
		close(a.done)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-a.turnCh:
			a.runTurn(ctx, msg)
		}
	}
}

func (a *OpenCodeAdapter) runTurn(ctx context.Context, message string) {
	a.mu.Lock()
	bin := a.bin
	cfg := a.cfg
	sessionID := a.sessionID
	cfgPath := a.configPath
	a.mu.Unlock()

	args := []string{"run", "--format", "json"}
	if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	args = append(args, message)

	cmd := exec.Command(bin, args...)
	if cfg.Workspace != "" {
		cmd.Dir = cfg.Workspace
	}
	cmd.Env = buildOpenCodeEnv(cfg, cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		a.emitEvent(aprotocol.EventError, map[string]any{"message": fmt.Sprintf("opencode stdout pipe: %v", err)})
		a.emitState(aprotocol.RunStateFailed, err.Error())
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		a.emitEvent(aprotocol.EventError, map[string]any{"message": fmt.Sprintf("opencode stderr pipe: %v", err)})
		a.emitState(aprotocol.RunStateFailed, err.Error())
		return
	}

	if err := cmd.Start(); err != nil {
		a.emitEvent(aprotocol.EventError, map[string]any{"message": fmt.Sprintf("start opencode (%s): %v", bin, err)})
		a.emitState(aprotocol.RunStateFailed, err.Error())
		return
	}

	a.mu.Lock()
	a.activeCmd = cmd
	a.mu.Unlock()

	var sawTerminal atomic.Bool
	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		a.readStdout(stdout, &sawTerminal)
	}()
	go func() {
		defer readersWG.Done()
		a.readStderr(stderr)
	}()

	turnDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
		case <-turnDone:
		}
	}()

	readersWG.Wait()
	waitErr := cmd.Wait()
	close(turnDone)

	a.mu.Lock()
	if a.activeCmd == cmd {
		a.activeCmd = nil
	}
	a.mu.Unlock()

	if a.stopping.Load() || ctx.Err() != nil {
		return
	}
	if waitErr != nil {
		if !sawTerminal.Load() {
			a.emitEvent(aprotocol.EventError, map[string]any{
				"message": fmt.Sprintf("opencode exited: %v", waitErr),
			})
			a.emitState(aprotocol.RunStateFailed, fmt.Sprintf("opencode exited: %v", waitErr))
		}
		return
	}
	if !sawTerminal.Load() {
		a.emitState(aprotocol.RunStateReadyForReview, "opencode turn completed")
	}
}

func (a *OpenCodeAdapter) readStdout(r io.Reader, sawTerminal *atomic.Bool) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimSpace(string(lineBytes))
			if line != "" {
				a.handleStdoutLine(line, sawTerminal)
			}
		}
		if err != nil {
			return
		}
	}
}

func (a *OpenCodeAdapter) readStderr(r io.Reader) {
	br := bufio.NewReaderSize(r, 16*1024)
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimSpace(string(lineBytes))
			if line != "" {
				a.emitEvent(aprotocol.EventLog, map[string]any{
					"stream": "stderr",
					"text":   SanitizeString(line),
				})
			}
		}
		if err != nil {
			return
		}
	}
}

func (a *OpenCodeAdapter) handleStdoutLine(line string, sawTerminal *atomic.Bool) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		a.emitEvent(aprotocol.EventLog, map[string]any{
			"stream": "stdout",
			"text":   SanitizeString(line),
		})
		return
	}

	part, _ := raw["part"].(map[string]any)
	if m := strings.TrimSpace(stringField(raw, "model")); m != "" {
		a.setModel(m)
	} else if m := strings.TrimSpace(stringField(raw, "modelID")); m != "" {
		a.setModel(m)
	} else if part != nil {
		if m := strings.TrimSpace(stringField(part, "model")); m != "" {
			a.setModel(m)
		} else if m := strings.TrimSpace(stringField(part, "modelID")); m != "" {
			a.setModel(m)
		}
	}

	if sid := stringField(raw, "sessionID"); sid != "" {
		a.setSessionID(sid)
	} else if sid := stringField(raw, "session_id"); sid != "" {
		a.setSessionID(sid)
	}

	if part != nil {
		if sid := stringField(part, "sessionID"); sid != "" {
			a.setSessionID(sid)
		}
	}

	typ := stringField(raw, "type")
	switch typ {
	case "text", "assistant":
		text := stringField(raw, "text")
		if text == "" && part != nil {
			text = stringField(part, "text")
		}
		if strings.TrimSpace(text) != "" {
			a.emitAssistantMessage(text)
		}

	case "reasoning":
		text := stringField(raw, "text")
		if text == "" && part != nil {
			text = stringField(part, "text")
		}
		if strings.TrimSpace(text) != "" {
			a.emitEvent(aprotocol.EventPlan, map[string]any{
				"text": SanitizeString(text),
			})
		}

	case "tool_use", "tool_call":
		if part != nil {
			callID := stringField(part, "callID")
			if callID == "" {
				callID = stringField(part, "id")
			}
			toolName := stringField(part, "tool")
			if toolName == "" {
				toolName = stringField(part, "name")
			}
			stateMap, _ := part["state"].(map[string]any)
			var input any
			if stateMap != nil {
				input = stateMap["input"]
			}
			a.emitEvent(aprotocol.EventToolCall, map[string]any{
				"id":    callID,
				"name":  toolName,
				"input": SanitizeValue(input),
			})
			if stateMap != nil {
				status := stringField(stateMap, "status")
				if status == "completed" || status == "error" || stateMap["output"] != nil || stateMap["error"] != nil {
					content := stateMap["output"]
					if content == nil {
						content = stateMap["error"]
					}
					a.emitEvent(aprotocol.EventToolResult, map[string]any{
						"tool_use_id": callID,
						"content":     SanitizeValue(content),
						"is_error":    status == "error" || stateMap["error"] != nil,
					})
				}
			}
			return
		}
		a.emitEvent(aprotocol.EventToolCall, map[string]any{
			"id":    stringField(raw, "id"),
			"name":  stringField(raw, "name"),
			"input": SanitizeValue(raw["input"]),
		})

	case "tool_result":
		a.emitEvent(aprotocol.EventToolResult, map[string]any{
			"tool_use_id": stringField(raw, "tool_use_id"),
			"content":     SanitizeValue(raw["content"]),
			"is_error":    boolField(raw, "is_error"),
		})

	case "step_finish":
		meta := map[string]any{
			"subtype":     "step_finish",
			"cli_adapter": "opencode",
		}
		if sid := a.getSessionID(); sid != "" {
			meta["sessionID"] = sid
		}
		if part != nil {
			if reason := stringField(part, "reason"); reason != "" {
				meta["reason"] = reason
			}
			if cost, ok := part["cost"]; ok {
				meta["cost"] = cost
			}
			if tokens, ok := part["tokens"]; ok {
				meta["tokens"] = tokens
			}
		}
		a.emitEvent(aprotocol.EventLog, SanitizeValue(meta))

	case "error":
		msg := extractErrorMessage(raw)
		a.emitEvent(aprotocol.EventError, map[string]any{
			"message": SanitizeString(msg),
		})
		sawTerminal.Store(true)
		a.emitState(aprotocol.RunStateFailed, SanitizeString(msg))

	case "result":
		if boolField(raw, "is_error") {
			msg := extractErrorMessage(raw)
			a.emitEvent(aprotocol.EventError, map[string]any{"message": SanitizeString(msg)})
			sawTerminal.Store(true)
			a.emitState(aprotocol.RunStateFailed, SanitizeString(msg))
			return
		}
		sawTerminal.Store(true)
		a.emitState(aprotocol.RunStateReadyForReview, "opencode turn completed")

	default:
		a.emitEvent(aprotocol.EventLog, SanitizeValue(raw))
	}
}

func (a *OpenCodeAdapter) setSessionID(id string) {
	a.mu.Lock()
	changed := a.sessionID != id
	a.sessionID = id
	shouldEmitInit := id != "" && (!a.emittedInit || changed)
	if shouldEmitInit {
		a.emittedInit = true
	}
	model := a.model
	a.mu.Unlock()

	if shouldEmitInit {
		meta := map[string]any{
			"subtype":     "init",
			"cli_adapter": "opencode",
			"sessionID":   SanitizeString(id),
		}
		if model != "" {
			meta["model"] = SanitizeString(model)
		}
		a.emitEvent(aprotocol.EventLog, meta)
	}
}

func (a *OpenCodeAdapter) getSessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionID
}

func (a *OpenCodeAdapter) setModel(model string) {
	a.mu.Lock()
	a.model = model
	a.mu.Unlock()
}

func (a *OpenCodeAdapter) getModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

func (a *OpenCodeAdapter) emitAssistantMessage(text string) {
	payload := map[string]any{
		"text":        SanitizeString(text),
		"cli_adapter": "opencode",
	}
	if model := a.getModel(); model != "" {
		payload["model"] = SanitizeString(model)
	}
	a.emitEvent(aprotocol.EventAssistantMessage, payload)
}

func writeOpenCodeConfig(cfg StartConfig) (string, string, error) {
	dir := cfg.DataDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}

	sysPrompt := buildSystemPrompt(cfg)

	instrFile, err := os.CreateTemp(dir, "litchi-opencode-instr-*.md")
	if err != nil {
		return "", "", err
	}
	instrPath := instrFile.Name()
	_ = instrFile.Chmod(0o600)
	if _, err := instrFile.WriteString(sysPrompt + "\n"); err != nil {
		_ = instrFile.Close()
		_ = os.Remove(instrPath)
		return "", "", err
	}
	_ = instrFile.Close()

	mcpServers := map[string]any{}
	if strings.TrimSpace(cfg.MCPPath) != "" {
		display := resolveMCPDisplay(cfg)
		mcpEnv := map[string]string{
			"LITCHI_INTERNAL_URL":   cfg.InternalURL,
			"LITCHI_INTERNAL_TOKEN": cfg.InternalToken,
			"DISPLAY":               display,
		}
		if cdpURL := resolveBrowserCDPURL(cfg, display); cdpURL != "" {
			mcpEnv["LITCHI_BROWSER_CDP_URL"] = cdpURL
		}
		mcpServers["litchi"] = map[string]any{
			"type":        "local",
			"command":     []string{"node", cfg.MCPPath},
			"environment": mcpEnv,
			"enabled":     true,
		}
	}

	doc := map[string]any{
		"$schema":      "https://opencode.ai/config.json",
		"instructions": []string{instrPath},
		"mcp":          mcpServers,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		_ = os.Remove(instrPath)
		return "", "", err
	}

	cfgFile, err := os.CreateTemp(dir, "litchi-opencode-*.json")
	if err != nil {
		_ = os.Remove(instrPath)
		return "", "", err
	}
	cfgPath := cfgFile.Name()
	_ = cfgFile.Chmod(0o600)
	if _, err := cfgFile.Write(b); err != nil {
		_ = cfgFile.Close()
		_ = os.Remove(cfgPath)
		_ = os.Remove(instrPath)
		return "", "", err
	}
	if err := cfgFile.Close(); err != nil {
		_ = os.Remove(cfgPath)
		_ = os.Remove(instrPath)
		return "", "", err
	}

	// Ensure canonical path resolution so OPENCODE_CONFIG works across symlinks.
	if absCfg, err := filepath.Abs(cfgPath); err == nil {
		cfgPath = absCfg
	}
	return cfgPath, instrPath, nil
}

func buildOpenCodeEnv(cfg StartConfig, configPath string) []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range cfg.Env {
		envMap[k] = v
	}
	if configPath != "" {
		envMap["OPENCODE_CONFIG"] = configPath
	}
	if cfg.InternalURL != "" {
		envMap["LITCHI_INTERNAL_URL"] = cfg.InternalURL
	}
	if cfg.InternalToken != "" {
		envMap["LITCHI_INTERNAL_TOKEN"] = cfg.InternalToken
	}
	if runID := cfg.effectiveRunID(); runID != "" {
		envMap["LITCHI_RUN_ID"] = runID
		envMap["LITCHI_SESSION_ID"] = runID
	}
	if cfg.EnvID != "" {
		envMap["LITCHI_ENV_ID"] = cfg.EnvID
	}
	if cfg.Auth != nil && cfg.Auth.Mode == "api_key" && cfg.Auth.APIKey != "" {
		envMap["ANTHROPIC_API_KEY"] = cfg.Auth.APIKey
	}

	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	return env
}

func (a *OpenCodeAdapter) emitEvent(eventType aprotocol.EventType, payload any) {
	if a.cb.OnEvent != nil {
		a.cb.OnEvent(eventType, payload)
	}
}

func (a *OpenCodeAdapter) emitState(state aprotocol.RunState, reason string) {
	if a.cb.OnState != nil {
		a.cb.OnState(state, reason)
	}
}
