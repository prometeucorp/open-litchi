package node

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/hashicorp/yamux"
)

func TestGitAuthModes(t *testing.T) {
	// Valid modes
	for _, m := range []string{"", "none", "NONE", "gh_cli", " GH_CLI "} {
		if err := ValidateGitAuthMode(m); err != nil {
			t.Fatalf("ValidateGitAuthMode(%q) unexpected error: %v", m, err)
		}
	}
	if err := ValidateGitAuthMode("ssh_agent"); err == nil {
		t.Fatal("expected error for invalid git-auth-mode")
	}

	ctx := context.Background()

	// none mode returns empty token without running gh.
	tok, err := LoadGitToken(ctx, GitAuthConfig{Mode: GitAuthModeNone, GHBin: "/nonexistent/gh"})
	if err != nil || tok != "" {
		t.Fatalf("LoadGitToken(none) = (%q, %v), want (\"\", nil)", tok, err)
	}

	// gh_cli mode with fake gh binary returning a token.
	tmp := t.TempDir()
	fakeGH := filepath.Join(tmp, "gh")
	script := "#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"token\" ]; then\n  printf '  gho_fake_host_token_12345\\n'\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(fakeGH, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	tok, err = LoadGitToken(ctx, GitAuthConfig{Mode: GitAuthModeGHCLI, GHBin: fakeGH})
	if err != nil {
		t.Fatalf("LoadGitToken(gh_cli) unexpected error: %v", err)
	}
	if tok != "gho_fake_host_token_12345" {
		t.Fatalf("LoadGitToken(gh_cli) = %q, want gho_fake_host_token_12345", tok)
	}

	// gh_cli failing must never leak stdout into returned error.
	failingGH := filepath.Join(tmp, "gh-fail")
	failScript := "#!/bin/sh\nprintf 'LEAKED_STDOUT_TOKEN_999\\n'\nprintf 'not logged into any hosts\\n' >&2\nexit 1\n"
	if err := os.WriteFile(failingGH, []byte(failScript), 0o755); err != nil {
		t.Fatalf("write failing gh: %v", err)
	}
	if _, err := LoadGitToken(ctx, GitAuthConfig{Mode: GitAuthModeGHCLI, GHBin: failingGH}); err == nil {
		t.Fatal("expected error from failing gh")
	} else {
		if strings.Contains(err.Error(), "LEAKED_STDOUT_TOKEN_999") {
			t.Fatalf("SECURITY VIOLATION: stdout leaked into error: %v", err)
		}
		if !strings.Contains(err.Error(), "not logged into any hosts") {
			t.Fatalf("expected stderr detail in error, got: %v", err)
		}
	}

	// gh_cli returning empty stdout must fail.
	emptyGH := filepath.Join(tmp, "gh-empty")
	if err := os.WriteFile(emptyGH, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write empty gh: %v", err)
	}
	if _, err := LoadGitToken(ctx, GitAuthConfig{Mode: GitAuthModeGHCLI, GHBin: emptyGH}); err == nil {
		t.Fatal("expected error for empty gh auth token output")
	}

	// gh_cli timeout must cancel cleanly.
	slowGH := filepath.Join(tmp, "gh-slow")
	if err := os.WriteFile(slowGH, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatalf("write slow gh: %v", err)
	}
	start := time.Now()
	if _, err := LoadGitToken(ctx, GitAuthConfig{Mode: GitAuthModeGHCLI, GHBin: slowGH, Timeout: 150 * time.Millisecond}); err == nil {
		t.Fatal("expected timeout error from slow gh")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected quick timeout, took %s", elapsed)
	}
}

func TestResolveSessionClaudeAuthPrecedence(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"expired-host-token"}}`), 0o600); err != nil {
		t.Fatalf("write host credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"host@example.com"}}`), 0o600); err != nil {
		t.Fatalf("write host claude.json: %v", err)
	}

	cfg := AuthConfig{
		Mode:       AuthModeOAuthCopy,
		ClaudeHome: home,
	}

	// 1. CLAUDE_CODE_OAUTH_TOKEN in runtime env must skip host oauth_copy.
	b, err := ResolveSessionClaudeAuth(cfg, map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault-token",
	}, nil, nil)
	if err != nil {
		t.Fatalf("ResolveSessionClaudeAuth(oauth token): %v", err)
	}
	if b.Mode != AuthModeNone || b.CredentialsJSON != "" || b.ClaudeJSON != "" || b.APIKey != "" {
		t.Fatalf("expected oauth_copy skipped when CLAUDE_CODE_OAUTH_TOKEN is set, got %+v", b)
	}

	// 2. ANTHROPIC_API_KEY in runtime env must skip host oauth_copy.
	b, err = ResolveSessionClaudeAuth(cfg, map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-api03-vault-key",
	}, nil, nil)
	if err != nil {
		t.Fatalf("ResolveSessionClaudeAuth(api key): %v", err)
	}
	if b.Mode != AuthModeNone || b.CredentialsJSON != "" || b.ClaudeJSON != "" {
		t.Fatalf("expected oauth_copy skipped when ANTHROPIC_API_KEY is set, got %+v", b)
	}

	// 3. Enabled LLMProxy must skip host oauth_copy.
	b, err = ResolveSessionClaudeAuth(cfg, nil, &protocol.LLMProxyRuntimeConfig{Enabled: true, Token: "litchi-llm-123"}, nil)
	if err != nil {
		t.Fatalf("ResolveSessionClaudeAuth(llm proxy): %v", err)
	}
	if b.Mode != AuthModeNone || b.CredentialsJSON != "" || b.ClaudeJSON != "" {
		t.Fatalf("expected oauth_copy skipped when LLMProxy enabled, got %+v", b)
	}

	// 4. Empty/whitespace runtime env and disabled LLMProxy falls back to host oauth_copy.
	b, err = ResolveSessionClaudeAuth(cfg, map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "   ",
		"UNRELATED":               "val",
	}, nil, nil)
	if err != nil {
		t.Fatalf("ResolveSessionClaudeAuth(fallback): %v", err)
	}
	if b.Mode != AuthModeOAuthCopy || !strings.Contains(b.CredentialsJSON, "expired-host-token") || !strings.Contains(b.ClaudeJSON, "host@example.com") {
		t.Fatalf("expected host oauth_copy fallback when no runtime creds, got %+v", b)
	}
}

