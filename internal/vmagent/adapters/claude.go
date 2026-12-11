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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

const (
	// MaxBase64Bytes is the maximum length allowed for inline base64 strings
	// before they are truncated/filtered out of timeline events.
	MaxBase64Bytes = 256 * 1024

	// MaxTextEventBytes caps non-base64 oversized payloads so timeline storage stays bounded.
	MaxTextEventBytes = 512 * 1024

	// DefaultLitchiSystemPrompt instructs Claude Code how to interact with Open Litchi MCP tools.
	DefaultLitchiSystemPrompt = `You are running autonomously inside an isolated Open Litchi sandbox VM.
Use the litchi MCP tools to coordinate with the human operator in the Control Tower:
- Call litchi_report_progress(phase, summary) at major milestones so the operator can track your work.
- Call litchi_register_preview(name, port) whenever you start a local HTTP server so the operator can open it live.
- Use browser_* tools (browser_navigate, browser_snapshot, browser_click, browser_type, browser_press, browser_screenshot, browser_console_logs, browser_network_logs) to visually verify web changes and attach screenshots as evidence.
- Call litchi_request_human_input(question, reason, needs_browser_takeover) whenever you need a decision, credentials, 2FA/login, or browser takeover from the operator; this pauses your turn until the operator responds.
- Never push directly or force-push to main/master; work only on the assigned task branch.`
)

var _ Adapter = (*ClaudeAdapter)(nil)

// ClaudeAdapter runs the Claude Code CLI in stream-json bidirectional NDJSON mode.
type ClaudeAdapter struct {
	mu            sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	stdinMu       sync.Mutex
	mcpConfigPath string
	started       bool
	cb            Callbacks

	stopping         atomic.Bool
	turnHasAssistant atomic.Bool
	sawResult        atomic.Bool
	done             chan struct{}
}

// NewClaudeAdapter constructs a new Claude Code CLI adapter instance.
func NewClaudeAdapter() *ClaudeAdapter {
	return &ClaudeAdapter{
		done: make(chan struct{}),
	}
}

func (a *ClaudeAdapter) Name() string {
	return "claude-code"
}

func (a *ClaudeAdapter) Done() <-chan struct{} {
	return a.done
}

