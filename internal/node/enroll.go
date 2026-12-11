package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// EnrollConfig configures one-time node enrollment against a Control Tower.
type EnrollConfig struct {
	ServerURL   string
	JoinToken   string
	NodeName    string
	Tags        []string
	Driver      string
	Profile     string
	BaseImageVM string
	EnvOutPath  string
	HTTPClient  *http.Client
}

// EnrollResult summarizes a successful enrollment without exposing raw secrets.
type EnrollResult struct {
	NodeID     string
	NodeName   string
	Tags       []string
	ServerWS   string
	EnvOutPath string
}

// Enroll exchanges a one-time join token with POST /api/v1/nodes/enroll for a
// persistent per-node credential and atomically writes the node env file (0600).
func Enroll(ctx context.Context, cfg EnrollConfig) (*EnrollResult, error) {
	joinToken := strings.TrimSpace(cfg.JoinToken)
	if joinToken == "" {
		return nil, errors.New("join token is required (pass --join-token or set LITCHI_JOIN_TOKEN)")
	}
	httpBase, wsURL, err := normalizeEnrollServerURLs(cfg.ServerURL)
	if err != nil {
		return nil, err
	}
	envOut := strings.TrimSpace(cfg.EnvOutPath)
	if envOut == "" {
		envOut = "/etc/litchi/node.env"
	}

	hostname, _ := os.Hostname()
	hostname = strings.TrimSpace(hostname)

	reqBody := struct {
		JoinToken string   `json:"join_token"`
		NodeName  string   `json:"node_name,omitempty"`
		Hostname  string   `json:"hostname,omitempty"`
		Tags      []string `json:"tags,omitempty"`
	}{
		JoinToken: joinToken,
		NodeName:  strings.TrimSpace(cfg.NodeName),
		Hostname:  hostname,
		Tags:      cfg.Tags,
	}

	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal enroll request: %w", err)
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	enrollURL := httpBase + "/api/v1/nodes/enroll"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, enrollURL, bytes.NewReader(rawReq))
	if err != nil {
		return nil, fmt.Errorf("build enroll request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", enrollURL, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read enroll response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBytes, &apiErr) == nil && strings.TrimSpace(apiErr.Error) != "" {
			return nil, fmt.Errorf("enrollment rejected (%d): %s", resp.StatusCode, apiErr.Error)
		}
		return nil, fmt.Errorf("enrollment failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var enrollResp struct {
		NodeID    string   `json:"node_id"`
		NodeName  string   `json:"node_name"`
		NodeToken string   `json:"node_token"`
		Tags      []string `json:"tags"`
	}
	if err := json.Unmarshal(respBytes, &enrollResp); err != nil {
		return nil, fmt.Errorf("decode enroll response: %w", err)
	}
	if strings.TrimSpace(enrollResp.NodeID) == "" || strings.TrimSpace(enrollResp.NodeToken) == "" {
		return nil, errors.New("enroll response missing node_id or node_token")
	}

	driver := strings.TrimSpace(cfg.Driver)
	if driver == "" {
		driver = "incus"
	}
	profile := strings.TrimSpace(cfg.Profile)
	if profile == "" {
		profile = defaultProfile
	}
	baseImageVM := strings.TrimSpace(cfg.BaseImageVM)
	if baseImageVM == "" {
		baseImageVM = defaultBaseImageVM
	}
	tags := enrollResp.Tags
	if len(tags) == 0 && len(cfg.Tags) > 0 {
		tags = cfg.Tags
	}

	lines := []string{
		"LITCHI_SERVER_URL=" + sanitizeEnvValue(wsURL),
		"LITCHI_NODE_ID=" + sanitizeEnvValue(enrollResp.NodeID),
		"LITCHI_NODE_NAME=" + sanitizeEnvValue(enrollResp.NodeName),
		"LITCHI_NODE_TOKEN=" + sanitizeEnvValue(enrollResp.NodeToken),
		"LITCHI_NODE_TAGS=" + sanitizeEnvValue(strings.Join(tags, ",")),
		"LITCHI_DRIVER=" + sanitizeEnvValue(driver),
		"LITCHI_PROFILE=" + sanitizeEnvValue(profile),
		"LITCHI_BASE_IMAGE_VM=" + sanitizeEnvValue(baseImageVM),
	}
	content := strings.Join(lines, "\n") + "\n"

	if err := writeEnvFileAtomic(envOut, []byte(content)); err != nil {
		return nil, err
	}

	return &EnrollResult{
		NodeID:     enrollResp.NodeID,
		NodeName:   enrollResp.NodeName,
		Tags:       tags,
		ServerWS:   wsURL,
		EnvOutPath: envOut,
	}, nil
}

func normalizeEnrollServerURLs(raw string) (httpBase string, wsURL string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("server URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("invalid server URL: %w", err)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", "", errors.New("server URL must include scheme and host")
	}

	var httpScheme, wsScheme string
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		httpScheme = "http"
		wsScheme = "ws"
	case "https", "wss":
		httpScheme = "https"
		wsScheme = "wss"
	default:
		return "", "", fmt.Errorf("unsupported server URL scheme %q", u.Scheme)
	}

	cleanPath := strings.TrimRight(u.Path, "/")
	cleanPath = strings.TrimSuffix(cleanPath, "/ws/node")
	cleanPath = strings.TrimRight(cleanPath, "/")

	httpU := &url.URL{Scheme: httpScheme, Host: u.Host, Path: cleanPath}
	wsU := &url.URL{Scheme: wsScheme, Host: u.Host, Path: cleanPath + "/ws/node"}
	return strings.TrimRight(httpU.String(), "/"), wsU.String(), nil
}

func sanitizeEnvValue(v string) string {
	return strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(strings.TrimSpace(v))
}

func writeEnvFileAtomic(destPath string, data []byte) error {
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create env directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".node.env.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp env file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	// Set restrictive permissions BEFORE writing credentials.
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp env file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp env file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp env file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp env file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename env file to %s: %w", destPath, err)
	}
	_ = os.Chmod(destPath, 0o600)
	return nil
}
