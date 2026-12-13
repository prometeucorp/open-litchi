package vmagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

const (
	DefaultSSHHostPubKeyPath = "/run/litchi-ssh/ssh_host_ed25519_key.pub"
	DefaultSSHAddr           = "127.0.0.1:22"
	defaultSSHReadyTimeout   = 5 * time.Second
	sshPollInterval          = 100 * time.Millisecond
)

// ParseAndNormalizeAuthorizedKey validates a single OpenSSH public key line via
// ssh.ParseAuthorizedKey, rejects multi-line strings and any authorized_keys
// options (e.g. command=, environment=, permitopen=), and returns the canonical
// single-line OpenSSH key string without options or comments.
func ParseAndNormalizeAuthorizedKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty ssh public key")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", errors.New("ssh public key must be a single line")
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return "", fmt.Errorf("invalid ssh public key: %w", err)
	}
	if len(options) > 0 {
		return "", errors.New("ssh authorized_keys options are not permitted")
	}
	if len(strings.TrimSpace(string(rest))) > 0 {
		return "", errors.New("unexpected trailing data in ssh public key")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), nil
}

// applySSHAuthorizedKeys validates and atomically writes <runDir>/authorized_keys
// (mode 0600, RAM-only tmpfs). When replace is false, new keys are merged with
// currently active keys (deduplicated). When the resulting set is empty,
// authorized_keys is removed so sshd refuses all logins cleanly.
func (d *Daemon) applySSHAuthorizedKeys(keys []string, replace bool) (int, error) {
	normalized := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))

	for i, raw := range keys {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		norm, err := ParseAndNormalizeAuthorizedKey(raw)
		if err != nil {
			return 0, fmt.Errorf("ssh_authorized_keys[%d]: %w", i, err)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		normalized = append(normalized, norm)
	}

	d.mu.Lock()
	var merged []string
	if !replace {
		for _, existing := range d.sshAuthorizedKeys {
			if _, dup := seen[existing]; !dup {
				seen[existing] = struct{}{}
				merged = append(merged, existing)
			}
		}
	}
	merged = append(merged, normalized...)
	d.sshAuthorizedKeys = merged
	runDir := d.runDirLocked()
	d.mu.Unlock()

	authPath := filepath.Join(runDir, "authorized_keys")
	if len(merged) == 0 {
		if err := os.Remove(authPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("remove empty authorized_keys: %w", err)
		}
		return 0, nil
	}

	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return 0, fmt.Errorf("mkdir run dir %q: %w", runDir, err)
	}
	payload := strings.Join(merged, "\n") + "\n"
	if err := atomicWriteFile(authPath, []byte(payload), 0o600); err != nil {
		return 0, fmt.Errorf("write tmpfs authorized_keys: %w", err)
	}
	return len(merged), nil
}

// pollSSHHostPublicKey polls the ephemeral tmpfs SSH host public key file
// (default /run/litchi-ssh/ssh_host_ed25519_key.pub) for up to SSHReadyTimeout
// (default 5s) and optionally verifies 127.0.0.1:22 TCP listen readiness.
// Returns ("", nil) cleanly if no host key path is configured or when running
// outside a systemd Linux VM (e.g. unit tests) when requireReady is false.
func (d *Daemon) pollSSHHostPublicKey(ctx context.Context, requireReady bool) (string, bool, error) {
	pubPath := strings.TrimSpace(d.cfg.SSHHostPubKey)
	if pubPath == "" {
		return "", false, nil
	}
	timeout := d.cfg.SSHReadyTimeout
	if timeout <= 0 {
		timeout = defaultSSHReadyTimeout
	}

	readOnce := func() (string, error) {
		raw, err := os.ReadFile(pubPath)
		if err != nil {
			return "", err
		}
		norm, err := ParseAndNormalizeAuthorizedKey(string(raw))
		if err != nil {
			return "", err
		}
		return norm, nil
	}

	checkTCP := func(c context.Context) bool {
		if d.cfg.SkipSSHVerify || strings.TrimSpace(d.cfg.SSHAddr) == "" {
			return true
		}
		dialer := net.Dialer{Timeout: 300 * time.Millisecond}
		conn, err := dialer.DialContext(c, "tcp", d.cfg.SSHAddr)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}

	// Fast-path check before waiting.
	if key, err := readOnce(); err == nil && checkTCP(ctx) {
		d.mu.Lock()
		d.sshHostPublicKey = key
		d.mu.Unlock()
		return key, true, nil
	} else if !requireReady {
		if key != "" {
			d.mu.Lock()
			d.sshHostPublicKey = key
			d.mu.Unlock()
			return key, false, nil
		}
		return "", false, nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(sshPollInterval)
	defer ticker.Stop()

	var lastKey string
	var lastErr error
	for {
		if key, err := readOnce(); err == nil {
			lastKey = key
			if checkTCP(waitCtx) {
				d.mu.Lock()
				d.sshHostPublicKey = key
				d.mu.Unlock()
				return key, true, nil
			}
			lastErr = fmt.Errorf("sshd not yet accepting connections on %s", d.cfg.SSHAddr)
		} else {
			lastErr = err
		}

		select {
		case <-waitCtx.Done():
			if lastKey != "" {
				d.mu.Lock()
				d.sshHostPublicKey = lastKey
				d.mu.Unlock()
				return lastKey, false, nil
			}
			return "", false, fmt.Errorf("ssh host public key %q not ready after %s: %w", pubPath, timeout, lastErr)
		case <-ticker.C:
		}
	}
}

func (d *Daemon) rpcSSHKeys(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.EnvSSHKeysParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.ssh.keys params: %w", err)
		}
	}

	count, err := d.applySSHAuthorizedKeys(params.AuthorizedKeys, params.Replace)
	if err != nil {
		return nil, err
	}

	pubKey, _, _ := d.pollSSHHostPublicKey(ctx, count > 0 && d.sshEnabledOrDefault())
	return protocol.EnvSSHKeysResult{
		OK:               true,
		SSHHostPublicKey: pubKey,
		Count:            count,
	}, nil
}

func (d *Daemon) sshEnabledOrDefault() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sshEnabled
}