func (a *ClaudeAdapter) Start(ctx context.Context, cfg StartConfig, cb Callbacks) error {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return errors.New("claude adapter already started")
	}
	a.cb = cb

	bin := strings.TrimSpace(cfg.ClaudeBin)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("LITCHI_CLAUDE_BIN"))
	}
	if bin == "" {
		bin = "claude"
	}

	mcpConfigPath, err := writeMCPConfig(cfg)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("write claude mcp config: %w", err)
	}

	sysPrompt := buildSystemPrompt(cfg)

	args := []string{
		"-p",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--mcp-config", mcpConfigPath,
		"--dangerously-skip-permissions",
		"--append-system-prompt", sysPrompt,
	}

	cmd := exec.Command(bin, args...)
	if cfg.Workspace != "" {
		cmd.Dir = cfg.Workspace
	}
	cmd.Env = buildClaudeEnv(cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = os.Remove(mcpConfigPath)
		a.mu.Unlock()
		return fmt.Errorf("claude stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = os.Remove(mcpConfigPath)
		a.mu.Unlock()
		return fmt.Errorf("claude stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = os.Remove(mcpConfigPath)
		a.mu.Unlock()
		return fmt.Errorf("claude stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = os.Remove(mcpConfigPath)
		a.mu.Unlock()
		return fmt.Errorf("start claude (%s): %w", bin, err)
	}

	a.cmd = cmd
	a.stdin = stdin
	a.mcpConfigPath = mcpConfigPath
	a.started = true
	a.mu.Unlock()

	var readersWG sync.WaitGroup
	readersWG.Add(2)
	go func() {
		defer readersWG.Done()
		a.readStdout(stdout)
	}()
	go func() {
		defer readersWG.Done()
		a.readStderr(stderr)
	}()

	go func() {
		defer close(a.done)
		defer func() {
			if mcpConfigPath != "" {
				_ = os.Remove(mcpConfigPath)
			}
		}()

		readersWG.Wait()
		waitErr := cmd.Wait()

		if a.stopping.Load() {
			return
		}
		if waitErr != nil {
			a.emitEvent(protocol.EventError, map[string]any{
				"message": fmt.Sprintf("claude process exited: %v", waitErr),
			})
			a.emitState(protocol.StateFailed, fmt.Sprintf("agent exited: %v", waitErr))
			return
		}
		if !a.sawResult.Load() {
			a.emitState(protocol.StateReadyForReview, "agent process exited cleanly")
		}
	}()

	if strings.TrimSpace(cfg.Prompt) != "" {
		if err := a.SendMessage(ctx, cfg.Prompt); err != nil {
			_ = a.Stop(context.Background())
			return fmt.Errorf("send initial prompt to claude: %w", err)
		}
	}

	return nil
}

type claudeUserTurn struct {
	Type    string            `json:"type"`
	Message claudeUserMessage `json:"message"`
}

type claudeUserMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// SendMessage writes a user turn as a single NDJSON line to the Claude subprocess stdin.
func (a *ClaudeAdapter) SendMessage(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.Lock()
	started := a.started
	stdin := a.stdin
	a.mu.Unlock()
	if !started || stdin == nil {
		return errors.New("claude adapter is not running")
	}

	select {
	case <-a.done:
		return errors.New("claude process has already exited")
	default:
	}

	a.turnHasAssistant.Store(false)
	a.sawResult.Store(false)

	payload := claudeUserTurn{
		Type: "user",
		Message: claudeUserMessage{
			Role:    "user",
			Content: message,
		},
	}
	line, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal claude user turn: %w", err)
	}
	line = append(line, '\n')

	a.stdinMu.Lock()
	defer a.stdinMu.Unlock()
	if _, err := stdin.Write(line); err != nil {
		return fmt.Errorf("write claude stdin: %w", err)
	}
	return nil
}

// Stop terminates the Claude CLI subprocess and its process group cleanly.
func (a *ClaudeAdapter) Stop(ctx context.Context) error {
	a.stopping.Store(true)

	a.mu.Lock()
	cmd := a.cmd
	stdin := a.stdin
	started := a.started
	a.mu.Unlock()

	if !started {
		return nil
	}

	if stdin != nil {
		a.stdinMu.Lock()
		_ = stdin.Close()
		a.stdinMu.Unlock()
	}

	if cmd != nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		_ = cmd.Process.Signal(syscall.SIGTERM)

		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-a.done:
			return nil
		case <-timer.C:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
			<-a.done
		case <-ctx.Done():
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
			<-a.done
			return ctx.Err()
		}
	}
	return nil
}

func (a *ClaudeAdapter) readStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimSpace(string(lineBytes))
			if line != "" {
				a.handleStdoutLine(line)
			}
		}
		if err != nil {
			return
		}
	}
}

