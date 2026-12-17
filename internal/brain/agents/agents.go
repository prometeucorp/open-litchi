package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	HarnessClaude       = "claude"
	HarnessCodex        = "codex"
	HarnessAgy          = "agy"
	HarnessAnthropicAPI = "anthropic_api"
	HarnessOpenAIAPI    = "openai_api"
	HarnessGeminiAPI    = "gemini_api"

	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultOpenAIBaseURL    = "https://api.openai.com"
	DefaultGeminiBaseURL    = "https://generativelanguage.googleapis.com"

	DefaultAnthropicModel = "claude-sonnet-4-20250514"
	DefaultOpenAIModel    = "gpt-4.1"
	DefaultGeminiModel    = "gemini-2.5-flash"

	defaultExecuteTimeout = 120 * time.Second
	maxAPIResponseBytes   = 8 * 1024 * 1024
)

var (
	ErrHarnessNotInstalled = errors.New("agent CLI binary is not installed")
	ErrMissingCredentials  = errors.New("agent credentials are not configured")
	ErrUnsupportedHarness  = errors.New("unsupported agent harness")

	safeOSRuntimeEnvKeys = map[string]struct{}{
		"PATH":          {},
		"USER":          {},
		"LOGNAME":       {},
		"TMPDIR":        {},
		"TEMP":          {},
		"TMP":           {},
		"LANG":          {},
		"LC_ALL":        {},
		"LC_CTYPE":      {},
		"SSL_CERT_FILE": {},
		"SSL_CERT_DIR":  {},
		"SYSTEMROOT":    {},
		"COMSPEC":       {},
		"PATHEXT":       {},
		"WINDIR":        {},
		"HTTP_PROXY":    {},
		"HTTPS_PROXY":   {},
		"NO_PROXY":      {},
		"http_proxy":    {},
		"https_proxy":   {},
		"no_proxy":      {},
	}

	claudeAllowedEnvKeys = []string{
		"ANTHROPIC_API_KEY",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_BASE_URL",
	}

	codexAllowedEnvKeys = []string{
		"OPENAI_API_KEY",
		"OPENAI_BASE_URL",
		"CODEX_HOME",
	}

	agyAllowedEnvKeys = []string{
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_GEMINI_BASE_URL",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"AGY_ADC_AUTH",
		"AGY_CLI_DISABLE_AUTO_UPDATE",
	}
)

// HarnessStatus reports host CLI installation and credential readiness for a BYO subscription harness.
type HarnessStatus struct {
	ID         string `json:"id"`
	Installed  bool   `json:"installed"`
	BinaryPath string `json:"binary_path,omitempty"`
	AuthSource string `json:"auth_source,omitempty"`
	Ready      bool   `json:"ready"`
}

// ExecuteRequest configures one non-interactive System 2 agent turn (host CLI or direct HTTP API).
type ExecuteRequest struct {
	Harness      string
	Model        string
	Workdir      string
	MaxTurns     int
	Timeout      time.Duration
	SystemPrompt string
	UserPrompt   string
	EnvOverrides map[string]string
}

// Runner executes named BYO-subscription CLI agents (claude, codex, agy) on the host
// or direct HTTP API completions (anthropic_api, openai_api, gemini_api).
type Runner struct {
	HTTPClient       *http.Client
	LookupSecret     func(key string) (string, bool)
	BinaryPaths      map[string]string
	HomeDir          string
	DisableHostPath  bool
	AnthropicBaseURL string
	OpenAIBaseURL    string
	GeminiBaseURL    string
}

// NewRunner constructs a Runner, optionally wired to a Vault/env secret lookup function.
func NewRunner(lookupFns ...func(key string) (string, bool)) *Runner {
	var fn func(key string) (string, bool)
	for _, candidate := range lookupFns {
		if candidate != nil {
			fn = candidate
			break
		}
	}
	return &Runner{
		LookupSecret: fn,
		HTTPClient: &http.Client{
			Timeout: defaultExecuteTimeout,
		},
	}
}

// DetectHarnesses inspects the host and optional Vault secret lookup function to report
// installation and authentication status for "claude", "codex", and "agy".
func DetectHarnesses(ctx context.Context, lookupSecret func(key string) (string, bool)) []HarnessStatus {
	r := &Runner{LookupSecret: lookupSecret}
	return r.DetectHarnesses(ctx)
}

// DetectHarnesses reports installation and authentication status for "claude", "codex", and "agy".
func (r *Runner) DetectHarnesses(_ context.Context) []HarnessStatus {
	home := r.resolveHomeDir()
	return []HarnessStatus{
		r.detectClaudeStatus(home),
		r.detectCodexStatus(home),
		r.detectAgyStatus(home),
	}
}

