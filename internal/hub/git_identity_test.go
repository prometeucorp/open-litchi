package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"golang.org/x/crypto/ssh"
)

func TestCreateEnvironmentPRBranchKeepsMainDefaultBranch(t *testing.T) {
	env := newTestHub(t, nil)
	fn := env.connectFakeNode("node-pr-1", "PR Node", nil, protocol.NodeCapabilities{
		Driver:         "incus",
		Provider:       "incus",
		SupportedTypes: []string{"vm"},
		CPUCores:       4,
		MemoryFreeMB:   8192,
	}, "")

	// 1. Registered project with default_branch="main" + PR branch override.
	pResp := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Capim Backend",
		"slug":           "capim-backend",
		"repo_url":       "https://github.com/capim/capim-backend.git",
		"default_branch": "main",
	}, nil)
	if pResp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status=%d", pResp.StatusCode)
	}
	var proj ProjectResponse
	decodeRespJSON(t, pResp, &proj)

	const prBranch = "prometeu/prego-longo-3428"
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":         "PR 7379 Workspace",
		"project_id":   proj.ID,
		"wait_ready":   true,
		"persistent":   true,
		"branch_overrides": map[string]string{
			"capim-backend": prBranch,
		},
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	cResp.Body.Close()

	fn.mu.Lock()
	if len(fn.creates) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 node.env.create call, got %d", len(fn.creates))
	}
	c1 := fn.creates[0]
	fn.mu.Unlock()

	if c1.DefaultBranch != "main" {
		t.Fatalf("expected DefaultBranch=\"main\", got %q", c1.DefaultBranch)
	}
	if c1.BranchName != prBranch {
		t.Fatalf("expected BranchName=%q, got %q", prBranch, c1.BranchName)
	}
	if len(c1.Repos) != 1 || c1.Repos[0].DefaultBranch != "main" || c1.Repos[0].Branch != prBranch {
		t.Fatalf("unexpected Repos[0]: %+v", c1.Repos)
	}
	if slices.Contains(c1.ProtectBranches, prBranch) {
		t.Fatalf("PR branch %q must NOT be in ProtectBranches: %v", prBranch, c1.ProtectBranches)
	}

	// 2. Ad-hoc repository creation (proj == nil) where caller specifies Branch without DefaultBranch.
	c2Resp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Ad-hoc PR Workspace",
		"wait_ready": true,
		"repos": []map[string]any{{
			"name":    "workspace",
			"url":     "https://github.com/capim/capim-backend.git",
			"branch":  prBranch,
			"path":    "/workspace",
			"primary": true,
		}},
	}, nil)
	if c2Resp.StatusCode != http.StatusCreated {
		t.Fatalf("create ad-hoc env status=%d", c2Resp.StatusCode)
	}
	c2Resp.Body.Close()

	fn.mu.Lock()
	if len(fn.creates) != 2 {
		fn.mu.Unlock()
		t.Fatalf("expected 2 node.env.create calls, got %d", len(fn.creates))
	}
	c2 := fn.creates[1]
	fn.mu.Unlock()

	if c2.DefaultBranch != "main" {
		t.Fatalf("ad-hoc env expected DefaultBranch=\"main\", got %q", c2.DefaultBranch)
	}
	if c2.BranchName != prBranch {
		t.Fatalf("ad-hoc env expected BranchName=%q, got %q", prBranch, c2.BranchName)
	}
	if len(c2.Repos) != 1 || c2.Repos[0].DefaultBranch != "main" || c2.Repos[0].Branch != prBranch {
		t.Fatalf("ad-hoc env unexpected Repos[0]: %+v", c2.Repos)
	}
	if slices.Contains(c2.ProtectBranches, prBranch) {
		t.Fatalf("ad-hoc PR branch %q must NOT be in ProtectBranches: %v", prBranch, c2.ProtectBranches)
	}
}

