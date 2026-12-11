package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

const (
	AuthModeNone      = "none"
	AuthModeAPIKey    = "api_key"
	AuthModeOAuthCopy = "oauth_copy"

	GitAuthModeNone  = "none"
	GitAuthModeGHCLI = "gh_cli"

	defaultGHAuthTimeout = 5 * time.Second
)

// AuthConfig controls how runtime-only Claude credentials are gathered on the host
// before being injected into an ephemeral sandbox via vm.setup.
type AuthConfig struct {
	Mode             string
	AnthropicKeyFile string
	ClaudeHome       string
}

// ValidateAuthMode validates the configured --claude-auth-mode flag.
func ValidateAuthMode(mode string) error {
	switch normalizeAuthMode(mode) {
	case AuthModeNone, AuthModeAPIKey, AuthModeOAuthCopy:
		return nil
	default:
		return fmt.Errorf("unsupported claude-auth-mode %q (expected none, api_key, or oauth_copy)", mode)
	}
}

func normalizeAuthMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return AuthModeNone
	}
	return m
}

// HasRuntimeClaudeCredentials reports whether runtime environment variables
// supplied by the Control Plane already carry Claude credentials (subscription
// OAuth token or API key), which take precedence over host-local fallback auth.
func HasRuntimeClaudeCredentials(env map[string]string) bool {
	if len(env) == 0 {
		return false
	}
	return strings.TrimSpace(env["CLAUDE_CODE_OAUTH_TOKEN"]) != "" ||
		strings.TrimSpace(env["ANTHROPIC_API_KEY"]) != ""
}

// ResolveSessionClaudeAuth resolves the ClaudeAuthBundle for a VM session start
// or resume. Control Plane Vault credentials (CLAUDE_CODE_OAUTH_TOKEN /
// ANTHROPIC_API_KEY) and active LLMProxy sessions always take precedence over
// node-local host credentials so an expired host ~/.claude/.credentials.json
// never interferes inside the VM.
func ResolveSessionClaudeAuth(
	cfg AuthConfig,
	runtimeEnv map[string]string,
	llmProxy *protocol.LLMProxyRuntimeConfig,
	explicit *protocol.ClaudeAuthBundle,
) (*protocol.ClaudeAuthBundle, error) {
	if (llmProxy != nil && llmProxy.Enabled) || HasRuntimeClaudeCredentials(runtimeEnv) {
		return &protocol.ClaudeAuthBundle{Mode: AuthModeNone}, nil
	}
	if explicit != nil {
		return explicit, nil
	}
	return LoadClaudeAuth(cfg)
}

// LoadClaudeAuth builds a runtime-only ClaudeAuthBundle according to cfg.
// Secret values are never logged or embedded in error messages.
func LoadClaudeAuth(cfg AuthConfig) (*protocol.ClaudeAuthBundle, error) {
	mode := normalizeAuthMode(cfg.Mode)
	switch mode {
	case AuthModeNone:
		return &protocol.ClaudeAuthBundle{Mode: AuthModeNone}, nil

	case AuthModeAPIKey:
		var apiKey string
		if keyFile := strings.TrimSpace(cfg.AnthropicKeyFile); keyFile != "" {
			raw, err := os.ReadFile(keyFile)
			if err != nil {
				return nil, fmt.Errorf("read anthropic key file: %w", err)
			}
			apiKey = strings.TrimSpace(string(raw))
		} else {
			apiKey = strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
		}
		if apiKey == "" {
			return nil, errors.New("claude-auth-mode=api_key requires ANTHROPIC_API_KEY or --anthropic-key-file")
		}
		return &protocol.ClaudeAuthBundle{
			Mode:   AuthModeAPIKey,
			APIKey: apiKey,
		}, nil

	case AuthModeOAuthCopy:
		home := strings.TrimSpace(cfg.ClaudeHome)
		if home == "" {
			home = strings.TrimSpace(os.Getenv("HOME"))
		}
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("resolve claude home directory: %w", err)
			}
		}

		bundle := &protocol.ClaudeAuthBundle{Mode: AuthModeOAuthCopy}

		credsPath := filepath.Join(home, ".claude", ".credentials.json")
		if raw, err := os.ReadFile(credsPath); err == nil {
			bundle.CredentialsJSON = string(raw)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read claude oauth credentials file: %w", err)
		}

		claudeJSONPath := filepath.Join(home, ".claude.json")
		if raw, err := os.ReadFile(claudeJSONPath); err == nil {
			bundle.ClaudeJSON = string(raw)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read claude config file: %w", err)
		}

		return bundle, nil

	default:
		return nil, fmt.Errorf("unsupported claude-auth-mode %q (expected none, api_key, or oauth_copy)", cfg.Mode)
	}
}

// GitAuthConfig controls optional fallback Git HTTPS authentication on the node host
// when the Control Plane does not supply a GitToken.
type GitAuthConfig struct {
	Mode    string
	GHBin   string
	Timeout time.Duration
}

// ValidateGitAuthMode validates the configured --git-auth-mode flag.
func ValidateGitAuthMode(mode string) error {
	switch normalizeGitAuthMode(mode) {
	case GitAuthModeNone, GitAuthModeGHCLI:
		return nil
	default:
		return fmt.Errorf("unsupported git-auth-mode %q (expected none or gh_cli)", mode)
	}
}

func normalizeGitAuthMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return GitAuthModeNone
	}
	return m
}

// LoadGitToken obtains a transient Git HTTPS token according to cfg.
// Tokens are never logged or included in returned error messages.
func LoadGitToken(ctx context.Context, cfg GitAuthConfig) (string, error) {
	mode := normalizeGitAuthMode(cfg.Mode)
	switch mode {
	case GitAuthModeNone:
		return "", nil
	case GitAuthModeGHCLI:
		ghBin := strings.TrimSpace(cfg.GHBin)
		if ghBin == "" {
			ghBin = "gh"
		}
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultGHAuthTimeout
		}
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		cmd := exec.CommandContext(runCtx, ghBin, "auth", "token")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			return cmd.Process.Kill()
		}
		cmd.WaitDelay = 200 * time.Millisecond
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			// Never include stdout in error output to guarantee no token leakage.
			detail := strings.TrimSpace(stderr.String())
			if len(detail) > 256 {
				detail = detail[:256]
			}
			if detail != "" {
				return "", fmt.Errorf("gh auth token failed: %w (%s)", err, detail)
			}
			return "", fmt.Errorf("gh auth token failed: %w", err)
		}
		tok := strings.TrimSpace(stdout.String())
		if tok == "" {
			return "", errors.New("gh auth token returned empty token")
		}
		return tok, nil
	default:
		return "", fmt.Errorf("unsupported git-auth-mode %q (expected none or gh_cli)", cfg.Mode)
	}
}
