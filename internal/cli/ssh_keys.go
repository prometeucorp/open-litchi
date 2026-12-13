package cli

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	knownHostsLockTimeout = 5 * time.Second
	knownHostsStaleLock   = 30 * time.Second
)

var (
	safeKeyBaseRegex  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	safeHostNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,252}$`)
)

// Keypair describes a locally generated OpenSSH Ed25519 keypair.
type Keypair struct {
	PrivateKeyPath      string
	PublicKeyPath       string
	PublicKeyAuthorized string
	Fingerprint         string
}

// DefaultKnownHostsPath returns ~/.ssh/known_hosts for the given home directory.
func DefaultKnownHostsPath(homeDir string) string {
	return filepath.Join(homeDir, ".ssh", "known_hosts")
}

// SanitizeKeyBase returns a safe filename prefix derived from slug (preferred) or envID.
func SanitizeKeyBase(slug, envID string) string {
	candidate := strings.TrimSpace(slug)
	if candidate == "" {
		candidate = strings.TrimSpace(envID)
	}
	var b strings.Builder
	for _, r := range candidate {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "env"
	}
	if len(out) > 100 {
		out = out[:100]
	}
	return out
}

func validateKeyBase(nameBase string) error {
	if !safeKeyBaseRegex.MatchString(nameBase) || strings.Contains(nameBase, "..") {
		return fmt.Errorf("invalid SSH key base name %q", nameBase)
	}
	return nil
}

// GenerateEd25519Keypair creates a fresh Ed25519 OpenSSH keypair in keysDir.
// Private key is written atomically with mode 0600 and never leaves the local machine.
func GenerateEd25519Keypair(keysDir, nameBase string) (Keypair, error) {
	if err := validateKeyBase(nameBase); err != nil {
		return Keypair{}, err
	}
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		return Keypair{}, fmt.Errorf("create keys directory %s: %w", keysDir, err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Keypair{}, fmt.Errorf("generate ed25519 keypair: %w", err)
	}

	pemBlock, err := ssh.MarshalPrivateKey(priv, "litchi-"+nameBase)
	if err != nil {
		return Keypair{}, fmt.Errorf("marshal openssh private key: %w", err)
	}
	privBytes := pem.EncodeToMemory(pemBlock)

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return Keypair{}, fmt.Errorf("build openssh public key: %w", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	privPath := filepath.Join(keysDir, nameBase+"_ed25519")
	pubPath := privPath + ".pub"

	if err := atomicWriteFile(privPath, privBytes, 0o600); err != nil {
		return Keypair{}, fmt.Errorf("write private key: %w", err)
	}
	if err := atomicWriteFile(pubPath, []byte(pubLine+"\n"), 0o644); err != nil {
		_ = os.Remove(privPath)
		return Keypair{}, fmt.Errorf("write public key: %w", err)
	}

	return Keypair{
		PrivateKeyPath:      privPath,
		PublicKeyPath:       pubPath,
		PublicKeyAuthorized: pubLine,
		Fingerprint:         ssh.FingerprintSHA256(sshPub),
	}, nil
}

// RenameKeypair atomically renames a generated keypair inside keysDir to <targetBase>_ed25519.
func RenameKeypair(kp Keypair, keysDir, targetBase string) (Keypair, error) {
	if err := validateKeyBase(targetBase); err != nil {
		return kp, err
	}
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		return kp, fmt.Errorf("create keys directory %s: %w", keysDir, err)
	}

	newPriv := filepath.Join(keysDir, targetBase+"_ed25519")
	newPub := newPriv + ".pub"

	if filepath.Clean(kp.PrivateKeyPath) != filepath.Clean(newPriv) {
		if err := os.Chmod(kp.PrivateKeyPath, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return kp, fmt.Errorf("chmod private key: %w", err)
		}
		if err := os.Rename(kp.PrivateKeyPath, newPriv); err != nil {
			return kp, fmt.Errorf("rename private key: %w", err)
		}
		kp.PrivateKeyPath = newPriv
	}
	if kp.PublicKeyPath != "" && filepath.Clean(kp.PublicKeyPath) != filepath.Clean(newPub) {
		if err := os.Rename(kp.PublicKeyPath, newPub); err != nil && !errors.Is(err, os.ErrNotExist) {
			return kp, fmt.Errorf("rename public key: %w", err)
		}
		kp.PublicKeyPath = newPub
	}
	return kp, nil
}

// EnsureManagedKeypair loads an existing managed keypair if present, or generates
// a fresh Ed25519 keypair when absent. Returns (keypair, created, err).
func EnsureManagedKeypair(keysDir, nameBase string) (Keypair, bool, error) {
	if err := validateKeyBase(nameBase); err != nil {
		return Keypair{}, false, err
	}
	privPath := filepath.Join(keysDir, nameBase+"_ed25519")
	pubPath := privPath + ".pub"

	privBytes, err := os.ReadFile(privPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			kp, genErr := GenerateEd25519Keypair(keysDir, nameBase)
			return kp, genErr == nil, genErr
		}
		return Keypair{}, false, fmt.Errorf("read private key %s: %w", privPath, err)
	}

	signer, err := ssh.ParsePrivateKey(privBytes)
	if err != nil {
		return Keypair{}, false, fmt.Errorf("parse existing private key %s: %w", privPath, err)
	}
	_ = os.Chmod(privPath, 0o600)

	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	if _, err := os.Stat(pubPath); errors.Is(err, os.ErrNotExist) {
		_ = atomicWriteFile(pubPath, []byte(pubLine+"\n"), 0o644)
	}

	return Keypair{
		PrivateKeyPath:      privPath,
		PublicKeyPath:       pubPath,
		PublicKeyAuthorized: pubLine,
		Fingerprint:         ssh.FingerprintSHA256(signer.PublicKey()),
	}, false, nil
}

// RemoveKeypair deletes <keysDir>/<nameBase>_ed25519 and its .pub companion if present.
func RemoveKeypair(keysDir, nameBase string) {
	if err := validateKeyBase(nameBase); err != nil {
		return
	}
	privPath := filepath.Join(keysDir, nameBase+"_ed25519")
	_ = os.Remove(privPath)
	_ = os.Remove(privPath + ".pub")
}

// RemoveManagedKeyFile removes keyPath (and .pub) ONLY when strictly contained inside keysDir.
func RemoveManagedKeyFile(keysDir, keyPath string) {
	if strings.TrimSpace(keysDir) == "" || strings.TrimSpace(keyPath) == "" {
		return
	}
	cleanDir := filepath.Clean(keysDir)
	cleanPath := filepath.Clean(keyPath)
	rel, err := filepath.Rel(cleanDir, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return
	}
	_ = os.Remove(cleanPath)
	_ = os.Remove(cleanPath + ".pub")
}

// PinKnownHost atomically sets/replaces the known_hosts entry for host using
// sshHostPublicKey (strictly validated with ssh.ParseAuthorizedKey).
func PinKnownHost(knownHostsPath, host, sshHostPublicKey string) error {
	host = strings.TrimSpace(host)
	if err := validateKnownHostName(host); err != nil {
		return err
	}

	canonicalKey, err := normalizeAuthorizedPublicKey(sshHostPublicKey)
	if err != nil {
		return fmt.Errorf("invalid ssh_host_public_key for %s: %w", host, err)
	}

	sshDir := filepath.Dir(knownHostsPath)
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return fmt.Errorf("create ssh directory %s: %w", sshDir, err)
	}

	unlock, err := acquireFileLock(knownHostsPath + ".litchi.lock")
	if err != nil {
		return fmt.Errorf("lock known_hosts: %w", err)
	}
	defer unlock()

	perm := os.FileMode(0o600)
	if info, err := os.Stat(knownHostsPath); err == nil {
		if m := info.Mode().Perm(); m != 0 {
			perm = m
		}
	}

	existing, err := os.ReadFile(knownHostsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", knownHostsPath, err)
	}

	filtered := filterKnownHostsLines(existing, host)
	entry := fmt.Sprintf("%s %s\n", host, canonicalKey)
	filtered = append(filtered, []byte(entry)...)

	if err := atomicWriteFile(knownHostsPath, filtered, perm); err != nil {
		return fmt.Errorf("write %s: %w", knownHostsPath, err)
	}
	return nil
}

// RemoveKnownHost atomically removes all entries for host from knownHostsPath.
// Missing known_hosts files are ignored without error.
func RemoveKnownHost(knownHostsPath, host string) error {
	host = strings.TrimSpace(host)
	if err := validateKnownHostName(host); err != nil {
		return err
	}

	info, err := os.Stat(knownHostsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", knownHostsPath, err)
	}

	unlock, err := acquireFileLock(knownHostsPath + ".litchi.lock")
	if err != nil {
		return fmt.Errorf("lock known_hosts: %w", err)
	}
	defer unlock()

	existing, err := os.ReadFile(knownHostsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", knownHostsPath, err)
	}

	filtered := filterKnownHostsLines(existing, host)
	if bytes.Equal(existing, filtered) {
		return nil
	}

	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o600
	}
	if err := atomicWriteFile(knownHostsPath, filtered, perm); err != nil {
		return fmt.Errorf("write %s: %w", knownHostsPath, err)
	}
	return nil
}

func validateKnownHostName(host string) error {
	if !safeHostNameRegex.MatchString(host) {
		return fmt.Errorf("invalid known_hosts hostname %q", host)
	}
	return nil
}

func normalizeAuthorizedPublicKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty host public key")
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return "", errors.New("host public key must be a single line")
	}
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pubKey))), nil
}

func filterKnownHostsLines(content []byte, targetHost string) []byte {
	if len(content) == 0 {
		return nil
	}
	var out bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(content))
	// Allow long RSA/cert lines up to 1 MiB.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}

		// Known_hosts line format: [@marker ]hosts keytype base64 [comment]
		fields := strings.Fields(trimmed)
		hostIdx := 0
		if len(fields) >= 3 && strings.HasPrefix(fields[0], "@") {
			hostIdx = 1
		}
		if len(fields) <= hostIdx+1 {
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}

		hostField := fields[hostIdx]
		hosts := strings.Split(hostField, ",")
		kept := make([]string, 0, len(hosts))
		matched := false
		for _, h := range hosts {
			if strings.EqualFold(h, targetHost) {
				matched = true
				continue
			}
			kept = append(kept, h)
		}
		if !matched {
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		if len(kept) == 0 {
			continue
		}
		fields[hostIdx] = strings.Join(kept, ",")
		out.WriteString(strings.Join(fields, " "))
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func acquireFileLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(knownHostsLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() {
				_ = os.Remove(lockPath)
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if info, statErr := os.Stat(lockPath); statErr == nil {
			if time.Since(info.ModTime()) > knownHostsStaleLock {
				_ = os.Remove(lockPath)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for lock %s", lockPath)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
