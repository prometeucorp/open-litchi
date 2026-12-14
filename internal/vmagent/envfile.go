package vmagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
)

const (
	maxRuntimeFileCount = 16
	maxRuntimeFileBytes = 64 * 1024 // 64 KiB per file
)

// allowedHomeSymlinks restricts runtime file symlink creation strictly to
// allowlisted CLI credential paths under /home/litchi (never /workspace or /etc).
var allowedHomeSymlinks = map[string]struct{}{
	".claude/.credentials.json":  {},
	".claude.json":               {},
	".codex/auth.json":           {},
	".config/opencode/auth.json": {},
	".config/gcloud/application_default_credentials.json": {},
}

// writeRuntimeEnvFileLocked atomically writes <runDir>/env.sh (mode 0600) so
// SSH login shells, non-interactive BASH_ENV SSH execs, and interactive PTYs
// receive Vault/runtime environment variables and active LLM proxy overrides.
// Security invariant: LITCHI_INTERNAL_TOKEN and LITCHI_INTERNAL_URL are NEVER
// written to env.sh.
func (d *Daemon) writeRuntimeEnvFileLocked() error {
	runDir := d.runDirLocked()
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("mkdir run dir %q: %w", runDir, err)
	}

	envCopy := make(map[string]string, len(d.env)+6)
	for k, v := range d.env {
		if !isSafeShellEnvKey(k) {
			continue
		}
		if k == "LITCHI_INTERNAL_TOKEN" || k == "LITCHI_INTERNAL_URL" {
			continue
		}
		envCopy[k] = v
	}

	if d.envID != "" {
		envCopy["LITCHI_ENV_ID"] = d.envID
	}
	if d.cfg.Workspace != "" {
		envCopy["LITCHI_WORKSPACE_ROOT"] = d.cfg.Workspace
	}
	if d.gitToken != "" {
		envCopy["GIT_ASKPASS"] = d.gitAskpassHelperPathLocked()
		envCopy["GIT_TERMINAL_PROMPT"] = "0"
		envCopy["GCM_INTERACTIVE"] = "never"
		if envCopy["GH_TOKEN"] == "" && envCopy["GITHUB_TOKEN"] == "" {
			envCopy["GH_TOKEN"] = d.gitToken
		}
	}

	keys := make([]string, 0, len(envCopy))
	for k := range envCopy {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString("# Managed by open-litchi vm-agent (RAM-only tmpfs). Do not bake into snapshots.\n")
	if home := d.HomeDir(); home != "" {
		localBin := filepath.Join(home, ".local", "bin")
		fmt.Fprintf(&b, "case \":${PATH:-}:\" in *:%s:*) ;; *) export PATH=%s\"${PATH:+:$PATH}\" ;; esac\n",
			shellSingleQuote(localBin), shellSingleQuote(localBin))
	}
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellSingleQuote(envCopy[k]))
	}

	envPath := filepath.Join(runDir, "env.sh")
	return atomicWriteFile(envPath, []byte(b.String()), 0o600)
}

// gitAskpassHelperPathLocked returns an executable path for the secret-free
// GIT_ASKPASS wrapper script. On Ubuntu 24.04 and similar Linux distros, /run
// is mounted noexec, so placing the wrapper in /run/litchi fails with EACCES.
// The token itself stays strictly in RAM-only tmpfs (<runDir>/git.token); the
// wrapper under <homeDir>/.local/bin/litchi-git-askpass contains zero secrets.
func (d *Daemon) gitAskpassHelperPathLocked() string {
	if home := d.HomeDir(); home != "" {
		return filepath.Join(home, ".local", "bin", "litchi-git-askpass")
	}
	return filepath.Join(d.runDirLocked(), "git-askpass.sh")
}

