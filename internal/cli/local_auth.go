package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	maxLocalAuthFiles          = 16
	maxLocalAuthFileBytes      = 64 * 1024       // 64 KiB cap matching vmagent confinement
	maxCompactSourceFileBytes  = 8 * 1024 * 1024 // 8 MiB safety cap when compacting ~/.claude.json
	maxGitIdentityFieldBytes   = 256
	macOSClaudeKeychainService = "Claude Code-credentials"
	keychainLookupTimeout      = 5 * time.Second
	gitConfigLookupTimeout     = 5 * time.Second
	runtimeGitConfigRelPath    = "git/gitconfig"
	vmRuntimeGitConfigPath     = "/run/litchi/runtime/git/gitconfig"
)

// Allowlist of small auth/onboarding fields preserved when compacting an
// oversized ~/.claude.json (which frequently grows >200 KiB due to local
// project history and feature-flag caches).
var claudeJSONCompactKeys = []string{
	"hasCompletedOnboarding",
	"oauthAccount",
	"userID",
	"lastOnboardingVersion",
	"theme",
	"autoUpdates",
	"knownAccounts",
}

// Package-level hooks overridable in unit tests.
var (
	userHomeDirFn             = os.UserHomeDir
	macOSClaudeKeychainReader = defaultReadMacOSClaudeKeychain
)

type localAuthSpec struct {
	localRelPath string
	runtimePath  string
	homeSymlink  string
}

// Allowlisted local CLI credential files eligible for --sync-local-auth.
// Matches vmagent/envfile.go's hardcoded /home/litchi/ symlink allowlist.
var localAuthAllowlist = []localAuthSpec{
	{
		localRelPath: filepath.Join(".claude", ".credentials.json"),
		runtimePath:  "claude/credentials.json",
		homeSymlink:  ".claude/.credentials.json",
	},
	{
		localRelPath: ".claude.json",
		runtimePath:  "claude/claude.json",
		homeSymlink:  ".claude.json",
	},
	{
		localRelPath: filepath.Join(".codex", "auth.json"),
		runtimePath:  "codex/auth.json",
		homeSymlink:  ".codex/auth.json",
	},
	{
		localRelPath: filepath.Join(".config", "opencode", "auth.json"),
		runtimePath:  "opencode/auth.json",
		homeSymlink:  ".config/opencode/auth.json",
	},
	{
		localRelPath: filepath.Join(".config", "gcloud", "application_default_credentials.json"),
		runtimePath:  "gcloud/application_default_credentials.json",
		homeSymlink:  ".config/gcloud/application_default_credentials.json",
	},
}

