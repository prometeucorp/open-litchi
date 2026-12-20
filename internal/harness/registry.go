package harness

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const defaultHTTPTimeout = 120 * time.Second

// Registry discovers installed coding-agent harnesses on the host and starts
// isolated multi-turn streaming sessions.
type Registry struct {
	LookupSecret     func(key string) (string, bool)
	BinaryPaths      map[string]string
	HomeDir          string
	DisableHostPath  bool
	HTTPClient       *http.Client
	AnthropicBaseURL string
	OpenAIBaseURL    string
	GeminiBaseURL    string
	ACPCommand       string
	ACPArgs          []string
}

// NewRegistry creates a Registry wired to an optional Vault/secret lookup callback.
func NewRegistry(lookupSecret func(key string) (string, bool)) *Registry {
	return &Registry{
		LookupSecret: lookupSecret,
		HTTPClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
	}
}

// Detect inspects the host and optional Vault secret lookup callback to report
// installation and authentication readiness across CLI agents, ACP, and HTTP APIs.
func (r *Registry) Detect(_ context.Context) []Status {
	home := r.resolveHomeDir()

	statuses := []Status{
		r.detectAgyStatus(home),
		r.detectClaudeStatus(home),
		r.detectCodexStatus(home),
		r.detectOpenCodeStatus(home),
	}

	if acpStatus, ok := r.detectACPStatus(home); ok {
		statuses = append(statuses, acpStatus)
	}

	if authSrc := r.detectSecretOrEnvSource("ANTHROPIC_API_KEY"); authSrc != "" {
		statuses = append(statuses, Status{
			ID:         HarnessAnthropicAPI,
			Label:      "Anthropic API",
			Protocol:   "http-api",
			Installed:  true,
			AuthSource: authSrc,
			Ready:      true,
			Models:     []string{"claude-sonnet-4-20250514", "claude-opus-4-20250514"},
		})
	}
	if authSrc := r.detectSecretOrEnvSource("OPENAI_API_KEY"); authSrc != "" {
		statuses = append(statuses, Status{
			ID:         HarnessOpenAIAPI,
			Label:      "OpenAI API",
			Protocol:   "http-api",
			Installed:  true,
			AuthSource: authSrc,
			Ready:      true,
			Models:     []string{"gpt-4.1", "o3", "gpt-4o"},
		})
	}
	if authSrc := r.detectSecretOrEnvSource("GEMINI_API_KEY", "GOOGLE_API_KEY"); authSrc != "" {
		statuses = append(statuses, Status{
			ID:         HarnessGeminiAPI,
			Label:      "Google Gemini API",
			Protocol:   "http-api",
			Installed:  true,
			AuthSource: authSrc,
			Ready:      true,
			Models:     []string{"gemini-2.5-flash", "gemini-2.5-pro"},
		})
	}

	return statuses
}

// StartSession launches a host-safe multi-turn streaming session for the requested harness.
func (r *Registry) StartSession(ctx context.Context, cfg SessionConfig) (Session, error) {
	if r == nil {
		r = NewRegistry(cfg.LookupSecret)
	}

	rawHarness := strings.TrimSpace(cfg.Harness)
	if rawHarness == "" {
		for _, st := range r.Detect(ctx) {
			if st.Ready {
				rawHarness = st.ID
				break
			}
		}
	}

	lowerRaw := strings.ToLower(rawHarness)
	switch lowerRaw {
	case "opencode acp", "opencode-acp", "opencode_acp":
		bin, err := r.resolveBinary(HarnessOpenCode, r.resolveHomeDir())
		if err != nil {
			return nil, err
		}
		return r.startACPSession(ctx, cfg, bin, []string{"acp"}, HarnessOpenCode)
	case "agy acp", "agy-acp", "agy_acp", "antigravity acp", "antigravity-acp":
		bin, err := r.resolveBinary(HarnessAgy, r.resolveHomeDir())
		if err != nil {
			return nil, err
		}
		return r.startACPSession(ctx, cfg, bin, []string{"acp"}, HarnessAgy)
	}

	h := NormalizeHarness(rawHarness)
	switch h {
	case HarnessACP:
		return r.startACPSession(ctx, cfg, "", nil, HarnessACP)
	case HarnessClaude:
		return r.startClaudeSession(ctx, cfg)
	case HarnessAgy:
		return r.startAgySession(ctx, cfg)
	case HarnessCodex:
		return r.startCodexSession(ctx, cfg)
	case HarnessOpenCode:
		return r.startOpenCodeSession(ctx, cfg)
	case HarnessAnthropicAPI, HarnessOpenAIAPI, HarnessGeminiAPI:
		return r.startHTTPAPISession(ctx, h, cfg)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedHarness, cfg.Harness)
	}
}