func (a *ClaudeAdapter) readStderr(r io.Reader) {
	br := bufio.NewReaderSize(r, 16*1024)
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimSpace(string(lineBytes))
			if line != "" {
				a.emitEvent(protocol.EventLog, map[string]any{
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

func (a *ClaudeAdapter) handleStdoutLine(line string) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		a.emitEvent(protocol.EventLog, map[string]any{
			"stream": "stdout",
			"text":   SanitizeString(line),
		})
		return
	}

	typ, _ := raw["type"].(string)
	switch typ {
	case "system":
		meta := map[string]any{"subtype": raw["subtype"]}
		if model, ok := raw["model"]; ok {
			meta["model"] = model
		}
		if sid, ok := raw["session_id"]; ok {
			meta["session_id"] = sid
		}
		a.emitEvent(protocol.EventLog, SanitizeValue(meta))

	case "assistant":
		a.handleAssistantEnvelope(raw)

	case "user":
		a.handleUserEnvelope(raw)

	case "tool_use", "tool_call":
		a.emitEvent(protocol.EventToolCall, map[string]any{
			"id":    stringField(raw, "id"),
			"name":  stringField(raw, "name"),
			"input": SanitizeValue(raw["input"]),
		})

	case "tool_result":
		a.emitEvent(protocol.EventToolResult, map[string]any{
			"tool_use_id": stringField(raw, "tool_use_id"),
			"content":     SanitizeValue(raw["content"]),
			"is_error":    boolField(raw, "is_error"),
		})

	case "error":
		msg := extractErrorMessage(raw)
		a.emitEvent(protocol.EventError, map[string]any{
			"message": SanitizeString(msg),
		})

	case "result":
		a.handleResultEnvelope(raw)

	default:
		a.emitEvent(protocol.EventLog, SanitizeValue(raw))
	}
}

func (a *ClaudeAdapter) handleAssistantEnvelope(raw map[string]any) {
	if msgMap, ok := raw["message"].(map[string]any); ok {
		if content, ok := msgMap["content"]; ok {
			switch c := content.(type) {
			case string:
				if strings.TrimSpace(c) != "" {
					a.turnHasAssistant.Store(true)
					a.emitEvent(protocol.EventAssistantMessage, map[string]any{
						"text": SanitizeString(c),
					})
				}
			case []any:
				for _, item := range c {
					block, ok := item.(map[string]any)
					if !ok {
						continue
					}
					a.handleContentBlock(block)
				}
			}
			return
		}
	}

	// Fallback for simplified synthetic assistant messages.
	if text := stringField(raw, "text"); strings.TrimSpace(text) != "" {
		a.turnHasAssistant.Store(true)
		a.emitEvent(protocol.EventAssistantMessage, map[string]any{
			"text": SanitizeString(text),
		})
	} else if content := stringField(raw, "content"); strings.TrimSpace(content) != "" {
		a.turnHasAssistant.Store(true)
		a.emitEvent(protocol.EventAssistantMessage, map[string]any{
			"text": SanitizeString(content),
		})
	}
}

func (a *ClaudeAdapter) handleUserEnvelope(raw map[string]any) {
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
			a.emitEvent(protocol.EventToolResult, map[string]any{
				"tool_use_id": stringField(block, "tool_use_id"),
				"content":     SanitizeValue(block["content"]),
				"is_error":    boolField(block, "is_error"),
			})
		}
	}
}

func (a *ClaudeAdapter) handleContentBlock(block map[string]any) {
	switch stringField(block, "type") {
	case "text":
		text := stringField(block, "text")
		if strings.TrimSpace(text) != "" {
			a.turnHasAssistant.Store(true)
			a.emitEvent(protocol.EventAssistantMessage, map[string]any{
				"text": SanitizeString(text),
			})
		}
	case "thinking":
		thinking := stringField(block, "thinking")
		if strings.TrimSpace(thinking) != "" {
			a.emitEvent(protocol.EventPlan, map[string]any{
				"text": SanitizeString(thinking),
			})
		}
	case "tool_use":
		a.emitEvent(protocol.EventToolCall, map[string]any{
			"id":    stringField(block, "id"),
			"name":  stringField(block, "name"),
			"input": SanitizeValue(block["input"]),
		})
	case "tool_result":
		a.emitEvent(protocol.EventToolResult, map[string]any{
			"tool_use_id": stringField(block, "tool_use_id"),
			"content":     SanitizeValue(block["content"]),
			"is_error":    boolField(block, "is_error"),
		})
	}
}

func (a *ClaudeAdapter) handleResultEnvelope(raw map[string]any) {
	a.sawResult.Store(true)
	subtype := stringField(raw, "subtype")
	isErr := boolField(raw, "is_error") || strings.HasPrefix(subtype, "error")
	resultText := stringField(raw, "result")

	if isErr {
		msg := resultText
		if msg == "" {
			msg = extractErrorMessage(raw)
		}
		if msg == "" {
			msg = "claude execution failed"
		}
		payload := map[string]any{
			"message": SanitizeString(msg),
			"subtype": subtype,
		}
		if cost, ok := raw["total_cost_usd"]; ok {
			payload["cost_usd"] = cost
		}
		a.emitEvent(protocol.EventError, payload)
		a.emitState(protocol.StateFailed, SanitizeString(msg))
		return
	}

	if strings.TrimSpace(resultText) != "" && !a.turnHasAssistant.Load() {
		a.turnHasAssistant.Store(true)
		a.emitEvent(protocol.EventAssistantMessage, map[string]any{
			"text": SanitizeString(resultText),
		})
	}
	a.emitState(protocol.StateReadyForReview, "agent turn completed")
}