// CollectLocalAuthFiles gathers existing allowlisted local CLI credential files
// from homeDir to transmit transiently via ephemeral_runtime_files.
// On macOS, when ~/.claude/.credentials.json is absent on disk and homeDir
// matches the active OS user home directory, it falls back to reading Claude
// Code's OAuth credentials from the macOS login Keychain.
// Warnings go strictly to warnOut (stderr) and never include secret contents.
func CollectLocalAuthFiles(homeDir string, warnOut io.Writer) ([]EphemeralRuntimeFile, error) {
	if homeDir == "" {
		return nil, errors.New("home directory is empty")
	}

	files := make([]EphemeralRuntimeFile, 0, len(localAuthAllowlist))
	hasClaudeCreds := false

	for _, spec := range localAuthAllowlist {
		if len(files) >= maxLocalAuthFiles {
			break
		}
		fullPath := filepath.Join(homeDir, spec.localRelPath)
		info, err := os.Stat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (%v)\n", spec.homeSymlink, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (not a regular file)\n", spec.homeSymlink)
			}
			continue
		}
		if info.Size() == 0 {
			continue
		}

		var data []byte
		if info.Size() > maxLocalAuthFileBytes {
			if spec.homeSymlink == ".claude.json" && info.Size() <= maxCompactSourceFileBytes {
				raw, readErr := os.ReadFile(fullPath)
				if readErr == nil && bytes.IndexByte(raw, 0) < 0 {
					if compacted, ok := compactClaudeJSON(raw); ok {
						data = compacted
					}
				}
			}
			if len(data) == 0 {
				if warnOut != nil {
					fmt.Fprintf(warnOut, "litchi: warning: skipping %s (exceeds %d byte limit)\n", spec.homeSymlink, maxLocalAuthFileBytes)
				}
				continue
			}
		} else {
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				if warnOut != nil {
					fmt.Fprintf(warnOut, "litchi: warning: skipping %s (%v)\n", spec.homeSymlink, readErr)
				}
				continue
			}
			data = raw
		}

		if len(data) == 0 || len(data) > maxLocalAuthFileBytes {
			continue
		}
		if bytes.IndexByte(data, 0) >= 0 {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (contains binary NUL byte)\n", spec.homeSymlink)
			}
			continue
		}

		if spec.homeSymlink == ".claude/.credentials.json" {
			hasClaudeCreds = true
		}
		files = append(files, EphemeralRuntimeFile{
			Path:        spec.runtimePath,
			Content:     string(data),
			Mode:        "0600",
			HomeSymlink: spec.homeSymlink,
		})
	}

	// macOS Keychain fallback for Claude Code OAuth credentials.
	// Only queried when homeDir matches the active OS user home so isolated test
	// temp directories never read the developer's login Keychain.
	if !hasClaudeCreds && len(files) < maxLocalAuthFiles && isActiveOSHomeDir(homeDir) {
		if data, err := macOSClaudeKeychainReader(); err == nil {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) > 0 && len(trimmed) <= maxLocalAuthFileBytes && bytes.IndexByte(trimmed, 0) < 0 && json.Valid(trimmed) {
				files = append(files, EphemeralRuntimeFile{
					Path:        "claude/credentials.json",
					Content:     string(trimmed),
					Mode:        "0600",
					HomeSymlink: ".claude/.credentials.json",
				})
			} else if len(trimmed) > maxLocalAuthFileBytes && warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping macOS Keychain %s (exceeds %d byte limit)\n", macOSClaudeKeychainService, maxLocalAuthFileBytes)
			}
		}
	}

	return files, nil
}

func isActiveOSHomeDir(homeDir string) bool {
	realHome, err := userHomeDirFn()
	if err != nil || realHome == "" {
		return false
	}
	return filepath.Clean(homeDir) == filepath.Clean(realHome)
}

func defaultReadMacOSClaudeKeychain() ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, os.ErrNotExist
	}
	ctx, cancel := context.WithTimeout(context.Background(), keychainLookupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-s", macOSClaudeKeychainService, "-w")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(out), nil
}

// compactClaudeJSON extracts only the minimal auth/onboarding keys from an
// oversized ~/.claude.json object so it fits cleanly inside maxLocalAuthFileBytes
// without shipping local project history or feature-flag caches to remote VMs.
func compactClaudeJSON(raw []byte) ([]byte, bool) {
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed) == 0 {
		return nil, false
	}
	compact := make(map[string]json.RawMessage, len(claudeJSONCompactKeys))
	for _, key := range claudeJSONCompactKeys {
		if val, ok := parsed[key]; ok {
			compact[key] = val
		}
	}
	if len(compact) == 0 {
		return nil, false
	}
	out, err := json.Marshal(compact)
	if err != nil || len(out) == 0 || len(out) > maxLocalAuthFileBytes {
		return nil, false
	}
	return out, true
}

// LocalGitIdentity holds the developer's resolved Git author/committer identity
// (user.name and user.email) to forward transiently to a VM's RAM-only tmpfs.
type LocalGitIdentity struct {
	Name  string
	Email string
}

// Empty reports whether both Name and Email are unset.
func (id LocalGitIdentity) Empty() bool {
	return id.Name == "" && id.Email == ""
}

// Summary formats a concise human-readable summary for stderr progress logs.
func (id LocalGitIdentity) Summary() string {
	switch {
	case id.Name != "" && id.Email != "":
		return fmt.Sprintf("%s <%s>", id.Name, id.Email)
	case id.Name != "":
		return id.Name
	default:
		return id.Email
	}
}

// CollectLocalGitIdentity resolves local git user.name and user.email.
// When homeDir matches the active OS home directory, git resolves config from
// workDir (honoring repo .git/config, includeIf rules, ~/.gitconfig, and system
// config). When homeDir is an isolated directory (e.g. tests), lookup is
// strictly confined to homeDir (and workDir only if inside homeDir) so the
// host developer's ~/.gitconfig never leaks into isolated test runs.
func CollectLocalGitIdentity(homeDir, workDir string) LocalGitIdentity {
	if strings.TrimSpace(homeDir) == "" {
		return LocalGitIdentity{}
	}
	return LocalGitIdentity{
		Name:  sanitizeGitIdentityField(readLocalGitConfigKey(homeDir, workDir, "user.name")),
		Email: sanitizeGitIdentityField(readLocalGitConfigKey(homeDir, workDir, "user.email")),
	}
}

