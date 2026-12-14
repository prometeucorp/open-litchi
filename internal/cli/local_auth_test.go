package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectLocalAuthFilesAllowlistAndCaps(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	writeFile := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Allowlisted valid files.
	writeFile(filepath.Join(".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"secret-claude"}}`))
	writeFile(filepath.Join(".codex", "auth.json"), []byte(`{"tokens":{"access_token":"secret-codex"}}`))
	writeFile(filepath.Join(".config", "opencode", "auth.json"), []byte(`{"provider":"anthropic"}`))

	// Oversized allowlisted file (>64 KiB) should be skipped with warning (and NO secret leaked).
	writeFile(".claude.json", bytes.Repeat([]byte("A"), maxLocalAuthFileBytes+10))

	// Binary NUL file should be skipped.
	writeFile(filepath.Join(".config", "gcloud", "application_default_credentials.json"), []byte("bad\x00file"))

	// Non-allowlisted sensitive files must NEVER be collected.
	writeFile(filepath.Join(".ssh", "id_ed25519"), []byte("PRIVATE KEY"))
	writeFile(filepath.Join(".aws", "credentials"), []byte("AWS_SECRET"))

	var warnBuf bytes.Buffer
	files, err := CollectLocalAuthFiles(home, &warnBuf)
	if err != nil {
		t.Fatalf("CollectLocalAuthFiles: %v", err)
	}

	if len(files) != 3 {
		t.Fatalf("expected 3 collected files, got %d: %+v", len(files), files)
	}

	bySymlink := make(map[string]EphemeralRuntimeFile, len(files))
	for _, f := range files {
		bySymlink[f.HomeSymlink] = f
		if f.Mode != "0600" {
			t.Errorf("file %s mode = %q, want 0600", f.Path, f.Mode)
		}
		if strings.HasPrefix(f.Path, "/") || strings.Contains(f.Path, "..") {
			t.Errorf("file path %q is not a clean relative path", f.Path)
		}
	}

	if got := bySymlink[".claude/.credentials.json"]; got.Path != "claude/credentials.json" || !strings.Contains(got.Content, "secret-claude") {
		t.Fatalf("unexpected claude credentials entry: %+v", got)
	}
	if got := bySymlink[".codex/auth.json"]; got.Path != "codex/auth.json" || !strings.Contains(got.Content, "secret-codex") {
		t.Fatalf("unexpected codex auth entry: %+v", got)
	}
	if got := bySymlink[".config/opencode/auth.json"]; got.Path != "opencode/auth.json" {
		t.Fatalf("unexpected opencode auth entry: %+v", got)
	}

	warnings := warnBuf.String()
	if !strings.Contains(warnings, ".claude.json") || !strings.Contains(warnings, "exceeds") {
		t.Fatalf("expected oversized warning for .claude.json, got: %q", warnings)
	}
	if !strings.Contains(warnings, "NUL") {
		t.Fatalf("expected NUL warning for gcloud adc, got: %q", warnings)
	}
	if strings.Contains(warnings, "secret-claude") || strings.Contains(warnings, "AAAA") {
		t.Fatalf("warnings must never leak file contents: %q", warnings)
	}
}

func TestCollectLocalAuthFilesMacOSKeychainAndClaudeJSONCompact(t *testing.T) {
	home := t.TempDir()

	// Oversized valid ~/.claude.json (>64 KiB) with giant local caches alongside
	// auth/onboarding keys should be compacted instead of skipped.
	bigCache := strings.Repeat("x", maxLocalAuthFileBytes+4096)
	claudeJSON := `{"hasCompletedOnboarding":true,"oauthAccount":{"emailAddress":"dev@example.com"},"userID":"uid-123","cachedFeatureFlags":{"blob":"` + bigCache + `"},"projects":{"/Users/dev/secret":{}}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(claudeJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	origHomeFn := userHomeDirFn
	origKeychainFn := macOSClaudeKeychainReader
	t.Cleanup(func() {
		userHomeDirFn = origHomeFn
		macOSClaudeKeychainReader = origKeychainFn
	})

	userHomeDirFn = func() (string, error) { return home, nil }
	macOSClaudeKeychainReader = func() ([]byte, error) {
		return []byte(`{"claudeAiOauth":{"accessToken":"keychain-secret-token"}}`), nil
	}

	var warnBuf bytes.Buffer
	files, err := CollectLocalAuthFiles(home, &warnBuf)
	if err != nil {
		t.Fatalf("CollectLocalAuthFiles: %v", err)
	}
	if warnBuf.Len() > 0 {
		t.Fatalf("unexpected warnings: %q", warnBuf.String())
	}

	bySymlink := make(map[string]EphemeralRuntimeFile, len(files))
	for _, f := range files {
		bySymlink[f.HomeSymlink] = f
	}

	creds, ok := bySymlink[".claude/.credentials.json"]
	if !ok {
		t.Fatalf("expected macOS Keychain fallback for .claude/.credentials.json, got: %+v", files)
	}
	if creds.Path != "claude/credentials.json" || !strings.Contains(creds.Content, "keychain-secret-token") {
		t.Fatalf("unexpected keychain creds entry: %+v", creds)
	}

	cfg, ok := bySymlink[".claude.json"]
	if !ok {
		t.Fatalf("expected compacted .claude.json to be collected, got: %+v", files)
	}
	if len(cfg.Content) > maxLocalAuthFileBytes {
		t.Fatalf("compacted .claude.json still too large: %d bytes", len(cfg.Content))
	}
	if !strings.Contains(cfg.Content, `"hasCompletedOnboarding":true`) || !strings.Contains(cfg.Content, `"oauthAccount"`) {
		t.Fatalf("compacted .claude.json missing auth/onboarding fields: %s", cfg.Content)
	}
	if strings.Contains(cfg.Content, "cachedFeatureFlags") || strings.Contains(cfg.Content, "/Users/dev/secret") {
		t.Fatalf("compacted .claude.json must strip local caches/projects: %s", cfg.Content)
	}

	// Non-active homeDir must NOT query OS Keychain.
	otherHome := t.TempDir()
	called := false
	macOSClaudeKeychainReader = func() ([]byte, error) {
		called = true
		return []byte(`{"claudeAiOauth":{"accessToken":"should-not-read"}}`), nil
	}
	otherFiles, err := CollectLocalAuthFiles(otherHome, &warnBuf)
	if err != nil {
		t.Fatalf("CollectLocalAuthFiles(otherHome): %v", err)
	}
	if called || len(otherFiles) != 0 {
		t.Fatalf("non-active homeDir must not query Keychain: called=%t files=%+v", called, otherFiles)
	}
}

func TestCollectAndBuildLocalGitIdentity(t *testing.T) {
	t.Parallel()

	// 1. Empty isolated homeDir must NOT leak the host developer's ~/.gitconfig.
	emptyHome := t.TempDir()
	if got := CollectLocalGitIdentity(emptyHome, ""); !got.Empty() {
		t.Fatalf("expected empty identity for unconfigured isolated home, got: %+v", got)
	}

	// 2. Global ~/.gitconfig in isolated homeDir (including quotes/spaces/backslash).
	home := t.TempDir()
	globalCfg := "[user]\n\tname = \"Gustavo \\\"Gus\\\" Brancaglione\"\n\temail = gus@example.com\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(globalCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	got := CollectLocalGitIdentity(home, "")
	if got.Name != `Gustavo "Gus" Brancaglione` || got.Email != "gus@example.com" {
		t.Fatalf("unexpected global git identity: %+v", got)
	}

	// 3. BuildGitIdentityRuntime produces valid gitconfig parsed cleanly by real git via GIT_CONFIG_GLOBAL.
	rf, envKey, envVal, ok := BuildGitIdentityRuntime(got)
	if !ok {
		t.Fatalf("expected BuildGitIdentityRuntime ok=true")
	}
	if rf.Path != runtimeGitConfigRelPath || rf.Mode != "0600" || rf.HomeSymlink != "" {
		t.Fatalf("unexpected runtime file metadata: %+v", rf)
	}
	if envKey != "GIT_CONFIG_GLOBAL" || envVal != vmRuntimeGitConfigPath {
		t.Fatalf("unexpected env override: %s=%s", envKey, envVal)
	}

	renderedPath := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(renderedPath, []byte(rf.Content), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitWithGlobal := func(key string) string {
		t.Helper()
		cmd := exec.Command("git", "config", "--get", key)
		cmd.Dir = emptyHome
		cmd.Env = append(isolatedGitEnv(emptyHome), "GIT_CONFIG_GLOBAL="+renderedPath)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git config --get %s failed: %v\ncontent:\n%s", key, err, rf.Content)
		}
		return strings.TrimSpace(string(out))
	}
	if name := runGitWithGlobal("user.name"); name != got.Name {
		t.Fatalf("parsed user.name = %q, want %q", name, got.Name)
	}
	if email := runGitWithGlobal("user.email"); email != got.Email {
		t.Fatalf("parsed user.email = %q, want %q", email, got.Email)
	}

	// 4. Repo-local .git/config inside homeDir overrides global user.email.
	repoDir := filepath.Join(home, "work-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initCmd := exec.Command("git", "init", repoDir)
	initCmd.Env = isolatedGitEnv(home)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, string(out))
	}
	cfgCmd := exec.Command("git", "-C", repoDir, "config", "user.email", "gus@work.example")
	cfgCmd.Env = isolatedGitEnv(home)
	if out, err := cfgCmd.CombinedOutput(); err != nil {
		t.Fatalf("git config user.email: %v (%s)", err, string(out))
	}

	repoID := CollectLocalGitIdentity(home, repoDir)
	if repoID.Name != got.Name || repoID.Email != "gus@work.example" {
		t.Fatalf("expected repo-local override for email, got: %+v", repoID)
	}

	// 5. Control chars / newline injection must be rejected.
	if _, _, _, ok := BuildGitIdentityRuntime(LocalGitIdentity{
		Name:  "Evil\n[core]\n\tsshCommand = evil",
		Email: "bad\x00@example.com",
	}); ok {
		t.Fatalf("expected control-character git identity to be rejected")
	}
}
