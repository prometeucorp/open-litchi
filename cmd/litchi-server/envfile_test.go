package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newMockEnv(initial map[string]string) (
	map[string]string,
	func(string) (string, bool),
	func(string, string) error,
) {
	store := make(map[string]string, len(initial))
	for k, v := range initial {
		store[k] = v
	}
	lookup := func(k string) (string, bool) {
		v, ok := store[k]
		return v, ok
	}
	set := func(k, v string) error {
		store[k] = v
		return nil
	}
	return store, lookup, set
}

func TestParseEnvReader(t *testing.T) {
	content := "\ufeff# Leading comment\n" +
		"\n" +
		"   # Indented comment\r\n" +
		"LITCHI_LISTEN=0.0.0.0:9090\r\n" +
		"export LITCHI_AUTH_TOKEN=hextoken123 # inline comment\n" +
		"export\tLITCHI_PUBLIC_URL=\"https://box.ts.net:8448\" # trailing comment\n" +
		"SINGLE_QUOTED='hello # world \\n literal' # trailing comment\n" +
		"DOUBLE_QUOTED=\"line1\\nline2\\\"quoted\\\"\\\\slash\\$ok # inside\"\n" +
		"BASE64_KEY=abc123+/==\n" +
		"HASH_IN_TOKEN=tok#notcomment\n" +
		"EMPTY_UNQUOTED=\n" +
		"EMPTY_COMMENT=   # only comment\n" +
		"EMPTY_SINGLE=''\n" +
		"EMPTY_DOUBLE=\"\"\n" +
		"export_dir=/tmp/exports\n" +
		"DUPLICATE=first\n" +
		"DUPLICATE=second\n" +
		"INVALID LINE WITHOUT EQUALS\n" +
		"123BADKEY=ignored\n"

	got, err := parseEnvReader(strings.NewReader(content))
	if err != nil {
		t.Fatalf("parseEnvReader returned unexpected error: %v", err)
	}

	want := map[string]string{
		"LITCHI_LISTEN":     "0.0.0.0:9090",
		"LITCHI_AUTH_TOKEN": "hextoken123",
		"LITCHI_PUBLIC_URL": "https://box.ts.net:8448",
		"SINGLE_QUOTED":     `hello # world \n literal`,
		"DOUBLE_QUOTED":     "line1\nline2\"quoted\"\\slash$ok # inside",
		"BASE64_KEY":        "abc123+/==",
		"HASH_IN_TOKEN":     "tok#notcomment",
		"EMPTY_UNQUOTED":    "",
		"EMPTY_COMMENT":     "",
		"EMPTY_SINGLE":      "",
		"EMPTY_DOUBLE":      "",
		"export_dir":        "/tmp/exports",
		"DUPLICATE":         "second",
	}

	if len(got) != len(want) {
		t.Fatalf("parsed %d keys (%v), want %d keys (%v)", len(got), got, len(want), want)
	}
	for k, wv := range want {
		if gv, ok := got[k]; !ok || gv != wv {
			t.Errorf("key %q: got %q (ok=%v), want %q", k, gv, ok, wv)
		}
	}
}

func TestLoadEnvFileMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist", "server.env")
	store, lookup, set := newMockEnv(nil)

	n, err := loadEnvFileWith(missing, lookup, set)
	if err != nil {
		t.Fatalf("expected nil error for missing file, got: %v", err)
	}
	if n != 0 || len(store) != 0 {
		t.Fatalf("expected 0 loaded keys, got n=%d store=%v", n, store)
	}
}

func TestLoadEnvFileEnvPrecedence(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "server.env")
	content := strings.Join([]string{
		"LITCHI_LISTEN=0.0.0.0:8090",
		"LITCHI_AUTH_TOKEN=file-token",
		"LITCHI_NODE_TOKEN=file-node-token",
		"LITCHI_PUBLIC_URL=https://from-file.example.com",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write server.env: %v", err)
	}

	// Explicit env vars (including an explicitly empty value) must NOT be overwritten.
	store, lookup, set := newMockEnv(map[string]string{
		"LITCHI_AUTH_TOKEN": "env-token",
		"LITCHI_NODE_TOKEN": "",
	})

	n, err := loadEnvFileWith(envPath, lookup, set)
	if err != nil {
		t.Fatalf("loadEnvFileWith error: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 keys loaded from file, got %d", n)
	}
	if store["LITCHI_AUTH_TOKEN"] != "env-token" {
		t.Errorf("expected explicit env var to win, got %q", store["LITCHI_AUTH_TOKEN"])
	}
	if v, ok := store["LITCHI_NODE_TOKEN"]; !ok || v != "" {
		t.Errorf("expected explicit empty env var to be preserved, got %q (ok=%v)", v, ok)
	}
	if store["LITCHI_LISTEN"] != "0.0.0.0:8090" {
		t.Errorf("expected LITCHI_LISTEN from file, got %q", store["LITCHI_LISTEN"])
	}
	if store["LITCHI_PUBLIC_URL"] != "https://from-file.example.com" {
		t.Errorf("expected LITCHI_PUBLIC_URL from file, got %q", store["LITCHI_PUBLIC_URL"])
	}
}

func TestParseServerConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "server.env")
	content := strings.Join([]string{
		"# Auto-generated server.env",
		"LITCHI_LISTEN=0.0.0.0:9191",
		"LITCHI_AUTH_TOKEN='file-secret'",
		"export LITCHI_NODE_TOKEN=\"file-node\"",
		"LITCHI_PUBLIC_URL=https://file.ts.net:8448",
		"LITCHI_OPEN=true",
		"LITCHI_ENABLE_LLM_PROXY=1",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write server.env: %v", err)
	}

	t.Run("loads server.env from data-dir", func(t *testing.T) {
		_, lookup, set := newMockEnv(nil)
		var flagOut bytes.Buffer
		cfg, err := parseServerConfig([]string{"--data-dir", dir}, &flagOut, lookup, set)
		if err != nil {
			t.Fatalf("parseServerConfig error: %v", err)
		}
		if cfg.DataDir != dir {
			t.Errorf("DataDir = %q, want %q", cfg.DataDir, dir)
		}
		if cfg.ListenAddr != "0.0.0.0:9191" {
			t.Errorf("ListenAddr = %q, want 0.0.0.0:9191", cfg.ListenAddr)
		}
		if cfg.AuthToken != "file-secret" {
			t.Errorf("AuthToken = %q, want file-secret", cfg.AuthToken)
		}
		if cfg.NodeToken != "file-node" {
			t.Errorf("NodeToken = %q, want file-node", cfg.NodeToken)
		}
		if cfg.PublicURL != "https://file.ts.net:8448" {
			t.Errorf("PublicURL = %q, want https://file.ts.net:8448", cfg.PublicURL)
		}
		if !cfg.OpenBrowser {
			t.Errorf("OpenBrowser = false, want true")
		}
		if !cfg.EnableLLMProxy {
			t.Errorf("EnableLLMProxy = false, want true")
		}
	})

	t.Run("env overrides server.env", func(t *testing.T) {
		_, lookup, set := newMockEnv(map[string]string{
			"LITCHI_DATA_DIR":   dir,
			"LITCHI_LISTEN":     "127.0.0.1:7070",
			"LITCHI_AUTH_TOKEN": "env-secret",
			"LITCHI_OPEN":       "false",
		})
		var flagOut bytes.Buffer
		cfg, err := parseServerConfig(nil, &flagOut, lookup, set)
		if err != nil {
			t.Fatalf("parseServerConfig error: %v", err)
		}
		if cfg.ListenAddr != "127.0.0.1:7070" {
			t.Errorf("ListenAddr = %q, want 127.0.0.1:7070", cfg.ListenAddr)
		}
		if cfg.AuthToken != "env-secret" {
			t.Errorf("AuthToken = %q, want env-secret", cfg.AuthToken)
		}
		if cfg.NodeToken != "file-node" {
			t.Errorf("NodeToken = %q, want file-node (inherited from server.env)", cfg.NodeToken)
		}
		if cfg.OpenBrowser {
			t.Errorf("OpenBrowser = true, want false (overridden by env)")
		}
	})

	t.Run("CLI flags override env and server.env", func(t *testing.T) {
		_, lookup, set := newMockEnv(map[string]string{
			"LITCHI_LISTEN":     "127.0.0.1:7070",
			"LITCHI_AUTH_TOKEN": "env-secret",
			"LITCHI_OPEN":       "true",
		})
		var flagOut bytes.Buffer
		args := []string{
			"--data-dir", dir,
			"--listen", "127.0.0.1:8090",
			"--auth-token", "",
			"--open=false",
			"--login-url",
		}
		cfg, err := parseServerConfig(args, &flagOut, lookup, set)
		if err != nil {
			t.Fatalf("parseServerConfig error: %v", err)
		}
		if cfg.ListenAddr != "127.0.0.1:8090" {
			t.Errorf("ListenAddr = %q, want 127.0.0.1:8090", cfg.ListenAddr)
		}
		if cfg.AuthToken != "" {
			t.Errorf("AuthToken = %q, want empty string (explicit CLI override)", cfg.AuthToken)
		}
		if cfg.OpenBrowser {
			t.Errorf("OpenBrowser = true, want false (explicit CLI override)")
		}
		if !cfg.ShowLoginURL {
			t.Errorf("ShowLoginURL = false, want true")
		}
	})

	t.Run("custom data-dir without server.env stays isolated", func(t *testing.T) {
		emptyDir := t.TempDir()
		_, lookup, set := newMockEnv(map[string]string{
			"LITCHI_NODE_TOKEN": "dev-token",
		})
		var flagOut bytes.Buffer
		args := []string{"--listen", "127.0.0.1:8090", "--data-dir", emptyDir, "--node-token", "dev-token"}
		cfg, err := parseServerConfig(args, &flagOut, lookup, set)
		if err != nil {
			t.Fatalf("parseServerConfig error: %v", err)
		}
		if cfg.AuthToken != "" {
			t.Errorf("AuthToken = %q, want empty (must not leak default home server.env)", cfg.AuthToken)
		}
		if cfg.DataDir != emptyDir {
			t.Errorf("DataDir = %q, want %q", cfg.DataDir, emptyDir)
		}
	})

	t.Run("help output never leaks secrets", func(t *testing.T) {
		_, lookup, set := newMockEnv(map[string]string{
			"LITCHI_DATA_DIR":   dir,
			"LITCHI_AUTH_TOKEN": "super-secret-env-token",
		})
		var flagOut bytes.Buffer
		_, err := parseServerConfig([]string{"--help"}, &flagOut, lookup, set)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected flag.ErrHelp, got %v", err)
		}
		helpText := flagOut.String()
		if strings.Contains(helpText, "super-secret-env-token") || strings.Contains(helpText, "file-secret") {
			t.Fatalf("help output leaked auth token:\n%s", helpText)
		}
		if !strings.Contains(helpText, "-login-url") {
			t.Errorf("help output missing -login-url flag:\n%s", helpText)
		}
	})
}

