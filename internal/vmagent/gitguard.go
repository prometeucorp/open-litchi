package vmagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const zeroGitSHA = "0000000000000000000000000000000000000000"

// NormalizeProtectedBranches returns a deduplicated sorted list of protected
// branch names always including "main" and "master".
func NormalizeProtectedBranches(extra []string) []string {
	set := map[string]struct{}{
		"main":   {},
		"master": {},
	}
	for _, b := range extra {
		b = strings.TrimSpace(strings.TrimPrefix(b, "refs/heads/"))
		if b != "" {
			set[b] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for b := range set {
		out = append(out, b)
	}
	sort.Strings(out)
	return out
}

// IsProtectedBranch reports whether branch (or refs/heads/<branch>) is protected.
func IsProtectedBranch(branch string, protected []string) bool {
	clean := strings.TrimSpace(strings.TrimPrefix(branch, "refs/heads/"))
	if clean == "" {
		return false
	}
	for _, p := range NormalizeProtectedBranches(protected) {
		if clean == p {
			return true
		}
	}
	return false
}

// InstallPrePushHook writes an executable .git/hooks/pre-push script that rejects
// any push, deletion, or force-push targeting protected branches (main, master,
// and any extra configured branches).
func InstallPrePushHook(workspace string, protected []string) error {
	gitDir := filepath.Join(workspace, ".git")
	info, err := os.Stat(gitDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}

	hooksDir := filepath.Join(gitDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return fmt.Errorf("create git hooks dir: %w", err)
	}

	branches := NormalizeProtectedBranches(protected)
	var patternParts []string
	for _, b := range branches {
		// Shell-safe literal escaping for single-quoted pattern checks.
		if isSafeBranchToken(b) {
			patternParts = append(patternParts, b)
		}
	}

	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	script.WriteString("# Managed by open-litchi git guardrails. Do not remove.\n")
	script.WriteString("set -eu\n\n")
	script.WriteString("ZERO_SHA=\"" + zeroGitSHA + "\"\n\n")
	script.WriteString("is_protected() {\n")
	script.WriteString("  case \"$1\" in\n")
	for _, b := range patternParts {
		script.WriteString("    " + b + ") return 0 ;;\n")
	}
	script.WriteString("    *) return 1 ;;\n")
	script.WriteString("  esac\n")
	script.WriteString("}\n\n")
	script.WriteString("while read -r local_ref local_sha remote_ref remote_sha; do\n")
	script.WriteString("  [ -n \"${remote_ref:-}\" ] || continue\n")
	script.WriteString("  branch=\"${remote_ref#refs/heads/}\"\n")
	script.WriteString("  if is_protected \"$branch\"; then\n")
	script.WriteString("    if [ \"$local_sha\" = \"$ZERO_SHA\" ]; then\n")
	script.WriteString("      echo \"open-litchi git guardrail: deleting protected branch '$branch' is forbidden\" >&2\n")
	script.WriteString("    elif [ \"$remote_sha\" != \"$ZERO_SHA\" ] && ! git merge-base --is-ancestor \"$remote_sha\" \"$local_sha\" 2>/dev/null; then\n")
	script.WriteString("      echo \"open-litchi git guardrail: force-pushing to protected branch '$branch' is forbidden\" >&2\n")
	script.WriteString("    else\n")
	script.WriteString("      echo \"open-litchi git guardrail: pushing directly to protected branch '$branch' is forbidden\" >&2\n")
	script.WriteString("    fi\n")
	script.WriteString("    exit 1\n")
	script.WriteString("  fi\n")
	script.WriteString("done\n")
	script.WriteString("exit 0\n")

	hookPath := filepath.Join(hooksDir, "pre-push")
	if err := os.WriteFile(hookPath, []byte(script.String()), 0o755); err != nil {
		return fmt.Errorf("write pre-push hook: %w", err)
	}
	return nil
}

func isSafeBranchToken(b string) bool {
	if b == "" {
		return false
	}
	for _, r := range b {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == '/' {
			continue
		}
		return false
	}
	return true
}

// GitPushOptions configures a guarded git commit & push operation.
type GitPushOptions struct {
	RemoteBranch      string
	CommitMessage     string
	GitToken          string
	ProtectedBranches []string
	BaseEnv           []string
}

// GitPushOutput holds the result of a guarded git push.
type GitPushOutput struct {
	Branch    string
	CommitSHA string
	Pushed    bool
}

// SafeGitPush stages/commits pending workspace changes (when CommitMessage is
// non-empty or when uncommitted changes exist with a default message), verifies
// the target branch is NOT protected, and pushes via ephemeral GIT_ASKPASS
// without ever writing credentials to .git/config or disk.
func SafeGitPush(ctx context.Context, workspace string, opts GitPushOptions) (GitPushOutput, error) {
	if _, err := os.Stat(filepath.Join(workspace, ".git")); err != nil {
		return GitPushOutput{}, errors.New("workspace is not a git repository")
	}

	// Ensure pre-push guardrail hook is installed even if repo was initialized externally.
	_ = InstallPrePushHook(workspace, opts.ProtectedBranches)

	baseEnv := opts.BaseEnv
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}

	branch := strings.TrimSpace(strings.TrimPrefix(opts.RemoteBranch, "refs/heads/"))
	if branch == "" {
		out, err := runGitInDir(ctx, workspace, baseEnv, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return GitPushOutput{}, fmt.Errorf("resolve current git branch: %w", err)
		}
		branch = strings.TrimSpace(out)
	}
	if branch == "" || branch == "HEAD" {
		return GitPushOutput{}, errors.New("cannot push detached HEAD without remote_branch")
	}
	if IsProtectedBranch(branch, opts.ProtectedBranches) {
		return GitPushOutput{}, fmt.Errorf("git guardrail: pushing to protected branch %q is forbidden", branch)
	}

	// Stage and commit uncommitted changes when CommitMessage is provided.
	if strings.TrimSpace(opts.CommitMessage) != "" {
		statusOut, err := runGitInDir(ctx, workspace, baseEnv, "status", "--porcelain")
		if err != nil {
			return GitPushOutput{}, fmt.Errorf("git status: %w", err)
		}
		if strings.TrimSpace(statusOut) != "" {
			if out, err := runGitInDir(ctx, workspace, baseEnv, "add", "-A"); err != nil {
				return GitPushOutput{}, fmt.Errorf("git add: %w (%s)", err, strings.TrimSpace(out))
			}
			commitEnv := append([]string(nil), baseEnv...)
			commitEnv = ensureGitIdentityEnv(ctx, workspace, commitEnv)
			if out, err := runGitInDir(ctx, workspace, commitEnv, "commit", "-m", opts.CommitMessage); err != nil {
				return GitPushOutput{}, fmt.Errorf("git commit: %w (%s)", err, strings.TrimSpace(out))
			}
		}
	}

	shaOut, err := runGitInDir(ctx, workspace, baseEnv, "rev-parse", "HEAD")
	if err != nil {
		return GitPushOutput{}, fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	commitSHA := strings.TrimSpace(shaOut)

	out, err := runGitWithAuth(ctx, workspace, baseEnv, opts.GitToken, "push", "-u", "origin", "HEAD:refs/heads/"+branch)
	if err != nil {
		return GitPushOutput{
			Branch:    branch,
			CommitSHA: commitSHA,
			Pushed:    false,
		}, fmt.Errorf("git push %s failed: %w (%s)", branch, err, strings.TrimSpace(out))
	}

	return GitPushOutput{
		Branch:    branch,
		CommitSHA: commitSHA,
		Pushed:    true,
	}, nil
}

// runGitWithAuth executes a git command in dir with GIT_TERMINAL_PROMPT=0.
// When gitToken is non-empty, it disables credential helpers (-c credential.helper=),
// creates an ephemeral GIT_ASKPASS script that reads the token strictly from child
// process environment memory (never writing the token to the helper file, .git/config,
// or ~/.git-credentials), removes the helper immediately on return, and redacts the
// token from all command output.
func runGitWithAuth(ctx context.Context, dir string, baseEnv []string, gitToken string, args ...string) (string, error) {
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	cmdEnv := filterEnvKeys(baseEnv,
		"GIT_TERMINAL_PROMPT",
		"GIT_ASKPASS",
		"SSH_ASKPASS",
		"LITCHI_GIT_ASKPASS_TOKEN",
		"GCM_INTERACTIVE",
	)
	cmdEnv = append(cmdEnv, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")

	fullArgs := make([]string, 0, len(args)+2)
	if gitToken != "" {
		// Prevent any system/global credential.helper from saving the transient
		// GIT_ASKPASS token to ~/.git-credentials or an OS keychain.
		fullArgs = append(fullArgs, "-c", "credential.helper=")

		f, err := os.CreateTemp("", "litchi-askpass-*")
		if err != nil {
			return "", fmt.Errorf("create ephemeral askpass helper: %w", err)
		}
		askpassPath := f.Name()
		// Token stays strictly in child env memory and is never written to the helper file.
		const helper = `#!/bin/sh
case "${1:-}" in
  *Username*|*username*) printf '%s\n' "x-access-token" ;;
  *) printf '%s\n' "${LITCHI_GIT_ASKPASS_TOKEN:-}" ;;
esac
`
		if err := f.Chmod(0o700); err != nil {
			_ = f.Close()
			_ = os.Remove(askpassPath)
			return "", err
		}
		if _, err := f.WriteString(helper); err != nil {
			_ = f.Close()
			_ = os.Remove(askpassPath)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(askpassPath)
			return "", err
		}
		defer os.Remove(askpassPath)

		cmdEnv = append(cmdEnv,
			"GIT_ASKPASS="+askpassPath,
			"LITCHI_GIT_ASKPASS_TOKEN="+gitToken,
		)
	}
	fullArgs = append(fullArgs, args...)

	out, err := runGitInDir(ctx, dir, cmdEnv, fullArgs...)
	if gitToken != "" {
		out = redactGitToken(out, gitToken)
	}
	return out, err
}

func redactGitToken(s, token string) string {
	if token == "" || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, token, "[REDACTED]")
	if escaped := url.QueryEscape(token); escaped != "" && escaped != token {
		s = strings.ReplaceAll(s, escaped, "[REDACTED]")
	}
	return s
}

func filterEnvKeys(env []string, dropKeys ...string) []string {
	drop := make(map[string]struct{}, len(dropKeys))
	for _, k := range dropKeys {
		drop[k] = struct{}{}
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, shouldDrop := drop[k]; shouldDrop {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// verifyCleanGitCredentials verifies that neither .git/config nor user git
// credential stores contain persisted tokens before finalizing a Golden Snapshot.
func verifyCleanGitCredentials(workspace, homeDir, gitToken string) error {
	gitCfgPath := filepath.Join(workspace, ".git", "config")
	if raw, err := os.ReadFile(gitCfgPath); err == nil {
		cfgText := string(raw)
		if gitToken != "" {
			if strings.Contains(cfgText, gitToken) {
				return errors.New("security check failed: git token found in .git/config")
			}
			if escaped := url.QueryEscape(gitToken); escaped != "" && strings.Contains(cfgText, escaped) {
				return errors.New("security check failed: encoded git token found in .git/config")
			}
		}
		for _, line := range strings.Split(cfgText, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
				continue
			}
			key, val, ok := strings.Cut(trimmed, "=")
			if !ok {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(key), "url") {
				continue
			}
			rawURL := strings.TrimSpace(val)
			lower := strings.ToLower(rawURL)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				if u, pErr := url.Parse(rawURL); pErr == nil && u.User != nil {
					return errors.New("security check failed: embedded credentials found in .git/config remote URL")
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("verify .git/config: %w", err)
	}

	if homeDir != "" {
		for _, credPath := range []string{
			filepath.Join(homeDir, ".git-credentials"),
			filepath.Join(homeDir, ".config", "git", "credentials"),
		} {
			if _, err := os.Stat(credPath); err == nil {
				return fmt.Errorf("security check failed: persisted git credentials file %q exists before snapshotting", filepath.Base(credPath))
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("verify git credentials path %q: %w", credPath, err)
			}
		}
	}
	return nil
}

func runGitInDir(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func ensureGitIdentityEnv(ctx context.Context, workspace string, env []string) []string {
	hasName := false
	hasEmail := false
	if out, err := runGitInDir(ctx, workspace, env, "config", "--get", "user.name"); err == nil && strings.TrimSpace(out) != "" {
		hasName = true
	}
	if out, err := runGitInDir(ctx, workspace, env, "config", "--get", "user.email"); err == nil && strings.TrimSpace(out) != "" {
		hasEmail = true
	}
	if !hasName {
		env = append(env, "GIT_AUTHOR_NAME=Open Litchi", "GIT_COMMITTER_NAME=Open Litchi")
	}
	if !hasEmail {
		env = append(env, "GIT_AUTHOR_EMAIL=litchi@open-litchi.local", "GIT_COMMITTER_EMAIL=litchi@open-litchi.local")
	}
	return env
}
