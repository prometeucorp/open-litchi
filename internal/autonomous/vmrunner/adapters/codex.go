package adapters

import (
	"bufio"
	"bytes"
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

var _ Adapter = (*CodexAdapter)(nil)

// CodexAdapter runs OpenAI Codex CLI (`codex exec --json`) in multi-turn mode,
// configuring `litchi-mcp` in `$HOME/.codex/config.toml` and resuming via thread ID.
type CodexAdapter struct {
	mu          sync.Mutex
	cfg         StartConfig
	cb          Callbacks
	bin         string
	started     bool
	threadID    string
	model       string
	activeCmd   *exec.Cmd
	turnCh      chan string
	cancel      context.CancelFunc
	stopping    atomic.Bool
	done        chan struct{}
	configOwned bool
	configPath  string
}

// NewCodexAdapter constructs a new Codex CLI adapter instance.
func NewCodexAdapter() *CodexAdapter {
	return &CodexAdapter{
		done: make(chan struct{}),
	}
}

func (a *CodexAdapter) Name() string {
	return "codex"
}

func (a *CodexAdapter) Done() <-chan struct{} {
	return a.done
}

func (a *CodexAdapter) Start(ctx context.Context, cfg StartConfig, cb Callbacks) error {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return errors.New("codex adapter already started")
	}

	bin := strings.TrimSpace(cfg.CodexBin)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("LITCHI_CODEX_BIN"))
	}
	if bin == "" {
		bin = "codex"
	}

	if err := a.configureCodexMCP(cfg); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("configure codex mcp: %w", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	a.cfg = cfg
	a.cb = cb
	a.bin = bin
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

func (a *CodexAdapter) SendMessage(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	started := a.started
	ch := a.turnCh
	a.mu.Unlock()
	if !started || ch == nil {
		return errors.New("codex adapter is not running")
	}

	select {
	case <-a.done:
		return errors.New("codex adapter has stopped")
	case ch <- message:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *CodexAdapter) Stop(ctx context.Context) error {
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

func (a *CodexAdapter) turnWorker(ctx context.Context) {
	defer close(a.done)

	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-a.turnCh:
			a.runTurn(ctx, msg)
		}
	}
}

func (a *CodexAdapter) runTurn(ctx context.Context, message string) {
	a.mu.Lock()
	bin := a.bin
	cfg := a.cfg
	threadID := a.threadID
	a.mu.Unlock()

	var args []string
	if threadID != "" {
		args = []string{
			"exec", "resume",
			"--json",
			"--skip-git-repo-check",
			"--dangerously-bypass-approvals-and-sandbox",
			threadID,
			message,
		}
	} else {
		prompt := message
		sysPrompt := buildSystemPrompt(cfg)
		args = []string{
			"exec",
			"--json",
			"--skip-git-repo-check",
			"--dangerously-bypass-approvals-and-sandbox",
			"-c", fmt.Sprintf("developer_instructions=%s", tomlQuote(sysPrompt)),
			prompt,
		}
	}

	cmd := exec.Command(bin, args...)
	if cfg.Workspace != "" {
		cmd.Dir = cfg.Workspace
	}
	cmd.Env = buildCodexEnv(cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		a.emitEvent(aprotocol.EventError, map[string]any{"message": fmt.Sprintf("codex stdout pipe: %v", err)})
		a.emitState(aprotocol.RunStateFailed, err.Error())
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		a.emitEvent(aprotocol.EventError, map[string]any{"message": fmt.Sprintf("codex stderr pipe: %v", err)})
		a.emitState(aprotocol.RunStateFailed, err.Error())
		return
	}

	if err := cmd.Start(); err != nil {
		a.emitEvent(aprotocol.EventError, map[string]any{"message": fmt.Sprintf("start codex (%s): %v", bin, err)})
		a.emitState(aprotocol.RunStateFailed, err.Error())
		return
	}

	a.mu.Lock()
	a.activeCmd = cmd
	a.mu.Unlock()

	var sawTerminalState atomic.Bool
	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		a.readStdout(stdout, &sawTerminalState)
	}()
	go func() {
		defer readersWG.Done()
		a.readStderr(stderr)
	}()

	// Terminate process group if ctx is canceled mid-turn.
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
		if !sawTerminalState.Load() {
			a.emitEvent(aprotocol.EventError, map[string]any{
				"message": fmt.Sprintf("codex exited: %v", waitErr),
			})
			a.emitState(aprotocol.RunStateFailed, fmt.Sprintf("codex exited: %v", waitErr))
		}
		return
	}
	if !sawTerminalState.Load() {
		a.emitState(aprotocol.RunStateReadyForReview, "codex turn completed")
	}
}