func TestAutoLoginURLAndPrintLoginURL(t *testing.T) {
	cases := []struct {
		name      string
		listen    string
		authToken string
		publicURL string
		wantOut   string
		wantErr   string
	}{
		{
			name:      "wildcard listen with hex token",
			listen:    "0.0.0.0:8090",
			authToken: "deadbeef1234",
			wantOut:   "http://127.0.0.1:8090/#token=deadbeef1234\n",
		},
		{
			name:      "ipv6 wildcard custom port and special chars",
			listen:    "[::]:9090",
			authToken: "a+b/c=d e&f#g",
			wantOut:   "http://127.0.0.1:9090/#token=a%2Bb%2Fc%3Dd%20e%26f%23g\n",
		},
		{
			name:      "no auth token",
			listen:    "127.0.0.1:8090",
			authToken: "",
			wantOut:   "http://127.0.0.1:8090\n",
		},
		{
			name:      "with public url",
			listen:    ":8095",
			authToken: "tok123",
			publicURL: "https://vps.tailnet.ts.net:8448/",
			wantOut:   "http://127.0.0.1:8095/#token=tok123\n",
			wantErr:   "Public: https://vps.tailnet.ts.net:8448/#token=tok123\n",
		},
		{
			name:      "fallback default port on malformed listen",
			listen:    "invalid",
			authToken: "tok",
			wantOut:   "http://127.0.0.1:8090/#token=tok\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			printLoginURL(&outBuf, &errBuf, serverConfig{
				ListenAddr: tc.listen,
				AuthToken:  tc.authToken,
				PublicURL:  tc.publicURL,
			})
			if outBuf.String() != tc.wantOut {
				t.Errorf("stdout = %q, want %q", outBuf.String(), tc.wantOut)
			}
			if errBuf.String() != tc.wantErr {
				t.Errorf("stderr = %q, want %q", errBuf.String(), tc.wantErr)
			}
		})
	}
}

func TestIsTerminalNonTTY(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "server.log")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	defer f.Close()

	if isTerminal(f) {
		t.Errorf("expected regular file server.log to return isTerminal=false")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	if isTerminal(w) {
		t.Errorf("expected pipe writer to return isTerminal=false")
	}
}
