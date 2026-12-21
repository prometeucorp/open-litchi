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
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

const (
	agyAgentsStartMarker = "<!-- BEGIN OPEN-LITCHI -->"
	agyAgentsEndMarker   = "<!-- END OPEN-LITCHI -->"
)

var agyLitchiMCPTools = []string{
	"browser_navigate",
	"browser_snapshot",
	"browser_click",
	"browser_type",
	"browser_press",
	"browser_screenshot",
	"browser_console_logs",
	"browser_network_logs",
	"litchi_report_progress",
	"litchi_request_human_input",
	"litchi_register_preview",
	"litchi_save_artifact",
}

var _ Adapter = (*AgyAdapter)(nil)

// AgyAdapter runs Google Antigravity CLI (`agy`) in persistent bidirectional
// stream-json NDJSON mode, writing MCP config to `$HOME/.gemini/config/mcp_config.json`,
// injecting system/environment instructions into `$HOME/.gemini/AGENTS.md`, and
// managing ephemeral ADC credential files cleanly.
type AgyAdapter struct {
	mu           sync.Mutex
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdinMu      sync.Mutex
	adcCredsPath string
	directAuth   bool
	started      bool
	cb           Callbacks

	parseMu         sync.Mutex
	conversationID  string
	model           string
	stepBuffers     map[int]*strings.Builder
	thoughtBuffers  map[int]*strings.Builder
	toolCallsSeen   map[int]bool
	toolResultsSeen map[int]bool

	stopping              atomic.Bool
	manualStop            atomic.Bool
	authRequiredTriggered atomic.Bool
	turnHasAssistant      atomic.Bool
	sawResult             atomic.Bool
	done                  chan struct{}
}

// NewAgyAdapter constructs a new Google Antigravity CLI adapter instance.
func NewAgyAdapter() *AgyAdapter {
	return &AgyAdapter{
		stepBuffers:     make(map[int]*strings.Builder),
		thoughtBuffers:  make(map[int]*strings.Builder),
		toolCallsSeen:   make(map[int]bool),
		toolResultsSeen: make(map[int]bool),
		done:            make(chan struct{}),
	}
}

func (a *AgyAdapter) Name() string {
	return "antigravity"
}

func (a *AgyAdapter) Done() <-chan struct{} {
	return a.done
}

func (a *AgyAdapter) Start(ctx context.Context, cfg StartConfig, cb Callbacks) error {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return errors.New("antigravity adapter already started")
	}
	a.cb = cb

	bin := strings.TrimSpace(cfg.AgyBin)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("LITCHI_AGY_BIN"))
	}
	if bin == "" {
		bin = "agy"
	}

	if err := configureAgyMCP(cfg); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("configure antigravity mcp: %w", err)
	}
	if err := writeAgyAgentsMD(cfg); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("write antigravity AGENTS.md: %w", err)
	}

	envList, settingsJSON, model, effort, adcCredsPath, directAuth, err := buildAgyRuntime(cfg)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("prepare antigravity runtime: %w", err)
	}

	// Never pass -p/--print alongside --input-format stream-json (prompt is dropped).
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		"--settings", settingsJSON,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}

	cmd := exec.Command(bin, args...)
	if cfg.Workspace != "" {
		cmd.Dir = cfg.Workspace
	}
	cmd.Env = envList
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		if adcCredsPath != "" {
			_ = os.Remove(adcCredsPath)
		}
		a.mu.Unlock()
		return fmt.Errorf("antigravity stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		if adcCredsPath != "" {
			_ = os.Remove(adcCredsPath)
		}
		a.mu.Unlock()
		return fmt.Errorf("antigravity stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		if adcCredsPath != "" {
			_ = os.Remove(adcCredsPath)
		}
		a.mu.Unlock()
		return fmt.Errorf("antigravity stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		if adcCredsPath != "" {
			_ = os.Remove(adcCredsPath)
		}
		a.mu.Unlock()
		return fmt.Errorf("start antigravity (%s): %w", bin, err)
	}

	a.cmd = cmd
	a.stdin = stdin
	a.adcCredsPath = adcCredsPath
	a.directAuth = directAuth
	if strings.TrimSpace(model) != "" {
		a.parseMu.Lock()
		a.model = strings.TrimSpace(model)
		a.parseMu.Unlock()
	}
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
		// Defer close(a.done) FIRST so cleanupADCCreds runs BEFORE Done() unblocks.
		defer close(a.done)
		defer a.cleanupADCCreds()

		readersWG.Wait()
		waitErr := cmd.Wait()

		if a.stopping.Load() {
			return
		}
		if waitErr != nil {
			a.emitEvent(aprotocol.EventError, map[string]any{
				"message": fmt.Sprintf("antigravity process exited: %v", waitErr),
			})
			a.emitState(aprotocol.RunStateFailed, fmt.Sprintf("agent exited: %v", waitErr))
			return
		}
		if !a.sawResult.Load() {
			a.flushAllStepBuffers()
			a.emitState(aprotocol.RunStateReadyForReview, "agent process exited cleanly")
		}
	}()

	if strings.TrimSpace(cfg.Prompt) != "" {
		if err := a.SendMessage(ctx, cfg.Prompt); err != nil {
			_ = a.Stop(context.Background())
			return fmt.Errorf("send initial prompt to antigravity: %w", err)
		}
	}

	return nil
}