func (a *CodexAdapter) readStdout(r io.Reader, sawTerminal *atomic.Bool) {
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

func (a *CodexAdapter) readStderr(r io.Reader) {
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

func (a *CodexAdapter) handleStdoutLine(line string, sawTerminal *atomic.Bool) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		a.emitEvent(aprotocol.EventLog, map[string]any{
			"stream": "stdout",
			"text":   SanitizeString(line),
		})
		return
	}

	if tid := stringField(raw, "thread_id"); tid != "" {
		a.setThreadID(tid)
	}
	if m := strings.TrimSpace(stringField(raw, "model")); m != "" {
		a.setModel(m)
	}

	typ := stringField(raw, "type")
	switch typ {
	case "thread.started":
		meta := map[string]any{
			"subtype":     "thread.started",
			"cli_adapter": "codex",
			"thread_id":   stringField(raw, "thread_id"),
		}
		if model := a.getModel(); model != "" {
			meta["model"] = SanitizeString(model)
		}
		a.emitEvent(aprotocol.EventLog, meta)

	case "turn.started":
		a.emitEvent(aprotocol.EventLog, map[string]any{"subtype": "turn.started"})

	case "item.started", "item.updated", "item.completed":
		item, ok := raw["item"].(map[string]any)
		if !ok {
			return
		}
		a.handleCodexItem(typ, item)

	case "turn.completed":
		if usage, ok := raw["usage"]; ok {
			a.emitEvent(aprotocol.EventLog, map[string]any{
				"subtype": "turn.completed",
				"usage":   SanitizeValue(usage),
			})
		}
		sawTerminal.Store(true)
		a.emitState(aprotocol.RunStateReadyForReview, "codex turn completed")

	case "turn.failed", "error":
		msg := extractErrorMessage(raw)
		a.emitEvent(aprotocol.EventError, map[string]any{
			"message": SanitizeString(msg),
		})
		sawTerminal.Store(true)
		a.emitState(aprotocol.RunStateFailed, SanitizeString(msg))

	case "assistant":
		if text := stringField(raw, "text"); text != "" {
			a.emitAssistantMessage(text)
		}

	case "tool_call", "tool_use":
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

	case "result":
		if boolField(raw, "is_error") {
			msg := extractErrorMessage(raw)
			a.emitEvent(aprotocol.EventError, map[string]any{"message": SanitizeString(msg)})
			sawTerminal.Store(true)
			a.emitState(aprotocol.RunStateFailed, SanitizeString(msg))
			return
		}
		sawTerminal.Store(true)
		a.emitState(aprotocol.RunStateReadyForReview, "codex turn completed")

	default:
		a.emitEvent(aprotocol.EventLog, SanitizeValue(raw))
	}
}

func (a *CodexAdapter) handleCodexItem(eventType string, item map[string]any) {
	itemType := stringField(item, "type")
	itemID := stringField(item, "id")

	switch itemType {
	case "agent_message", "message":
		if eventType == "item.started" {
			return
		}
		text := stringField(item, "text")
		if text == "" {
			text = stringField(item, "content")
		}
		if strings.TrimSpace(text) != "" {
			a.emitAssistantMessage(text)
		}

	case "reasoning":
		if eventType == "item.started" {
			return
		}
		if text := stringField(item, "text"); strings.TrimSpace(text) != "" {
			a.emitEvent(aprotocol.EventPlan, map[string]any{
				"text": SanitizeString(text),
			})
		}

	case "command_execution":
		if eventType == "item.started" {
			a.emitEvent(aprotocol.EventToolCall, map[string]any{
				"id":   itemID,
				"name": "bash",
				"input": map[string]any{
					"command": SanitizeString(stringField(item, "command")),
				},
			})
		} else if eventType == "item.completed" {
			isErr := false
			if code, ok := item["exit_code"].(float64); ok && int(code) != 0 {
				isErr = true
			}
			a.emitEvent(aprotocol.EventToolResult, map[string]any{
				"tool_use_id": itemID,
				"content":     SanitizeString(stringField(item, "aggregated_output")),
				"is_error":    isErr,
			})
		}

	case "mcp_tool_call":
		toolName := stringField(item, "tool")
		if srv := stringField(item, "server"); srv != "" && toolName != "" {
			toolName = srv + "." + toolName
		}
		if eventType == "item.started" {
			a.emitEvent(aprotocol.EventToolCall, map[string]any{
				"id":    itemID,
				"name":  toolName,
				"input": SanitizeValue(item["arguments"]),
			})
		} else if eventType == "item.completed" {
			isErr := stringField(item, "status") == "failed" || item["error"] != nil
			content := item["result"]
			if content == nil {
				content = item["error"]
			}
			a.emitEvent(aprotocol.EventToolResult, map[string]any{
				"tool_use_id": itemID,
				"content":     SanitizeValue(content),
				"is_error":    isErr,
			})
		}

	case "file_change":
		if eventType == "item.completed" {
			a.emitEvent(aprotocol.EventToolResult, map[string]any{
				"tool_use_id": itemID,
				"content":     SanitizeValue(item["changes"]),
				"is_error":    stringField(item, "status") == "failed",
			})
		}

	case "error":
		a.emitEvent(aprotocol.EventError, map[string]any{
			"message": SanitizeString(extractErrorMessage(item)),
		})
	}
}