func TestResolveGitIdentityPriorityAndSettingsAPI(t *testing.T) {
	env := newTestHub(t, func(cfg *Config) {
		cfg.AuthToken = "operator-secret"
	})
	authHdr := map[string]string{"Authorization": "Bearer operator-secret"}

	// Unauthenticated requests must be rejected.
	unauth := env.doJSON(http.MethodGet, "/api/v1/settings/git-identity", nil, nil)
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth token, got %d", unauth.StatusCode)
	}
	unauth.Body.Close()

	// Step 4: Default fallback when Vault, local git, and GitHub are all empty.
	g0 := env.doJSON(http.MethodGet, "/api/v1/settings/git-identity", nil, authHdr)
	if g0.StatusCode != http.StatusOK {
		t.Fatalf("GET git-identity status=%d", g0.StatusCode)
	}
	var st GitIdentityStatus
	decodeRespJSON(t, g0, &st)
	if st.Source != GitIdentitySourceDefault ||
		st.EffectiveName != DefaultGitUserName ||
		st.EffectiveEmail != DefaultGitUserEmail ||
		st.ConfiguredName != "" ||
		st.ConfiguredEmail != "" {
		t.Fatalf("expected default fallback identity, got %+v", st)
	}

	// Step 3b: GitHub REST API fallback via Vault GITHUB_TOKEN (and noreply email synthesis + cache).
	var ghAPICalls atomic.Int32
	env.hub.discovery.fetchGitHubUser = func(ctx context.Context, token string) (ghUserPayload, error) {
		ghAPICalls.Add(1)
		if token != "ghp_valid_vault_token_12345" {
			t.Fatalf("unexpected github token %q", token)
		}
		return ghUserPayload{
			ID:    45099000,
			Login: "gbrancaglione",
			Name:  "",
			Email: "",
		}, nil
	}
	ct, nonce, err := env.hub.Vault().Encrypt([]byte("ghp_valid_vault_token_12345"))
	if err != nil {
		t.Fatalf("encrypt gh token: %v", err)
	}
	if _, err := env.store.UpsertSecret(context.Background(), store.Secret{
		ID: "sec-gh", Scope: "global", Key: "GITHUB_TOKEN", Ciphertext: ct, Nonce: nonce,
	}); err != nil {
		t.Fatalf("upsert gh token: %v", err)
	}

	stGH1 := env.hub.ResolveGitIdentity(context.Background(), "")
	stGH2 := env.hub.ResolveGitIdentity(context.Background(), "")
	if stGH1.Source != GitIdentitySourceGitHub ||
		stGH1.EffectiveName != "gbrancaglione" ||
		stGH1.EffectiveEmail != "45099000+gbrancaglione@users.noreply.github.com" {
		t.Fatalf("expected github token fallback with noreply email, got %+v", stGH1)
	}
	if stGH2 != stGH1 || ghAPICalls.Load() != 1 {
		t.Fatalf("expected 10m in-memory GitHub identity cache hit (calls=%d)", ghAPICalls.Load())
	}

	// Step 3a: `gh api user` CLI takes priority within github tier when available.
	var ghCLICalls atomic.Int32
	env.hub.discovery.detectGitHubCLI = func(ctx context.Context) (ghUserPayload, error) {
		ghCLICalls.Add(1)
		return ghUserPayload{
			ID:    45099000,
			Login: "gbrancaglione",
			Name:  "Gustavo via GH CLI",
			Email: "45099000+gbrancaglione@users.noreply.github.com",
		}, nil
	}
	stGHCLI := env.hub.ResolveGitIdentity(context.Background(), "")
	if stGHCLI.Source != GitIdentitySourceGitHub || stGHCLI.EffectiveName != "Gustavo via GH CLI" {
		t.Fatalf("expected gh CLI identity, got %+v", stGHCLI)
	}
	_ = env.hub.ResolveGitIdentity(context.Background(), "")
	if ghCLICalls.Load() != 1 {
		t.Fatalf("expected gh CLI result cached, calls=%d", ghCLICalls.Load())
	}

	// Step 2: `local_git` overrides `github` (and fills partial missing email from `github` if local email is empty).
	env.hub.discovery.detectLocalGit = func(ctx context.Context) (string, string) {
		return "Gustavo Local Git", ""
	}
	stPartialLocal := env.hub.ResolveGitIdentity(context.Background(), "")
	if stPartialLocal.Source != GitIdentitySourceLocalGit ||
		stPartialLocal.EffectiveName != "Gustavo Local Git" ||
		stPartialLocal.EffectiveEmail != "45099000+gbrancaglione@users.noreply.github.com" {
		t.Fatalf("expected local_git name + github fallback email, got %+v", stPartialLocal)
	}

	env.hub.discovery.detectLocalGit = func(ctx context.Context) (string, string) {
		return "Gustavo Brancaglione", "gustavo.local@example.com"
	}
	stLocal := env.hub.ResolveGitIdentity(context.Background(), "")
	if stLocal.Source != GitIdentitySourceLocalGit ||
		stLocal.EffectiveName != "Gustavo Brancaglione" ||
		stLocal.EffectiveEmail != "gustavo.local@example.com" {
		t.Fatalf("expected full local_git identity, got %+v", stLocal)
	}

	// Step 1: PUT /api/v1/settings/git-identity stores Vault override -> source="vault".
	putResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "  Gustavo Vault Override  ",
		"email": "  gustavo@capim.com.br  ",
	}, authHdr)
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT git-identity status=%d", putResp.StatusCode)
	}
	var stVault GitIdentityStatus
	decodeRespJSON(t, putResp, &stVault)
	if stVault.Source != GitIdentitySourceVault ||
		stVault.ConfiguredName != "Gustavo Vault Override" ||
		stVault.ConfiguredEmail != "gustavo@capim.com.br" ||
		stVault.EffectiveName != "Gustavo Vault Override" ||
		stVault.EffectiveEmail != "gustavo@capim.com.br" {
		t.Fatalf("unexpected vault identity after PUT: %+v", stVault)
	}

	// Project-scoped GIT_USER_EMAIL overrides global Vault GIT_USER_EMAIL for that project.
	pResp := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name": "Proj Scope",
		"slug": "proj-scope",
	}, authHdr)
	var proj ProjectResponse
	decodeRespJSON(t, pResp, &proj)

	pCt, pNonce, _ := env.hub.Vault().Encrypt([]byte("proj-bot@capim.com.br"))
	_, _ = env.store.UpsertSecret(context.Background(), store.Secret{
		ID: "sec-proj-email", Scope: "project", ProjectID: proj.ID, Key: "GIT_USER_EMAIL", Ciphertext: pCt, Nonce: pNonce,
	})
	stProj := env.hub.ResolveGitIdentity(context.Background(), proj.ID)
	if stProj.Source != GitIdentitySourceVault ||
		stProj.EffectiveName != "Gustavo Vault Override" ||
		stProj.EffectiveEmail != "proj-bot@capim.com.br" {
		t.Fatalf("expected project-scoped Vault email override, got %+v", stProj)
	}

	// Reset via PUT {"name": "", "email": ""} clears global Vault override and reverts to local_git!
	resetResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "",
		"email": "",
	}, authHdr)
	if resetResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT reset git-identity status=%d", resetResp.StatusCode)
	}
	var stReset GitIdentityStatus
	decodeRespJSON(t, resetResp, &stReset)
	if stReset.Source != GitIdentitySourceLocalGit ||
		stReset.ConfiguredName != "" ||
		stReset.ConfiguredEmail != "" ||
		stReset.EffectiveName != "Gustavo Brancaglione" ||
		stReset.EffectiveEmail != "gustavo.local@example.com" {
		t.Fatalf("expected reset to revert to local_git, got %+v", stReset)
	}
}

