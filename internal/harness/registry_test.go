package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/harness"
)

func TestNormalizeHarness(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", harness.HarnessClaude},
		{"claude", harness.HarnessClaude},
		{"Claude-Code", harness.HarnessClaude},
		{"claude_code", harness.HarnessClaude},
		{"agy", harness.HarnessAgy},
		{"Antigravity", harness.HarnessAgy},
		{"codex", harness.HarnessCodex},
		{"openai-codex", harness.HarnessCodex},
		{"opencode", harness.HarnessOpenCode},
		{"Open-Code", harness.HarnessOpenCode},
		{"acp", harness.HarnessACP},
		{"agent-client-protocol", harness.HarnessACP},
		{"anthropic_api", harness.HarnessAnthropicAPI},
		{"anthropic", harness.HarnessAnthropicAPI},
		{"openai_api", harness.HarnessOpenAIAPI},
		{"openai", harness.HarnessOpenAIAPI},
		{"gemini_api", harness.HarnessGeminiAPI},
		{"gemini", harness.HarnessGeminiAPI},
		{"custom_driver", "custom_driver"},
	}

	for _, tc := range cases {
		if got := harness.NormalizeHarness(tc.in); got != tc.want {
			t.Errorf("NormalizeHarness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRegistryDetectCLIsACPFallbacksAndVault(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}

	claudeBin := writeNoopExecutable(t, binDir, "claude")
	codexBin := writeNoopExecutable(t, binDir, "codex")
	opencodeBin := writeNoopExecutable(t, binDir, "opencode")
	acpBin := writeNoopExecutable(t, binDir, "custom-acp")

	// Seed host auth for codex and opencode.
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"token":"sk-host"}`), 0o600); err != nil {
		t.Fatalf("write .codex/auth.json: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".local", "share", "opencode"), 0o700); err != nil {
		t.Fatalf("mkdir opencode share: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".local", "share", "opencode", "auth.json"), []byte(`{"provider":"ok"}`), 0o600); err != nil {
		t.Fatalf("write opencode auth.json: %v", err)
	}

	secrets := map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault",
		"ANTHROPIC_API_KEY":       "sk-ant-api-key",
		"OPENAI_API_KEY":          "sk-openai-key",
		"GEMINI_API_KEY":          "AIza-gemini-key",
		"LITCHI_ACP_CMD":          acpBin + " --stdio",
	}

	reg := harness.NewRegistry(func(key string) (string, bool) {
		v, ok := secrets[key]
		return v, ok
	})
	reg.HomeDir = home
	reg.DisableHostPath = true
	reg.BinaryPaths = map[string]string{
		harness.HarnessAgy:      "", // Not installed -> falls back to gemini_api
		harness.HarnessClaude:   claudeBin,
		harness.HarnessCodex:    codexBin,
		harness.HarnessOpenCode: opencodeBin,
	}

	statuses := reg.Detect(context.Background())
	byID := make(map[string]harness.Status, len(statuses))
	for _, st := range statuses {
		byID[st.ID] = st
	}

	// 1. agy: binary absent, but GEMINI_API_KEY in Vault -> Ready via http-api fallback!
	agySt, ok := byID[harness.HarnessAgy]
	if !ok || agySt.Installed || !agySt.Ready || agySt.Protocol != "http-api" || agySt.AuthSource != "vault:GEMINI_API_KEY" {
		t.Fatalf("unexpected agy status: %+v", agySt)
	}

	// 2. claude: installed + vault:CLAUDE_CODE_OAUTH_TOKEN
	claudeSt, ok := byID[harness.HarnessClaude]
	if !ok || !claudeSt.Installed || !claudeSt.Ready || claudeSt.Protocol != "stream-json" || claudeSt.BinaryPath != claudeBin {
		t.Fatalf("unexpected claude status: %+v", claudeSt)
	}

	// 3. codex: installed + vault:OPENAI_API_KEY (or host auth)
	codexSt, ok := byID[harness.HarnessCodex]
	if !ok || !codexSt.Installed || !codexSt.Ready || codexSt.Protocol != "app-server" {
		t.Fatalf("unexpected codex status: %+v", codexSt)
	}

	// 4. opencode: installed + ready
	ocSt, ok := byID[harness.HarnessOpenCode]
	if !ok || !ocSt.Installed || !ocSt.Ready || ocSt.Protocol != "exec-json" {
		t.Fatalf("unexpected opencode status: %+v", ocSt)
	}

	// 5. acp: configured via LITCHI_ACP_CMD
	acpSt, ok := byID[harness.HarnessACP]
	if !ok || !acpSt.Installed || !acpSt.Ready || acpSt.Protocol != "acp" || acpSt.BinaryPath != acpBin {
		t.Fatalf("unexpected acp status: %+v", acpSt)
	}

	// 6. API fallbacks present when keys exist.
	for _, apiID := range []string{harness.HarnessAnthropicAPI, harness.HarnessOpenAIAPI, harness.HarnessGeminiAPI} {
		st, exists := byID[apiID]
		if !exists || !st.Ready || st.Protocol != "http-api" {
			t.Fatalf("expected %s to be ready with http-api protocol, got: %+v (exists=%v)", apiID, st, exists)
		}
	}
}

func writeNoopExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestRegistryErrorPathsAutoSelectAndExplicitACPSubcommands(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")

	emptyReg := harness.NewRegistry(nil)
	emptyReg.HomeDir = home
	emptyReg.DisableHostPath = true

	// Missing binaries & credentials
	for _, h := range []string{harness.HarnessClaude, harness.HarnessCodex, harness.HarnessOpenCode, harness.HarnessAgy, harness.HarnessACP} {
		if _, err := emptyReg.StartSession(context.Background(), harness.SessionConfig{Harness: h}); err == nil {
			t.Fatalf("expected ErrHarnessNotInstalled for %s", h)
		}
	}
	for _, apiH := range []string{harness.HarnessAnthropicAPI, harness.HarnessOpenAIAPI, harness.HarnessGeminiAPI} {
		if _, err := emptyReg.StartSession(context.Background(), harness.SessionConfig{Harness: apiH}); err == nil {
			t.Fatalf("expected ErrMissingCredentials for %s", apiH)
		}
	}
	if _, err := emptyReg.StartSession(context.Background(), harness.SessionConfig{Harness: "nonexistent_driver"}); err == nil {
		t.Fatal("expected ErrUnsupportedHarness")
	}

	// Explicit "opencode acp" and "agy acp" modes + session/load ResumeRef + auto-created Workdir cleanup
	argsLog := filepath.Join(tmp, "acp-subcmd-args.log")
	acpHelper := writeHelperScript(t, tmp, "mock-multi-acp", "acp", map[string]string{
		"HARNESS_ARGS_LOG": argsLog,
	})

	acpReg := harness.NewRegistry(nil)
	acpReg.HomeDir = home
	acpReg.DisableHostPath = true
	acpReg.BinaryPaths = map[string]string{
		harness.HarnessOpenCode: acpHelper,
		harness.HarnessAgy:      acpHelper,
	}

	for _, subMode := range []string{"opencode acp", "agy acp"} {
		sess, err := acpReg.StartSession(context.Background(), harness.SessionConfig{
			Harness:   subMode,
			ResumeRef: "resumed-acp-123",
			MCPServers: []harness.MCPServerConfig{
				{
					Name:    "stdio_helper",
					Command: "node",
					Args:    []string{"server.js"},
					Env:     map[string]string{"MODE": "test"},
				},
			},
		})
		if err != nil {
			t.Fatalf("StartSession(%s): %v", subMode, err)
		}
		if sess.ExternalID() != "resumed-acp-123" {
			t.Fatalf("expected resumed ExternalID=resumed-acp-123, got %q", sess.ExternalID())
		}
		if err := sess.SendTurn(context.Background(), "hello"); err != nil {
			t.Fatalf("SendTurn(%s): %v", subMode, err)
		}
		if err := sess.Close(context.Background()); err != nil {
			t.Fatalf("Close(%s): %v", subMode, err)
		}
		if err := sess.SendTurn(context.Background(), "after close"); err == nil {
			t.Fatalf("expected ErrSessionClosed after Close() on %s", subMode)
		}
	}
}