func (a *CodexAdapter) setThreadID(id string) {
	a.mu.Lock()
	a.threadID = id
	a.mu.Unlock()
}

func (a *CodexAdapter) setModel(model string) {
	a.mu.Lock()
	a.model = model
	a.mu.Unlock()
}

func (a *CodexAdapter) getModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

func (a *CodexAdapter) emitAssistantMessage(text string) {
	payload := map[string]any{
		"text":        SanitizeString(text),
		"cli_adapter": "codex",
	}
	if model := a.getModel(); model != "" {
		payload["model"] = SanitizeString(model)
	}
	a.emitEvent(aprotocol.EventAssistantMessage, payload)
}

func (a *CodexAdapter) configureCodexMCP(cfg StartConfig) error {
	if strings.TrimSpace(cfg.MCPPath) == "" {
		return nil
	}
	home := os.Getenv("HOME")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		return err
	}
	configPath := filepath.Join(codexDir, "config.toml")

	display := resolveMCPDisplay(cfg)
	cdpLine := ""
	if cdpURL := resolveBrowserCDPURL(cfg, display); cdpURL != "" {
		cdpLine = fmt.Sprintf("LITCHI_BROWSER_CDP_URL = %s\n", tomlQuote(cdpURL))
	}

	section := fmt.Sprintf(`
# BEGIN OPEN-LITCHI MCP
[mcp_servers.litchi]
command = "node"
args = [%s]

[mcp_servers.litchi.env]
LITCHI_INTERNAL_URL = %s
LITCHI_INTERNAL_TOKEN = %s
DISPLAY = %s
%s# END OPEN-LITCHI MCP
`, tomlQuote(cfg.MCPPath), tomlQuote(cfg.InternalURL), tomlQuote(cfg.InternalToken), tomlQuote(display), cdpLine)

	existingBytes, _ := os.ReadFile(configPath)
	existing := stripMarkedBlock(string(existingBytes), "# BEGIN OPEN-LITCHI MCP", "# END OPEN-LITCHI MCP")
	content := strings.TrimSpace(existing)
	if content != "" {
		content += "\n"
	}
	content += strings.TrimLeft(section, "\n")

	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		return err
	}
	a.configPath = configPath
	a.configOwned = true
	return nil
}

func buildCodexEnv(cfg StartConfig) []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range cfg.Env {
		envMap[k] = v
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

	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	return env
}

func tomlQuote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func stripMarkedBlock(text, startMarker, endMarker string) string {
	start := strings.Index(text, startMarker)
	if start < 0 {
		return text
	}
	end := strings.Index(text[start:], endMarker)
	if end < 0 {
		return text[:start]
	}
	endPos := start + end + len(endMarker)
	if endPos < len(text) && text[endPos] == '\n' {
		endPos++
	}
	return text[:start] + text[endPos:]
}

func (a *CodexAdapter) emitEvent(eventType aprotocol.EventType, payload any) {
	if a.cb.OnEvent != nil {
		a.cb.OnEvent(eventType, payload)
	}
}

func (a *CodexAdapter) emitState(state aprotocol.RunState, reason string) {
	if a.cb.OnState != nil {
		a.cb.OnState(state, reason)
	}
}
