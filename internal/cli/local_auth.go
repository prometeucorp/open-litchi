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
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	maxLocalAuthFiles            = 16
	maxLocalAuthFileBytes        = 64 * 1024       // 64 KiB cap matching vmagent confinement
	maxCompactSourceFileBytes    = 8 * 1024 * 1024 // 8 MiB safety cap when compacting ~/.claude.json
	maxGitIdentityFieldBytes     = 256
	maxSSHSigningKeyConfigBytes  = 8192
	maxSSHSigningPublicKeyBytes  = 16 * 1024 // 16 KiB
	maxSSHSigningPrivateKeyBytes = 32 * 1024 // 32 KiB
	macOSClaudeKeychainService   = "Claude Code-credentials"
	keychainLookupTimeout        = 5 * time.Second
	gitConfigLookupTimeout       = 5 * time.Second
	runtimeGitConfigRelPath      = "git/gitconfig"
	runtimeGitSigningKeyRelPath  = "git/signing_key"
	runtimeGitSigningPubRelPath  = "git/signing_key.pub"
	vmRuntimeGitConfigPath       = "/run/litchi/runtime/git/gitconfig"
	vmRuntimeGitSigningKeyPath   = "/run/litchi/runtime/git/signing_key"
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
// (user.name and user.email) and optional unencrypted SSH commit signing key
// to forward transiently to a VM's RAM-only tmpfs.
type LocalGitIdentity struct {
	Name                  string
	Email                 string
	SigningEnabled        bool
	SigningKeyFingerprint string
	SigningPublicKey      string
	signingPrivateKeyPEM  string
}

type parsedCLISSHSigningKey struct {
	privateKeyPEM string
	publicKeyLine string
	fingerprint   string
}

// Empty reports whether Name, Email, and SSH commit signing are all unset.
func (id LocalGitIdentity) Empty() bool {
	return id.Name == "" && id.Email == "" && !id.SigningEnabled
}

// Summary formats a concise non-secret summary for stderr progress logs.
func (id LocalGitIdentity) Summary() string {
	var base string
	switch {
	case id.Name != "" && id.Email != "":
		base = fmt.Sprintf("%s <%s>", id.Name, id.Email)
	case id.Name != "":
		base = id.Name
	default:
		base = id.Email
	}
	if id.SigningEnabled && id.SigningKeyFingerprint != "" {
		if base != "" {
			return fmt.Sprintf("%s, ssh signing %s", base, id.SigningKeyFingerprint)
		}
		return fmt.Sprintf("ssh signing %s", id.SigningKeyFingerprint)
	}
	return base
}

// CollectLocalGitIdentity resolves local git user.name, user.email, and any
// unencrypted local SSH commit signing key (`gpg.format == "ssh"`).
// When homeDir matches the active OS home directory, git resolves config from
// workDir (honoring repo .git/config, includeIf rules, ~/.gitconfig, and system
// config). When homeDir is an isolated directory (e.g. tests), lookup and key
// file reads are strictly confined to homeDir (and workDir only if inside
// homeDir) so the host developer's ~/.gitconfig and ~/.ssh never leak into
// isolated test runs.
func CollectLocalGitIdentity(homeDir, workDir string) LocalGitIdentity {
	if strings.TrimSpace(homeDir) == "" {
		return LocalGitIdentity{}
	}
	out := LocalGitIdentity{
		Name:  sanitizeGitIdentityField(readLocalGitConfigKey(homeDir, workDir, "user.name")),
		Email: sanitizeGitIdentityField(readLocalGitConfigKey(homeDir, workDir, "user.email")),
	}
	if signing, ok := collectLocalGitSSHSigningKey(homeDir, workDir); ok {
		out.SigningEnabled = true
		out.SigningKeyFingerprint = signing.fingerprint
		out.SigningPublicKey = signing.publicKeyLine
		out.signingPrivateKeyPEM = signing.privateKeyPEM
	}
	return out
}

