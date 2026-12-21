package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"golang.org/x/crypto/ssh"
)

const (
	RuntimeGitConfigRelPath        = "git/gitconfig"
	RuntimeGitSigningKeyRelPath    = "git/signing_key"
	RuntimeGitSigningPubKeyRelPath = "git/signing_key.pub"

	VMRuntimeGitConfigPath     = "/run/litchi/runtime/git/gitconfig"
	VMRuntimeGitSigningKeyPath = "/run/litchi/runtime/git/signing_key"

	EnvCallerGitIdentityMarker      = "LITCHI_CALLER_GIT_IDENTITY"
	EnvRunExplicitGitIdentityMarker = "LITCHI_RUN_EXPLICIT_GIT_IDENTITY"

	GitSSHSigningKeySecret = "GIT_SSH_SIGNING_KEY"

	GitSigningSourceVault    = "vault"
	GitSigningSourceLocalGit = "local_git"
	GitSigningSourceNone     = "none"
	GitSigningFormatSSH      = "ssh"

	DefaultGitUserName  = "Open Litchi"
	DefaultGitUserEmail = "litchi@open-litchi.local"

	localGitConfigTimeout        = 1500 * time.Millisecond
	gitHubLookupTimeout          = 2 * time.Second
	gitHubIdentityCacheTTL       = 10 * time.Minute
	maxGitIdentityFieldLen       = 256
	maxSSHSigningKeyConfigLen    = 8192
	maxSSHSigningPublicKeyBytes  = 16 * 1024 // 16 KiB
	maxSSHSigningPrivateKeyBytes = 32 * 1024 // 32 KiB
)

var (
	errSSHKeyPassphraseProtected = errors.New("ssh private key is passphrase-protected")
	errSSHKeyTooLarge            = errors.New("ssh private key exceeds maximum size")
)

type GitIdentitySource string

const (
	GitIdentitySourceVault    GitIdentitySource = "vault"
	GitIdentitySourceLocalGit GitIdentitySource = "local_git"
	GitIdentitySourceGitHub   GitIdentitySource = "github"
	GitIdentitySourceDefault  GitIdentitySource = "default"
)

// GitIdentityStatus describes the configured Vault override, effective Git
// commit identity, and non-secret SSH commit signing metadata automatically
// injected into sandbox VMs and agent runs.
type GitIdentityStatus struct {
	ConfiguredName        string            `json:"configured_name"`
	ConfiguredEmail       string            `json:"configured_email"`
	EffectiveName         string            `json:"effective_name"`
	EffectiveEmail        string            `json:"effective_email"`
	Source                GitIdentitySource `json:"source"` // "vault" | "local_git" | "github" | "default"
	SigningEnabled        bool              `json:"signing_enabled"`
	SigningSource         string            `json:"signing_source"`                    // "vault" | "local_git" | "none"
	SigningFormat         string            `json:"signing_format,omitempty"`          // "ssh" (when SigningEnabled)
	SigningKeyFingerprint string            `json:"signing_key_fingerprint,omitempty"` // "SHA256:..." (public fingerprint ONLY, never private key!)
	SigningPublicKey      string            `json:"signing_public_key,omitempty"`      // "ssh-ed25519 AAAA..." (public key line ONLY, never private key!)
}

type updateGitIdentityRequest struct {
	Name          string  `json:"name"`
	Email         string  `json:"email"`
	SSHSigningKey *string `json:"ssh_signing_key,omitempty"`
}

type parsedSSHSigningKey struct {
	privateKeyPEM string
	publicKeyLine string
	fingerprint   string
}

type resolvedGitIdentity struct {
	status        GitIdentityStatus
	signingKeyPEM string
}

type ghUserPayload struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type cachedGitHubIdentity struct {
	name      string
	email     string
	expiresAt time.Time
}

// IsGitIdentityEnvKey reports whether key is a non-secret Git author/committer
// or config path variable that must not be treated as an opaque secret token
// during error redaction.
func IsGitIdentityEnvKey(key string) bool {
	switch strings.TrimSpace(key) {
	case "GIT_CONFIG_GLOBAL",
		"GIT_AUTHOR_NAME",
		"GIT_AUTHOR_EMAIL",
		"GIT_COMMITTER_NAME",
		"GIT_COMMITTER_EMAIL",
		"GIT_USER_NAME",
		"GIT_USER_EMAIL",
		EnvCallerGitIdentityMarker,
		EnvRunExplicitGitIdentityMarker:
		return true
	default:
		return false
	}
}