type agyUserTurn struct {
	Event   string         `json:"event"`
	Message agyUserMessage `json:"message"`
}

type agyUserMessage struct {
	Content string `json:"content"`
}

// SendMessage writes a user turn as a single NDJSON line to the agy subprocess stdin.
func (a *AgyAdapter) SendMessage(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.Lock()
	started := a.started
	stdin := a.stdin
	a.mu.Unlock()
	if !started || stdin == nil {
		return errors.New("antigravity adapter is not running")
	}

	select {
	case <-a.done:
		return errors.New("antigravity process has already exited")
	default:
	}

	a.turnHasAssistant.Store(false)
	a.sawResult.Store(false)

	payload := agyUserTurn{
		Event: "user",
		Message: agyUserMessage{
			Content: message,
		},
	}
	line, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal antigravity user turn: %w", err)
	}
	line = append(line, '\n')

	a.stdinMu.Lock()
	defer a.stdinMu.Unlock()
	if _, err := stdin.Write(line); err != nil {
		return fmt.Errorf("write antigravity stdin: %w", err)
	}
	return nil
}

// Stop closes stdin so agy can exit cleanly, falling back to SIGTERM -> 3s -> SIGKILL on its process group.
func (a *AgyAdapter) Stop(ctx context.Context) error {
	a.manualStop.Store(true)
	return a.stopInternal(ctx)
}

func (a *AgyAdapter) stopInternal(ctx context.Context) error {
	a.stopping.Store(true)

	a.mu.Lock()
	cmd := a.cmd
	stdin := a.stdin
	started := a.started
	a.mu.Unlock()

	if !started {
		a.cleanupADCCreds()
		return nil
	}

	if stdin != nil {
		a.stdinMu.Lock()
		_ = stdin.Close()
		a.stdinMu.Unlock()
	}

	if cmd != nil && cmd.Process != nil {
		// Allow agy a brief grace window to exit 0 cleanly upon stdin EOF.
		eofTimer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-a.done:
			eofTimer.Stop()
			a.cleanupADCCreds()
			return nil
		case <-eofTimer.C:
		case <-ctx.Done():
			eofTimer.Stop()
		}

		pid := cmd.Process.Pid
		if ctx.Err() == nil {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			_ = cmd.Process.Signal(syscall.SIGTERM)

			termTimer := time.NewTimer(3 * time.Second)
			defer termTimer.Stop()
			select {
			case <-a.done:
				a.cleanupADCCreds()
				return nil
			case <-termTimer.C:
			case <-ctx.Done():
			}
		}

		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		<-a.done
		a.cleanupADCCreds()
		return ctx.Err()
	}

	<-a.done
	a.cleanupADCCreds()
	return nil
}

func isAgyAuthRequiredMessage(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "authentication expired") ||
		strings.Contains(lower, "authentication required")
}

// triggerAuthRequired handles mid-session OAuth expiration or unauthenticated prompts
// when using personal OAuth (not GEMINI_API_KEY / ADC). It suppresses StateFailed,
// terminates the stale agy subprocess asynchronously (avoiding read-loop deadlocks
// and agy's 60s auth hang), and invokes Callbacks.OnAuthRequired once stopped.
func (a *AgyAdapter) triggerAuthRequired(reason string) bool {
	if a.directAuth || a.cb.OnAuthRequired == nil || a.manualStop.Load() {
		return false
	}
	if !a.authRequiredTriggered.CompareAndSwap(false, true) {
		return true
	}
	a.stopping.Store(true)
	cleanReason := SanitizeString(strings.TrimSpace(reason))
	cb := a.cb.OnAuthRequired
	go func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = a.stopInternal(stopCtx)
		cancel()
		if !a.manualStop.Load() {
			cb(cleanReason)
		}
	}()
	return true
}

