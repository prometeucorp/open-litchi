package nodeplugin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

const (
	AuthModeNone      = "none"
	AuthModeAPIKey    = "api_key"
	AuthModeOAuthCopy = "oauth_copy"
)

// AuthConfig controls how runtime-only host Claude credentials are gathered on
// the node host as a Layer 2 fallback before being passed to vm.agent.start.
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

// llmProxyCoversAnthropic reports whether llmProxy routes Anthropic calls
// (either explicitly via Providers.Anthropic or via legacy Enabled with empty Providers).
func llmProxyCoversAnthropic(llmProxy *autoproto.LLMProxyRuntimeConfig) bool {
	if llmProxy == nil || !llmProxy.Enabled {
		return false
	}
	if !llmProxy.Providers.Any() {
		return true
	}
	return llmProxy.Providers.Anthropic
}

// ResolveRunClaudeAuth resolves the ClaudeAuthBundle for a Layer 2 autonomous run.
// Control Plane Vault credentials (CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY)
// and active Anthropic LLMProxy configs always take precedence over node-local
// host credentials so an expired host ~/.claude/.credentials.json never interferes.
func ResolveRunClaudeAuth(
	cfg AuthConfig,
	runtimeEnv map[string]string,
	llmProxy *autoproto.LLMProxyRuntimeConfig,
	explicit *autoproto.ClaudeAuthBundle,
) (*autoproto.ClaudeAuthBundle, error) {
	if llmProxyCoversAnthropic(llmProxy) || HasRuntimeClaudeCredentials(runtimeEnv) {
		return &autoproto.ClaudeAuthBundle{Mode: AuthModeNone}, nil
	}
	if explicit != nil {
		return explicit, nil
	}
	return LoadClaudeAuth(cfg)
}

// LoadClaudeAuth builds a runtime-only ClaudeAuthBundle according to cfg.
// Secret values are never logged or embedded in error messages.
func LoadClaudeAuth(cfg AuthConfig) (*autoproto.ClaudeAuthBundle, error) {
	mode := normalizeAuthMode(cfg.Mode)
	switch mode {
	case AuthModeNone:
		return &autoproto.ClaudeAuthBundle{Mode: AuthModeNone}, nil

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
		return &autoproto.ClaudeAuthBundle{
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

		bundle := &autoproto.ClaudeAuthBundle{Mode: AuthModeOAuthCopy}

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