func TestEnvironmentCreateAndResumeInjectGitIdentity(t *testing.T) {
	env := newTestHub(t, nil)
	env.hub.discovery.detectLocalGit = func(ctx context.Context) (string, string) {
		return `Gustavo "Litchi" #1; Dev`, "45099000+gbrancaglione@users.noreply.github.com"
	}

	fn := env.connectFakeNode("node-gitid-1", "GitID Node", nil, protocol.NodeCapabilities{
		Driver:            "incus",
		Provider:          "incus",
		SupportsHibernate: true,
		SupportsSnapshots: true,
		SupportedTypes:    []string{"vm"},
		CPUCores:          4,
		MemoryFreeMB:      8192,
	}, "")

	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Git Identity VM",
		"wait_ready": true,
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	fn.mu.Lock()
	if len(fn.creates) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 create, got %d", len(fn.creates))
	}
	cp := fn.creates[0]
	fn.mu.Unlock()

	const wantName = `Gustavo "Litchi" #1; Dev`
	const wantEmail = "45099000+gbrancaglione@users.noreply.github.com"

	if cp.Env["GIT_CONFIG_GLOBAL"] != VMRuntimeGitConfigPath ||
		cp.Env["GIT_AUTHOR_NAME"] != wantName ||
		cp.Env["GIT_AUTHOR_EMAIL"] != wantEmail ||
		cp.Env["GIT_COMMITTER_NAME"] != wantName ||
		cp.Env["GIT_COMMITTER_EMAIL"] != wantEmail {
		t.Fatalf("unexpected injected git env on create: %+v", cp.Env)
	}
	if cp.Env[EnvCallerGitIdentityMarker] != "" {
		t.Fatalf("Hub-default environment without caller gitconfig/env must NOT set %s, got %q",
			EnvCallerGitIdentityMarker, cp.Env[EnvCallerGitIdentityMarker])
	}

	var gitCfgFile *protocol.RuntimeFile
	for i := range cp.RuntimeFiles {
		if cp.RuntimeFiles[i].Path == RuntimeGitConfigRelPath {
			gitCfgFile = &cp.RuntimeFiles[i]
			break
		}
	}
	if gitCfgFile == nil || gitCfgFile.Mode != "0600" {
		t.Fatalf("expected git/gitconfig mode 0600 in RuntimeFiles, got %+v", cp.RuntimeFiles)
	}

	// Verify real `git config --file` parses escaped quotes, `#`, and `;` cleanly if git is installed.
	if gitBin, err := exec.LookPath("git"); err == nil && gitBin != "" {
		tmpCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(tmpCfg, []byte(gitCfgFile.Content), 0o600); err != nil {
			t.Fatalf("write temp gitconfig: %v", err)
		}
		outName, err := exec.Command(gitBin, "config", "--file", tmpCfg, "--get", "user.name").Output()
		if err != nil || strings.TrimSpace(string(outName)) != wantName {
			t.Fatalf("git config user.name mismatch: got %q err=%v\ncontent:\n%s", string(outName), err, gitCfgFile.Content)
		}
		outEmail, err := exec.Command(gitBin, "config", "--file", tmpCfg, "--get", "user.email").Output()
		if err != nil || strings.TrimSpace(string(outEmail)) != wantEmail {
			t.Fatalf("git config user.email mismatch: got %q err=%v", string(outEmail), err)
		}
	}

	// Update identity via PUT, hibernate + resume -> ResumeEnvironment MUST inject the updated identity!
	env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "Updated Resume Name",
		"email": "updated.resume@example.com",
	}, nil).Body.Close()

	env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/hibernate", nil, nil).Body.Close()
	rResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/resume", map[string]any{}, nil)
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("resume status=%d", rResp.StatusCode)
	}
	rResp.Body.Close()

	fn.mu.Lock()
	if len(fn.resumes) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 resume, got %d", len(fn.resumes))
	}
	rp := fn.resumes[0]
	fn.mu.Unlock()

	if rp.RuntimeEnv["GIT_CONFIG_GLOBAL"] != VMRuntimeGitConfigPath ||
		rp.RuntimeEnv["GIT_AUTHOR_NAME"] != "Updated Resume Name" ||
		rp.RuntimeEnv["GIT_AUTHOR_EMAIL"] != "updated.resume@example.com" ||
		rp.RuntimeEnv["GIT_COMMITTER_NAME"] != "Updated Resume Name" ||
		rp.RuntimeEnv["GIT_COMMITTER_EMAIL"] != "updated.resume@example.com" {
		t.Fatalf("unexpected injected git env on resume: %+v", rp.RuntimeEnv)
	}
	var resumeGitCfg *protocol.RuntimeFile
	for i := range rp.RuntimeFiles {
		if rp.RuntimeFiles[i].Path == RuntimeGitConfigRelPath {
			resumeGitCfg = &rp.RuntimeFiles[i]
			break
		}
	}
	if resumeGitCfg == nil || !strings.Contains(resumeGitCfg.Content, "Updated Resume Name") {
		t.Fatalf("expected updated git/gitconfig in resume RuntimeFiles, got %+v", rp.RuntimeFiles)
	}

	// Caller-provided EphemeralRuntimeFiles["git/gitconfig"] + explicit GIT_AUTHOR_NAME must NOT be duplicated/overwritten.
	cCustom := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Custom CLI Git Identity",
		"wait_ready": true,
		"env": map[string]string{
			"GIT_AUTHOR_NAME": "CLI Explicit Author",
		},
		"ephemeral_runtime_files": []protocol.RuntimeFile{{
			Path:    RuntimeGitConfigRelPath,
			Content: "[user]\n\tname = \"CLI Explicit Author\"\n",
			Mode:    "0600",
		}},
	}, nil)
	if cCustom.StatusCode != http.StatusCreated {
		t.Fatalf("create custom env status=%d", cCustom.StatusCode)
	}
	cCustom.Body.Close()

	fn.mu.Lock()
	cp2 := fn.creates[1]
	fn.mu.Unlock()
	if cp2.Env["GIT_AUTHOR_NAME"] != "CLI Explicit Author" {
		t.Fatalf("explicit GIT_AUTHOR_NAME must not be overwritten, got %q", cp2.Env["GIT_AUTHOR_NAME"])
	}
	for _, rf := range cp2.RuntimeFiles {
		if rf.Path == RuntimeGitConfigRelPath {
			t.Fatalf("must not duplicate git/gitconfig in RuntimeFiles when caller passed EphemeralRuntimeFiles: %+v", cp2.RuntimeFiles)
		}
	}
}

type testSSHKeyFixture struct {
	privPEM     string
	pubLine     string
	fingerprint string
}

func generateTestEd25519Key(t *testing.T, passphrase string) testSSHKeyFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	var pemBlock *pem.Block
	if passphrase != "" {
		pemBlock, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "test-encrypted", []byte(passphrase))
	} else {
		pemBlock, err = ssh.MarshalPrivateKey(priv, "test-signing")
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	privBytes := pem.EncodeToMemory(pemBlock)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh public key: %v", err)
	}
	return testSSHKeyFixture{
		privPEM:     string(privBytes),
		pubLine:     strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))),
		fingerprint: ssh.FingerprintSHA256(sshPub),
	}
}