func (r *Runner) detectClaudeStatus(home string) HarnessStatus {
	bin, _ := r.resolveBinary(HarnessClaude, home)
	installed := bin != ""
	authSource := r.detectSecretOrEnvSource("CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY")
	if authSource == "" && home != "" {
		if fileOrNonEmptyDirExists(filepath.Join(home, ".claude", ".credentials.json")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".claude.json")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".claude")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".config", "claude")) {
			authSource = "host:~/.claude"
		}
	}
	return HarnessStatus{
		ID:         HarnessClaude,
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      installed && authSource != "",
	}
}

func (r *Runner) detectCodexStatus(home string) HarnessStatus {
	bin, _ := r.resolveBinary(HarnessCodex, home)
	installed := bin != ""
	authSource := r.detectSecretOrEnvSource("CODEX_AUTH_JSON", "OPENAI_API_KEY")
	if authSource == "" {
		if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" && !r.DisableHostPath {
			if fileExists(filepath.Join(codexHome, "auth.json")) {
				authSource = "host:$CODEX_HOME/auth.json"
			}
		}
		if authSource == "" && home != "" && fileExists(filepath.Join(home, ".codex", "auth.json")) {
			authSource = "host:~/.codex/auth.json"
		}
	}
	return HarnessStatus{
		ID:         HarnessCodex,
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      installed && authSource != "",
	}
}

func (r *Runner) detectAgyStatus(home string) HarnessStatus {
	bin, _ := r.resolveBinary(HarnessAgy, home)
	installed := bin != ""
	geminiKeySource := r.detectSecretOrEnvSource("GEMINI_API_KEY")
	authSource := geminiKeySource
	if authSource == "" {
		authSource = r.detectSecretOrEnvSource("GOOGLE_APPLICATION_CREDENTIALS_JSON")
	}
	if authSource == "" && !r.DisableHostPath {
		if adc := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); adc != "" && fileExists(adc) {
			authSource = "env:GOOGLE_APPLICATION_CREDENTIALS"
		}
	}
	if authSource == "" && home != "" {
		if fileExists(filepath.Join(home, ".gemini", "oauth_creds.json")) ||
			fileExists(filepath.Join(home, ".gemini", "google_accounts.json")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".gemini", "antigravity-cli")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".gemini")) {
			authSource = "host:~/.gemini"
		}
	}
	// Agy falls back cleanly to Gemini HTTP API when GEMINI_API_KEY is available even if agy CLI is absent.
	ready := (installed && authSource != "") || geminiKeySource != ""
	return HarnessStatus{
		ID:         HarnessAgy,
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      ready,
	}
}

func (r *Runner) detectSecretOrEnvSource(keys ...string) string {
	for _, k := range keys {
		if r != nil && r.LookupSecret != nil {
			if v, ok := r.LookupSecret(k); ok && strings.TrimSpace(v) != "" {
				return "vault:" + k
			}
		}
		if r == nil || !r.DisableHostPath {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				return "env:" + k
			}
		}
	}
	return ""
}

// NormalizeHarness canonicalizes harness names across CLI and API variants.
func NormalizeHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "claude", "claude-code", "claude_code":
		return HarnessClaude
	case "codex", "openai-codex", "openai_codex":
		return HarnessCodex
	case "agy", "antigravity":
		return HarnessAgy
	case "anthropic_api", "anthropic-api", "anthropic":
		return HarnessAnthropicAPI
	case "openai_api", "openai-api", "openai":
		return HarnessOpenAIAPI
	case "gemini_api", "gemini-api", "gemini":
		return HarnessGeminiAPI
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// Execute runs the configured CLI or HTTP API harness and returns the unwrapped assistant response text.
func (r *Runner) Execute(ctx context.Context, req ExecuteRequest) (string, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultExecuteTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	effectiveOverrides := r.mergedCredentials(req.EnvOverrides)
	harness := NormalizeHarness(req.Harness)

	switch harness {
	case HarnessClaude:
		return r.executeClaudeCLI(execCtx, req, effectiveOverrides)
	case HarnessCodex:
		return r.executeCodexCLI(execCtx, req, effectiveOverrides)
	case HarnessAgy:
		return r.executeAgyOrFallback(execCtx, req, effectiveOverrides)
	case HarnessAnthropicAPI:
		return r.executeAnthropicAPI(execCtx, req, effectiveOverrides)
	case HarnessOpenAIAPI:
		return r.executeOpenAIAPI(execCtx, req, effectiveOverrides)
	case HarnessGeminiAPI:
		return r.executeGeminiAPI(execCtx, req, effectiveOverrides)
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedHarness, req.Harness)
	}
}