// ResolveGitIdentity deterministically resolves the Git commit identity and
// non-secret SSH commit signing metadata for projectID (or global when
// projectID == "") in strict priority order:
//  1. "vault"     — project scope first, then global scope (GIT_USER_* -> GIT_AUTHOR_*, GIT_SSH_SIGNING_KEY)
//  2. "local_git" — `git config --global` user.name, user.email, and unencrypted SSH signing key
//  3. "github"    — `gh api user` or `GET https://api.github.com/user` via Vault token
//  4. "default"   — "Open Litchi <litchi@open-litchi.local>"
func (h *Hub) ResolveGitIdentity(ctx context.Context, projectID string) GitIdentityStatus {
	return h.resolveGitIdentityWithSigningKey(ctx, projectID).status
}

func (h *Hub) resolveGitIdentityWithSigningKey(ctx context.Context, projectID string) resolvedGitIdentity {
	if ctx == nil {
		ctx = context.Background()
	}

	vaultVals := h.readVaultGitIdentitySecrets(ctx, strings.TrimSpace(projectID))

	status := GitIdentityStatus{
		ConfiguredName:  vaultVals.globalUserName,
		ConfiguredEmail: vaultVals.globalUserEmail,
		SigningEnabled:  false,
		SigningSource:   GitSigningSourceNone,
	}

	effectiveName := vaultVals.effectiveName
	effectiveEmail := vaultVals.effectiveEmail
	var source GitIdentitySource
	if effectiveName != "" || effectiveEmail != "" {
		source = GitIdentitySourceVault
	}

	// Tier 2: local_git (`git config --global user.name` / `user.email`).
	if effectiveName == "" || effectiveEmail == "" {
		localName, localEmail := h.detectLocalGitIdentity(ctx)
		usedLocal := false
		if effectiveName == "" && localName != "" {
			effectiveName = localName
			usedLocal = true
		}
		if effectiveEmail == "" && localEmail != "" {
			effectiveEmail = localEmail
			usedLocal = true
		}
		if usedLocal && source == "" {
			source = GitIdentitySourceLocalGit
		}
	}

	// Tier 3: github (`gh api user` or `GET https://api.github.com/user` with Vault token).
	if effectiveName == "" || effectiveEmail == "" {
		ghName, ghEmail := h.detectGitHubIdentity(ctx, vaultVals.gitHubToken)
		usedGH := false
		if effectiveName == "" && ghName != "" {
			effectiveName = ghName
			usedGH = true
		}
		if effectiveEmail == "" && ghEmail != "" {
			effectiveEmail = ghEmail
			usedGH = true
		}
		if usedGH && source == "" {
			source = GitIdentitySourceGitHub
		}
	}

	// Tier 4: default safety net.
	if effectiveName == "" {
		effectiveName = DefaultGitUserName
	}
	if effectiveEmail == "" {
		effectiveEmail = DefaultGitUserEmail
	}
	if source == "" {
		source = GitIdentitySourceDefault
	}

	status.EffectiveName = effectiveName
	status.EffectiveEmail = effectiveEmail
	status.Source = source

	// SSH Commit Signing resolution:
	// Tier 1 ("vault"): project-scoped GIT_SSH_SIGNING_KEY -> global GIT_SSH_SIGNING_KEY.
	var signingKeyPEM string
	if vaultVals.hasSigningKey {
		status.SigningEnabled = true
		status.SigningSource = GitSigningSourceVault
		status.SigningFormat = GitSigningFormatSSH
		status.SigningKeyFingerprint = vaultVals.signingKey.fingerprint
		status.SigningPublicKey = vaultVals.signingKey.publicKeyLine
		signingKeyPEM = vaultVals.signingKey.privateKeyPEM
	} else if localSigning, ok := h.detectLocalGitSigningKey(ctx); ok {
		// Tier 2 ("local_git"): unencrypted local SSH signing key from git config.
		status.SigningEnabled = true
		status.SigningSource = GitSigningSourceLocalGit
		status.SigningFormat = GitSigningFormatSSH
		status.SigningKeyFingerprint = localSigning.fingerprint
		status.SigningPublicKey = localSigning.publicKeyLine
		signingKeyPEM = localSigning.privateKeyPEM
	}

	return resolvedGitIdentity{
		status:        status,
		signingKeyPEM: signingKeyPEM,
	}
}

type vaultGitIdentitySecrets struct {
	globalUserName  string
	globalUserEmail string
	effectiveName   string
	effectiveEmail  string
	gitHubToken     string
	hasSigningKey   bool
	signingKey      parsedSSHSigningKey
}