func findRuntimeFile(files []protocol.RuntimeFile, relPath string) *protocol.RuntimeFile {
	for i := range files {
		if files[i].Path == relPath {
			return &files[i]
		}
	}
	return nil
}

func assertNoPrivateKeyLeak(t *testing.T, raw string, privPEM string) {
	t.Helper()
	if strings.Contains(raw, "PRIVATE KEY") {
		t.Fatalf("detected PRIVATE KEY marker leak in payload: %s", raw)
	}
	for _, line := range strings.Split(privPEM, "\n") {
		line = strings.TrimSpace(line)
		if len(line) >= 16 && !strings.HasPrefix(line, "-----") {
			if strings.Contains(raw, line) {
				t.Fatalf("detected private key material leak in payload: %s", raw)
			}
		}
	}
}

func TestSSHCommitSigningDiscoveryVaultOverrideAndInjection(t *testing.T) {
	env := newTestHub(t, func(cfg *Config) {
		cfg.AuthToken = "operator-secret"
	})
	authHdr := map[string]string{"Authorization": "Bearer operator-secret"}

	fakeHome := t.TempDir()
	fakeSSHDir := filepath.Join(fakeHome, ".ssh")
	if err := os.MkdirAll(fakeSSHDir, 0o700); err != nil {
		t.Fatal(err)
	}

	localKey := generateTestEd25519Key(t, "")
	localPrivPath := filepath.Join(fakeSSHDir, "id_ed25519")
	localPubPath := localPrivPath + ".pub"
	// Deliberately omit trailing newline on disk to verify normalization adds '\n'.
	if err := os.WriteFile(localPrivPath, []byte(strings.TrimRight(localKey.privPEM, "\r\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPubPath, []byte(localKey.pubLine+" gustavo@local\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env.hub.discovery.sshDir = func() string { return fakeSSHDir }
	env.hub.discovery.detectLocalGit = func(ctx context.Context) (string, string) {
		return "Gustavo Local", "gustavo@example.com"
	}

	// 1. Local Git Case A (.pub path with ~/), Case B (direct private key path), Case C (inline key & key:: prefix).
	for _, tc := range []struct {
		name       string
		signingKey string
	}{
		{name: "tilde pub path", signingKey: "~/.ssh/id_ed25519.pub"},
		{name: "abs pub path", signingKey: localPubPath},
		{name: "tilde direct priv path", signingKey: "~/.ssh/id_ed25519"},
		{name: "abs direct priv path", signingKey: localPrivPath},
		{name: "inline ssh-ed25519 key", signingKey: localKey.pubLine + " comment"},
		{name: "key:: inline ssh-ed25519 key", signingKey: "key::" + localKey.pubLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.hub.discovery.detectLocalGitSigning = func(ctx context.Context) localGitSigningConfig {
				return localGitSigningConfig{
					gpgFormat:  "ssh",
					signingKey: tc.signingKey,
					gpgSign:    "true",
				}
			}
			resp := env.doJSON(http.MethodGet, "/api/v1/settings/git-identity", nil, authHdr)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET status=%d", resp.StatusCode)
			}
			rawBytes, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			assertNoPrivateKeyLeak(t, string(rawBytes), localKey.privPEM)

			var st GitIdentityStatus
			if err := json.Unmarshal(rawBytes, &st); err != nil {
				t.Fatal(err)
			}
			if !st.SigningEnabled ||
				st.SigningSource != GitSigningSourceLocalGit ||
				st.SigningFormat != GitSigningFormatSSH ||
				st.SigningKeyFingerprint != localKey.fingerprint ||
				st.SigningPublicKey != localKey.pubLine {
				t.Fatalf("unexpected signing status for %s: %+v", tc.name, st)
			}
		})
	}

	// 2. Graceful degradation for encrypted, missing, mismatched, agent-only, or gpgsign=false keys.
	encKey := generateTestEd25519Key(t, "correct-horse-battery-staple")
	encPrivPath := filepath.Join(fakeSSHDir, "id_encrypted")
	if err := os.WriteFile(encPrivPath, []byte(encKey.privPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(encPrivPath+".pub", []byte(encKey.pubLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	otherKey := generateTestEd25519Key(t, "")
	mismatchPrivPath := filepath.Join(fakeSSHDir, "id_mismatch")
	if err := os.WriteFile(mismatchPrivPath, []byte(localKey.privPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mismatchPrivPath+".pub", []byte(otherKey.pubLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		cfg  localGitSigningConfig
	}{
		{
			name: "passphrase-protected private key",
			cfg:  localGitSigningConfig{gpgFormat: "ssh", signingKey: encPrivPath + ".pub", gpgSign: "true"},
		},
		{
			name: "missing private key",
			cfg:  localGitSigningConfig{gpgFormat: "ssh", signingKey: filepath.Join(fakeSSHDir, "missing_ed25519"), gpgSign: "true"},
		},
		{
			name: "mismatched pub and private key",
			cfg:  localGitSigningConfig{gpgFormat: "ssh", signingKey: mismatchPrivPath + ".pub", gpgSign: "true"},
		},
		{
			name: "1Password agent-only inline key with no file on disk",
			cfg:  localGitSigningConfig{gpgFormat: "ssh", signingKey: generateTestEd25519Key(t, "").pubLine, gpgSign: "true"},
		},
		{
			name: "commit.gpgsign explicitly false",
			cfg:  localGitSigningConfig{gpgFormat: "ssh", signingKey: localPubPath, gpgSign: "false"},
		},
		{
			name: "gpg format openpgp",
			cfg:  localGitSigningConfig{gpgFormat: "openpgp", signingKey: "ABCD1234", gpgSign: "true"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.hub.discovery.detectLocalGitSigning = func(ctx context.Context) localGitSigningConfig {
				return tc.cfg
			}
			st := env.hub.ResolveGitIdentity(context.Background(), "")
			if st.SigningEnabled || st.SigningSource != GitSigningSourceNone || st.SigningKeyFingerprint != "" || st.SigningPublicKey != "" {
				t.Fatalf("expected graceful fallback to unsigned, got: %+v", st)
			}
			if st.EffectiveName != "Gustavo Local" || st.EffectiveEmail != "gustavo@example.com" {
				t.Fatalf("author identity must be preserved on signing fallback, got: %+v", st)
			}
		})
	}

	// Restore active local_git SSH signing for Vault override & VM RuntimeFiles injection tests.
	env.hub.discovery.detectLocalGitSigning = func(ctx context.Context) localGitSigningConfig {
		return localGitSigningConfig{gpgFormat: "ssh", signingKey: "~/.ssh/id_ed25519.pub", gpgSign: "true"}
	}

	// 3. PUT /api/v1/settings/git-identity rejects malformed and passphrase-encrypted ssh_signing_key with 400 (no leak!).
	badResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]any{
		"name":            "Gustavo",
		"email":           "gustavo@example.com",
		"ssh_signing_key": "not-a-valid-ssh-private-key",
	}, authHdr)
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed ssh_signing_key, got %d", badResp.StatusCode)
	}
	badResp.Body.Close()

	encResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]any{
		"name":            "Gustavo",
		"email":           "gustavo@example.com",
		"ssh_signing_key": encKey.privPEM,
	}, authHdr)
	if encResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for passphrase-encrypted ssh_signing_key, got %d", encResp.StatusCode)
	}
	encErrBytes, _ := io.ReadAll(encResp.Body)
	encResp.Body.Close()
	assertNoPrivateKeyLeak(t, string(encErrBytes), encKey.privPEM)
	if !strings.Contains(strings.ToLower(string(encErrBytes)), "passphrase") {
		t.Fatalf("expected clear passphrase error message, got: %s", string(encErrBytes))
	}

	// 4. PUT valid Vault ssh_signing_key (without trailing newline) overrides local_git, normalizes '\n', and never leaks private key.
	vaultKey := generateTestEd25519Key(t, "")
	putVaultResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]any{
		"name":            "Gustavo Vault",
		"email":           "gustavo.vault@example.com",
		"ssh_signing_key": strings.TrimRight(vaultKey.privPEM, "\r\n"),
	}, authHdr)
	if putVaultResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT valid ssh_signing_key status=%d", putVaultResp.StatusCode)
	}
	putBody, _ := io.ReadAll(putVaultResp.Body)
	putVaultResp.Body.Close()
	assertNoPrivateKeyLeak(t, string(putBody), vaultKey.privPEM)

	var stVault GitIdentityStatus
	if err := json.Unmarshal(putBody, &stVault); err != nil {
		t.Fatal(err)
	}
	if !stVault.SigningEnabled ||
		stVault.SigningSource != GitSigningSourceVault ||
		stVault.SigningFormat != GitSigningFormatSSH ||
		stVault.SigningKeyFingerprint != vaultKey.fingerprint ||
		stVault.SigningPublicKey != vaultKey.pubLine {
		t.Fatalf("unexpected Vault signing status: %+v", stVault)
	}

	// Omitting ssh_signing_key on subsequent PUT {name, email} preserves Vault GIT_SSH_SIGNING_KEY!
	putNameOnly := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]any{
		"name":  "Gustavo Vault Renamed",
		"email": "gustavo.vault@example.com",
	}, authHdr)
	if putNameOnly.StatusCode != http.StatusOK {
		t.Fatalf("PUT name-only status=%d", putNameOnly.StatusCode)
	}
	var stPreserved GitIdentityStatus
	decodeRespJSON(t, putNameOnly, &stPreserved)
	if !stPreserved.SigningEnabled ||
		stPreserved.SigningSource != GitSigningSourceVault ||
		stPreserved.SigningKeyFingerprint != vaultKey.fingerprint ||
		stPreserved.EffectiveName != "Gustavo Vault Renamed" {
		t.Fatalf("expected Vault signing key preserved when ssh_signing_key is omitted, got: %+v", stPreserved)
	}

	// 5. CreateEnvironment & ResumeEnvironment inject RAM-only 0600 git/signing_key (with trailing '\n'),
	// git/signing_key.pub, and signed git/gitconfig — and do NOT leak GIT_SSH_SIGNING_KEY in Env!
	fn := env.connectFakeNode("node-sign-1", "Signing Node", nil, protocol.NodeCapabilities{
		Driver:            "incus",
		Provider:          "incus",
		SupportsHibernate: true,
		SupportedTypes:    []string{"vm"},
		CPUCores:          4,
		MemoryFreeMB:      8192,
	}, "")

	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Signed VM",
		"wait_ready": true,
	}, authHdr)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	fn.mu.Lock()
	cp := fn.creates[len(fn.creates)-1]
	fn.mu.Unlock()

	if _, leakedInEnv := cp.Env[GitSSHSigningKeySecret]; leakedInEnv {
		t.Fatalf("GIT_SSH_SIGNING_KEY must NOT be injected into shell runtime Env!")
	}
	privRF := findRuntimeFile(cp.RuntimeFiles, RuntimeGitSigningKeyRelPath)
	pubRF := findRuntimeFile(cp.RuntimeFiles, RuntimeGitSigningPubKeyRelPath)
	cfgRF := findRuntimeFile(cp.RuntimeFiles, RuntimeGitConfigRelPath)
	if privRF == nil || pubRF == nil || cfgRF == nil {
		t.Fatalf("expected git/signing_key, git/signing_key.pub, and git/gitconfig in RuntimeFiles; got len=%d", len(cp.RuntimeFiles))
	}
	if privRF.Mode != "0600" || pubRF.Mode != "0600" || cfgRF.Mode != "0600" {
		t.Fatalf("all git runtime files MUST have Mode 0600, got priv=%q pub=%q cfg=%q", privRF.Mode, pubRF.Mode, cfgRF.Mode)
	}
	if !strings.HasSuffix(privRF.Content, "\n") || privRF.Content != vaultKey.privPEM {
		t.Fatalf("git/signing_key must end with trailing newline and match normalized PEM")
	}
	if pubRF.Content != vaultKey.pubLine+"\n" {
		t.Fatalf("unexpected git/signing_key.pub content: %q", pubRF.Content)
	}
	for _, snippet := range []string{
		`signingkey = "/run/litchi/runtime/git/signing_key"`,
		"[gpg]\n\tformat = ssh",
		"[commit]\n\tgpgsign = true",
	} {
		if !strings.Contains(cfgRF.Content, snippet) {
			t.Fatalf("git/gitconfig missing %q:\n%s", snippet, cfgRF.Content)
		}
	}

	// Verify collectRedactionTokens redacts git/signing_key (full PEM & individual base64 lines) while preserving git/gitconfig.
	tokens := collectRedactionTokens("", cp.Env, cp.RuntimeFiles, nil)
	errWithSecret := fmt.Sprintf("provision failed writing %s and config %s", privRF.Content, cfgRF.Content)
	for _, tok := range tokens {
		errWithSecret = strings.ReplaceAll(errWithSecret, tok, "[REDACTED]")
	}
	assertNoPrivateKeyLeak(t, errWithSecret, vaultKey.privPEM)
	if !strings.Contains(errWithSecret, "Gustavo Vault Renamed") {
		t.Fatalf("git/gitconfig non-secret author name must not be redacted: %s", errWithSecret)
	}

	// 6. Reset Vault signing key via ssh_signing_key="" -> reverts to local_git signing key, and Resume injects localKey!
	clearVaultResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]any{
		"name":            "Gustavo Vault Renamed",
		"email":           "gustavo.vault@example.com",
		"ssh_signing_key": "",
	}, authHdr)
	if clearVaultResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT clear ssh_signing_key status=%d", clearVaultResp.StatusCode)
	}
	var stReverted GitIdentityStatus
	decodeRespJSON(t, clearVaultResp, &stReverted)
	if !stReverted.SigningEnabled ||
		stReverted.SigningSource != GitSigningSourceLocalGit ||
		stReverted.SigningKeyFingerprint != localKey.fingerprint {
		t.Fatalf("expected revert to local_git signing after clearing Vault key, got: %+v", stReverted)
	}

	env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/hibernate", nil, authHdr).Body.Close()
	rResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/resume", map[string]any{}, authHdr)
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("resume env status=%d", rResp.StatusCode)
	}
	rResp.Body.Close()

	fn.mu.Lock()
	rp := fn.resumes[len(fn.resumes)-1]
	fn.mu.Unlock()
	resumePrivRF := findRuntimeFile(rp.RuntimeFiles, RuntimeGitSigningKeyRelPath)
	if resumePrivRF == nil || resumePrivRF.Mode != "0600" || resumePrivRF.Content != localKey.privPEM {
		t.Fatalf("expected local_git signing_key mode 0600 with trailing newline on resume")
	}

	// Also verify redaction on node provisioning RPC error path.
	fn.rpc.Handle(protocol.RPCNodeEnvResume, func(ctx context.Context, params json.RawMessage) (any, error) {
		return nil, errors.New("failed writing key: " + strings.TrimSpace(localKey.privPEM))
	})
	env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/hibernate", nil, authHdr).Body.Close()
	failResume := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/resume", map[string]any{}, authHdr)
	failBytes, _ := io.ReadAll(failResume.Body)
	failResume.Body.Close()
	assertNoPrivateKeyLeak(t, string(failBytes), localKey.privPEM)
}

