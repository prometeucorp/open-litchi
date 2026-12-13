package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/version"
)

func TestVersionCommandAndFlags(t *testing.T) {
	t.Parallel()
	cases := [][]string{
		{"--version"},
		{"-v"},
		{"version"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), args, Runtime{
			Stdout: &stdout,
			Stderr: &stderr,
		})
		if code != 0 {
			t.Fatalf("args %v: expected exit 0, got %d (stderr=%q)", args, code, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != version.String() {
			t.Fatalf("args %v: got %q, want %q", args, got, version.String())
		}
	}
}

func TestLoginPersistsConfig0600AndValidatesServerInfo(t *testing.T) {
	t.Parallel()
	const wantToken = "tok-super-secret-123"
	var gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/server/info" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		_ = json.NewEncoder(w).Encode(ServerInfo{
			Version:           "v2.0.0",
			AutonomousEnabled: false,
			Capabilities: &ServerCapabilities{
				AutonomousEnabled: false,
				SSHTunnelEnabled:  true,
			},
		})
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	rt := Runtime{
		Stdin:      strings.NewReader(""),
		Stdout:     &stdout,
		Stderr:     &stderr,
		HomeDir:    func() (string, error) { return homeDir, nil },
		HTTPClient: srv.Client(),
	}

	// Bad token should fail and not write config.
	code := Run(context.Background(), []string{"login", "--server", srv.URL, "--token", "wrong"}, rt)
	if code == 0 {
		t.Fatalf("expected non-zero exit for invalid token")
	}
	cfgPath := DefaultConfigPath(homeDir)
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("config should not exist after failed login")
	}

	// Valid login via --token-stdin.
	stdout.Reset()
	stderr.Reset()
	rt.Stdin = strings.NewReader(wantToken + "\n")
	code = Run(context.Background(), []string{"login", "--server", srv.URL + "/", "--token-stdin"}, rt)
	if code != 0 {
		t.Fatalf("login failed (code=%d): stderr=%s", code, stderr.String())
	}
	if gotAuth != "Bearer "+wantToken {
		t.Fatalf("server received auth %q, want %q", gotAuth, "Bearer "+wantToken)
	}
	if strings.Contains(stdout.String(), wantToken) {
		t.Fatalf("login stdout must never leak raw auth token: %q", stdout.String())
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config permissions = %o, want 0600", perm)
	}

	dirInfo, err := os.Stat(filepath.Dir(cfgPath))
	if err != nil {
		t.Fatalf("stat config dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir permissions = %o, want 0700", perm)
	}

	// Verify env override precedence over persisted config.
	envMap := map[string]string{
		EnvServerURL: "https://env.example.com/",
		EnvAuthToken: "env-token",
	}
	rtEnv := Runtime{
		HomeDir: func() (string, error) { return homeDir, nil },
		Getenv:  func(k string) string { return envMap[k] },
	}
	cfg, _, err := LoadConfig(rtEnv, ConfigOverrides{})
	if err != nil {
		t.Fatalf("LoadConfig with env overrides: %v", err)
	}
	if cfg.ServerURL != "https://env.example.com" || cfg.AuthToken != "env-token" {
		t.Fatalf("env override mismatch: %+v", cfg)
	}

	// Flag overrides win over env.
	cfgFlag, _, err := LoadConfig(rtEnv, ConfigOverrides{
		ServerURL: "https://flag.example.com",
		AuthToken: "flag-token",
	})
	if err != nil {
		t.Fatalf("LoadConfig with flag overrides: %v", err)
	}
	if cfgFlag.ServerURL != "https://flag.example.com" || cfgFlag.AuthToken != "flag-token" {
		t.Fatalf("flag override mismatch: %+v", cfgFlag)
	}

	// Mutually exclusive --token and --token-stdin must fail with usage code 2.
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"login", "--server", srv.URL, "--token", "a", "--token-stdin"}, rt)
	if code != 2 {
		t.Fatalf("expected exit 2 for conflicting token flags, got %d", code)
	}
}

func TestValidateEnvSlug(t *testing.T) {
	t.Parallel()
	valid := []string{"", "a", "ab", "env-0194f1a2", strings.Repeat("a", 57)}
	for _, s := range valid {
		if err := ValidateEnvSlug(s); err != nil {
			t.Errorf("ValidateEnvSlug(%q) unexpected error: %v", s, err)
		}
	}
	invalid := []string{
		"-leading",
		"trailing-",
		"UpperCase",
		"has_underscore",
		"has.dot",
		strings.Repeat("a", 58),
	}
	for _, s := range invalid {
		if err := ValidateEnvSlug(s); err == nil {
			t.Errorf("ValidateEnvSlug(%q) expected error, got nil", s)
		}
	}
}
