package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	GitAuthModeNone  = "none"
	GitAuthModeGHCLI = "gh_cli"

	defaultGHAuthTimeout = 5 * time.Second
)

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
