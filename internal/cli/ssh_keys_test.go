package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

func mustGenerateTestHostPubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate test host key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

func TestEd25519KeypairGenerationRenameAndCleanup(t *testing.T) {
	t.Parallel()
	keysDir := filepath.Join(t.TempDir(), "keys")

	kp, err := GenerateEd25519Keypair(keysDir, "tmp-abc123")
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair: %v", err)
	}

	privInfo, err := os.Stat(kp.PrivateKeyPath)
	if err != nil {
		t.Fatalf("stat privkey: %v", err)
	}
	if privInfo.Mode().Perm() != 0o600 {
		t.Fatalf("privkey mode = %o, want 0600", privInfo.Mode().Perm())
	}

	privBytes, err := os.ReadFile(kp.PrivateKeyPath)
	if err != nil {
		t.Fatalf("read privkey: %v", err)
	}
	signer, err := ssh.ParsePrivateKey(privBytes)
	if err != nil {
		t.Fatalf("ssh.ParsePrivateKey: %v", err)
	}
	if !strings.HasPrefix(kp.PublicKeyAuthorized, "ssh-ed25519 ") {
		t.Fatalf("unexpected authorized key format: %q", kp.PublicKeyAuthorized)
	}
	if got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))); got != kp.PublicKeyAuthorized {
		t.Fatalf("public key mismatch:\n got: %s\nwant: %s", got, kp.PublicKeyAuthorized)
	}

	renamed, err := RenameKeypair(kp, keysDir, "env-0194f1a2")
	if err != nil {
		t.Fatalf("RenameKeypair: %v", err)
	}
	if filepath.Base(renamed.PrivateKeyPath) != "env-0194f1a2_ed25519" {
		t.Fatalf("renamed private key path = %q", renamed.PrivateKeyPath)
	}
	if _, err := os.Stat(kp.PrivateKeyPath); !os.IsNotExist(err) {
		t.Fatalf("old temp key should no longer exist")
	}

	// EnsureManagedKeypair reuses existing key.
	reused, created, err := EnsureManagedKeypair(keysDir, "env-0194f1a2")
	if err != nil {
		t.Fatalf("EnsureManagedKeypair: %v", err)
	}
	if created {
		t.Fatalf("expected existing keypair to be reused")
	}
	if reused.PublicKeyAuthorized != renamed.PublicKeyAuthorized {
		t.Fatalf("reused public key mismatch")
	}

	// RemoveManagedKeyFile refuses to delete files outside keysDir.
	outsideFile := filepath.Join(filepath.Dir(keysDir), "important_id_ed25519")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	RemoveManagedKeyFile(keysDir, outsideFile)
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file must never be deleted: %v", err)
	}

	RemoveKeypair(keysDir, "env-0194f1a2")
	if _, err := os.Stat(renamed.PrivateKeyPath); !os.IsNotExist(err) {
		t.Fatalf("private key should be removed")
	}
	if _, err := os.Stat(renamed.PublicKeyPath); !os.IsNotExist(err) {
		t.Fatalf("public key should be removed")
	}
}

func TestKnownHostsPinUpdateRemoveAndInjectionGuard(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	khPath := DefaultKnownHostsPath(homeDir)

	// Removing from non-existent known_hosts is a clean no-op.
	if err := RemoveKnownHost(khPath, "env-a.litchi.internal"); err != nil {
		t.Fatalf("RemoveKnownHost missing file: %v", err)
	}
	if _, err := os.Stat(khPath); !os.IsNotExist(err) {
		t.Fatalf("known_hosts should not have been created on remove")
	}

	keyOther := mustGenerateTestHostPubKey(t)
	keyA1 := mustGenerateTestHostPubKey(t)
	keyA2 := mustGenerateTestHostPubKey(t)

	if err := os.MkdirAll(filepath.Dir(khPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := fmt.Sprintf("# user comment\ngithub.com %s\nshared.example,env-a.litchi.internal %s\n", keyOther, keyA1)
	if err := os.WriteFile(khPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pinning env-a replaces its host entry while preserving github.com and shared.example.
	if err := PinKnownHost(khPath, "env-a.litchi.internal", keyA2+" root@vm"); err != nil {
		t.Fatalf("PinKnownHost: %v", err)
	}

	raw, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	if !strings.Contains(content, "# user comment\n") {
		t.Fatalf("expected comment preserved:\n%s", content)
	}
	if !strings.Contains(content, "github.com "+keyOther+"\n") {
		t.Fatalf("expected github.com preserved:\n%s", content)
	}
	if !strings.Contains(content, "shared.example "+keyA1+"\n") {
		t.Fatalf("expected sibling host from comma-separated line preserved:\n%s", content)
	}
	if !strings.Contains(content, "env-a.litchi.internal "+keyA2+"\n") {
		t.Fatalf("expected canonical pinned key without comment:\n%s", content)
	}
	if strings.Count(content, "env-a.litchi.internal") != 1 {
		t.Fatalf("expected exactly one env-a entry:\n%s", content)
	}

	// Guard against newline / arbitrary text injection in ssh_host_public_key.
	if err := PinKnownHost(khPath, "env-evil.litchi.internal", keyA2+"\n* "+keyA2); err == nil {
		t.Fatalf("expected error on multiline ssh_host_public_key")
	}
	if err := PinKnownHost(khPath, "env-evil.litchi.internal", "not-a-valid-key"); err == nil {
		t.Fatalf("expected error on invalid ssh_host_public_key")
	}
	if err := PinKnownHost(khPath, "bad host", keyA2); err == nil {
		t.Fatalf("expected error on invalid hostname with space")
	}

	// RemoveKnownHost removes env-a while preserving others.
	if err := RemoveKnownHost(khPath, "env-a.litchi.internal"); err != nil {
		t.Fatalf("RemoveKnownHost: %v", err)
	}
	after, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), "env-a.litchi.internal") {
		t.Fatalf("env-a.litchi.internal should be removed:\n%s", string(after))
	}
	if !strings.Contains(string(after), "github.com "+keyOther) {
		t.Fatalf("github.com should remain after removal:\n%s", string(after))
	}
}

func TestKnownHostsConcurrentAtomicUpdates(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	khPath := DefaultKnownHostsPath(homeDir)

	const workers = 8
	keys := make([]string, workers)
	for i := 0; i < workers; i++ {
		keys[i] = mustGenerateTestHostPubKey(t)
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			host := fmt.Sprintf("env-%d.litchi.internal", idx)
			if err := PinKnownHost(khPath, host, keys[idx]); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PinKnownHost error: %v", err)
	}

	raw, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < workers; i++ {
		want := fmt.Sprintf("env-%d.litchi.internal %s\n", i, keys[i])
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing entry %q in known_hosts:\n%s", want, string(raw))
		}
	}
}
