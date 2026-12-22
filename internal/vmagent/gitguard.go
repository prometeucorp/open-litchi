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

	"github.com/prometeucorp/open-litchi/internal/sanitize"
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
func InstallPrePushHook(repoDir string, protected []string) error {
	gitDir := filepath.Join(repoDir, ".git")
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
		if isSafeBranchToken(b) {
			patternParts = append(patternParts, b)
		}
	}

	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	script.WriteString("# Managed by open-litchi git guardrails. Do not remove.\n")
	script.WriteString("set -eu\n\n")
	script.WriteString("ZERO_SHA=\"" + zeroGitSHA + "\"\n")
	script.WriteString("remote_name=\"${1:-}\"\n")
	script.WriteString("remote_url=\"${2:-}\"\n\n")
	script.WriteString("norm_url() {\n")
	script.WriteString("  u=\"$1\"\n")
	script.WriteString("  case \"$u\" in\n")
	script.WriteString("    http://*|https://*|ssh://*|git://*)\n")
	script.WriteString("      scheme=\"${u%%://*}\"\n")
	script.WriteString("      u=\"${u#*://}\"\n")
	script.WriteString("      case \"$u\" in\n")
	script.WriteString("        */*) hostpart=\"${u%%/*}\"; rest=\"${u#*/}\" ;;\n")
	script.WriteString("        *) hostpart=\"$u\"; rest=\"\" ;;\n")
	script.WriteString("      esac\n")
	script.WriteString("      case \"$hostpart\" in\n")
	script.WriteString("        *@*) hostpart=\"${hostpart#*@}\" ;;\n")
	script.WriteString("      esac\n")
	script.WriteString("      case \"$scheme:$hostpart\" in\n")
	script.WriteString("        http:*:80|[Hh][Tt][Tt][Pp]:*:80) hostpart=\"${hostpart%:80}\" ;;\n")
	script.WriteString("        https:*:443|[Hh][Tt][Tt][Pp][Ss]:*:443) hostpart=\"${hostpart%:443}\" ;;\n")
	script.WriteString("        ssh:*:22|[Ss][Ss][Hh]:*:22) hostpart=\"${hostpart%:22}\" ;;\n")
	script.WriteString("        git:*:9418|[Gg][Ii][Tt]:*:9418) hostpart=\"${hostpart%:9418}\" ;;\n")
	script.WriteString("      esac\n")
	script.WriteString("      if [ -n \"$rest\" ]; then u=\"$hostpart/$rest\"; else u=\"$hostpart\"; fi\n")
	script.WriteString("      u=\"$(printf '%s' \"$u\" | tr '[:upper:]' '[:lower:]')\"\n")
	script.WriteString("      ;;\n")
	script.WriteString("    /*|./*|../*|file://*)\n")
	script.WriteString("      u=\"${u#file://}\"\n")
	script.WriteString("      ;;\n")
	script.WriteString("    *:*)\n")
	script.WriteString("      prefix=\"${u%%:*}\"\n")
	script.WriteString("      rest=\"${u#*:}\"\n")
	script.WriteString("      case \"$prefix\" in\n")
	script.WriteString("        */*) ;;\n")
	script.WriteString("        *)\n")
	script.WriteString("          prefix=\"${prefix#*@}\"\n")
	script.WriteString("          rest=\"${rest#/}\"\n")
	script.WriteString("          if [ -n \"$rest\" ]; then u=\"$prefix/$rest\"; else u=\"$prefix\"; fi\n")
	script.WriteString("          u=\"$(printf '%s' \"$u\" | tr '[:upper:]' '[:lower:]')\"\n")
	script.WriteString("          ;;\n")
	script.WriteString("      esac\n")
	script.WriteString("      ;;\n")
	script.WriteString("  esac\n")
	script.WriteString("  while [ \"${u%/}\" != \"$u\" ]; do u=\"${u%/}\"; done\n")
	script.WriteString("  case \"$u\" in\n")
	script.WriteString("    *.[gG][iI][tT]) u=\"${u%.[gG][iI][tT]}\" ;;\n")
	script.WriteString("  esac\n")
	script.WriteString("  while [ \"${u%/}\" != \"$u\" ]; do u=\"${u%/}\"; done\n")
	script.WriteString("  printf '%s' \"$u\"\n")
	script.WriteString("}\n\n")
	script.WriteString("origin_url=\"$(git config --get remote.origin.url 2>/dev/null || true)\"\n")
	script.WriteString("is_distinct_fork=0\n")
	script.WriteString("if [ \"$remote_name\" = \"fork\" ] && [ -n \"$remote_url\" ] && [ -n \"$origin_url\" ]; then\n")
	script.WriteString("  if [ \"$(norm_url \"$remote_url\")\" != \"$(norm_url \"$origin_url\")\" ]; then\n")
	script.WriteString("    is_distinct_fork=1\n")
	script.WriteString("  fi\n")
	script.WriteString("fi\n\n")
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
	script.WriteString("      exit 1\n")
	script.WriteString("    elif [ \"$remote_sha\" != \"$ZERO_SHA\" ] && ! git merge-base --is-ancestor \"$remote_sha\" \"$local_sha\" 2>/dev/null; then\n")
	script.WriteString("      echo \"open-litchi git guardrail: force-pushing to protected branch '$branch' is forbidden\" >&2\n")
	script.WriteString("      exit 1\n")
	script.WriteString("    elif [ \"$is_distinct_fork\" -ne 1 ]; then\n")
	script.WriteString("      echo \"open-litchi git guardrail: pushing directly to protected branch '$branch' is forbidden\" >&2\n")
	script.WriteString("      exit 1\n")
	script.WriteString("    fi\n")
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
	Remote            string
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