// ExecuteJSON runs req against the configured CLI or HTTP API harness, strips any markdown
// code fences or surrounding prose to isolate the embedded JSON payload, and unmarshals it into out.
func (r *Runner) ExecuteJSON(ctx context.Context, req ExecuteRequest, out any) (rawText string, err error) {
	rawText, err = r.Execute(ctx, req)
	if err != nil {
		return rawText, err
	}
	cleanJSON, err := ExtractJSON(rawText)
	if err != nil {
		return rawText, err
	}
	if out != nil {
		if err := json.Unmarshal([]byte(cleanJSON), out); err != nil {
			return rawText, fmt.Errorf("unmarshal agent JSON output: %w", err)
		}
	}
	return cleanJSON, nil
}

func (r *Runner) mergedCredentials(overrides map[string]string) map[string]string {
	merged := make(map[string]string, len(overrides)+6)
	knownKeys := []string{
		"CLAUDE_CODE_OAUTH_TOKEN",
		"ANTHROPIC_API_KEY",
		"CODEX_AUTH_JSON",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_APPLICATION_CREDENTIALS_JSON",
	}
	if r != nil && r.LookupSecret != nil {
		for _, k := range knownKeys {
			if v, ok := r.LookupSecret(k); ok && strings.TrimSpace(v) != "" {
				merged[k] = strings.TrimSpace(v)
			}
		}
	}
	for k, v := range overrides {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if strings.TrimSpace(v) != "" {
			merged[k] = v
		}
	}
	return merged
}

func (r *Runner) resolveSecret(key string, overrides map[string]string) string {
	if v := strings.TrimSpace(overrides[key]); v != "" {
		return v
	}
	if r != nil && r.LookupSecret != nil {
		if v, ok := r.LookupSecret(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if r == nil || !r.DisableHostPath {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

func (r *Runner) resolveHomeDir() string {
	if r != nil && strings.TrimSpace(r.HomeDir) != "" {
		return strings.TrimSpace(r.HomeDir)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func (r *Runner) resolveBinary(harness, home string) (string, error) {
	if r != nil && len(r.BinaryPaths) > 0 {
		if explicit, ok := r.BinaryPaths[harness]; ok {
			p := strings.TrimSpace(explicit)
			if p == "" {
				return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, harness)
			}
			if fileExists(p) {
				return p, nil
			}
			return "", fmt.Errorf("%w: %s (%s)", ErrHarnessNotInstalled, harness, p)
		}
	}

	if r != nil && r.DisableHostPath {
		return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, harness)
	}

	var envVar string
	switch harness {
	case HarnessClaude:
		envVar = "LITCHI_CLAUDE_BIN"
	case HarnessCodex:
		envVar = "LITCHI_CODEX_BIN"
	case HarnessAgy:
		envVar = "LITCHI_AGY_BIN"
	}
	if envVar != "" {
		if envBin := strings.TrimSpace(os.Getenv(envVar)); envBin != "" && fileExists(envBin) {
			return envBin, nil
		}
	}

	if found, err := exec.LookPath(harness); err == nil && found != "" && fileExists(found) {
		return found, nil
	}

	candidates := []string{
		filepath.Join("/opt/homebrew/bin", harness),
		filepath.Join("/usr/local/bin", harness),
	}
	if home != "" {
		localCands := []string{
			filepath.Join(home, ".local", "bin", harness),
			filepath.Join(home, ".bun", "bin", harness),
			filepath.Join(home, ".npm-global", "bin", harness),
		}
		if harness == HarnessClaude {
			localCands = append(localCands,
				filepath.Join(home, ".claude", "local", "claude"),
				filepath.Join(home, ".claude", "local", "node_modules", ".bin", "claude"),
			)
		}
		if harness == HarnessAgy {
			localCands = append(localCands, filepath.Join(home, ".antigravity", "bin", "agy"))
		}
		candidates = append(localCands, candidates...)
	}
	for _, cand := range candidates {
		if fileExists(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, harness)
}

func (r *Runner) executeClaudeCLI(ctx context.Context, req ExecuteRequest, overrides map[string]string) (string, error) {
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessClaude, home)
	if err != nil {
		return "", err
	}

	isolatedDir, err := createIsolatedAgentCWD()
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(isolatedDir)

	args := []string{
		"-p",
		"--output-format", "json",
		"--tools", "",
		"--disable-slash-commands",
		"--strict-mcp-config",
		"--no-session-persistence",
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
	}
	if req.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(req.MaxTurns))
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "--model", model)
	}
	if sys := strings.TrimSpace(req.SystemPrompt); sys != "" {
		args = append(args, "--append-system-prompt", sys)
	}

	env := r.buildIsolatedChildEnv(home, claudeAllowedEnvKeys, overrides)
	stdout, stderr, runErr := runSubprocess(ctx, bin, args, isolatedDir, env, req.UserPrompt)
	if unwrapped, isErr, ok := unwrapClaudeEnvelope(stdout); ok {
		if isErr {
			return stdout, fmt.Errorf("claude CLI reported error: %s", truncateText(unwrapped, 320))
		}
		if runErr == nil || strings.TrimSpace(unwrapped) != "" {
			return unwrapped, nil
		}
	}
	if runErr != nil {
		return stdout, fmt.Errorf("claude CLI failed: %s", formatSubprocessError(runErr, stderr, stdout))
	}
	return strings.TrimSpace(stdout), nil
}

func unwrapClaudeEnvelope(raw string) (result string, isErr bool, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, false
	}

	type claudeEnvelope struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
		Error   string `json:"error"`
	}

	var single claudeEnvelope
	if json.Unmarshal([]byte(trimmed), &single) == nil && (single.Result != "" || single.Type == "result" || single.IsError) {
		txt := single.Result
		if txt == "" {
			txt = single.Error
		}
		return txt, single.IsError || strings.EqualFold(single.Subtype, "error"), true
	}

	var arr []claudeEnvelope
	if strings.HasPrefix(trimmed, "[") && json.Unmarshal([]byte(trimmed), &arr) == nil {
		for i := len(arr) - 1; i >= 0; i-- {
			item := arr[i]
			if item.Type == "result" || item.Result != "" || item.IsError {
				txt := item.Result
				if txt == "" {
					txt = item.Error
				}
				return txt, item.IsError, true
			}
		}
	}

	// Fallback: scan NDJSON lines for the final {"type":"result",...} line.
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var item claudeEnvelope
		if json.Unmarshal([]byte(line), &item) == nil && (item.Type == "result" || item.Result != "") {
			txt := item.Result
			if txt == "" {
				txt = item.Error
			}
			return txt, item.IsError, true
		}
	}

	return "", false, false
}

