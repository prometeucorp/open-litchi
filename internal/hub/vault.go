package hub

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// singleTokenProviderKeys lists known provider credential keys whose valid values
// are single opaque tokens that never legitimately contain whitespace. Terminal
// line-wraps copied into password inputs commonly embed spaces or line breaks.
var singleTokenProviderKeys = map[string]struct{}{
	"CLAUDE_CODE_OAUTH_TOKEN": {},
	"ANTHROPIC_API_KEY":       {},
	"OPENAI_API_KEY":          {},
	"GEMINI_API_KEY":          {},
	"TYPESAFE_API_KEY":        {},
	"GITHUB_TOKEN":            {},
	"GIT_TOKEN":               {},
}

// SanitizeSecretValue normalizes known single-token provider keys by stripping
// optional shell assignment prefixes (`export KEY=` / `KEY=`), matching surrounding
// quotes, and all whitespace. Arbitrary non-provider secrets (such as PEM keys)
// are preserved verbatim.
func SanitizeSecretValue(key, value string) string {
	if _, ok := singleTokenProviderKeys[key]; !ok {
		return value
	}
	val := strings.TrimSpace(value)
	if len(val) > len("export") && strings.EqualFold(val[:len("export")], "export") && unicode.IsSpace(rune(val[len("export")])) {
		val = strings.TrimSpace(val[len("export"):])
	}
	if len(val) > len(key) && strings.EqualFold(val[:len(key)], key) {
		rest := strings.TrimSpace(val[len(key):])
		if strings.HasPrefix(rest, "=") {
			val = strings.TrimSpace(rest[1:])
		}
	}
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		val = val[1 : len(val)-1]
	}
	return strings.Join(strings.Fields(val), "")
}

// Vault provides AES-256-GCM encryption for runtime secrets, cloud provider
// credentials, and Layer 2 encrypted configurations.
type Vault struct {
	store *store.Store
	aead  cipher.AEAD
}

func NewVault(st *store.Store, dataDir, masterKeyRaw string) (*Vault, error) {
	key, err := loadOrCreateMasterKey(dataDir, masterKeyRaw)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create gcm: %w", err)
	}
	return &Vault{store: st, aead: aead}, nil
}

func loadOrCreateMasterKey(dataDir, raw string) ([]byte, error) {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return parseMasterKey(trimmed)
	}
	if dataDir != "" {
		keyPath := filepath.Join(dataDir, "master.key")
		if b, err := os.ReadFile(keyPath); err == nil {
			return parseMasterKey(strings.TrimSpace(string(b)))
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read master key %s: %w", keyPath, err)
		}

		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("create data dir for master key: %w", err)
		}
		key := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			return nil, fmt.Errorf("generate master key: %w", err)
		}
		if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("write master key %s: %w", keyPath, err)
		}
		return key, nil
	}

	// Ephemeral in-memory key for tests with no dataDir or explicit key.
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate ephemeral master key: %w", err)
	}
	return key, nil
}

func parseMasterKey(raw string) ([]byte, error) {
	if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	return nil, errors.New("master key must be 32 bytes encoded as hex (64 chars) or base64")
}

func (v *Vault) Encrypt(plaintext []byte) (ciphertext, nonce []byte, err error) {
	nonce = make([]byte, v.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, fmt.Errorf("generate nonce: %w", err)
	}
	ciphertext = v.aead.Seal(nil, nonce, plaintext, nil)
	return ciphertext, nonce, nil
}

func (v *Vault) Decrypt(ciphertext, nonce []byte) ([]byte, error) {
	if len(nonce) != v.aead.NonceSize() {
		return nil, errors.New("invalid nonce length")
	}
	plain, err := v.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt secret: %w", err)
	}
	return plain, nil
}

// EnvSecrets resolves decrypted global + project secrets for runtime injection.
// Project-scoped secrets override global secrets with the same key.
// File-only secrets (such as GIT_SSH_SIGNING_KEY, which is materialized as a
// 0600 tmpfs RuntimeFile) are excluded from shell environment injection.
func (v *Vault) EnvSecrets(ctx context.Context, projectID string) (map[string]string, error) {
	if v == nil || v.store == nil {
		return map[string]string{}, nil
	}
	secrets, err := v.store.ListSecretsForEnv(ctx, projectID)
	if err != nil {
		return nil, err
	}
	env := make(map[string]string, len(secrets))
	for _, sec := range secrets {
		if sec.Key == GitSSHSigningKeySecret {
			continue
		}
		plain, err := v.Decrypt(sec.Ciphertext, sec.Nonce)
		if err != nil {
			return nil, fmt.Errorf("decrypt secret %s: %w", sec.Key, err)
		}
		env[sec.Key] = SanitizeSecretValue(sec.Key, string(plain))
	}
	return env, nil
}