type fakeAuthDriver struct {
	mu      sync.Mutex
	setups  []protocol.VMSetupParams
	resumes []protocol.SessionResumeParams
	t       *testing.T
}

func (f *fakeAuthDriver) Name() string { return "fake" }
func (f *fakeAuthDriver) HostInfo(context.Context) (*protocol.NodeCapabilities, error) {
	return &protocol.NodeCapabilities{Driver: "fake", CPUCores: 4, MemoryTotalMB: 8192, MemoryFreeMB: 4096}, nil
}
func (f *fakeAuthDriver) Create(context.Context, sandbox.CreateSpec) error                     { return nil }
func (f *fakeAuthDriver) CreateFromSnapshot(context.Context, sandbox.CreateSpec, string) error { return nil }
func (f *fakeAuthDriver) CreateSnapshot(context.Context, string, string) error                 { return nil }
func (f *fakeAuthDriver) DeleteSnapshot(context.Context, string, string) error                 { return nil }
func (f *fakeAuthDriver) Start(context.Context, string) error                                  { return nil }
func (f *fakeAuthDriver) Stop(context.Context, string, bool) error                             { return nil }
func (f *fakeAuthDriver) Hibernate(context.Context, string) error                              { return nil }
func (f *fakeAuthDriver) Resume(context.Context, string) error                                 { return nil }
func (f *fakeAuthDriver) Delete(context.Context, string) error                                 { return nil }
func (f *fakeAuthDriver) WaitReady(context.Context, string, time.Duration) error               { return nil }
func (f *fakeAuthDriver) ListManaged(context.Context) ([]string, error)                        { return nil, nil }