func (r *Registry) detectAgyStatus(home string) Status {
	bin, _ := r.resolveBinary(HarnessAgy, home)
	installed := bin != ""
	geminiKeySource := r.detectSecretOrEnvSource("GEMINI_API_KEY", "GOOGLE_API_KEY")
	authSource := geminiKeySource
	if authSource == "" {
		authSource = r.detectSecretOrEnvSource("GOOGLE_APPLICATION_CREDENTIALS_JSON")
	}
	if authSource == "" && (r == nil || !r.DisableHostPath) {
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
	ready := (installed && authSource != "") || geminiKeySource != ""
	protocol := "stream-json"
	models := []string{"gemini-4-neon-high", "gemini-4-carbon-high", "gemini-4-hydrogen-high"}
	if !installed && geminiKeySource != "" {
		protocol = "http-api"
		models = []string{"gemini-2.5-pro", "gemini-2.5-flash"}
	} else if authSource == geminiKeySource && geminiKeySource != "" {
		models = []string{"gemini-2.5-pro", "gemini-2.5-flash"}
	}
	return Status{
		ID:         HarnessAgy,
		Label:      "Google Antigravity",
		Protocol:   protocol,
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      ready,
		Models:     models,
	}
}

func (r *Registry) detectClaudeStatus(home string) Status {
	bin, _ := r.resolveBinary(HarnessClaude, home)
	installed := bin != ""
	authSource := r.detectSecretOrEnvSource("CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN")
	if authSource == "" && home != "" {
		if fileOrNonEmptyDirExists(filepath.Join(home, ".claude", ".credentials.json")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".claude.json")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".claude")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".config", "claude")) {
			authSource = "host:~/.claude"
		}
	}
	return Status{
		ID:         HarnessClaude,
		Label:      "Claude Code",
		Protocol:   "stream-json",
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      installed && authSource != "",
		Models:     []string{"claude-sonnet-4-20250514", "claude-opus-4-20250514"},
	}
}

func (r *Registry) detectCodexStatus(home string) Status {
	bin, _ := r.resolveBinary(HarnessCodex, home)
	installed := bin != ""
	authSource := r.detectSecretOrEnvSource("CODEX_AUTH_JSON", "OPENAI_API_KEY")
	if authSource == "" {
		if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" && (r == nil || !r.DisableHostPath) {
			if fileExists(filepath.Join(codexHome, "auth.json")) {
				authSource = "host:$CODEX_HOME/auth.json"
			}
		}
		if authSource == "" && home != "" && fileExists(filepath.Join(home, ".codex", "auth.json")) {
			authSource = "host:~/.codex/auth.json"
		}
	}
	return Status{
		ID:         HarnessCodex,
		Label:      "OpenAI Codex",
		Protocol:   "app-server",
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      installed && authSource != "",
		Models:     []string{"gpt-5-codex", "o3", "gpt-4.1"},
	}
}