func (r *Runner) executeCodexCLI(ctx context.Context, req ExecuteRequest, overrides map[string]string) (string, error) {
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessCodex, home)
	if err != nil {
		return "", err
	}

	isolatedDir, err := createIsolatedAgentCWD()
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(isolatedDir)

	childOverrides := make(map[string]string, len(overrides)+2)
	for k, v := range overrides {
		childOverrides[k] = v
	}

	// Materialize ephemeral CODEX_HOME/auth.json when CODEX_AUTH_JSON is provided
	// and ~/.codex/auth.json (or $CODEX_HOME/auth.json) is absent on the host.
	codexAuthJSON := r.resolveSecret("CODEX_AUTH_JSON", childOverrides)
	delete(childOverrides, "CODEX_AUTH_JSON")

	hostCodexHome := strings.TrimSpace(childOverrides["CODEX_HOME"])
	if hostCodexHome == "" && !r.DisableHostPath {
		hostCodexHome = strings.TrimSpace(os.Getenv("CODEX_HOME"))
	}
	if hostCodexHome == "" && home != "" {
		hostCodexHome = filepath.Join(home, ".codex")
	}
	hasHostAuthFile := hostCodexHome != "" && fileExists(filepath.Join(hostCodexHome, "auth.json"))

	if !hasHostAuthFile && codexAuthJSON != "" {
		tmpCodexDir, mkErr := os.MkdirTemp("", "litchi-codex-home-*")
		if mkErr != nil {
			return "", fmt.Errorf("create ephemeral CODEX_HOME: %w", mkErr)
		}
		defer os.RemoveAll(tmpCodexDir)
		if chErr := os.Chmod(tmpCodexDir, 0o700); chErr != nil {
			return "", fmt.Errorf("chmod ephemeral CODEX_HOME: %w", chErr)
		}
		authFile := filepath.Join(tmpCodexDir, "auth.json")
		if wErr := os.WriteFile(authFile, []byte(codexAuthJSON), 0o600); wErr != nil {
			return "", fmt.Errorf("write ephemeral codex auth.json: %w", wErr)
		}
		childOverrides["CODEX_HOME"] = tmpCodexDir
	}

	outFile, tmpErr := os.CreateTemp("", "litchi-codex-last-*.txt")
	if tmpErr != nil {
		return "", fmt.Errorf("create codex output temp file: %w", tmpErr)
	}
	outPath := outFile.Name()
	_ = outFile.Close()
	defer os.Remove(outPath)

	args := []string{
		"exec",
		"--skip-git-repo-check",
		"--sandbox", "read-only",
		"--ephemeral",
		"--ignore-user-config",
		"--ignore-rules",
		"-C", isolatedDir,
		"-c", "mcp_servers={}",
		"-o", outPath,
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "-m", model)
	}
	if sys := strings.TrimSpace(req.SystemPrompt); sys != "" {
		args = append(args, "-c", fmt.Sprintf("developer_instructions=%s", jsonQuote(sys)))
	}
	args = append(args, "-")

	env := r.buildIsolatedChildEnv(home, codexAllowedEnvKeys, childOverrides)
	stdout, stderr, runErr := runSubprocess(ctx, bin, args, isolatedDir, env, req.UserPrompt)

	if fileBytes, rErr := os.ReadFile(outPath); rErr == nil {
		if msg := strings.TrimSpace(string(fileBytes)); msg != "" {
			return msg, nil
		}
	}

	if unwrapped, ok := unwrapCodexStdout(stdout); ok && strings.TrimSpace(unwrapped) != "" {
		return unwrapped, nil
	}

	if runErr != nil {
		return stdout, fmt.Errorf("codex CLI failed: %s", formatSubprocessError(runErr, stderr, stdout))
	}
	return strings.TrimSpace(stdout), nil
}