// BuildGitIdentityRuntime constructs RAM-only gitconfig (and optional 0600 SSH
// signing key) runtime files and the matching GIT_CONFIG_GLOBAL environment
// variable override.
// Using GIT_CONFIG_GLOBAL ensures both `git commit` and `git config user.*`
// immediately reflect the developer's identity (and Verified SSH signature)
// without ever writing to disk or baking personal info into Golden Snapshots,
// while still allowing per-repo `git config user.*` overrides.
func BuildGitIdentityRuntime(id LocalGitIdentity) (files []EphemeralRuntimeFile, envKey, envVal string, ok bool) {
	name := sanitizeGitIdentityField(id.Name)
	email := sanitizeGitIdentityField(id.Email)

	var (
		parsedSigning parsedCLISSHSigningKey
		useSigning    bool
	)
	if id.SigningEnabled && strings.TrimSpace(id.signingPrivateKeyPEM) != "" {
		if parsed, err := parseUnencryptedCLISSHSigningKey(id.signingPrivateKeyPEM); err == nil {
			parsedSigning = parsed
			useSigning = true
		}
	}

	if name == "" && email == "" && !useSigning {
		return nil, "", "", false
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
	if useSigning {
		fmt.Fprintf(&b, "\tsigningkey = %s\n", quoteGitConfigValue(vmRuntimeGitSigningKeyPath))
		b.WriteString("[gpg]\n")
		b.WriteString("\tformat = ssh\n")
		b.WriteString("[commit]\n")
		b.WriteString("\tgpgsign = true\n")
	}

	gitCfgFile := EphemeralRuntimeFile{
		Path:    runtimeGitConfigRelPath,
		Content: b.String(),
		Mode:    "0600",
	}

	if !useSigning {
		return []EphemeralRuntimeFile{gitCfgFile}, "GIT_CONFIG_GLOBAL", vmRuntimeGitConfigPath, true
	}

	out := []EphemeralRuntimeFile{
		{
			Path:    runtimeGitSigningKeyRelPath,
			Content: parsedSigning.privateKeyPEM,
			Mode:    "0600",
		},
		{
			Path:    runtimeGitSigningPubRelPath,
			Content: parsedSigning.publicKeyLine + "\n",
			Mode:    "0600",
		},
		gitCfgFile,
	}
	return out, "GIT_CONFIG_GLOBAL", vmRuntimeGitConfigPath, true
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
	return sanitizeSingleLineGitField(raw, maxGitIdentityFieldBytes)
}

func sanitizeSingleLineGitField(raw string, maxLen int) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxLen {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return s
}

func collectLocalGitSSHSigningKey(homeDir, workDir string) (parsedCLISSHSigningKey, bool) {
	gpgFormat := strings.TrimSpace(readLocalGitConfigKey(homeDir, workDir, "gpg.format"))
	signingKey := sanitizeSingleLineGitField(readLocalGitConfigKey(homeDir, workDir, "user.signingkey"), maxSSHSigningKeyConfigBytes)
	gpgSign := strings.TrimSpace(readLocalGitConfigKey(homeDir, workDir, "commit.gpgsign"))

	if !strings.EqualFold(gpgFormat, "ssh") || signingKey == "" || isExplicitCLIGitFalse(gpgSign) {
		return parsedCLISSHSigningKey{}, false
	}

	activeHome := isActiveOSHomeDir(homeDir)
	sshDir := filepath.Join(homeDir, ".ssh")

	// Case C: inline SSH public key (`key::ssh-ed25519 ...` or `ssh-ed25519 ...` / `ecdsa-sha2-...` / `ssh-rsa ...`).
	if inlinePub, ok := parseInlineCLISSHSigningPubKey(signingKey); ok {
		matches, err := filepath.Glob(filepath.Join(sshDir, "*.pub"))
		if err != nil || len(matches) == 0 {
			return parsedCLISSHSigningKey{}, false
		}
		sort.Strings(matches)
		for _, pubPath := range matches {
			if !activeHome && !isPathWithin(pubPath, homeDir) {
				continue
			}
			pubBytes, ok := readBoundedCLIRegularFile(pubPath, maxSSHSigningPublicKeyBytes)
			if !ok {
				continue
			}
			candPub, _, _, _, err := ssh.ParseAuthorizedKey(pubBytes)
			if err != nil || !bytes.Equal(candPub.Marshal(), inlinePub.Marshal()) {
				continue
			}
			privPath := strings.TrimSuffix(pubPath, ".pub")
			if !activeHome && !isPathWithin(privPath, homeDir) {
				continue
			}
			if parsed, ok := loadAndVerifyCLISSHPrivateKeyFile(privPath, inlinePub); ok {
				return parsed, true
			}
		}
		return parsedCLISSHSigningKey{}, false
	}

	// Case A (.pub path) & Case B (direct private key path).
	expanded := expandLocalSigningKeyPath(signingKey, homeDir, workDir, activeHome)
	if expanded == "" {
		return parsedCLISSHSigningKey{}, false
	}
	if !activeHome && !isPathWithin(expanded, homeDir) {
		return parsedCLISSHSigningKey{}, false
	}
	if strings.HasSuffix(expanded, ".pub") {
		pubBytes, ok := readBoundedCLIRegularFile(expanded, maxSSHSigningPublicKeyBytes)
		if !ok {
			return parsedCLISSHSigningKey{}, false
		}
		expectedPub, _, _, _, err := ssh.ParseAuthorizedKey(pubBytes)
		if err != nil {
			return parsedCLISSHSigningKey{}, false
		}
		privPath := strings.TrimSuffix(expanded, ".pub")
		if !activeHome && !isPathWithin(privPath, homeDir) {
			return parsedCLISSHSigningKey{}, false
		}
		return loadAndVerifyCLISSHPrivateKeyFile(privPath, expectedPub)
	}
	return loadAndVerifyCLISSHPrivateKeyFile(expanded, nil)
}

func isExplicitCLIGitFalse(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "false", "no", "off", "0":
		return true
	default:
		return false
	}
}