func TestEndToEndGitCommitSSHSignatureWithoutSSHAgent(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil || gitBin == "" {
		t.Skip("git not found on PATH")
	}
	sshKeygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil || sshKeygenBin == "" {
		t.Skip("ssh-keygen not found on PATH")
	}

	key := generateTestEd25519Key(t, "")
	tmpRoot := t.TempDir()
	runtimeGitDir := filepath.Join(tmpRoot, "run", "litchi", "runtime", "git")
	if err := os.MkdirAll(runtimeGitDir, 0o700); err != nil {
		t.Fatal(err)
	}

	signingKeyPath := filepath.Join(runtimeGitDir, "signing_key")
	signingPubPath := filepath.Join(runtimeGitDir, "signing_key.pub")
	gitConfigPath := filepath.Join(runtimeGitDir, "gitconfig")

	const authorName = "Gustavo Brancaglione"
	const authorEmail = "45099000+gbrancaglione@users.noreply.github.com"

	// Materialize the exact files produced by formatGitConfig + RuntimeFiles (mode 0600, trailing '\n').
	if err := os.WriteFile(signingKeyPath, []byte(key.privPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signingPubPath, []byte(key.pubLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgContent := formatGitConfig(authorName, authorEmail, signingKeyPath)
	if err := os.WriteFile(gitConfigPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(tmpRoot, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Strict isolated environment with SSH_AUTH_SOCK="" so ssh-keygen -Y sign MUST sign directly from file!
	isolatedHome := filepath.Join(tmpRoot, "home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cmdEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + isolatedHome,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + gitConfigPath,
		"SSH_AUTH_SOCK=",
	}

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		cmd.Dir = repoDir
		cmd.Env = cmdEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s failed: %v\noutput:\n%s", strings.Join(args, " "), err, string(out))
		}
		return string(out)
	}

	runGit("init")
	runGit("commit", "--allow-empty", "-m", "feat: zero-config RAM-only SSH signed commit")

	rawCommit := runGit("cat-file", "commit", "HEAD")
	if !strings.Contains(rawCommit, "gpgsig -----BEGIN SSH SIGNATURE-----") {
		t.Fatalf("expected commit object to contain SSH signature, got:\n%s", rawCommit)
	}

	// Verify signature via both `git verify-commit` and `ssh-keygen -Y verify`.
	allowedSignersPath := filepath.Join(tmpRoot, "allowed_signers")
	allowedLine := fmt.Sprintf("%s namespaces=\"git\" %s\n", authorEmail, key.pubLine)
	if err := os.WriteFile(allowedSignersPath, []byte(allowedLine), 0o600); err != nil {
		t.Fatal(err)
	}

	runGit("-c", "gpg.ssh.allowedSignersFile="+allowedSignersPath, "verify-commit", "HEAD")

	// Also extract raw signature & signed payload from commit object and verify directly with `ssh-keygen -Y verify`.
	sigBlob, signedPayload := extractGitCommitSSHSignatureAndPayload(t, rawCommit)
	sigPath := filepath.Join(tmpRoot, "commit.sig")
	if err := os.WriteFile(sigPath, []byte(sigBlob), 0o600); err != nil {
		t.Fatal(err)
	}

	verifyCmd := exec.Command(
		sshKeygenBin,
		"-Y", "verify",
		"-f", allowedSignersPath,
		"-I", authorEmail,
		"-n", "git",
		"-s", sigPath,
	)
	verifyCmd.Env = cmdEnv
	verifyCmd.Stdin = bytes.NewReader([]byte(signedPayload))
	if out, err := verifyCmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen -Y verify failed: %v\noutput:\n%s", err, string(out))
	}
}

func extractGitCommitSSHSignatureAndPayload(t *testing.T, rawCommit string) (sig string, payload string) {
	t.Helper()
	lines := strings.Split(rawCommit, "\n")
	var sigLines []string
	var payloadLines []string
	inSig := false
	inBody := false

	for i, line := range lines {
		if !inBody {
			if line == "" {
				inSig = false
				inBody = true
				payloadLines = append(payloadLines, line)
				continue
			}
			if strings.HasPrefix(line, "gpgsig ") {
				inSig = true
				sigLines = append(sigLines, strings.TrimPrefix(line, "gpgsig "))
				continue
			}
			if inSig && strings.HasPrefix(line, " ") {
				sigLines = append(sigLines, strings.TrimPrefix(line, " "))
				continue
			}
			inSig = false
			payloadLines = append(payloadLines, line)
		} else {
			if i == len(lines)-1 && line == "" {
				continue
			}
			payloadLines = append(payloadLines, line)
		}
	}
	if len(sigLines) == 0 {
		t.Fatalf("no gpgsig header found in commit:\n%s", rawCommit)
	}
	return strings.Join(sigLines, "\n") + "\n", strings.Join(payloadLines, "\n") + "\n"
}

func TestCallerForwardedGitConfigNotOverriddenByHubIdentity(t *testing.T) {
	env := newTestHub(t, nil)
	env.hub.discovery.detectLocalGit = func(ctx context.Context) (string, string) {
		return "Hub Local Fallback", "hub-local@example.com"
	}

	// Configure a global Hub Vault Git identity so Hub has a strong non-default identity.
	putResp := env.doJSON(http.MethodPut, "/api/v1/settings/git-identity", map[string]string{
		"name":  "Hub Vault Identity",
		"email": "hub-vault@example.com",
	}, nil)
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT git-identity status=%d", putResp.StatusCode)
	}
	putResp.Body.Close()

	fn := env.connectFakeNode("node-caller-git-1", "Caller Git Node", nil, protocol.NodeCapabilities{
		Driver:            "incus",
		Provider:          "incus",
		SupportsHibernate: true,
		SupportedTypes:    []string{"vm"},
		CPUCores:          4,
		MemoryFreeMB:      8192,
	}, "")

	const callerName = `Alice "CLI" \ Dev #2; Lead`
	const callerEmail = "alice.cli@example.org"
	callerGitConfig := strings.Join([]string{
		"# Forwarded from CLI",
		`[user "work"]`,
		`	name = "Ignored Subsection Name"`,
		`	email = "ignored-subsection@example.org"`,
		"[user] ; main user section",
		`	name = "Alice \"CLI\" \\ Dev #2; Lead" # inline comment`,
		"	email = alice.cli@example.org ; inline comment",
		"",
	}, "\n")

	// 1. EphemeralRuntimeFiles (CLI create & resume path, which sets GIT_CONFIG_GLOBAL but not GIT_AUTHOR_*).
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "CLI Forwarded Git VM",
		"wait_ready": true,
		"env": map[string]string{
			"GIT_CONFIG_GLOBAL": VMRuntimeGitConfigPath,
		},
		"ephemeral_runtime_files": []protocol.RuntimeFile{{
			Path:    RuntimeGitConfigRelPath,
			Content: callerGitConfig,
			Mode:    "0600",
		}},
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	fn.mu.Lock()
	cp := fn.creates[len(fn.creates)-1]
	fn.mu.Unlock()

	if cp.Env["GIT_AUTHOR_NAME"] != callerName ||
		cp.Env["GIT_COMMITTER_NAME"] != callerName ||
		cp.Env["GIT_AUTHOR_EMAIL"] != callerEmail ||
		cp.Env["GIT_COMMITTER_EMAIL"] != callerEmail ||
		cp.Env[EnvCallerGitIdentityMarker] != "1" {
		t.Fatalf("expected caller identity + %s=1 in GIT_AUTHOR_*/GIT_COMMITTER_*, got %+v", EnvCallerGitIdentityMarker, cp.Env)
	}
	if findRuntimeFile(cp.RuntimeFiles, RuntimeGitConfigRelPath) != nil {
		t.Fatalf("must not duplicate git/gitconfig in RuntimeFiles when EphemeralRuntimeFiles provides it")
	}

	// Hibernate & resume with a partial caller git/gitconfig (name only, no email):
	// email env vars must remain unset so Git uses git/gitconfig without Hub overriding email.
	env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/hibernate", nil, nil).Body.Close()
	rResp := env.doJSON(http.MethodPost, "/api/v1/environments/"+created.ID+"/resume", map[string]any{
		"ephemeral_runtime_files": []protocol.RuntimeFile{{
			Path:    RuntimeGitConfigRelPath,
			Content: "[user]\n\tname = \"Resume Only Name\"\n",
			Mode:    "0600",
		}},
	}, nil)
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("resume env status=%d", rResp.StatusCode)
	}
	rResp.Body.Close()

	fn.mu.Lock()
	rp := fn.resumes[len(fn.resumes)-1]
	fn.mu.Unlock()

	if rp.RuntimeEnv["GIT_AUTHOR_NAME"] != "Resume Only Name" ||
		rp.RuntimeEnv["GIT_COMMITTER_NAME"] != "Resume Only Name" ||
		rp.RuntimeEnv[EnvCallerGitIdentityMarker] != "1" {
		t.Fatalf("expected partial caller name + %s=1 on resume, got %+v", EnvCallerGitIdentityMarker, rp.RuntimeEnv)
	}
	if rp.RuntimeEnv["GIT_AUTHOR_EMAIL"] != "" || rp.RuntimeEnv["GIT_COMMITTER_EMAIL"] != "" {
		t.Fatalf("expected unset email env vars when caller gitconfig omits email, got %+v", rp.RuntimeEnv)
	}

	// 2. Caller-forwarded git/gitconfig in runtimeFiles (e.g. prepare hook) -> preserved without Hub override.
	runtimeEnv2 := map[string]string{}
	runtimeFiles2 := []protocol.RuntimeFile{{
		Path:    "./" + RuntimeGitConfigRelPath,
		Content: "[user]\n\tname = \"Hook Runtime Author\"\n\temail = \"hook@example.org\"\n",
		Mode:    "0600",
	}}
	env.hub.injectEnvironmentGitIdentity(context.Background(), "", runtimeEnv2, &runtimeFiles2, nil)
	if len(runtimeFiles2) != 1 {
		t.Fatalf("expected single git/gitconfig in runtimeFiles2, got %d", len(runtimeFiles2))
	}
	if runtimeEnv2["GIT_AUTHOR_NAME"] != "Hook Runtime Author" ||
		runtimeEnv2["GIT_COMMITTER_NAME"] != "Hook Runtime Author" ||
		runtimeEnv2["GIT_AUTHOR_EMAIL"] != "hook@example.org" ||
		runtimeEnv2["GIT_COMMITTER_EMAIL"] != "hook@example.org" {
		t.Fatalf("expected runtimeFiles caller identity, got %+v", runtimeEnv2)
	}

	// 3. Explicit GIT_AUTHOR_NAME in runtimeEnv is still respected by setEnvIfUnset while other vars come from caller gitconfig.
	runtimeEnv3 := map[string]string{
		"GIT_AUTHOR_NAME": "Explicit Env Author",
	}
	ephemeral3 := []protocol.RuntimeFile{{
		Path:    RuntimeGitConfigRelPath,
		Content: "[user]\n\tname = \"Config Committer\"\n\temail = \"config@example.org\"\n",
		Mode:    "0600",
	}}
	var runtimeFiles3 []protocol.RuntimeFile
	env.hub.injectEnvironmentGitIdentity(context.Background(), "", runtimeEnv3, &runtimeFiles3, ephemeral3)
	if runtimeEnv3["GIT_AUTHOR_NAME"] != "Explicit Env Author" {
		t.Fatalf("expected explicit GIT_AUTHOR_NAME preserved, got %q", runtimeEnv3["GIT_AUTHOR_NAME"])
	}
	if runtimeEnv3["GIT_COMMITTER_NAME"] != "Config Committer" ||
		runtimeEnv3["GIT_AUTHOR_EMAIL"] != "config@example.org" ||
		runtimeEnv3["GIT_COMMITTER_EMAIL"] != "config@example.org" ||
		runtimeEnv3[EnvCallerGitIdentityMarker] != "1" {
		t.Fatalf("expected remaining git env vars + %s=1 from caller gitconfig, got %+v", EnvCallerGitIdentityMarker, runtimeEnv3)
	}

	// 4. Explicit GIT_AUTHOR_* in runtimeEnv WITHOUT git/gitconfig also sets LITCHI_CALLER_GIT_IDENTITY=1.
	runtimeEnv4 := map[string]string{
		"GIT_AUTHOR_NAME":  "Explicit Env Only",
		"GIT_AUTHOR_EMAIL": "explicit@example.org",
	}
	var runtimeFiles4 []protocol.RuntimeFile
	env.hub.injectEnvironmentGitIdentity(context.Background(), "", runtimeEnv4, &runtimeFiles4, nil)
	if runtimeEnv4[EnvCallerGitIdentityMarker] != "1" {
		t.Fatalf("expected %s=1 when caller explicitly supplied GIT_AUTHOR_*, got %+v", EnvCallerGitIdentityMarker, runtimeEnv4)
	}
	if !IsGitIdentityEnvKey(EnvCallerGitIdentityMarker) || !IsGitIdentityEnvKey(EnvRunExplicitGitIdentityMarker) {
		t.Fatalf("expected %s and %s recognized by IsGitIdentityEnvKey", EnvCallerGitIdentityMarker, EnvRunExplicitGitIdentityMarker)
	}
}