func (h *Hub) readVaultGitIdentitySecrets(ctx context.Context, projectID string) vaultGitIdentitySecrets {
	var out vaultGitIdentitySecrets
	if h == nil || h.vault == nil || h.store == nil {
		return out
	}

	secrets, err := h.store.ListSecretsForEnv(ctx, projectID)
	if err != nil {
		return out
	}

	var (
		globalAuthorName, globalAuthorEmail string
		projUserName, projAuthorName        string
		projUserEmail, projAuthorEmail      string
		globalGHToken, globalGHTokenAlt     string
		projGHToken, projGHTokenAlt         string
		globalSigningKey, projSigningKey    string
	)

	for _, sec := range secrets {
		switch sec.Key {
		case "GIT_USER_NAME", "GIT_AUTHOR_NAME",
			"GIT_USER_EMAIL", "GIT_AUTHOR_EMAIL",
			"GITHUB_TOKEN", "GH_TOKEN",
			GitSSHSigningKeySecret:
		default:
			continue
		}

		plain, err := h.vault.Decrypt(sec.Ciphertext, sec.Nonce)
		if err != nil {
			continue
		}
		raw := string(plain)

		switch sec.Key {
		case "GIT_USER_NAME":
			val := sanitizeGitIdentityField(raw)
			if sec.Scope == "project" {
				projUserName = val
			} else {
				out.globalUserName = val
			}
		case "GIT_AUTHOR_NAME":
			val := sanitizeGitIdentityField(raw)
			if sec.Scope == "project" {
				projAuthorName = val
			} else {
				globalAuthorName = val
			}
		case "GIT_USER_EMAIL":
			val := sanitizeGitIdentityField(raw)
			if sec.Scope == "project" {
				projUserEmail = val
			} else {
				out.globalUserEmail = val
			}
		case "GIT_AUTHOR_EMAIL":
			val := sanitizeGitIdentityField(raw)
			if sec.Scope == "project" {
				projAuthorEmail = val
			} else {
				globalAuthorEmail = val
			}
		case "GITHUB_TOKEN":
			tok := SanitizeSecretValue("GITHUB_TOKEN", raw)
			if sec.Scope == "project" {
				projGHToken = tok
			} else {
				globalGHToken = tok
			}
		case "GH_TOKEN":
			tok := SanitizeSecretValue("GITHUB_TOKEN", raw)
			if sec.Scope == "project" {
				projGHTokenAlt = tok
			} else {
				globalGHTokenAlt = tok
			}
		case GitSSHSigningKeySecret:
			if sec.Scope == "project" {
				projSigningKey = raw
			} else {
				globalSigningKey = raw
			}
		}
	}

	out.effectiveName = firstNonEmptyGitField(projUserName, projAuthorName, out.globalUserName, globalAuthorName)
	out.effectiveEmail = firstNonEmptyGitField(projUserEmail, projAuthorEmail, out.globalUserEmail, globalAuthorEmail)
	out.gitHubToken = firstNonEmptyGitField(projGHToken, projGHTokenAlt, globalGHToken, globalGHTokenAlt)

	for _, candidate := range []string{projSigningKey, globalSigningKey} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		if parsed, err := parseUnencryptedSSHSigningKey(candidate); err == nil {
			out.signingKey = parsed
			out.hasSigningKey = true
			break
		}
	}
	return out
}

func (h *Hub) detectLocalGitSigningKey(ctx context.Context) (parsedSSHSigningKey, bool) {
	hooks := h.effectiveDiscoveryHooks()
	if hooks.detectLocalGitSigning == nil {
		return parsedSSHSigningKey{}, false
	}
	cfg := hooks.detectLocalGitSigning(ctx)
	var sshDir string
	if hooks.sshDir != nil {
		sshDir = strings.TrimSpace(hooks.sshDir())
	}
	return resolveLocalGitSSHSigningKey(cfg, sshDir)
}

func (h *Hub) detectLocalGitIdentity(ctx context.Context) (name, email string) {
	hooks := h.effectiveDiscoveryHooks()
	if hooks.detectLocalGit == nil {
		return "", ""
	}
	n, e := hooks.detectLocalGit(ctx)
	return sanitizeGitIdentityField(n), sanitizeGitIdentityField(e)
}

func (h *Hub) detectGitHubIdentity(ctx context.Context, vaultGHToken string) (name, email string) {
	hooks := h.effectiveDiscoveryHooks()

	if hooks.detectGitHubCLI != nil {
		n, e := h.lookupCachedGitHubIdentity("gh_cli", func() (ghUserPayload, error) {
			return hooks.detectGitHubCLI(ctx)
		})
		if name == "" {
			name = n
		}
		if email == "" {
			email = e
		}
	}

	if (name == "" || email == "") && vaultGHToken != "" && hooks.fetchGitHubUser != nil {
		sum := sha256.Sum256([]byte(vaultGHToken))
		cacheKey := "tok:" + hex.EncodeToString(sum[:])
		n, e := h.lookupCachedGitHubIdentity(cacheKey, func() (ghUserPayload, error) {
			return hooks.fetchGitHubUser(ctx, vaultGHToken)
		})
		if name == "" {
			name = n
		}
		if email == "" {
			email = e
		}
	}

	return name, email
}

