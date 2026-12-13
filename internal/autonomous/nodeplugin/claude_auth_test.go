package nodeplugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

func TestValidateAuthMode(t *testing.T) {
	for _, m := range []string{"", "none", "NONE", "api_key", "oauth_copy", " OAUTH_COPY "} {
		if err := ValidateAuthMode(m); err != nil {
			t.Fatalf("ValidateAuthMode(%q) unexpected error: %v", m, err)
		}
	}
	if err := ValidateAuthMode("invalid"); err == nil {
		t.Fatal("expected error for invalid claude-auth-mode")
	}
}

func TestResolveRunClaudeAuthPrecedenceAndPerProviderIsolation(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"host-oauth-token"}}`), 0o600); err != nil {
		t.Fatalf("write host credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"host@example.com"}}`), 0o600); err != nil {
		t.Fatalf("write host claude.json: %v", err)
	}

	cfg := AuthConfig{
		Mode:       AuthModeOAuthCopy,
		ClaudeHome: home,
	}

	// 1. CLAUDE_CODE_OAUTH_TOKEN in runtime env skips host oauth_copy.
	b, err := ResolveRunClaudeAuth(cfg, map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault-token",
	}, nil, nil)
	if err != nil {
		t.Fatalf("ResolveRunClaudeAuth(oauth token): %v", err)
	}
	if b.Mode != AuthModeNone || b.CredentialsJSON != "" || b.ClaudeJSON != "" || b.APIKey != "" {
		t.Fatalf("expected oauth_copy skipped when CLAUDE_CODE_OAUTH_TOKEN set, got %+v", b)
	}

	// 2. ANTHROPIC_API_KEY in runtime env skips host oauth_copy.
	b, err = ResolveRunClaudeAuth(cfg, map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-api03-vault-key",
	}, nil, nil)
	if err != nil {
		t.Fatalf("ResolveRunClaudeAuth(api key): %v", err)
	}
	if b.Mode != AuthModeNone || b.CredentialsJSON != "" || b.ClaudeJSON != "" {
		t.Fatalf("expected oauth_copy skipped when ANTHROPIC_API_KEY set, got %+v", b)
	}

	// 3. Enabled LLMProxy with Anthropic (or legacy empty Providers) skips host oauth_copy.
	b, err = ResolveRunClaudeAuth(cfg, nil, &autoproto.LLMProxyRuntimeConfig{
		Enabled:   true,
		Token:     "litchi-llm-123",
		Providers: autoproto.LLMProxyProviders{Anthropic: true},
	}, nil)
	if err != nil {
		t.Fatalf("ResolveRunClaudeAuth(llm proxy anthropic): %v", err)
	}
	if b.Mode != AuthModeNone || b.CredentialsJSON != "" {
		t.Fatalf("expected oauth_copy skipped when Anthropic LLMProxy enabled, got %+v", b)
	}

	// 4. Per-provider isolation: LLMProxy enabled ONLY for OpenAI (Anthropic=false) still allows host Claude fallback!
	b, err = ResolveRunClaudeAuth(cfg, nil, &autoproto.LLMProxyRuntimeConfig{
		Enabled:   true,
		Token:     "litchi-llm-openai-only",
		Providers: autoproto.LLMProxyProviders{OpenAI: true},
	}, nil)
	if err != nil {
		t.Fatalf("ResolveRunClaudeAuth(llm proxy openai-only): %v", err)
	}
	if b.Mode != AuthModeOAuthCopy || !strings.Contains(b.CredentialsJSON, "host-oauth-token") {
		t.Fatalf("expected host Claude fallback when LLMProxy is OpenAI-only, got %+v", b)
	}

	// 5. Empty/whitespace runtime env and nil LLMProxy falls back to host oauth_copy.
	b, err = ResolveRunClaudeAuth(cfg, map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "   ",
		"UNRELATED":               "val",
	}, nil, nil)
	if err != nil {
		t.Fatalf("ResolveRunClaudeAuth(fallback): %v", err)
	}
	if b.Mode != AuthModeOAuthCopy || !strings.Contains(b.CredentialsJSON, "host-oauth-token") || !strings.Contains(b.ClaudeJSON, "host@example.com") {
		t.Fatalf("expected host oauth_copy fallback, got %+v", b)
	}
}