func (a *AgyAdapter) cleanupADCCreds() {
	a.mu.Lock()
	path := a.adcCredsPath
	a.adcCredsPath = ""
	a.mu.Unlock()
	if path != "" {
		_ = os.Remove(path)
	}
}

func (a *AgyAdapter) readStdout(r io.Reader) {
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

func (a *AgyAdapter) readStderr(r io.Reader) {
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
				if isAgyAuthRequiredMessage(line) {
					a.triggerAuthRequired(line)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (a *AgyAdapter) handleStdoutLine(line string) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		a.emitEvent(aprotocol.EventLog, map[string]any{
			"stream": "stdout",
			"text":   SanitizeString(line),
		})
		return
	}

	event := stringField(raw, "event")
	switch event {
	case "init":
		a.handleInitEvent(raw)
	case "step_update":
		a.handleStepUpdateEvent(raw)
	case "error":
		msg := extractErrorMessage(raw)
		if isAgyAuthRequiredMessage(msg) && a.triggerAuthRequired(msg) {
			return
		}
		if a.authRequiredTriggered.Load() {
			return
		}
		a.emitEvent(aprotocol.EventError, map[string]any{
			"message": SanitizeString(msg),
		})
	case "result":
		a.handleResultEvent(raw)
	default:
		a.emitEvent(aprotocol.EventLog, SanitizeValue(raw))
	}
}

func (a *AgyAdapter) handleInitEvent(raw map[string]any) {
	cid := stringField(raw, "conversation_id")
	model := strings.TrimSpace(stringField(raw, "model"))
	if cid != "" || model != "" {
		a.parseMu.Lock()
		if cid != "" {
			a.conversationID = cid
		}
		if model != "" {
			a.model = model
		}
		a.parseMu.Unlock()
	}
	meta := map[string]any{
		"subtype":     "init",
		"cli_adapter": "antigravity",
	}
	if cid != "" {
		meta["conversation_id"] = cid
	}
	if pm := stringField(raw, "permission_mode"); pm != "" {
		meta["permission_mode"] = pm
	}
	if model != "" {
		meta["model"] = model
	} else if curModel := a.getModel(); curModel != "" {
		meta["model"] = curModel
	}
	a.emitEvent(aprotocol.EventLog, SanitizeValue(meta))
}

func (a *AgyAdapter) handleStepUpdateEvent(raw map[string]any) {
	stepUpdate, ok := raw["step_update"].(map[string]any)
	if !ok {
		a.emitEvent(aprotocol.EventLog, SanitizeValue(raw))
		return
	}

	stepIndex := intField(stepUpdate, "step_index")
	stepType := stringField(stepUpdate, "step_type")
	state := strings.ToUpper(strings.TrimSpace(stringField(stepUpdate, "state")))

	switch stepType {
	case "agent_response":
		delta := stringField(stepUpdate, "text_delta")
		var emitText string
		a.parseMu.Lock()
		if delta != "" {
			sb, exists := a.stepBuffers[stepIndex]
			if !exists {
				sb = &strings.Builder{}
				a.stepBuffers[stepIndex] = sb
			}
			sb.WriteString(delta)
		}
		if state == "DONE" {
			if sb, exists := a.stepBuffers[stepIndex]; exists {
				emitText = sb.String()
				delete(a.stepBuffers, stepIndex)
			}
		} else if state == "ERROR" || state == "CANCELED" {
			delete(a.stepBuffers, stepIndex)
		}
		a.parseMu.Unlock()

		if state == "DONE" && strings.TrimSpace(emitText) != "" {
			a.turnHasAssistant.Store(true)
			a.emitAssistantMessage(emitText)
		}

	case "thought", "thinking":
		delta := stringField(stepUpdate, "text_delta")
		var emitPlan string
		a.parseMu.Lock()
		if delta != "" {
			sb, exists := a.thoughtBuffers[stepIndex]
			if !exists {
				sb = &strings.Builder{}
				a.thoughtBuffers[stepIndex] = sb
			}
			sb.WriteString(delta)
		}
		if state == "DONE" {
			if sb, exists := a.thoughtBuffers[stepIndex]; exists {
				emitPlan = sb.String()
				delete(a.thoughtBuffers, stepIndex)
			}
		} else if state == "ERROR" || state == "CANCELED" {
			delete(a.thoughtBuffers, stepIndex)
		}
		a.parseMu.Unlock()

		if state == "DONE" && strings.TrimSpace(emitPlan) != "" {
			a.emitEvent(aprotocol.EventPlan, map[string]any{
				"text": SanitizeString(emitPlan),
			})
		}

	case "tool":
		id := fmt.Sprintf("step-%d", stepIndex)
		toolInfo, _ := stepUpdate["tool_info"].(map[string]any)
		name := stringField(stepUpdate, "tool_name")
		if name == "" && toolInfo != nil {
			name = stringField(toolInfo, "name")
		}
		var params any
		if toolInfo != nil {
			params = toolInfo["parameters"]
		}

		isTerminal := state == "DONE" || state == "ERROR" || state == "CANCELED"

		var shouldEmitCall, shouldEmitResult bool
		a.parseMu.Lock()
		if state == "ACTIVE" || isTerminal {
			if !a.toolCallsSeen[stepIndex] {
				a.toolCallsSeen[stepIndex] = true
				shouldEmitCall = true
			}
		}
		if isTerminal && !a.toolResultsSeen[stepIndex] {
			a.toolResultsSeen[stepIndex] = true
			shouldEmitResult = true
		}
		a.parseMu.Unlock()

		if shouldEmitCall {
			a.emitEvent(aprotocol.EventToolCall, map[string]any{
				"id":    id,
				"name":  name,
				"input": SanitizeValue(params),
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
			if content == nil && state == "CANCELED" {
				content = "tool execution canceled"
			}
			a.emitEvent(aprotocol.EventToolResult, map[string]any{
				"tool_use_id": id,
				"content":     SanitizeValue(content),
				"is_error":    isErr,
			})
		}
	}
}

func (a *AgyAdapter) handleResultEvent(raw map[string]any) {
	if a.authRequiredTriggered.Load() {
		return
	}
	a.sawResult.Store(true)

	resMap, _ := raw["result"].(map[string]any)
	status := strings.ToUpper(strings.TrimSpace(stringField(resMap, "status")))
	if status == "" {
		status = strings.ToUpper(strings.TrimSpace(stringField(raw, "status")))
	}

	if status != "SUCCESS" {
		a.resetTurnState()
		msg := extractAgyResultError(resMap, raw, status)
		if (isAgyAuthRequiredMessage(msg) && a.triggerAuthRequired(msg)) || a.authRequiredTriggered.Load() {
			return
		}
		payload := map[string]any{
			"message": SanitizeString(msg),
			"status":  status,
		}
		if resMap != nil {
			if usage, ok := resMap["usage"]; ok && usage != nil {
				payload["usage"] = SanitizeValue(usage)
			}
		}
		a.emitEvent(aprotocol.EventError, payload)
		a.emitState(aprotocol.RunStateFailed, SanitizeString(msg))
		return
	}

	a.flushAllStepBuffers()

	if !a.turnHasAssistant.Load() {
		respText := stringField(resMap, "response")
		if respText == "" {
			respText = stringField(raw, "response")
		}
		if strings.TrimSpace(respText) != "" {
			a.turnHasAssistant.Store(true)
			a.emitAssistantMessage(respText)
		}
	}

	logPayload := map[string]any{
		"subtype":     "result",
		"status":      status,
		"cli_adapter": "antigravity",
	}
	if resMap != nil {
		if usage, ok := resMap["usage"]; ok && usage != nil {
			logPayload["usage"] = SanitizeValue(usage)
		}
	}
	if cid := a.getConversationID(); cid != "" {
		logPayload["conversation_id"] = cid
	}
	a.emitEvent(aprotocol.EventLog, logPayload)
	a.emitState(aprotocol.RunStateReadyForReview, "agent turn completed")
}

func (a *AgyAdapter) flushAllStepBuffers() {
	a.parseMu.Lock()
	var texts []string
	if len(a.stepBuffers) > 0 {
		keys := make([]int, 0, len(a.stepBuffers))
		for k := range a.stepBuffers {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			if s := a.stepBuffers[k].String(); strings.TrimSpace(s) != "" {
				texts = append(texts, s)
			}
		}
	}
	a.stepBuffers = make(map[int]*strings.Builder)
	a.thoughtBuffers = make(map[int]*strings.Builder)
	a.toolCallsSeen = make(map[int]bool)
	a.toolResultsSeen = make(map[int]bool)
	a.parseMu.Unlock()

	for _, text := range texts {
		a.turnHasAssistant.Store(true)
		a.emitAssistantMessage(text)
	}
}

func (a *AgyAdapter) resetTurnState() {
	a.parseMu.Lock()
	a.stepBuffers = make(map[int]*strings.Builder)
	a.thoughtBuffers = make(map[int]*strings.Builder)
	a.toolCallsSeen = make(map[int]bool)
	a.toolResultsSeen = make(map[int]bool)
	a.parseMu.Unlock()
}

func (a *AgyAdapter) getConversationID() string {
	a.parseMu.Lock()
	defer a.parseMu.Unlock()
	return a.conversationID
}

func (a *AgyAdapter) getModel() string {
	a.parseMu.Lock()
	defer a.parseMu.Unlock()
	return a.model
}

func (a *AgyAdapter) emitAssistantMessage(text string) {
	payload := map[string]any{
		"text":        SanitizeString(text),
		"cli_adapter": "antigravity",
	}
	if model := a.getModel(); model != "" {
		payload["model"] = SanitizeString(model)
	}
	a.emitEvent(aprotocol.EventAssistantMessage, payload)
}

func (a *AgyAdapter) emitEvent(eventType aprotocol.EventType, payload any) {
	if a.cb.OnEvent != nil {
		a.cb.OnEvent(eventType, payload)
	}
}

func (a *AgyAdapter) emitState(state aprotocol.RunState, reason string) {
	if a.cb.OnState != nil {
		a.cb.OnState(state, reason)
	}
}

type agySettingsPayload struct {
	ModelProvider        string `json:"modelProvider,omitempty"`
	ArtifactReviewPolicy string `json:"artifactReviewPolicy"`
}

func stripLinuxDBusEnv(envMap map[string]string, goos string) {
	if goos == "linux" {
		delete(envMap, "DBUS_SESSION_BUS_ADDRESS")
	}
}

func buildAgyRuntime(cfg StartConfig) (env []string, settingsJSON, model, effort, adcCredsPath string, directAuth bool, err error) {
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
	// Always disable auto-updater in sandbox VMs (critical for non-root litchi user).
	envMap["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	// On headless Linux VMs, strip DBUS_SESSION_BUS_ADDRESS so agy cleanly bypasses
	// D-Bus Secret Service and uses atomic file-backed credentials under $HOME/.gemini/.
	stripLinuxDBusEnv(envMap, runtime.GOOS)

	useADC := false
	if adcJSON := envMap["GOOGLE_APPLICATION_CREDENTIALS_JSON"]; strings.TrimSpace(adcJSON) != "" {
		adcPath, wErr := writeEphemeralADCCredentials(cfg.DataDir, adcJSON)
		if wErr != nil {
			return nil, "", "", "", "", false, fmt.Errorf("write ephemeral ADC credentials: %w", wErr)
		}
		adcCredsPath = adcPath
		envMap["GOOGLE_APPLICATION_CREDENTIALS"] = adcPath
		envMap["AGY_ADC_AUTH"] = "true"
		delete(envMap, "GOOGLE_APPLICATION_CREDENTIALS_JSON")
		useADC = true
	} else if strings.EqualFold(strings.TrimSpace(envMap["AGY_ADC_AUTH"]), "true") ||
		strings.TrimSpace(envMap["GOOGLE_APPLICATION_CREDENTIALS"]) != "" {
		useADC = true
	}

	hasGeminiKey := strings.TrimSpace(envMap["GEMINI_API_KEY"]) != ""
	directAuth = useADC || hasGeminiKey

	settings := agySettingsPayload{
		ArtifactReviewPolicy: "always-proceed",
	}
	if !useADC && hasGeminiKey {
		settings.ModelProvider = "gemini"
	}
	settingsBytes, mErr := json.Marshal(settings)
	if mErr != nil {
		if adcCredsPath != "" {
			_ = os.Remove(adcCredsPath)
		}
		return nil, "", "", "", "", false, fmt.Errorf("marshal antigravity settings: %w", mErr)
	}

	model = strings.TrimSpace(envMap["LITCHI_AGY_MODEL"])
	if model == "" {
		model = strings.TrimSpace(envMap["AGY_MODEL"])
	}
	effort = strings.TrimSpace(envMap["LITCHI_AGY_EFFORT"])
	if effort == "" {
		effort = strings.TrimSpace(envMap["AGY_EFFORT"])
	}

	env = make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	return env, string(settingsBytes), model, effort, adcCredsPath, directAuth, nil
}

func writeEphemeralADCCredentials(dataDir, rawJSON string) (string, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "litchi-agy-adc-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.WriteString(rawJSON); err != nil {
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

func resolveAgyHome(cfg StartConfig) (string, error) {
	if h := strings.TrimSpace(cfg.Env["HOME"]); h != "" {
		return h, nil
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return h, nil
	}
	return os.UserHomeDir()
}

func configureAgyMCP(cfg StartConfig) error {
	if strings.TrimSpace(cfg.MCPPath) == "" {
		return nil
	}
	home, err := resolveAgyHome(cfg)
	if err != nil {
		return err
	}
	configDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	configPath := filepath.Join(configDir, "mcp_config.json")

	doc := make(map[string]any)
	if existingBytes, rErr := os.ReadFile(configPath); rErr == nil && len(strings.TrimSpace(string(existingBytes))) > 0 {
		var parsed map[string]any
		if json.Unmarshal(existingBytes, &parsed) == nil && parsed != nil {
			doc = parsed
		}
	}

	mcpServers, ok := doc["mcpServers"].(map[string]any)
	if !ok || mcpServers == nil {
		mcpServers = make(map[string]any)
	}

	display := resolveMCPDisplay(cfg)
	mcpEnv := map[string]string{
		"LITCHI_INTERNAL_URL":   cfg.InternalURL,
		"LITCHI_INTERNAL_TOKEN": cfg.InternalToken,
		"DISPLAY":               display,
	}
	if cdpURL := resolveBrowserCDPURL(cfg, display); cdpURL != "" {
		mcpEnv["LITCHI_BROWSER_CDP_URL"] = cdpURL
	}

	toolsCfg := make(map[string]any, len(agyLitchiMCPTools))
	for _, tool := range agyLitchiMCPTools {
		toolsCfg[tool] = map[string]any{"eager": true}
	}

	mcpServers["litchi"] = map[string]any{
		"command":        "node",
		"args":           []string{cfg.MCPPath},
		"env":            mcpEnv,
		"timeoutSeconds": -1,
		"tools":          toolsCfg,
	}
	doc["mcpServers"] = mcpServers

	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.WriteFile(configPath, b, 0o600); err != nil {
		return err
	}
	return os.Chmod(configPath, 0o600)
}

func writeAgyAgentsMD(cfg StartConfig) error {
	home, err := resolveAgyHome(cfg)
	if err != nil {
		return err
	}
	geminiDir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(geminiDir, 0o700); err != nil {
		return err
	}
	agentsPath := filepath.Join(geminiDir, "AGENTS.md")

	sysPrompt := strings.TrimSpace(buildSystemPrompt(cfg))
	block := agyAgentsStartMarker + "\n" + sysPrompt + "\n" + agyAgentsEndMarker + "\n"

	existingBytes, _ := os.ReadFile(agentsPath)
	existing := string(existingBytes)
	for {
		stripped := stripMarkedBlock(existing, agyAgentsStartMarker, agyAgentsEndMarker)
		if stripped == existing {
			break
		}
		existing = stripped
	}

	content := strings.TrimSpace(existing)
	if content != "" {
		content += "\n\n"
	}
	content += block

	if err := os.WriteFile(agentsPath, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(agentsPath, 0o600)
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

func extractAgyResultError(resMap, raw map[string]any, status string) string {
	if resMap != nil {
		if s := extractErrorMessageIfPresent(resMap); s != "" {
			return s
		}
		if s := stringField(resMap, "response"); strings.TrimSpace(s) != "" {
			return s
		}
	}
	if s := extractErrorMessageIfPresent(raw); s != "" {
		return s
	}
	if status != "" {
		return fmt.Sprintf("antigravity execution failed (%s)", status)
	}
	return "antigravity execution failed"
}

func extractErrorMessageIfPresent(m map[string]any) string {
	if m == nil {
		return ""
	}
	if s := stringField(m, "message"); strings.TrimSpace(s) != "" {
		return s
	}
	switch errVal := m["error"].(type) {
	case string:
		if strings.TrimSpace(errVal) != "" {
			return errVal
		}
	case map[string]any:
		if s := stringField(errVal, "message"); strings.TrimSpace(s) != "" {
			return s
		}
		if s := stringField(errVal, "type"); strings.TrimSpace(s) != "" {
			return s
		}
	}
	if errs, ok := m["errors"].([]any); ok && len(errs) > 0 {
		if s, ok := errs[0].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
