package cli

import (
	"bytes"
	"os"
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