func parseInlineCLISSHSigningPubKey(raw string) (ssh.PublicKey, bool) {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "key::") {
		trimmed = strings.TrimSpace(trimmed[len("key::"):])
	} else if !strings.HasPrefix(lower, "ssh-") &&
		!strings.HasPrefix(lower, "ecdsa-sha2-") &&
		!strings.HasPrefix(lower, "sk-ssh-") &&
		!strings.HasPrefix(lower, "sk-ecdsa-") {
		return nil, false
	}
	if trimmed == "" {
		return nil, false
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return nil, false
	}
	return pub, true
}

func expandLocalSigningKeyPath(rawPath, homeDir, workDir string, activeHome bool) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		rest := strings.TrimPrefix(strings.TrimPrefix(p[1:], "/"), `\`)
		if rest == "" {
			return filepath.Clean(homeDir)
		}
		return filepath.Join(homeDir, filepath.FromSlash(rest))
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	baseDir := homeDir
	if strings.TrimSpace(workDir) != "" && (activeHome || isPathWithin(workDir, homeDir)) {
		baseDir = workDir
	}
	return filepath.Join(baseDir, filepath.FromSlash(p))
}

func parseUnencryptedCLISSHSigningKey(raw string) (parsedCLISSHSigningKey, error) {
	if len(raw) > maxSSHSigningPrivateKeyBytes || strings.IndexByte(raw, 0) >= 0 {
		return parsedCLISSHSigningKey{}, errors.New("invalid ssh signing key")
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	trimmed := strings.TrimSpace(normalized)
	if trimmed == "" {
		return parsedCLISSHSigningKey{}, errors.New("empty ssh signing key")
	}
	pemWithNewline := trimmed + "\n"
	if len(pemWithNewline) > maxSSHSigningPrivateKeyBytes {
		return parsedCLISSHSigningKey{}, errors.New("ssh signing key exceeds size limit")
	}
	signer, err := ssh.ParsePrivateKey([]byte(pemWithNewline))
	if err != nil {
		return parsedCLISSHSigningKey{}, err
	}
	pub := signer.PublicKey()
	return parsedCLISSHSigningKey{
		privateKeyPEM: pemWithNewline,
		publicKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		fingerprint:   ssh.FingerprintSHA256(pub),
	}, nil
}

func loadAndVerifyCLISSHPrivateKeyFile(privPath string, expectedPub ssh.PublicKey) (parsedCLISSHSigningKey, bool) {
	privBytes, ok := readBoundedCLIRegularFile(privPath, maxSSHSigningPrivateKeyBytes)
	if !ok {
		return parsedCLISSHSigningKey{}, false
	}
	normalized := strings.ReplaceAll(string(privBytes), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	pemWithNewline := strings.TrimRight(normalized, "\n") + "\n"
	if strings.TrimSpace(pemWithNewline) == "" {
		return parsedCLISSHSigningKey{}, false
	}
	signer, err := ssh.ParsePrivateKey([]byte(pemWithNewline))
	if err != nil {
		return parsedCLISSHSigningKey{}, false
	}
	pub := signer.PublicKey()
	if expectedPub != nil && !bytes.Equal(pub.Marshal(), expectedPub.Marshal()) {
		return parsedCLISSHSigningKey{}, false
	}
	return parsedCLISSHSigningKey{
		privateKeyPEM: pemWithNewline,
		publicKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		fingerprint:   ssh.FingerprintSHA256(pub),
	}, true
}

func readBoundedCLIRegularFile(path string, maxBytes int64) ([]byte, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) == 0 || int64(len(data)) > maxBytes || bytes.IndexByte(data, 0) >= 0 {
		return nil, false
	}
	return data, true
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
	rfs, envKey, envVal, ok := BuildGitIdentityRuntime(gitID)
	if !ok || len(rfs) == 0 {
		return
	}
	if len(*files)+len(rfs) > maxLocalAuthFiles {
		// If signed identity (3 files) exceeds cap but unsigned (1 file) fits, degrade cleanly to unsigned identity.
		if gitID.SigningEnabled && len(*files)+1 <= maxLocalAuthFiles {
			unsigned := LocalGitIdentity{Name: gitID.Name, Email: gitID.Email}
			if fallbackRFs, fk, fv, fOK := BuildGitIdentityRuntime(unsigned); fOK && len(*files)+len(fallbackRFs) <= maxLocalAuthFiles {
				if logOut != nil {
					fmt.Fprintf(logOut, "litchi: warning: skipping local SSH signing key (exceeds %d runtime file limit)\n", maxLocalAuthFiles)
				}
				gitID = unsigned
				rfs, envKey, envVal = fallbackRFs, fk, fv
			} else {
				if logOut != nil {
					fmt.Fprintf(logOut, "litchi: warning: skipping local git identity (exceeds %d runtime file limit)\n", maxLocalAuthFiles)
				}
				return
			}
		} else {
			if logOut != nil {
				fmt.Fprintf(logOut, "litchi: warning: skipping local git identity (exceeds %d runtime file limit)\n", maxLocalAuthFiles)
			}
			return
		}
	}
	*files = append(*files, rfs...)
	if *env == nil {
		*env = make(map[string]string, 1)
	}
	(*env)[envKey] = envVal
	if logOut != nil {
		fmt.Fprintf(logOut, "litchi: forwarding local git identity (%s) transiently to VM tmpfs\n", gitID.Summary())
	}
}