func (h *Hub) lookupCachedGitHubIdentity(cacheKey string, fetch func() (ghUserPayload, error)) (name, email string) {
	now := time.Now()
	h.gitIdentityMu.Lock()
	if entry, ok := h.ghIdentityCache[cacheKey]; ok && now.Before(entry.expiresAt) {
		h.gitIdentityMu.Unlock()
		return entry.name, entry.email
	}
	h.gitIdentityMu.Unlock()

	payload, err := fetch()
	if err != nil {
		return "", ""
	}
	n, e := extractGitHubIdentity(payload)
	if n == "" && e == "" {
		return "", ""
	}

	h.gitIdentityMu.Lock()
	if h.ghIdentityCache == nil {
		h.ghIdentityCache = make(map[string]cachedGitHubIdentity)
	}
	h.ghIdentityCache[cacheKey] = cachedGitHubIdentity{
		name:      n,
		email:     e,
		expiresAt: time.Now().Add(gitHubIdentityCacheTTL),
	}
	h.gitIdentityMu.Unlock()
	return n, e
}

func extractGitHubIdentity(u ghUserPayload) (name, email string) {
	login := sanitizeGitIdentityField(u.Login)
	name = sanitizeGitIdentityField(u.Name)
	if name == "" {
		name = login
	}
	email = sanitizeGitIdentityField(u.Email)
	if email == "" && login != "" {
		if u.ID > 0 {
			email = fmt.Sprintf("%d+%s@users.noreply.github.com", u.ID, login)
		} else {
			email = fmt.Sprintf("%s@users.noreply.github.com", login)
		}
	}
	return name, email
}

func defaultDetectLocalGit(ctx context.Context) (name, email string) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", ""
	}
	return readGlobalGitConfigValue(ctx, "user.name"), readGlobalGitConfigValue(ctx, "user.email")
}

func defaultDetectLocalGitSigning(ctx context.Context) localGitSigningConfig {
	if _, err := exec.LookPath("git"); err != nil {
		return localGitSigningConfig{}
	}
	return localGitSigningConfig{
		gpgFormat:  readGlobalGitConfigRaw(ctx, "gpg.format", maxGitIdentityFieldLen),
		signingKey: readGlobalGitConfigRaw(ctx, "user.signingkey", maxSSHSigningKeyConfigLen),
		gpgSign:    readGlobalGitConfigRaw(ctx, "commit.gpgsign", maxGitIdentityFieldLen),
	}
}

func readGlobalGitConfigValue(parent context.Context, key string) string {
	return sanitizeGitIdentityField(readGlobalGitConfigRaw(parent, key, maxGitIdentityFieldLen))
}