func parseGitNetURL(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

func isDistinctForkRemote(ctx context.Context, repoDir string, env []string) bool {
	originOut, originErr := runGitInDir(ctx, repoDir, env, "remote", "get-url", "origin")
	forkOut, forkErr := runGitInDir(ctx, repoDir, env, "remote", "get-url", "fork")
	if originErr != nil || forkErr != nil {
		return false
	}
	return isDistinctForkRepoURL(strings.TrimSpace(originOut), strings.TrimSpace(forkOut))
}

// SafeGitPush stages/commits pending repository changes when CommitMessage is
// non-empty, verifies the target branch is NOT protected on origin, and pushes via
// ephemeral GIT_ASKPASS without ever writing credentials to .git/config or disk.
func SafeGitPush(ctx context.Context, repoDir string, opts GitPushOptions) (GitPushOutput, error) {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return GitPushOutput{}, errors.New("workspace is not a git repository")
	}

	_ = InstallPrePushHook(repoDir, opts.ProtectedBranches)

	baseEnv := opts.BaseEnv
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}

	branch := strings.TrimSpace(strings.TrimPrefix(opts.RemoteBranch, "refs/heads/"))
	if branch == "" {
		out, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return GitPushOutput{}, fmt.Errorf("resolve current git branch: %w", err)
		}
		branch = strings.TrimSpace(out)
	}
	if branch == "" || branch == "HEAD" {
		return GitPushOutput{}, errors.New("cannot push detached HEAD without remote_branch")
	}
	if err := validateGitCheckoutArg("branch", branch); err != nil {
		return GitPushOutput{}, err
	}

	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		if cfgOut, err := runGitInDir(ctx, repoDir, baseEnv, "config", "--get", "branch."+branch+".pushRemote"); err == nil {
			if cand := strings.TrimSpace(cfgOut); cand == "fork" {
				remote = "fork"
			}
		}
	}
	if remote == "" {
		remote = "origin"
	}
	if err := validateGitCheckoutArg("remote", remote); err != nil {
		return GitPushOutput{}, err
	}

	allowProtectedOnFork := remote == "fork" && isDistinctForkRemote(ctx, repoDir, baseEnv)
	if !allowProtectedOnFork && IsProtectedBranch(branch, opts.ProtectedBranches) {
		return GitPushOutput{}, fmt.Errorf("git guardrail: pushing to protected branch %q is forbidden", branch)
	}

	if strings.TrimSpace(opts.CommitMessage) != "" {
		statusOut, err := runGitInDir(ctx, repoDir, baseEnv, "status", "--porcelain")
		if err != nil {
			return GitPushOutput{}, fmt.Errorf("git status: %w", err)
		}
		if strings.TrimSpace(statusOut) != "" {
			if out, err := runGitInDir(ctx, repoDir, baseEnv, "add", "-A"); err != nil {
				return GitPushOutput{}, fmt.Errorf("git add: %w (%s)", err, strings.TrimSpace(out))
			}
			commitEnv := append([]string(nil), baseEnv...)
			commitEnv = ensureGitIdentityEnv(ctx, repoDir, commitEnv)
			if out, err := runGitInDir(ctx, repoDir, commitEnv, "commit", "-m", opts.CommitMessage); err != nil {
				return GitPushOutput{}, fmt.Errorf("git commit: %w (%s)", err, strings.TrimSpace(out))
			}
		}
	}

	shaOut, err := runGitInDir(ctx, repoDir, baseEnv, "rev-parse", "HEAD")
	if err != nil {
		return GitPushOutput{}, fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	commitSHA := strings.TrimSpace(shaOut)

	out, err := runGitWithAuth(ctx, repoDir, baseEnv, opts.GitToken, "push", "-u", remote, "HEAD:refs/heads/"+branch)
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
		fullArgs = append(fullArgs, "-c", "credential.helper=")

		f, err := os.CreateTemp("", "litchi-askpass-*")
		if err != nil {
			return "", fmt.Errorf("create ephemeral askpass helper: %w", err)
		}
		askpassPath := f.Name()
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
		out = sanitize.RedactToken(out, gitToken)
	}
	return out, err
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

// verifyCleanGitCredentials verifies that neither repoDir/.git/config nor user git
// credential stores contain persisted tokens before finalizing a Golden Snapshot.
func verifyCleanGitCredentials(repoDir, homeDir, gitToken string) error {
	gitCfgPath := filepath.Join(repoDir, ".git", "config")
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

func ensureGitIdentityEnv(ctx context.Context, repoDir string, env []string) []string {
	hasName := false
	hasEmail := false
	if out, err := runGitInDir(ctx, repoDir, env, "config", "--get", "user.name"); err == nil && strings.TrimSpace(out) != "" {
		hasName = true
	}
	if out, err := runGitInDir(ctx, repoDir, env, "config", "--get", "user.email"); err == nil && strings.TrimSpace(out) != "" {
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