func TestCreateEnvironmentRefAndHeadRepoURLOverridesRoundTrip(t *testing.T) {
	env := newTestHub(t, nil)
	fn := env.connectFakeNode("node-fork-pr-1", "Fork PR Node", nil, protocol.NodeCapabilities{
		Driver:         "incus",
		Provider:       "incus",
		SupportedTypes: []string{"vm"},
		CPUCores:       4,
		MemoryFreeMB:   8192,
	}, "")

	pResp := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Open Litchi",
		"slug":           "open-litchi",
		"repo_url":       "https://github.com/prometeucorp/open-litchi.git",
		"default_branch": "main",
	}, nil)
	if pResp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status=%d", pResp.StatusCode)
	}
	var proj ProjectResponse
	decodeRespJSON(t, pResp, &proj)

	const (
		prBranch    = "feat/fork-pr-42"
		prRef       = "refs/pull/42/head"
		forkRepoURL = "https://github.com/contributor/open-litchi.git"
	)
	cResp := env.doJSON(http.MethodPost, "/api/v1/environments", map[string]any{
		"name":       "Fork PR 42 Workspace",
		"project_id": proj.ID,
		"wait_ready": true,
		"branch_overrides": map[string]string{
			"open-litchi": prBranch,
		},
		"ref_overrides": map[string]string{
			"open-litchi": prRef,
		},
		"head_repo_url_overrides": map[string]string{
			"open-litchi": forkRepoURL,
		},
	}, nil)
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create env status=%d", cResp.StatusCode)
	}
	var created EnvironmentResponse
	decodeRespJSON(t, cResp, &created)

	fn.mu.Lock()
	if len(fn.creates) != 1 {
		fn.mu.Unlock()
		t.Fatalf("expected 1 create RPC, got %d", len(fn.creates))
	}
	cp := fn.creates[0]
	fn.mu.Unlock()

	if len(cp.Repos) != 1 {
		t.Fatalf("expected 1 RepoSpec, got %+v", cp.Repos)
	}
	if cp.Repos[0].Branch != prBranch || cp.Repos[0].Ref != prRef || cp.Repos[0].HeadRepoURL != forkRepoURL {
		t.Fatalf("unexpected RepoSpec[0]: %+v", cp.Repos[0])
	}

	stored, err := env.store.GetEnvironment(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetEnvironment: %v", err)
	}
	if len(stored.Repos) != 1 ||
		stored.Repos[0].Branch != prBranch ||
		stored.Repos[0].Ref != prRef ||
		stored.Repos[0].HeadRepoURL != forkRepoURL {
		t.Fatalf("expected SQLite repos_json to round-trip Ref and HeadRepoURL, got %+v", stored.Repos)
	}
}