func readGlobalGitConfigRaw(parent context.Context, key string, maxLen int) string {
	ctx, cancel := context.WithTimeout(parent, localGitConfigTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--global", "--get", key)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return sanitizeSingleLineField(string(out), maxLen)
}

func defaultDetectGitHubCLI(parent context.Context) (ghUserPayload, error) {
	ghBin, err := exec.LookPath("gh")
	if err != nil || ghBin == "" {
		return ghUserPayload{}, errors.New("gh binary not found")
	}
	ctx, cancel := context.WithTimeout(parent, gitHubLookupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ghBin, "api", "user")
	out, err := cmd.Output()
	if err != nil {
		return ghUserPayload{}, err
	}
	var payload ghUserPayload
	if err := json.Unmarshal(out, &payload); err != nil {
		return ghUserPayload{}, err
	}
	return payload, nil
}

func defaultFetchGitHubUser(parent context.Context, token string) (ghUserPayload, error) {
	if strings.TrimSpace(token) == "" {
		return ghUserPayload{}, errors.New("empty github token")
	}
	ctx, cancel := context.WithTimeout(parent, gitHubLookupTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return ghUserPayload{}, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "open-litchi")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ghUserPayload{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ghUserPayload{}, fmt.Errorf("github api /user returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ghUserPayload{}, err
	}
	var payload ghUserPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return ghUserPayload{}, err
	}
	return payload, nil
}

func (h *Hub) handleGetGitIdentity(w http.ResponseWriter, r *http.Request) {
	status := h.ResolveGitIdentity(r.Context(), "")
	WriteJSON(w, http.StatusOK, status)
}

func (h *Hub) handlePutGitIdentity(w http.ResponseWriter, r *http.Request) {
	var req updateGitIdentityRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	rawName := strings.TrimSpace(req.Name)
	rawEmail := strings.TrimSpace(req.Email)
	if rawName != "" && sanitizeGitIdentityField(rawName) == "" {
		WriteJSONError(w, http.StatusBadRequest, "invalid git author name")
		return
	}
	if rawEmail != "" && sanitizeGitIdentityField(rawEmail) == "" {
		WriteJSONError(w, http.StatusBadRequest, "invalid git author email")
		return
	}

	var normalizedSigningKey string
	updateSigningKey := req.SSHSigningKey != nil
	if updateSigningKey {
		if strings.TrimSpace(*req.SSHSigningKey) != "" {
			parsed, err := parseUnencryptedSSHSigningKey(*req.SSHSigningKey)
			if err != nil {
				switch {
				case errors.Is(err, errSSHKeyPassphraseProtected):
					WriteJSONError(w, http.StatusBadRequest, "ssh_signing_key is passphrase-encrypted; provide an unencrypted SSH private key")
				case errors.Is(err, errSSHKeyTooLarge):
					WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("ssh_signing_key exceeds %d byte limit", maxSSHSigningPrivateKeyBytes))
				default:
					WriteJSONError(w, http.StatusBadRequest, "invalid ssh_signing_key: must be a valid unencrypted SSH private key")
				}
				return
			}
			normalizedSigningKey = parsed.privateKeyPEM
		}
	}

	name := sanitizeGitIdentityField(rawName)
	email := sanitizeGitIdentityField(rawEmail)

	if err := h.setOrClearGlobalSecret(r.Context(), "GIT_USER_NAME", name); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := h.setOrClearGlobalSecret(r.Context(), "GIT_USER_EMAIL", email); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if updateSigningKey {
		if err := h.setOrClearGlobalSecret(r.Context(), GitSSHSigningKeySecret, normalizedSigningKey); err != nil {
			WriteJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	status := h.ResolveGitIdentity(r.Context(), "")
	WriteJSON(w, http.StatusOK, status)
}

func (h *Hub) setOrClearGlobalSecret(ctx context.Context, key, value string) error {
	if value == "" {
		secrets, err := h.store.ListSecretsForEnv(ctx, "")
		if err != nil {
			return err
		}
		for _, sec := range secrets {
			if sec.Scope == "global" && sec.ProjectID == "" && sec.Key == key {
				if dErr := h.store.DeleteSecret(ctx, sec.ID); dErr != nil && !errors.Is(dErr, store.ErrNotFound) {
					return dErr
				}
			}
		}
		return nil
	}

	ct, nonce, err := h.vault.Encrypt([]byte(value))
	if err != nil {
		return fmt.Errorf("encrypt %s: %w", key, err)
	}
	_, err = h.store.UpsertSecret(ctx, store.Secret{
		ID:         uuid.NewString(),
		Scope:      "global",
		ProjectID:  "",
		Key:        key,
		Ciphertext: ct,
		Nonce:      nonce,
	})
	return err
}

func (h *Hub) injectEnvironmentGitIdentity(
	ctx context.Context,
	projectID string,
	runtimeEnv map[string]string,
	runtimeFiles *[]protocol.RuntimeFile,
	ephemeralFiles []protocol.RuntimeFile,
) {
	resolved := h.resolveGitIdentityWithSigningKey(ctx, projectID)
	id := resolved.status

	var (
		callerGitCfg       protocol.RuntimeFile
		callerHasGitConfig bool
	)
	if rf, ok := findRuntimeFileAtPath(ephemeralFiles, RuntimeGitConfigRelPath); ok {
		callerGitCfg = rf
		callerHasGitConfig = true
	} else if runtimeFiles != nil {
		if rf, ok := findRuntimeFileAtPath(*runtimeFiles, RuntimeGitConfigRelPath); ok {
			callerGitCfg = rf
			callerHasGitConfig = true
		}
	}

	if runtimeFiles != nil {
		callerHasSigningKey := hasRuntimeFileAtPath(*runtimeFiles, RuntimeGitSigningKeyRelPath) ||
			hasRuntimeFileAtPath(ephemeralFiles, RuntimeGitSigningKeyRelPath)

		useSigning := resolved.signingKeyPEM != "" && !callerHasGitConfig && !callerHasSigningKey
		if useSigning {
			*runtimeFiles = append(*runtimeFiles, protocol.RuntimeFile{
				Path:    RuntimeGitSigningKeyRelPath,
				Content: resolved.signingKeyPEM,
				Mode:    "0600",
			})
			if id.SigningPublicKey != "" &&
				!hasRuntimeFileAtPath(*runtimeFiles, RuntimeGitSigningPubKeyRelPath) &&
				!hasRuntimeFileAtPath(ephemeralFiles, RuntimeGitSigningPubKeyRelPath) {
				*runtimeFiles = append(*runtimeFiles, protocol.RuntimeFile{
					Path:    RuntimeGitSigningPubKeyRelPath,
					Content: strings.TrimSpace(id.SigningPublicKey) + "\n",
					Mode:    "0600",
				})
			}
		}

		if !callerHasGitConfig {
			signingKeyPath := ""
			if useSigning {
				signingKeyPath = VMRuntimeGitSigningKeyPath
			}
			*runtimeFiles = append(*runtimeFiles, protocol.RuntimeFile{
				Path:    RuntimeGitConfigRelPath,
				Content: formatGitConfig(id.EffectiveName, id.EffectiveEmail, signingKeyPath),
				Mode:    "0600",
			})
		}
	}

	if runtimeEnv == nil {
		return
	}
	callerHasExplicitEnvIdentity := strings.TrimSpace(runtimeEnv["GIT_AUTHOR_NAME"]) != "" ||
		strings.TrimSpace(runtimeEnv["GIT_AUTHOR_EMAIL"]) != "" ||
		strings.TrimSpace(runtimeEnv["GIT_COMMITTER_NAME"]) != "" ||
		strings.TrimSpace(runtimeEnv["GIT_COMMITTER_EMAIL"]) != ""
	if callerHasGitConfig || callerHasExplicitEnvIdentity {
		runtimeEnv[EnvCallerGitIdentityMarker] = "1"
	}

	setEnvIfUnset(runtimeEnv, "GIT_CONFIG_GLOBAL", VMRuntimeGitConfigPath)
	if callerHasGitConfig {
		callerName, callerEmail := parseGitConfigUserIdentity(callerGitCfg.Content)
		setEnvIfUnset(runtimeEnv, "GIT_AUTHOR_NAME", callerName)
		setEnvIfUnset(runtimeEnv, "GIT_AUTHOR_EMAIL", callerEmail)
		setEnvIfUnset(runtimeEnv, "GIT_COMMITTER_NAME", callerName)
		setEnvIfUnset(runtimeEnv, "GIT_COMMITTER_EMAIL", callerEmail)
		return
	}
	setEnvIfUnset(runtimeEnv, "GIT_AUTHOR_NAME", id.EffectiveName)
	setEnvIfUnset(runtimeEnv, "GIT_AUTHOR_EMAIL", id.EffectiveEmail)
	setEnvIfUnset(runtimeEnv, "GIT_COMMITTER_NAME", id.EffectiveName)
	setEnvIfUnset(runtimeEnv, "GIT_COMMITTER_EMAIL", id.EffectiveEmail)
}

func findRuntimeFileAtPath(files []protocol.RuntimeFile, relPath string) (protocol.RuntimeFile, bool) {
	want := strings.TrimPrefix(strings.TrimSpace(relPath), "./")
	for i := len(files) - 1; i >= 0; i-- {
		got := strings.TrimPrefix(strings.TrimSpace(files[i].Path), "./")
		if got == want {
			return files[i], true
		}
	}
	return protocol.RuntimeFile{}, false
}

func hasRuntimeFileAtPath(files []protocol.RuntimeFile, relPath string) bool {
	_, ok := findRuntimeFileAtPath(files, relPath)
	return ok
}

// parseGitConfigUserIdentity extracts [user] name and email from a gitconfig
// payload, handling quoted strings (with \" and \\ escapes), inline # / ;
// comments outside quotes, and ignoring subsections such as [user "work"].
func parseGitConfigUserIdentity(content string) (name, email string) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	inUserSection := false
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == ';' {
			continue
		}
		if trimmed[0] == '[' {
			secName, hasSub, rest, ok := parseGitConfigSectionHeader(trimmed)
			if !ok {
				inUserSection = false
				continue
			}
			inUserSection = strings.EqualFold(secName, "user") && !hasSub
			trimmed = strings.TrimLeft(rest, " \t")
			if trimmed == "" || trimmed[0] == '#' || trimmed[0] == ';' {
				continue
			}
		}
		if !inUserSection {
			continue
		}
		lhs, rhs, hasEq := strings.Cut(trimmed, "=")
		if !hasEq {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(lhs)) {
		case "name":
			name = parseGitConfigValue(rhs)
		case "email":
			email = parseGitConfigValue(rhs)
		}
	}
	return sanitizeGitIdentityField(name), sanitizeGitIdentityField(email)
}

