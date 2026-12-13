package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	EnvServerURL = "LITCHI_SERVER_URL"
	EnvAuthToken = "LITCHI_AUTH_TOKEN"
	EnvConfig    = "LITCHI_CONFIG"

	MaxEnvSlugLen = 57
)

var (
	envSlugRegex  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,55}[a-z0-9])?$`)
	recipeIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// Config stores persisted CLI credentials at ~/.config/litchi/config.json (0600).
type Config struct {
	ServerURL string `json:"server_url"`
	AuthToken string `json:"auth_token,omitempty"`
}

// ConfigOverrides captures explicit CLI flag overrides.
type ConfigOverrides struct {
	ServerURL  string
	AuthToken  string
	ConfigPath string
}

// DefaultConfigDir returns ~/.config/litchi for the given home directory.
func DefaultConfigDir(homeDir string) string {
	return filepath.Join(homeDir, ".config", "litchi")
}

// DefaultConfigPath returns ~/.config/litchi/config.json for the given home directory.
func DefaultConfigPath(homeDir string) string {
	return filepath.Join(DefaultConfigDir(homeDir), "config.json")
}

// DefaultKeysDir returns ~/.config/litchi/keys for the given home directory.
func DefaultKeysDir(homeDir string) string {
	return filepath.Join(DefaultConfigDir(homeDir), "keys")
}

// ResolveConfigPath determines which config.json path to load/save.
func ResolveConfigPath(rt Runtime, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override), nil
	}
	if envPath := strings.TrimSpace(rt.Getenv(EnvConfig)); envPath != "" {
		return envPath, nil
	}
	if strings.TrimSpace(rt.ConfigDir) != "" {
		return filepath.Join(rt.ConfigDir, "config.json"), nil
	}
	home, err := rt.HomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return DefaultConfigPath(home), nil
}

// ResolveKeysDir determines where managed Ed25519 keys are stored.
func ResolveKeysDir(rt Runtime, configPathOverride string) (string, error) {
	if strings.TrimSpace(configPathOverride) != "" {
		return filepath.Join(filepath.Dir(strings.TrimSpace(configPathOverride)), "keys"), nil
	}
	if envPath := strings.TrimSpace(rt.Getenv(EnvConfig)); envPath != "" {
		return filepath.Join(filepath.Dir(envPath), "keys"), nil
	}
	if strings.TrimSpace(rt.ConfigDir) != "" {
		return filepath.Join(rt.ConfigDir, "keys"), nil
	}
	home, err := rt.HomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return DefaultKeysDir(home), nil
}

// LoadConfig reads config from disk (returning empty Config if not present)
// and applies environment variable and flag overrides.
func LoadConfig(rt Runtime, overrides ConfigOverrides) (Config, string, error) {
	cfgPath, err := ResolveConfigPath(rt, overrides.ConfigPath)
	if err != nil {
		return Config{}, "", err
	}

	var cfg Config
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Config{}, cfgPath, fmt.Errorf("read config %s: %w", cfgPath, err)
		}
	} else if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return Config{}, cfgPath, fmt.Errorf("parse config %s: %w", cfgPath, err)
		}
	}

	if v := strings.TrimSpace(rt.Getenv(EnvServerURL)); v != "" {
		cfg.ServerURL = v
	}
	if v := strings.TrimSpace(rt.Getenv(EnvAuthToken)); v != "" {
		cfg.AuthToken = v
	}
	if v := strings.TrimSpace(overrides.ServerURL); v != "" {
		cfg.ServerURL = v
	}
	if v := strings.TrimSpace(overrides.AuthToken); v != "" {
		cfg.AuthToken = v
	}

	if cfg.ServerURL != "" {
		norm, err := NormalizeServerURL(cfg.ServerURL)
		if err != nil {
			return Config{}, cfgPath, err
		}
		cfg.ServerURL = norm
	}

	return cfg, cfgPath, nil
}

// SaveConfig atomically writes cfg to cfgPath with strict 0600 permissions.
func SaveConfig(cfgPath string, cfg Config) error {
	norm, err := NormalizeServerURL(cfg.ServerURL)
	if err != nil {
		return err
	}
	cfg.ServerURL = norm

	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}

	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	encoded = append(encoded, '\n')

	return atomicWriteFile(cfgPath, encoded, 0o600)
}

// NormalizeServerURL validates and normalizes a Control Plane HTTP(S) base URL.
func NormalizeServerURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("server URL is required (run `litchi login --server <url>` or set LITCHI_SERVER_URL)")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid server URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		u.Scheme = strings.ToLower(u.Scheme)
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("invalid server URL scheme %q (expected http or https)", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q: missing host", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// BuildWebSocketURL converts an HTTP(S) server base URL + path + query into a WS(S) URL.
func BuildWebSocketURL(serverBaseURL, path string, query url.Values) (string, error) {
	norm, err := NormalizeServerURL(serverBaseURL)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(norm)
	if err != nil {
		return "", err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	basePath := strings.TrimRight(u.Path, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u.Path = basePath + path
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

// ValidateEnvSlug enforces RFC 1035 DNS-label-safe slugs <= 57 chars so
// <slug>-<65535> never exceeds the 63-char DNS label limit.
func ValidateEnvSlug(slug string) error {
	if slug == "" {
		return nil
	}
	if len(slug) > MaxEnvSlugLen {
		return fmt.Errorf("invalid slug %q: exceeds %d characters", slug, MaxEnvSlugLen)
	}
	if !envSlugRegex.MatchString(slug) {
		return fmt.Errorf("invalid slug %q: must match [a-z0-9] and '-' only (no leading/trailing '-')", slug)
	}
	return nil
}

// ValidateRecipeID checks that an Orca recipe ID is safe for YAML and filenames.
func ValidateRecipeID(id string) error {
	if !recipeIDRegex.MatchString(id) {
		return fmt.Errorf("invalid recipe-id %q: must start with alphanumeric and contain only [a-zA-Z0-9._-]", id)
	}
	return nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".litchi-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}