func (r *Registry) detectOpenCodeStatus(home string) Status {
	bin, _ := r.resolveBinary(HarnessOpenCode, home)
	installed := bin != ""
	authSource := r.detectSecretOrEnvSource(
		"OPENCODE_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"OPENROUTER_API_KEY",
	)
	if authSource == "" && home != "" {
		if fileExists(filepath.Join(home, ".local", "share", "opencode", "auth.json")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".config", "opencode")) ||
			fileOrNonEmptyDirExists(filepath.Join(home, ".opencode")) {
			authSource = "host:~/.local/share/opencode"
		}
	}
	return Status{
		ID:         HarnessOpenCode,
		Label:      "OpenCode",
		Protocol:   "exec-json",
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSource,
		Ready:      installed && authSource != "",
		Models:     []string{"anthropic/claude-sonnet-4-20250514", "openai/gpt-4.1", "google/gemini-2.5-pro"},
	}
}

func (r *Registry) detectACPStatus(home string) (Status, bool) {
	bin, _, authSrc, configured, err := r.resolveACPCommand(SessionConfig{}, home)
	if !configured {
		return Status{}, false
	}
	installed := err == nil && bin != ""
	return Status{
		ID:         HarnessACP,
		Label:      "ACP Agent",
		Protocol:   "acp",
		Installed:  installed,
		BinaryPath: bin,
		AuthSource: authSrc,
		Ready:      installed,
	}, true
}

func (r *Registry) resolveACPCommand(cfg SessionConfig, home string) (bin string, args []string, authSource string, configured bool, err error) {
	if r != nil && len(r.BinaryPaths) > 0 {
		if explicit, ok := r.BinaryPaths[HarnessACP]; ok {
			p := strings.TrimSpace(explicit)
			if p == "" {
				return "", nil, "", true, fmt.Errorf("%w: %s", ErrHarnessNotInstalled, HarnessACP)
			}
			cmdBin, cmdArgs := splitCommandLine(p)
			resolved, rErr := r.resolveCommandExecutable(cmdBin, home)
			if rErr != nil {
				return "", nil, "config:BinaryPaths", true, rErr
			}
			return resolved, append(cmdArgs, r.ACPArgs...), "config:BinaryPaths", true, nil
		}
	}

	if r != nil && strings.TrimSpace(r.ACPCommand) != "" {
		cmdBin, cmdArgs := splitCommandLine(r.ACPCommand)
		resolved, rErr := r.resolveCommandExecutable(cmdBin, home)
		if rErr != nil {
			return "", nil, "config:ACPCommand", true, rErr
		}
		return resolved, append(cmdArgs, r.ACPArgs...), "config:ACPCommand", true, nil
	}

	var rawSpec string
	if v := strings.TrimSpace(cfg.EnvOverrides["LITCHI_ACP_CMD"]); v != "" {
		rawSpec = v
		authSource = "override:LITCHI_ACP_CMD"
	} else if cfg.LookupSecret != nil {
		if v, ok := cfg.LookupSecret("LITCHI_ACP_CMD"); ok && strings.TrimSpace(v) != "" {
			rawSpec = strings.TrimSpace(v)
			authSource = "vault:LITCHI_ACP_CMD"
		}
	}
	if rawSpec == "" && r != nil && r.LookupSecret != nil {
		if v, ok := r.LookupSecret("LITCHI_ACP_CMD"); ok && strings.TrimSpace(v) != "" {
			rawSpec = strings.TrimSpace(v)
			authSource = "vault:LITCHI_ACP_CMD"
		}
	}
	if rawSpec == "" && (r == nil || !r.DisableHostPath) {
		if v := strings.TrimSpace(os.Getenv("LITCHI_ACP_CMD")); v != "" {
			rawSpec = v
			authSource = "env:LITCHI_ACP_CMD"
		}
	}

	if rawSpec == "" {
		return "", nil, "", false, fmt.Errorf("%w: %s (set LITCHI_ACP_CMD)", ErrHarnessNotInstalled, HarnessACP)
	}

	cmdBin, cmdArgs := splitCommandLine(rawSpec)
	resolved, rErr := r.resolveCommandExecutable(cmdBin, home)
	if rErr != nil {
		return "", nil, authSource, true, rErr
	}
	return resolved, cmdArgs, authSource, true, nil
}