func (f *fakeAuthDriver) OpenBridge(ctx context.Context, _ string) (io.ReadWriteCloser, error) {
	clientConn, serverConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		vmMux, err := yamux.Server(serverConn, protocol.YamuxConfig())
		if err != nil {
			return
		}
		defer vmMux.Close()
		go func() {
			<-ctx.Done()
			_ = vmMux.Close()
		}()
		stream, err := vmMux.AcceptStream()
		if err != nil {
			return
		}
		defer stream.Close()
		if _, err := protocol.ReadStreamHeader(stream); err != nil {
			return
		}
		rpc := protocol.NewRPCConn(stream)
		rpc.Handle("vm.health", func(context.Context, json.RawMessage) (any, error) {
			return protocol.VMHealthResult{OK: true}, nil
		})
		rpc.Handle("vm.setup", func(_ context.Context, raw json.RawMessage) (any, error) {
			var p protocol.VMSetupParams
			_ = json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.setups = append(f.setups, p)
			f.mu.Unlock()
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle("vm.agent.start", func(context.Context, json.RawMessage) (any, error) {
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle("vm.agent.stop", func(context.Context, json.RawMessage) (any, error) {
			return map[string]bool{"ok": true}, nil
		})
		rpc.Handle("vm.resume", func(_ context.Context, raw json.RawMessage) (any, error) {
			var p protocol.SessionResumeParams
			_ = json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.resumes = append(f.resumes, p)
			f.mu.Unlock()
			return map[string]bool{"ok": true}, nil
		})
		_ = rpc.Serve()
	}()
	return clientConn, nil
}

func TestDaemonSkipsHostOAuthCopyWhenRuntimeTokenPresent(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"expired-host-creds"}}`), 0o600); err != nil {
		t.Fatalf("write host credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"host@dell"}}`), 0o600); err != nil {
		t.Fatalf("write host claude.json: %v", err)
	}

	drv := &fakeAuthDriver{t: t}
	d := New(Config{
		NodeID:         "test-node",
		NodeName:       "test-node",
		Driver:         drv,
		ClaudeAuthMode: AuthModeOAuthCopy,
		ClaudeHome:     home,
	})
	t.Cleanup(d.closeAllSessionBridges)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Start with CLAUDE_CODE_OAUTH_TOKEN in Env -> must skip host oauth_copy.
	startRaw, _ := json.Marshal(protocol.SessionStartParams{
		SessionID: "sess-vault-oauth",
		Prompt:    "hello",
		Env: map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault-123",
		},
	})
	if _, err := d.handleSessionStart(ctx, startRaw); err != nil {
		t.Fatalf("handleSessionStart(oauth token): %v", err)
	}

	// 2. Hibernate then Resume with CLAUDE_CODE_OAUTH_TOKEN in RuntimeEnv -> must skip host oauth_copy.
	hibRaw, _ := json.Marshal(protocol.SessionHibernateParams{SessionID: "sess-vault-oauth"})
	if _, err := d.handleSessionHibernate(ctx, hibRaw); err != nil {
		t.Fatalf("handleSessionHibernate: %v", err)
	}
	resumeRaw, _ := json.Marshal(protocol.SessionResumeParams{
		SessionID: "sess-vault-oauth",
		RuntimeEnv: map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault-resumed",
		},
	})
	if _, err := d.handleSessionResume(ctx, resumeRaw); err != nil {
		t.Fatalf("handleSessionResume(oauth token): %v", err)
	}

	// 3. Start with ANTHROPIC_API_KEY in Env -> must skip host oauth_copy.
	startKeyRaw, _ := json.Marshal(protocol.SessionStartParams{
		SessionID: "sess-vault-apikey",
		Prompt:    "hello",
		Env: map[string]string{
			"ANTHROPIC_API_KEY": "sk-ant-api03-vault-456",
		},
	})
	if _, err := d.handleSessionStart(ctx, startKeyRaw); err != nil {
		t.Fatalf("handleSessionStart(api key): %v", err)
	}

	// 4. Start with NO runtime Claude creds -> must fall back to host oauth_copy.
	startFallbackRaw, _ := json.Marshal(protocol.SessionStartParams{
		SessionID: "sess-host-fallback",
		Prompt:    "hello",
	})
	if _, err := d.handleSessionStart(ctx, startFallbackRaw); err != nil {
		t.Fatalf("handleSessionStart(fallback): %v", err)
	}

	drv.mu.Lock()
	defer drv.mu.Unlock()

	if len(drv.setups) != 3 {
		t.Fatalf("expected 3 vm.setup calls, got %d", len(drv.setups))
	}
	// Setup 0: CLAUDE_CODE_OAUTH_TOKEN present -> oauth_copy skipped.
	s0 := drv.setups[0]
	if s0.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-vault-123" {
		t.Fatalf("setup[0] missing CLAUDE_CODE_OAUTH_TOKEN: %+v", s0.Env)
	}
	if s0.ClaudeAuth == nil || s0.ClaudeAuth.Mode != AuthModeNone || s0.ClaudeAuth.CredentialsJSON != "" || s0.ClaudeAuth.ClaudeJSON != "" {
		t.Fatalf("setup[0] must skip host oauth_copy when CLAUDE_CODE_OAUTH_TOKEN present, got %+v", s0.ClaudeAuth)
	}

	// Setup 1: ANTHROPIC_API_KEY present -> oauth_copy skipped.
	s1 := drv.setups[1]
	if s1.ClaudeAuth == nil || s1.ClaudeAuth.Mode != AuthModeNone || s1.ClaudeAuth.CredentialsJSON != "" {
		t.Fatalf("setup[1] must skip host oauth_copy when ANTHROPIC_API_KEY present, got %+v", s1.ClaudeAuth)
	}

	// Setup 2: No runtime creds -> host oauth_copy fallback used.
	s2 := drv.setups[2]
	if s2.ClaudeAuth == nil || s2.ClaudeAuth.Mode != AuthModeOAuthCopy || !strings.Contains(s2.ClaudeAuth.CredentialsJSON, "expired-host-creds") {
		t.Fatalf("setup[2] expected host oauth_copy fallback, got %+v", s2.ClaudeAuth)
	}

	// Resume 0: CLAUDE_CODE_OAUTH_TOKEN in RuntimeEnv -> oauth_copy skipped.
	if len(drv.resumes) != 1 {
		t.Fatalf("expected 1 vm.resume call, got %d", len(drv.resumes))
	}
	r0 := drv.resumes[0]
	if r0.RuntimeEnv["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-vault-resumed" {
		t.Fatalf("resume[0] missing CLAUDE_CODE_OAUTH_TOKEN: %+v", r0.RuntimeEnv)
	}
	if r0.ClaudeAuth == nil || r0.ClaudeAuth.Mode != AuthModeNone || r0.ClaudeAuth.CredentialsJSON != "" || r0.ClaudeAuth.ClaudeJSON != "" {
		t.Fatalf("resume[0] must skip host oauth_copy when CLAUDE_CODE_OAUTH_TOKEN present, got %+v", r0.ClaudeAuth)
	}
}