// BuildGitIdentityRuntime constructs a minimal RAM-only gitconfig runtime file
// and its matching GIT_CONFIG_GLOBAL environment variable override.
// Using GIT_CONFIG_GLOBAL ensures both `git commit` and `git config user.*`
// immediately reflect the developer's identity without ever writing to disk or
// baking personal info into Golden Snapshots, while still allowing per-repo
// `git config user.*` overrides.
func BuildGitIdentityRuntime(id LocalGitIdentity) (file EphemeralRuntimeFile, envKey, envVal string, ok bool) {
	name := sanitizeGitIdentityField(id.Name)
	email := sanitizeGitIdentityField(id.Email)
	if name == "" && email == "" {
		return EphemeralRuntimeFile{}, "", "", false
	}

	var b strings.Builder
	b.WriteString("# Managed by open-litchi CLI (RAM-only tmpfs). Never baked into snapshots.\n")
	b.WriteString("[user]\n")
	if name != "" {
		fmt.Fprintf(&b, "\tname = %s\n", quoteGitConfigValue(name))
	}
	if email != "" {
		fmt.Fprintf(&b, "\temail = %s\n", quoteGitConfigValue(email))
	}

	return EphemeralRuntimeFile{
		Path:    runtimeGitConfigRelPath,
		Content: b.String(),
		Mode:    "0600",
	}, "GIT_CONFIG_GLOBAL", vmRuntimeGitConfigPath, true
}

func readLocalGitConfigKey(homeDir, workDir, key string) string {
	ctx, cancel := context.WithTimeout(context.Background(), gitConfigLookupTimeout)
	defer cancel()

	var cmd *exec.Cmd
	if isActiveOSHomeDir(homeDir) {
		cmd = exec.CommandContext(ctx, "git", "config", "--get", key)
		if strings.TrimSpace(workDir) != "" {
			cmd.Dir = workDir
		}
	} else {
		env := isolatedGitEnv(homeDir)
		if strings.TrimSpace(workDir) != "" && isPathWithin(workDir, homeDir) {
			cmd = exec.CommandContext(ctx, "git", "config", "--get", key)
			cmd.Dir = workDir
		} else {
			cmd = exec.CommandContext(ctx, "git", "config", "--global", "--get", key)
			cmd.Dir = homeDir
		}
		cmd.Env = env
	}

	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isolatedGitEnv(homeDir string) []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+3)
	for _, kv := range raw {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "HOME", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
			"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
			"GIT_DIR", "GIT_WORK_TREE":
			continue
		default:
			env = append(env, kv)
		}
	}
	env = append(env,
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+filepath.Join(homeDir, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
	)
	return env
}

func isPathWithin(target, root string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	if resolved, rErr := filepath.EvalSymlinks(absRoot); rErr == nil {
		absRoot = resolved
	}
	if resolved, rErr := filepath.EvalSymlinks(absTarget); rErr == nil {
		absTarget = resolved
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func sanitizeGitIdentityField(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxGitIdentityFieldBytes {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return s
}

func quoteGitConfigValue(val string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(val)
	return `"` + escaped + `"`
}

func applyLocalGitIdentity(homeDir, workDir string, files *[]EphemeralRuntimeFile, env *map[string]string, logOut io.Writer) {
	gitID := CollectLocalGitIdentity(homeDir, workDir)
	if gitID.Empty() {
		return
	}
	if len(*files) >= maxLocalAuthFiles {
		if logOut != nil {
			fmt.Fprintf(logOut, "litchi: warning: skipping local git identity (exceeds %d runtime file limit)\n", maxLocalAuthFiles)
		}
		return
	}
	rf, envKey, envVal, ok := BuildGitIdentityRuntime(gitID)
	if !ok {
		return
	}
	*files = append(*files, rf)
	if *env == nil {
		*env = make(map[string]string, 1)
	}
	(*env)[envKey] = envVal
	if logOut != nil {
		fmt.Fprintf(logOut, "litchi: forwarding local git identity (%s) transiently to VM tmpfs\n", gitID.Summary())
	}
}