// LookupVaultKey checks only the Vault (project scope first, then global).
func (v *Vault) LookupVaultKey(ctx context.Context, projectID, key string) (string, bool) {
	if v == nil || v.store == nil || strings.TrimSpace(key) == "" {
		return "", false
	}
	secrets, err := v.store.ListSecretsForEnv(ctx, projectID)
	if err != nil {
		return "", false
	}
	var globalVal, projVal string
	for _, sec := range secrets {
		if sec.Key != key {
			continue
		}
		plain, err := v.Decrypt(sec.Ciphertext, sec.Nonce)
		if err != nil {
			return "", false
		}
		val := SanitizeSecretValue(sec.Key, string(plain))
		if sec.Scope == "project" {
			projVal = val
		} else {
			globalVal = val
		}
	}
	if projVal != "" {
		return projVal, true
	}
	if globalVal != "" {
		return globalVal, true
	}
	return "", false
}

// LookupKey checks Vault (project -> global) and falls back to process environment.
func (v *Vault) LookupKey(ctx context.Context, projectID, key string) (string, bool) {
	if val, ok := v.LookupVaultKey(ctx, projectID, key); ok {
		return val, true
	}
	if val := SanitizeSecretValue(key, strings.TrimSpace(os.Getenv(key))); val != "" {
		return val, true
	}
	return "", false
}

// LookupGitToken resolves a Git HTTPS token from Vault (project-scoped overriding
// global, checking GITHUB_TOKEN then GIT_TOKEN within each scope), falling back
// to process environment variables GITHUB_TOKEN then GIT_TOKEN.
// Only GITHUB_TOKEN and GIT_TOKEN entries are decrypted; unrelated Vault secrets
// are never touched.
func (v *Vault) LookupGitToken(ctx context.Context, projectID string) string {
	if v != nil && v.store != nil {
		if secrets, err := v.store.ListSecretsForEnv(ctx, projectID); err == nil {
			var globalGH, globalGit, projGH, projGit string
			for _, sec := range secrets {
				if sec.Key != "GITHUB_TOKEN" && sec.Key != "GIT_TOKEN" {
					continue
				}
				plain, err := v.Decrypt(sec.Ciphertext, sec.Nonce)
				if err != nil {
					continue
				}
				val := SanitizeSecretValue(sec.Key, string(plain))
				if val == "" {
					continue
				}
				if sec.Scope == "project" {
					if sec.Key == "GITHUB_TOKEN" {
						projGH = val
					} else {
						projGit = val
					}
				} else {
					if sec.Key == "GITHUB_TOKEN" {
						globalGH = val
					} else {
						globalGit = val
					}
				}
			}
			for _, candidate := range []string{projGH, projGit, globalGH, globalGit} {
				if candidate != "" {
					return candidate
				}
			}
		}
	}
	if tok := SanitizeSecretValue("GITHUB_TOKEN", os.Getenv("GITHUB_TOKEN")); tok != "" {
		return tok
	}
	if tok := SanitizeSecretValue("GIT_TOKEN", os.Getenv("GIT_TOKEN")); tok != "" {
		return tok
	}
	return ""
}

type upsertSecretRequest struct {
	Scope     string `json:"scope"`
	ProjectID string `json:"project_id"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

func (h *Hub) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	secrets, err := h.store.ListSecrets(r.Context())
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// store.Secret marks Ciphertext/Nonce with json:"-" so only metadata is returned.
	WriteJSON(w, http.StatusOK, secrets)
}

func (h *Hub) handleUpsertSecret(w http.ResponseWriter, r *http.Request) {
	var req upsertSecretRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	if scope == "" {
		scope = "global"
	}
	if scope != "global" && scope != "project" {
		WriteJSONError(w, http.StatusBadRequest, "scope must be 'global' or 'project'")
		return
	}
	projectID := strings.TrimSpace(req.ProjectID)
	if scope == "global" {
		projectID = ""
	} else {
		if projectID == "" {
			WriteJSONError(w, http.StatusBadRequest, "project_id is required for project-scoped secrets")
			return
		}
		proj, err := h.store.GetProjectByIDOrSlug(r.Context(), projectID)
		if errors.Is(err, store.ErrNotFound) {
			WriteJSONError(w, http.StatusNotFound, "project not found")
			return
		}
		if err != nil {
			WriteJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		projectID = proj.ID
	}

	key := strings.TrimSpace(req.Key)
	if !isValidSecretKey(key) {
		WriteJSONError(w, http.StatusBadRequest, "invalid secret key (use letters, digits, underscores)")
		return
	}
	value := SanitizeSecretValue(key, req.Value)
	if value == "" {
		WriteJSONError(w, http.StatusBadRequest, "value is required")
		return
	}

	ct, nonce, err := h.vault.Encrypt([]byte(value))
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "failed to encrypt secret")
		return
	}

	saved, err := h.store.UpsertSecret(r.Context(), store.Secret{
		ID:         uuid.NewString(),
		Scope:      scope,
		ProjectID:  projectID,
		Key:        key,
		Ciphertext: ct,
		Nonce:      nonce,
	})
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusCreated, saved)
}

func (h *Hub) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := h.store.DeleteSecret(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "secret not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func isValidSecretKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i, r := range k {
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_' || (i > 0 && r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}