// writeGitAskpassLocked writes or cleans up the RAM-only tmpfs git token file
// (<runDir>/git.token) and its secret-free executable wrapper script so git
// fetch/push over SSH works even when /run is mounted noexec, without ever
// persisting tokens to .git/config or disk.
func (d *Daemon) writeGitAskpassLocked(token string) error {
	runDir := d.runDirLocked()
	tokenPath := filepath.Join(runDir, "git.token")
	helperPath := d.gitAskpassHelperPathLocked()
	legacyHelperPath := filepath.Join(runDir, "git-askpass.sh")

	if legacyHelperPath != helperPath {
		_ = os.Remove(legacyHelperPath)
	}

	if strings.TrimSpace(token) == "" {
		_ = os.Remove(tokenPath)
		_ = os.Remove(helperPath)
		return nil
	}

	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("mkdir run dir %q: %w", runDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(helperPath), 0o755); err != nil {
		return fmt.Errorf("mkdir git askpass dir %q: %w", filepath.Dir(helperPath), err)
	}
	if err := atomicWriteFile(tokenPath, []byte(token), 0o600); err != nil {
		return fmt.Errorf("write tmpfs git token: %w", err)
	}

	helper := fmt.Sprintf(`#!/bin/sh
case "${1:-}" in
  *Username*|*username*) printf '%%s\n' "x-access-token" ;;
  *) cat %s 2>/dev/null || true ;;
esac
`, shellSingleQuote(tokenPath))

	if err := atomicWriteFile(helperPath, []byte(helper), 0o700); err != nil {
		return fmt.Errorf("write git askpass helper: %w", err)
	}
	return nil
}

// applyRuntimeFiles writes validated runtime-only files strictly inside
// <runDir>/runtime/ (tmpfs, mode 0600/0400) and optionally materializes
// symlinks strictly for allowlisted credential paths under HomeDir.
func (d *Daemon) applyRuntimeFiles(files []protocol.RuntimeFile) error {
	if len(files) == 0 {
		return nil
	}
	if len(files) > maxRuntimeFileCount {
		return fmt.Errorf("too many runtime files (%d > max %d)", len(files), maxRuntimeFileCount)
	}

	runDir := d.RunDir()
	runtimeRoot := filepath.Join(runDir, "runtime")
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		return fmt.Errorf("create runtime files dir: %w", err)
	}
	homeDir := d.HomeDir()

	for i, rf := range files {
		if len(rf.Content) > maxRuntimeFileBytes {
			return fmt.Errorf("runtime_files[%d] (%q) exceeds %d byte limit", i, rf.Path, maxRuntimeFileBytes)
		}

		cleanRel, err := validateRuntimeRelPath(rf.Path)
		if err != nil {
			return fmt.Errorf("runtime_files[%d].path: %w", i, err)
		}

		mode := os.FileMode(0o600)
		switch strings.TrimSpace(rf.Mode) {
		case "", "0600", "600":
			mode = 0o600
		case "0400", "400":
			mode = 0o400
		default:
			return fmt.Errorf("runtime_files[%d] (%q) invalid mode %q (only 0600 or 0400 permitted)", i, rf.Path, rf.Mode)
		}

		destPath := filepath.Join(runtimeRoot, filepath.FromSlash(cleanRel))
		if err := ensureNoSymlinkEscape(runtimeRoot, destPath); err != nil {
			return fmt.Errorf("runtime_files[%d] (%q): %w", i, rf.Path, err)
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
			return fmt.Errorf("mkdir runtime parent for %q: %w", cleanRel, err)
		}
		if err := atomicWriteFile(destPath, []byte(rf.Content), mode); err != nil {
			return fmt.Errorf("write runtime file %q: %w", cleanRel, err)
		}

		if linkRel := strings.TrimSpace(rf.HomeSymlink); linkRel != "" {
			cleanLink, err := validateAllowedHomeSymlink(linkRel)
			if err != nil {
				return fmt.Errorf("runtime_files[%d].home_symlink: %w", i, err)
			}
			if homeDir == "" {
				return fmt.Errorf("runtime_files[%d]: cannot resolve home directory for symlink %q", i, cleanLink)
			}
			linkPath := filepath.Join(homeDir, filepath.FromSlash(cleanLink))
			if err := ensureNoSymlinkEscape(homeDir, filepath.Dir(linkPath)); err != nil {
				return fmt.Errorf("runtime_files[%d].home_symlink (%q): %w", i, cleanLink, err)
			}
			if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
				return fmt.Errorf("mkdir home symlink dir for %q: %w", cleanLink, err)
			}
			if err := ensureHomeSymlink(linkPath, destPath); err != nil {
				return fmt.Errorf("create home symlink %q: %w", cleanLink, err)
			}
		}
	}
	return nil
}