func parseGitConfigSectionHeader(s string) (section string, hasSubsection bool, rest string, ok bool) {
	if len(s) == 0 || s[0] != '[' {
		return "", false, "", false
	}
	inQuotes := false
	closeIdx := -1
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if inQuotes {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == '"' {
				inQuotes = false
			}
			continue
		}
		if ch == '"' {
			inQuotes = true
			hasSubsection = true
			continue
		}
		if ch == ']' {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return "", false, "", false
	}
	inner := strings.TrimSpace(s[1:closeIdx])
	rest = s[closeIdx+1:]
	if inner == "" {
		return "", false, rest, false
	}
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if ch == '"' || ch == ' ' || ch == '\t' || ch == '.' {
			return inner[:i], true, rest, true
		}
	}
	return inner, hasSubsection, rest, true
}

func parseGitConfigValue(raw string) string {
	s := strings.TrimLeft(raw, " \t")
	var buf strings.Builder
	inQuotes := false
	trimmedLen := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case '\\':
				buf.WriteByte('\\')
			case '"':
				buf.WriteByte('"')
			case 'n':
				buf.WriteByte('\n')
			case 't':
				buf.WriteByte('\t')
			case 'b':
				buf.WriteByte('\b')
			default:
				buf.WriteByte(s[i])
			}
			trimmedLen = buf.Len()
			continue
		}
		if ch == '"' {
			inQuotes = !inQuotes
			if !inQuotes {
				trimmedLen = buf.Len()
			}
			continue
		}
		if !inQuotes && (ch == '#' || ch == ';') {
			break
		}
		buf.WriteByte(ch)
		if inQuotes || (ch != ' ' && ch != '\t') {
			trimmedLen = buf.Len()
		}
	}
	return buf.String()[:trimmedLen]
}