func unwrapCodexStdout(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	var lastMsg string
	lines := strings.Split(trimmed, "\n")
	sawNDJSON := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var evt map[string]any
		if json.Unmarshal([]byte(line), &evt) != nil {
			continue
		}
		typ, _ := evt["type"].(string)
		switch typ {
		case "item.completed", "item.updated":
			sawNDJSON = true
			if item, ok := evt["item"].(map[string]any); ok {
				itemType, _ := item["type"].(string)
				if itemType == "agent_message" || itemType == "message" {
					if txt, _ := item["text"].(string); strings.TrimSpace(txt) != "" {
						lastMsg = txt
					} else if txt, _ := item["content"].(string); strings.TrimSpace(txt) != "" {
						lastMsg = txt
					}
				}
			}
		case "assistant":
			sawNDJSON = true
			if txt, _ := evt["text"].(string); strings.TrimSpace(txt) != "" {
				lastMsg = txt
			}
		}
	}
	if sawNDJSON && lastMsg != "" {
		return lastMsg, true
	}
	return "", false
}

func (r *Runner) executeAgyOrFallback(ctx context.Context, req ExecuteRequest, overrides map[string]string) (string, error) {
	home := r.resolveHomeDir()
	bin, err := r.resolveBinary(HarnessAgy, home)
	if err != nil {
		// Cleanly fall back to Gemini HTTP API when GEMINI_API_KEY is available and agy CLI isn't installed.
		if r.resolveSecret("GEMINI_API_KEY", overrides) != "" {
			return r.executeGeminiAPI(ctx, req, overrides)
		}
		return "", err
	}

	isolatedDir, err := createIsolatedAgentCWD()
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(isolatedDir)

	childOverrides := make(map[string]string, len(overrides)+4)
	for k, v := range overrides {
		childOverrides[k] = v
	}
	childOverrides["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"

	useADC := false
	if adcJSON := r.resolveSecret("GOOGLE_APPLICATION_CREDENTIALS_JSON", childOverrides); adcJSON != "" {
		delete(childOverrides, "GOOGLE_APPLICATION_CREDENTIALS_JSON")
		adcFile, wErr := writeTempSecretFile("litchi-agy-adc-*.json", adcJSON)
		if wErr != nil {
			return "", fmt.Errorf("write ephemeral ADC credentials: %w", wErr)
		}
		defer os.Remove(adcFile)
		childOverrides["GOOGLE_APPLICATION_CREDENTIALS"] = adcFile
		childOverrides["AGY_ADC_AUTH"] = "true"
		useADC = true
	} else if r.resolveSecret("GOOGLE_APPLICATION_CREDENTIALS", childOverrides) != "" ||
		strings.EqualFold(r.resolveSecret("AGY_ADC_AUTH", childOverrides), "true") {
		useADC = true
	}

	hasGeminiKey := r.resolveSecret("GEMINI_API_KEY", childOverrides) != ""
	settings := map[string]string{
		"artifactReviewPolicy": "always-proceed",
	}
	if !useADC && hasGeminiKey {
		settings["modelProvider"] = "gemini"
		childOverrides["GEMINI_API_KEY"] = r.resolveSecret("GEMINI_API_KEY", childOverrides)
	}
	settingsBytes, _ := json.Marshal(settings)

	args := []string{
		"-p",
		"--output-format", "json",
		"--sandbox",
		"--mode", "plan",
		"--disable-slash-commands",
		"--settings", string(settingsBytes),
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "--model", model)
	}

	prompt := req.UserPrompt
	if sys := strings.TrimSpace(req.SystemPrompt); sys != "" {
		prompt = "<system_instructions>\n" + sys + "\n</system_instructions>\n\n" + req.UserPrompt
	}

	env := r.buildIsolatedChildEnv(home, agyAllowedEnvKeys, childOverrides)
	stdout, stderr, runErr := runSubprocess(ctx, bin, args, isolatedDir, env, prompt)
	if unwrapped, isErr, ok := unwrapAgyOutput(stdout); ok {
		if isErr {
			return stdout, fmt.Errorf("agy CLI reported error: %s", truncateText(unwrapped, 320))
		}
		if runErr == nil || strings.TrimSpace(unwrapped) != "" {
			return unwrapped, nil
		}
	}
	if runErr != nil {
		return stdout, fmt.Errorf("agy CLI failed: %s", formatSubprocessError(runErr, stderr, stdout))
	}
	return strings.TrimSpace(stdout), nil
}