// applyWorkspaceEnvFiles materializes blueprint workspace.env_files as RAM-only
// tmpfs files under <runDir>/envfiles/ symlinked into /workspace/<relPath>.
// Refuses to overwrite existing non-symlink regular files or git-tracked files.
func (d *Daemon) applyWorkspaceEnvFiles(ctx context.Context, specs []blueprint.EnvFileSpec) error {
	if len(specs) == 0 {
		return nil
	}

	runDir := d.RunDir()
	envFilesDir := filepath.Join(runDir, "envfiles")
	if err := os.MkdirAll(envFilesDir, 0o700); err != nil {
		return fmt.Errorf("mkdir envfiles dir: %w", err)
	}

	envSnap := d.EnvSnapshot()
	workspace := d.cfg.Workspace

	for i, spec := range specs {
		cleanRel, err := blueprint.ValidateWorkspaceRelPath(spec.Path, false)
		if err != nil {
			return fmt.Errorf("workspace.env_files[%d]: %w", i, err)
		}
		dstPath := filepath.Join(workspace, filepath.FromSlash(cleanRel))
		if err := ensureNoSymlinkEscape(workspace, filepath.Dir(dstPath)); err != nil {
			return fmt.Errorf("workspace.env_files[%d] (%q): %w", i, cleanRel, err)
		}

		// Refuse to overwrite any existing regular file or non-litchi symlink.
		if info, lErr := os.Lstat(dstPath); lErr == nil {
			if info.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("workspace.env_files[%d] (%q): refusing to overwrite existing regular file", i, cleanRel)
			}
			target, rErr := os.Readlink(dstPath)
			if rErr != nil || !strings.HasPrefix(filepath.Clean(target), filepath.Clean(envFilesDir)+string(os.PathSeparator)) {
				return fmt.Errorf("workspace.env_files[%d] (%q): refusing to overwrite non-litchi symlink", i, cleanRel)
			}
		} else if !errors.Is(lErr, os.ErrNotExist) {
			return fmt.Errorf("stat workspace.env_files[%d] (%q): %w", i, cleanRel, lErr)
		}

		// Refuse to overwrite git-tracked files.
		if d.isGitTrackedPath(ctx, dstPath) {
			return fmt.Errorf("workspace.env_files[%d] (%q): refusing to overwrite git-tracked file", i, cleanRel)
		}

		var content strings.Builder
		for _, k := range spec.Keys {
			if val, ok := envSnap[k]; ok {
				fmt.Fprintf(&content, "%s=%s\n", k, formatDotenvValue(val))
			}
		}

		sum := sha256.Sum256([]byte(cleanRel))
		tmpfsFile := filepath.Join(envFilesDir, hex.EncodeToString(sum[:8])+".env")
		if err := atomicWriteFile(tmpfsFile, []byte(content.String()), 0o600); err != nil {
			return fmt.Errorf("write tmpfs env file for %q: %w", cleanRel, err)
		}

		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return fmt.Errorf("mkdir parent for %q: %w", cleanRel, err)
		}
		_ = os.Remove(dstPath)
		if err := os.Symlink(tmpfsFile, dstPath); err != nil {
			return fmt.Errorf("symlink workspace env file %q: %w", cleanRel, err)
		}
	}
	return nil
}