func (r *Registry) resolveCommandExecutable(cmdBin, home string) (string, error) {
	cmdBin = strings.TrimSpace(cmdBin)
	if cmdBin == "" {
		return "", fmt.Errorf("%w: empty command", ErrHarnessNotInstalled)
	}
	if filepath.IsAbs(cmdBin) || strings.ContainsRune(cmdBin, filepath.Separator) {
		if fileExists(cmdBin) {
			return cmdBin, nil
		}
		return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, cmdBin)
	}
	if resolved, err := r.resolveBinary(cmdBin, home); err == nil && resolved != "" {
		return resolved, nil
	}
	if r == nil || !r.DisableHostPath {
		if found, err := exec.LookPath(cmdBin); err == nil && found != "" && fileExists(found) {
			return found, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, cmdBin)
}

func splitCommandLine(spec string) (bin string, args []string) {
	var tokens []string
	var cur strings.Builder
	var quote rune
	escaped := false

	for _, ch := range strings.TrimSpace(spec) {
		if escaped {
			cur.WriteRune(ch)
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteRune(ch)
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' {
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteRune(ch)
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	if len(tokens) == 0 {
		return "", nil
	}
	return tokens[0], tokens[1:]
}

func (r *Registry) detectSecretOrEnvSource(keys ...string) string {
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

func (r *Registry) resolveSessionSecret(cfg SessionConfig, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(cfg.EnvOverrides[key]); v != "" {
			return v
		}
		if cfg.LookupSecret != nil {
			if v, ok := cfg.LookupSecret(key); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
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
	}
	return ""
}

func (r *Registry) resolveHomeDir() string {
	if r != nil && strings.TrimSpace(r.HomeDir) != "" {
		return strings.TrimSpace(r.HomeDir)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func (r *Registry) resolveBinary(harnessName, home string) (string, error) {
	if r != nil && len(r.BinaryPaths) > 0 {
		if explicit, ok := r.BinaryPaths[harnessName]; ok {
			p := strings.TrimSpace(explicit)
			if p == "" {
				return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, harnessName)
			}
			if fileExists(p) {
				return p, nil
			}
			return "", fmt.Errorf("%w: %s (%s)", ErrHarnessNotInstalled, harnessName, p)
		}
	}

	if r != nil && r.DisableHostPath {
		return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, harnessName)
	}

	var envVar string
	switch harnessName {
	case HarnessClaude:
		envVar = "LITCHI_CLAUDE_BIN"
	case HarnessCodex:
		envVar = "LITCHI_CODEX_BIN"
	case HarnessAgy:
		envVar = "LITCHI_AGY_BIN"
	case HarnessOpenCode:
		envVar = "LITCHI_OPENCODE_BIN"
	}
	if envVar != "" {
		if envBin := strings.TrimSpace(os.Getenv(envVar)); envBin != "" && fileExists(envBin) {
			return envBin, nil
		}
	}

	if found, err := exec.LookPath(harnessName); err == nil && found != "" && fileExists(found) {
		return found, nil
	}

	candidates := []string{
		filepath.Join("/opt/homebrew/bin", harnessName),
		filepath.Join("/usr/local/bin", harnessName),
	}
	if home != "" {
		localCands := []string{
			filepath.Join(home, ".local", "bin", harnessName),
			filepath.Join(home, ".bun", "bin", harnessName),
			filepath.Join(home, ".npm-global", "bin", harnessName),
		}
		switch harnessName {
		case HarnessClaude:
			localCands = append(localCands,
				filepath.Join(home, ".claude", "local", "claude"),
				filepath.Join(home, ".claude", "local", "node_modules", ".bin", "claude"),
			)
		case HarnessAgy:
			localCands = append(localCands, filepath.Join(home, ".antigravity", "bin", "agy"))
		case HarnessOpenCode:
			localCands = append(localCands, filepath.Join(home, ".opencode", "bin", "opencode"))
		}
		candidates = append(localCands, candidates...)
	}

	for _, cand := range candidates {
		if fileExists(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrHarnessNotInstalled, harnessName)
}

func (r *Registry) httpClient() *http.Client {
	if r != nil && r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}