func unwrapAgyOutput(raw string) (text string, isErr bool, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, false
	}

	var obj map[string]any
	if json.Unmarshal([]byte(trimmed), &obj) == nil {
		if resObj, hasResObj := obj["result"].(map[string]any); hasResObj {
			status, _ := resObj["status"].(string)
			resp, _ := resObj["response"].(string)
			if strings.EqualFold(status, "ERROR") || strings.EqualFold(status, "FAILED") {
				errMsg, _ := resObj["error"].(string)
				if errMsg == "" {
					errMsg = resp
				}
				return firstNonEmpty(errMsg, status), true, true
			}
			if resp != "" {
				return resp, false, true
			}
		}
		if resp, hasResp := obj["response"].(string); hasResp && resp != "" {
			status, _ := obj["status"].(string)
			failed := strings.EqualFold(status, "ERROR") || strings.EqualFold(status, "FAILED")
			return resp, failed, true
		}
		if resStr, hasResStr := obj["result"].(string); hasResStr && resStr != "" {
			isError, _ := obj["is_error"].(bool)
			return resStr, isError, true
		}
	}

	// Also support stream-json NDJSON output ending in {"event":"result","result":{"response":"..."}}.
	lines := strings.Split(trimmed, "\n")
	var stepText strings.Builder
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var evt map[string]any
		if json.Unmarshal([]byte(line), &evt) != nil {
			continue
		}
		eventName, _ := evt["event"].(string)
		switch eventName {
		case "step_update":
			if su, ok := evt["step_update"].(map[string]any); ok {
				if su["step_type"] == "agent_response" {
					if delta, _ := su["text_delta"].(string); delta != "" {
						stepText.WriteString(delta)
					}
				}
			}
		case "result":
			if resObj, ok := evt["result"].(map[string]any); ok {
				status, _ := resObj["status"].(string)
				resp, _ := resObj["response"].(string)
				if strings.EqualFold(status, "ERROR") || strings.EqualFold(status, "FAILED") {
					return firstNonEmpty(resp, status), true, true
				}
				if resp != "" {
					return resp, false, true
				}
				if stepText.Len() > 0 {
					return stepText.String(), false, true
				}
			}
		}
	}
	if stepText.Len() > 0 {
		return stepText.String(), false, true
	}
	return "", false, false
}

func (r *Runner) httpClient() *http.Client {
	if r != nil && r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: defaultExecuteTimeout}
}