// isGitTrackedPath reports whether absPath is tracked inside its containing git repo.
func (d *Daemon) isGitTrackedPath(ctx context.Context, absPath string) bool {
	wsClean := filepath.Clean(d.cfg.Workspace)
	dir := filepath.Dir(filepath.Clean(absPath))
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			rel, err := filepath.Rel(dir, absPath)
			if err != nil {
				return false
			}
			_, err = runGitInDir(ctx, dir, os.Environ(), "ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
			return err == nil
		}
		if dir == wsClean || dir == filepath.Dir(dir) {
			return false
		}
		dir = filepath.Dir(dir)
	}
}

// writeWorkspaceMetadata writes <runDir>/workspace.json (mode 0644) describing
// the workspace root, workspace entry mode, and checked-out repositories for SSH tools.
func (d *Daemon) writeWorkspaceMetadata() error {
	d.mu.Lock()
	runDir := d.runDirLocked()
	envID := d.envID
	wsRoot := d.cfg.Workspace
	wsEntry := blueprint.WorkspaceEntryPrimary
	if d.blueprint != nil {
		wsEntry = d.blueprint.EffectiveWorkspaceEntry()
	}
	repos := append([]protocol.RepoSpec(nil), d.repos...)
	d.mu.Unlock()

	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	doc := map[string]any{
		"env_id":          envID,
		"workspace_root":  wsRoot,
		"workspace_entry": wsEntry,
		"repos":           repos,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteFile(filepath.Join(runDir, "workspace.json"), raw, 0o644)
}

// WriteLeaseFile atomically writes <runDir>/lease.json (mode 0644) read by
// /etc/profile.d/litchi-motd.sh to warn SSH users about active exclusive leases.
// Pass nil to clear the lease file.
func (d *Daemon) WriteLeaseFile(lease any) error {
	runDir := d.RunDir()
	leasePath := filepath.Join(runDir, "lease.json")
	if lease == nil {
		if err := os.Remove(leasePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(lease)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteFile(leasePath, raw, 0o644)
}

// validateRuntimeRelPath enforces clean relative paths under /run/litchi/runtime/.
func validateRuntimeRelPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.ContainsRune(trimmed, 0) || strings.ContainsRune(trimmed, '\\') {
		return "", fmt.Errorf("path %q contains forbidden characters", raw)
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("path %q must be relative", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path %q must not contain '..'", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("invalid runtime file path %q", raw)
	}
	return cleaned, nil
}

func validateAllowedHomeSymlink(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsRune(trimmed, 0) || strings.ContainsRune(trimmed, '\\') {
		return "", fmt.Errorf("home_symlink %q contains forbidden characters", raw)
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("home_symlink %q must be relative to home directory", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("home_symlink %q must not contain '..'", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if _, ok := allowedHomeSymlinks[cleaned]; !ok {
		return "", fmt.Errorf("home_symlink %q is not in the allowlist", raw)
	}
	return cleaned, nil
}

func ensureNoSymlinkEscape(root, target string) error {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("path %q escapes %q", target, root)
	}
	if rel == "." {
		return nil
	}
	cur := cleanRoot
	for _, seg := range strings.Split(rel, string(os.PathSeparator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, lErr := os.Lstat(cur)
		if errors.Is(lErr, os.ErrNotExist) {
			break
		}
		if lErr != nil {
			return lErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink traversal rejected at %q", cur)
		}
	}
	return nil
}

func ensureHomeSymlink(linkPath, target string) error {
	if info, err := os.Lstat(linkPath); err == nil {
		if info.IsDir() {
			return fmt.Errorf("cannot symlink over existing directory %q", linkPath)
		}
		if err := os.Remove(linkPath); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(target, linkPath)
}

func atomicWriteFile(dest string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".litchi-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func formatDotenvValue(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\r\n\"'#$\\") {
		return s
	}
	escaped := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"\n", `\n`,
		"\r", `\r`,
	).Replace(s)
	return `"` + escaped + `"`
}

func isSafeShellEnvKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i, r := range k {
		isLetter := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if i > 0 && !isLetter && !isDigit {
			return false
		}
	}
	return true
}