func setEnvIfUnset(env map[string]string, key, val string) {
	if strings.TrimSpace(val) == "" {
		return
	}
	if strings.TrimSpace(env[key]) == "" {
		env[key] = val
	}
}

func formatGitConfig(name, email, signingKeyPath string) string {
	var b strings.Builder
	b.WriteString("[user]\n")
	if n := sanitizeGitIdentityField(name); n != "" {
		fmt.Fprintf(&b, "\tname = %s\n", escapeGitConfigQuoted(n))
	}
	if e := sanitizeGitIdentityField(email); e != "" {
		fmt.Fprintf(&b, "\temail = %s\n", escapeGitConfigQuoted(e))
	}
	if sk := sanitizeSingleLineField(signingKeyPath, maxGitIdentityFieldLen); sk != "" {
		fmt.Fprintf(&b, "\tsigningkey = %s\n", escapeGitConfigQuoted(sk))
		b.WriteString("[gpg]\n")
		b.WriteString("\tformat = ssh\n")
		b.WriteString("[commit]\n")
		b.WriteString("\tgpgsign = true\n")
	}
	return b.String()
}

func escapeGitConfigQuoted(val string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(val)
	return `"` + escaped + `"`
}

func sanitizeGitIdentityField(raw string) string {
	return sanitizeSingleLineField(raw, maxGitIdentityFieldLen)
}