func (r *Runner) executeAnthropicAPI(ctx context.Context, req ExecuteRequest, overrides map[string]string) (string, error) {
	apiKey := r.resolveSecret("ANTHROPIC_API_KEY", overrides)
	if apiKey == "" {
		return "", fmt.Errorf("%w: ANTHROPIC_API_KEY", ErrMissingCredentials)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = DefaultAnthropicModel
	}
	baseURL := strings.TrimRight(strings.TrimSpace(r.AnthropicBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultAnthropicBaseURL
	}

	payload := map[string]any{
		"model":      model,
		"max_tokens": 4096,
		"messages": []map[string]string{
			{"role": "user", "content": req.UserPrompt},
		},
	}
	if sys := strings.TrimSpace(req.SystemPrompt); sys != "" {
		payload["system"] = sys
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("x-api-key", apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	httpReq.Header.Set("content-type", "application/json")

	respBody, err := r.doAPIRequest(httpReq, "anthropic_api")
	if err != nil {
		return "", err
	}

	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decode anthropic_api response: %w", err)
	}
	var sb strings.Builder
	for _, blk := range parsed.Content {
		if blk.Type == "" || blk.Type == "text" {
			sb.WriteString(blk.Text)
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", errors.New("anthropic_api returned empty content")
	}
	return text, nil
}

func (r *Runner) executeOpenAIAPI(ctx context.Context, req ExecuteRequest, overrides map[string]string) (string, error) {
	apiKey := r.resolveSecret("OPENAI_API_KEY", overrides)
	if apiKey == "" {
		return "", fmt.Errorf("%w: OPENAI_API_KEY", ErrMissingCredentials)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = DefaultOpenAIModel
	}
	baseURL := strings.TrimRight(strings.TrimSpace(r.OpenAIBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultOpenAIBaseURL
	}

	messages := make([]map[string]string, 0, 2)
	if sys := strings.TrimSpace(req.SystemPrompt); sys != "" {
		messages = append(messages, map[string]string{"role": "system", "content": sys})
	}
	messages = append(messages, map[string]string{"role": "user", "content": req.UserPrompt})

	payload := map[string]any{
		"model":           model,
		"messages":        messages,
		"response_format": map[string]string{"type": "json_object"},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	respBody, err := r.doAPIRequest(httpReq, "openai_api")
	if err != nil {
		return "", err
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decode openai_api response: %w", err)
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", errors.New("openai_api returned empty completion")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func (r *Runner) executeGeminiAPI(ctx context.Context, req ExecuteRequest, overrides map[string]string) (string, error) {
	apiKey := r.resolveSecret("GEMINI_API_KEY", overrides)
	if apiKey == "" {
		return "", fmt.Errorf("%w: GEMINI_API_KEY", ErrMissingCredentials)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = DefaultGeminiModel
	}
	model = strings.TrimPrefix(model, "models/")
	baseURL := strings.TrimRight(strings.TrimSpace(r.GeminiBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultGeminiBaseURL
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role": "user",
				"parts": []map[string]string{
					{"text": req.UserPrompt},
				},
			},
		},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
		},
	}
	if sys := strings.TrimSpace(req.SystemPrompt); sys != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]string{
				{"text": sys},
			},
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", baseURL, url.PathEscape(model))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("x-goog-api-key", apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	respBody, err := r.doAPIRequest(httpReq, "gemini_api")
	if err != nil {
		return "", err
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decode gemini_api response: %w", err)
	}
	if len(parsed.Candidates) == 0 {
		return "", errors.New("gemini_api returned zero candidates")
	}
	var sb strings.Builder
	for _, part := range parsed.Candidates[0].Content.Parts {
		sb.WriteString(part.Text)
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", errors.New("gemini_api returned empty candidate text")
	}
	return text, nil
}

func (r *Runner) doAPIRequest(req *http.Request, provider string) ([]byte, error) {
	resp, err := r.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %w", provider, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", provider, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s HTTP %d: %s", provider, resp.StatusCode, extractAPIErrorMessage(body))
	}
	return body, nil
}

func extractAPIErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "empty error response"
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		if errVal, ok := obj["error"]; ok {
			switch ev := errVal.(type) {
			case string:
				if strings.TrimSpace(ev) != "" {
					return truncateText(strings.TrimSpace(ev), 240)
				}
			case map[string]any:
				if msg, ok := ev["message"].(string); ok && strings.TrimSpace(msg) != "" {
					return truncateText(strings.TrimSpace(msg), 240)
				}
			}
		}
		if msg, ok := obj["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return truncateText(strings.TrimSpace(msg), 240)
		}
	}
	return truncateText(trimmed, 240)
}

