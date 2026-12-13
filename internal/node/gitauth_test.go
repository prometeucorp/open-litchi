package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