func sanitizeSingleLineField(raw string, maxLen int) string {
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

func parseUnencryptedSSHSigningKey(raw string) (parsedSSHSigningKey, error) {
	if len(raw) > maxSSHSigningPrivateKeyBytes {
		return parsedSSHSigningKey{}, errSSHKeyTooLarge
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return parsedSSHSigningKey{}, errors.New("ssh private key contains NUL byte")
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	trimmed := strings.TrimSpace(normalized)
	if trimmed == "" {
		return parsedSSHSigningKey{}, errors.New("empty ssh private key")
	}
	pemWithNewline := trimmed + "\n"
	if len(pemWithNewline) > maxSSHSigningPrivateKeyBytes {
		return parsedSSHSigningKey{}, errSSHKeyTooLarge
	}

	signer, err := ssh.ParsePrivateKey([]byte(pemWithNewline))
	if err != nil {
		var passErr *ssh.PassphraseMissingError
		if errors.As(err, &passErr) {
			return parsedSSHSigningKey{}, errSSHKeyPassphraseProtected
		}
		return parsedSSHSigningKey{}, errors.New("invalid ssh private key")
	}

	pub := signer.PublicKey()
	return parsedSSHSigningKey{
		privateKeyPEM: pemWithNewline,
		publicKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		fingerprint:   ssh.FingerprintSHA256(pub),
	}, nil
}

func resolveLocalGitSSHSigningKey(cfg localGitSigningConfig, sshDir string) (parsedSSHSigningKey, bool) {
	gpgFormat := strings.TrimSpace(cfg.gpgFormat)
	signingKey := sanitizeSingleLineField(cfg.signingKey, maxSSHSigningKeyConfigLen)
	gpgSign := strings.TrimSpace(cfg.gpgSign)

	if !strings.EqualFold(gpgFormat, "ssh") || signingKey == "" || isExplicitGitFalse(gpgSign) {
		return parsedSSHSigningKey{}, false
	}

	// Case C: inline SSH public key (`key::ssh-ed25519 ...` or `ssh-ed25519 ...` / `ecdsa-sha2-...` / `ssh-rsa ...`).
	if inlinePub, ok := parseInlineSSHSigningPublicKey(signingKey); ok {
		if sshDir == "" {
			return parsedSSHSigningKey{}, false
		}
		matches, err := filepath.Glob(filepath.Join(sshDir, "*.pub"))
		if err != nil || len(matches) == 0 {
			return parsedSSHSigningKey{}, false
		}
		sort.Strings(matches)
		for _, pubPath := range matches {
			pubBytes, ok := readBoundedRegularFile(pubPath, maxSSHSigningPublicKeyBytes)
			if !ok {
				continue
			}
			candPub, _, _, _, err := ssh.ParseAuthorizedKey(pubBytes)
			if err != nil || !bytes.Equal(candPub.Marshal(), inlinePub.Marshal()) {
				continue
			}
			privPath := strings.TrimSuffix(pubPath, ".pub")
			if parsed, ok := loadAndVerifySSHPrivateKeyFile(privPath, inlinePub); ok {
				return parsed, true
			}
		}
		return parsedSSHSigningKey{}, false
	}

	// Case A (.pub path) & Case B (direct private key path).
	expandedPath := expandSSHSigningKeyPath(signingKey, sshDir)
	if expandedPath == "" {
		return parsedSSHSigningKey{}, false
	}
	if strings.HasSuffix(expandedPath, ".pub") {
		pubBytes, ok := readBoundedRegularFile(expandedPath, maxSSHSigningPublicKeyBytes)
		if !ok {
			return parsedSSHSigningKey{}, false
		}
		expectedPub, _, _, _, err := ssh.ParseAuthorizedKey(pubBytes)
		if err != nil {
			return parsedSSHSigningKey{}, false
		}
		privPath := strings.TrimSuffix(expandedPath, ".pub")
		return loadAndVerifySSHPrivateKeyFile(privPath, expectedPub)
	}
	return loadAndVerifySSHPrivateKeyFile(expandedPath, nil)
}

func isExplicitGitFalse(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "false", "no", "off", "0":
		return true
	default:
		return false
	}
}

func parseInlineSSHSigningPublicKey(raw string) (ssh.PublicKey, bool) {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	hasKeyPrefix := strings.HasPrefix(lower, "key::")
	if hasKeyPrefix {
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

func expandSSHSigningKeyPath(rawPath, sshDir string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	if p == "~/.ssh" || strings.HasPrefix(p, "~/.ssh/") || strings.HasPrefix(p, `~\.ssh\`) {
		if sshDir == "" {
			return ""
		}
		rest := strings.TrimPrefix(strings.TrimPrefix(p[len("~/.ssh"):], "/"), `\`)
		if rest == "" {
			return filepath.Clean(sshDir)
		}
		return filepath.Join(sshDir, filepath.FromSlash(rest))
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if sshDir == "" || filepath.Base(filepath.Clean(sshDir)) != ".ssh" {
			return ""
		}
		homeDir := filepath.Dir(filepath.Clean(sshDir))
		rest := strings.TrimPrefix(strings.TrimPrefix(p[1:], "/"), `\`)
		if rest == "" {
			return homeDir
		}
		return filepath.Join(homeDir, filepath.FromSlash(rest))
	}
	return filepath.Clean(p)
}

func loadAndVerifySSHPrivateKeyFile(privPath string, expectedPub ssh.PublicKey) (parsedSSHSigningKey, bool) {
	privBytes, ok := readBoundedRegularFile(privPath, maxSSHSigningPrivateKeyBytes)
	if !ok {
		return parsedSSHSigningKey{}, false
	}
	normalized := strings.ReplaceAll(string(privBytes), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	pemWithNewline := strings.TrimRight(normalized, "\n") + "\n"
	if strings.TrimSpace(pemWithNewline) == "" {
		return parsedSSHSigningKey{}, false
	}

	signer, err := ssh.ParsePrivateKey([]byte(pemWithNewline))
	if err != nil {
		return parsedSSHSigningKey{}, false
	}
	pub := signer.PublicKey()
	if expectedPub != nil && !bytes.Equal(pub.Marshal(), expectedPub.Marshal()) {
		return parsedSSHSigningKey{}, false
	}
	return parsedSSHSigningKey{
		privateKeyPEM: pemWithNewline,
		publicKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		fingerprint:   ssh.FingerprintSHA256(pub),
	}, true
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, bool) {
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
	if err != nil || len(data) == 0 || int64(len(data)) > maxBytes {
		return nil, false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, false
	}
	return data, true
}

func firstNonEmptyGitField(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