// ExtractJSON strips optional markdown code fences (```json ... ```) and surrounding
// explanatory prose, returning the embedded top-level JSON object or array string.
func ExtractJSON(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty agent output")
	}
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		return trimmed, nil
	}

	// 1. Prefer valid JSON inside ```json ... ``` or ``` ... ``` markdown blocks first.
	if fenced, ok := extractFromMarkdownFences(trimmed); ok {
		return fenced, nil
	}

	// 2. Scan for a balanced JSON object or array anywhere in the output.
	if balanced, ok := scanBalancedJSON(trimmed); ok {
		return balanced, nil
	}

	return "", fmt.Errorf("no valid JSON found in agent output: %s", truncateText(trimmed, 200))
}

func extractFromMarkdownFences(s string) (string, bool) {
	rem := s
	for {
		idx := strings.Index(rem, "```")
		if idx < 0 {
			return "", false
		}
		afterOpen := rem[idx+3:]
		if nl := strings.IndexByte(afterOpen, '\n'); nl >= 0 {
			firstLine := strings.TrimSpace(afterOpen[:nl])
			if firstLine == "" || strings.EqualFold(firstLine, "json") || strings.EqualFold(firstLine, "jsonc") {
				afterOpen = afterOpen[nl+1:]
			}
		}
		closeIdx := strings.Index(afterOpen, "```")
		if closeIdx < 0 {
			return "", false
		}
		block := strings.TrimSpace(afterOpen[:closeIdx])
		if (strings.HasPrefix(block, "{") || strings.HasPrefix(block, "[")) && json.Valid([]byte(block)) {
			return block, true
		}
		if balanced, ok := scanBalancedJSON(block); ok {
			return balanced, true
		}
		rem = afterOpen[closeIdx+3:]
	}
}

func scanBalancedJSON(s string) (string, bool) {
	for start := 0; start < len(s); start++ {
		open := s[start]
		if open != '{' && open != '[' {
			continue
		}
		stack := []byte{open}
		inStr := false
		escaped := false

		for i := start + 1; i < len(s); i++ {
			ch := s[i]
			if inStr {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inStr = false
				}
				continue
			}
			switch ch {
			case '"':
				inStr = true
			case '{', '[':
				stack = append(stack, ch)
			case '}', ']':
				top := stack[len(stack)-1]
				if (ch == '}' && top != '{') || (ch == ']' && top != '[') {
					stack = nil
					break
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					cand := s[start : i+1]
					if json.Valid([]byte(cand)) {
						return cand, true
					}
					break
				}
			}
			if stack == nil {
				break
			}
		}
	}
	return "", false
}

func runSubprocess(
	ctx context.Context,
	bin string,
	args []string,
	workdir string,
	env []string,
	stdinText string,
) (stdoutStr, stderrStr string, err error) {
	cmd := exec.Command(bin, args...)
	configureChildProcessGroup(cmd)
	if wd := strings.TrimSpace(workdir); wd != "" {
		cmd.Dir = wd
	}
	cmd.Env = env
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", "", err
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	select {
	case waitErr := <-doneCh:
		return stdout.String(), stderr.String(), waitErr
	case <-ctx.Done():
		killProcessGroup(cmd)
		<-doneCh
		return stdout.String(), stderr.String(), ctx.Err()
	}
}

func createIsolatedAgentCWD() (string, error) {
	dir, err := os.MkdirTemp("", "litchi-brain-agent-cwd-*")
	if err != nil {
		return "", fmt.Errorf("create isolated agent cwd: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("chmod isolated agent cwd: %w", err)
	}
	return dir, nil
}

func (r *Runner) buildIsolatedChildEnv(home string, harnessAllowedKeys []string, overrides map[string]string) []string {
	envMap := make(map[string]string, len(safeOSRuntimeEnvKeys)+len(harnessAllowedKeys)+4)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if _, allowed := safeOSRuntimeEnvKeys[k]; allowed {
			envMap[k] = v
		}
	}
	if trimmedHome := strings.TrimSpace(home); trimmedHome != "" {
		envMap["HOME"] = trimmedHome
	}
	envMap["TERM"] = "dumb"
	envMap["NO_COLOR"] = "1"

	for _, k := range harnessAllowedKeys {
		if val := r.resolveSecret(k, overrides); val != "" {
			envMap[k] = val
		}
	}

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func writeTempSecretFile(pattern, content string) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	p := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(p)
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(p)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(p)
		return "", err
	}
	return p, nil
}

func jsonQuote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func fileOrNonEmptyDirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	if !st.IsDir() {
		return true
	}
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 0
}

func formatSubprocessError(runErr error, stderr, stdout string) string {
	detail := strings.TrimSpace(stderr)
	if detail == "" {
		detail = strings.TrimSpace(stdout)
	}
	if detail == "" {
		return runErr.Error()
	}
	return truncateText(detail, 320)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