func (a *ClaudeAdapter) emitEvent(eventType protocol.EventType, payload any) {
	if a.cb.OnEvent != nil {
		a.cb.OnEvent(eventType, payload)
	}
}

func (a *ClaudeAdapter) emitState(state protocol.SessionState, reason string) {
	if a.cb.OnState != nil {
		a.cb.OnState(state, reason)
	}
}

func writeMCPConfig(cfg StartConfig) (string, error) {
	servers := map[string]any{}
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
		servers["litchi"] = map[string]any{
			"command": "node",
			"args":    []string{cfg.MCPPath},
			"env":     mcpEnv,
		}
	}

	doc := map[string]any{
		"mcpServers": servers,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}

	dir := cfg.DataDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "litchi-mcp-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func buildClaudeEnv(cfg StartConfig) []string {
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
	if cfg.SessionID != "" {
		envMap["LITCHI_SESSION_ID"] = cfg.SessionID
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

// SanitizeValue recursively walks parsed JSON values and truncates/filters
// oversized base64 image payloads (>256 KiB) and excessively large text blobs.
func SanitizeValue(v any) any {
	switch val := v.(type) {
	case string:
		return SanitizeString(val)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = SanitizeValue(elem)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		isBase64Source := stringField(val, "type") == "base64"
		for k, elem := range val {
			if isBase64Source && k == "data" {
				if s, ok := elem.(string); ok && len(s) > MaxBase64Bytes {
					out[k] = fmt.Sprintf("[truncated base64 image: %d bytes]", len(s))
					continue
				}
			}
			out[k] = SanitizeValue(elem)
		}
		return out
	default:
		return v
	}
}

// SanitizeString truncates inline base64 images (>256 KiB), raw base64 blobs (>256 KiB),
// and overly large strings so timeline events remain fast and bounded.
func SanitizeString(s string) string {
	if len(s) <= MaxBase64Bytes {
		return s
	}

	// Detect inline data:image/...;base64,... payloads (either full string or embedded).
	if idx := strings.Index(s, "data:image/"); idx >= 0 {
		if b64Idx := strings.Index(s[idx:], ";base64,"); b64Idx >= 0 {
			prefixEnd := idx + b64Idx + len(";base64,")
			rem := len(s) - prefixEnd
			if rem > MaxBase64Bytes {
				return s[:prefixEnd] + fmt.Sprintf("[truncated base64 image: %d bytes]", rem)
			}
		}
	}

	if looksLikeBase64(s) {
		return fmt.Sprintf("[truncated base64 data: %d bytes]", len(s))
	}

	if len(s) > MaxTextEventBytes {
		return s[:MaxBase64Bytes] + fmt.Sprintf("... [truncated: %d bytes total]", len(s))
	}
	return s
}

func looksLikeBase64(s string) bool {
	if len(s) <= MaxBase64Bytes {
		return false
	}
	// Sample prefix and middle slices to classify large blobs in O(1) time.
	sample := func(chunk string) bool {
		if len(chunk) == 0 {
			return false
		}
		valid := 0
		for i := 0; i < len(chunk); i++ {
			c := chunk[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
				c == '+' || c == '/' || c == '=' || c == '-' || c == '_' || c == '\n' || c == '\r' {
				valid++
			}
		}
		return valid*100 >= len(chunk)*98
	}
	n := len(s)
	head := s[:min(4096, n)]
	midStart := n / 2
	mid := s[midStart:min(midStart+4096, n)]
	return sample(head) && sample(mid)
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if b, ok := m[key].(bool); ok {
		return b
	}
	return false
}

func extractErrorMessage(raw map[string]any) string {
	if s := stringField(raw, "message"); s != "" {
		return s
	}
	switch errVal := raw["error"].(type) {
	case string:
		return errVal
	case map[string]any:
		if s := stringField(errVal, "message"); s != "" {
			return s
		}
	}
	if errs, ok := raw["errors"].([]any); ok && len(errs) > 0 {
		if s, ok := errs[0].(string); ok {
			return s
		}
	}
	return "unknown error"
}
