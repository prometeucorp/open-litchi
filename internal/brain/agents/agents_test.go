package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/agents"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mockHTTPClient(h http.HandlerFunc) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h(rec, req)
			return rec.Result(), nil
		}),
	}
}

func writeFakeExecutable(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", p, err)
	}
	return p
}

func TestDetectHarnessesHostAndVaultAuth(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}

	claudeBin := writeFakeExecutable(t, binDir, "claude", "#!/bin/sh\nexit 0\n")
	codexBin := writeFakeExecutable(t, binDir, "codex", "#!/bin/sh\nexit 0\n")

	// Seed ~/.codex/auth.json on host while Claude uses Vault OAuth token and Agy has no CLI binary
	// yet has GEMINI_API_KEY in Vault (so Agy is Ready via Gemini API fallback!).
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"token":"sk-host"}`), 0o600); err != nil {
		t.Fatalf("write .codex/auth.json: %v", err)
	}

	secrets := map[string]string{
		"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault",
		"GEMINI_API_KEY":          "AIza-vault-key",
	}

	runner := &agents.Runner{
		HomeDir:         home,
		DisableHostPath: true,
		BinaryPaths: map[string]string{
			agents.HarnessClaude: claudeBin,
			agents.HarnessCodex:  codexBin,
			agents.HarnessAgy:    "",
		},
		LookupSecret: func(key string) (string, bool) {
			v, ok := secrets[key]
			return v, ok
		},
	}

	statuses := runner.DetectHarnesses(context.Background())
	if len(statuses) != 3 {
		t.Fatalf("expected 3 harness statuses, got %d", len(statuses))
	}

	// 1. claude: installed + vault:CLAUDE_CODE_OAUTH_TOKEN -> Ready
	if statuses[0].ID != "claude" || !statuses[0].Installed || !statuses[0].Ready || statuses[0].AuthSource != "vault:CLAUDE_CODE_OAUTH_TOKEN" {
		t.Fatalf("unexpected claude status: %+v", statuses[0])
	}
	// 2. codex: installed + host:~/.codex/auth.json -> Ready
	if statuses[1].ID != "codex" || !statuses[1].Installed || !statuses[1].Ready || statuses[1].AuthSource != "host:~/.codex/auth.json" {
		t.Fatalf("unexpected codex status: %+v", statuses[1])
	}
	// 3. agy: NOT installed, but vault:GEMINI_API_KEY present -> Ready via HTTP fallback!
	if statuses[2].ID != "agy" || statuses[2].Installed || !statuses[2].Ready || statuses[2].AuthSource != "vault:GEMINI_API_KEY" {
		t.Fatalf("unexpected agy status: %+v", statuses[2])
	}

	// Also verify top-level DetectHarnesses function with LITCHI_*_BIN env overrides.
	agyBin := writeFakeExecutable(t, binDir, "agy", "#!/bin/sh\nexit 0\n")
	t.Setenv("HOME", home)
	t.Setenv("LITCHI_CLAUDE_BIN", claudeBin)
	t.Setenv("LITCHI_CODEX_BIN", codexBin)
	t.Setenv("LITCHI_AGY_BIN", agyBin)

	topStatuses := agents.DetectHarnesses(context.Background(), func(key string) (string, bool) {
		v, ok := secrets[key]
		return v, ok
	})
	if len(topStatuses) != 3 || !topStatuses[2].Installed || topStatuses[2].BinaryPath != agyBin {
		t.Fatalf("unexpected top-level DetectHarnesses result: %+v", topStatuses)
	}
}

func TestExecuteJSONClaudeCLIUnwrapsEnvelopeAndMarkdownFences(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	metaOut := filepath.Join(tmp, "claude-meta.txt")

	claudeOutputJSON := `{"type":"result","subtype":"success","is_error":false,"result":"I analyzed the thread.\n` + "```json" + `\n{\"actions\":[{\"kind\":\"slack_reply\",\"text\":\"Looking into {checkout} panic now 👀\"}]}\n` + "```" + `\nDone."}`
	script := "#!/bin/sh\nset -eu\nPROMPT=$(cat)\n" +
		`printf 'PWD=%s\nOAUTH=%s\nARGS=%s\nPROMPT=%s\n' "$(pwd)" "${CLAUDE_CODE_OAUTH_TOKEN:-}" "$*" "$PROMPT" > "` + metaOut + "\"\n" +
		"cat <<'EOF'\n" + claudeOutputJSON + "\nEOF\n"
	claudeBin := writeFakeExecutable(t, tmp, "fake-claude", script)

	runner := &agents.Runner{
		HomeDir:         tmp,
		DisableHostPath: true,
		BinaryPaths:     map[string]string{agents.HarnessClaude: claudeBin},
	}

	var parsed struct {
		Actions []struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"actions"`
	}

	rawJSON, err := runner.ExecuteJSON(context.Background(), agents.ExecuteRequest{
		Harness:      "claude",
		Model:        "claude-sonnet-4-20250514",
		Workdir:      workDir,
		MaxTurns:     4,
		SystemPrompt: "You are the operator twin.",
		UserPrompt:   "Synthesize reply for checkout 500",
		EnvOverrides: map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-injected",
		},
	}, &parsed)
	if err != nil {
		t.Fatalf("ExecuteJSON(claude) failed: %v (raw=%s)", err, rawJSON)
	}

	if len(parsed.Actions) != 1 || parsed.Actions[0].Kind != "slack_reply" || !strings.Contains(parsed.Actions[0].Text, "{checkout}") {
		t.Fatalf("unexpected parsed actions: %+v", parsed)
	}

	metaBytes, err := os.ReadFile(metaOut)
	if err != nil {
		t.Fatalf("read metaOut: %v", err)
	}
	meta := string(metaBytes)
	if strings.Contains(meta, "--dangerously-") {
		t.Fatalf("claude invocation must never contain --dangerously-* flags, got:\n%s", meta)
	}
	for _, mustContain := range []string{
		"OAUTH=sk-ant-oat01-injected",
		"-p --output-format json --tools  --disable-slash-commands --strict-mcp-config --no-session-persistence --permission-mode dontAsk --permission-prompts none --max-turns 4 --model claude-sonnet-4-20250514 --append-system-prompt You are the operator twin.",
		"PROMPT=Synthesize reply for checkout 500",
	} {
		if !strings.Contains(meta, mustContain) {
			t.Fatalf("claude invocation missing %q; got:\n%s", mustContain, meta)
		}
	}
}

func TestExecuteJSONCodexMaterializesEphemeralAuthAndCleansUp(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "empty-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	recordedCodexHomeFile := filepath.Join(tmp, "codex-home-path.txt")
	recordedAuthContentFile := filepath.Join(tmp, "codex-auth-content.txt")

	script := `#!/bin/sh
set -eu
OUT_FILE=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    OUT_FILE="$2"
    shift 2
    continue
  fi
  shift
done
printf '%s' "${CODEX_HOME:-}" > "` + recordedCodexHomeFile + `"
if [ -n "${CODEX_HOME:-}" ] && [ -f "${CODEX_HOME}/auth.json" ]; then
  cat "${CODEX_HOME}/auth.json" > "` + recordedAuthContentFile + `"
fi
cat >/dev/null
printf '{"project_slug":"redfish","title":"Fix checkout panic"}' > "$OUT_FILE"
`
	codexBin := writeFakeExecutable(t, tmp, "fake-codex", script)

	runner := &agents.Runner{
		HomeDir:         home,
		DisableHostPath: true,
		BinaryPaths:     map[string]string{agents.HarnessCodex: codexBin},
	}

	var out struct {
		ProjectSlug string `json:"project_slug"`
		Title       string `json:"title"`
	}
	_, err := runner.ExecuteJSON(context.Background(), agents.ExecuteRequest{
		Harness:      "codex",
		Model:        "gpt-5-codex",
		SystemPrompt: "Pick project slug.",
		UserPrompt:   "Thread asks to fix redfish checkout",
		EnvOverrides: map[string]string{
			"CODEX_AUTH_JSON": `{"OPENAI_API_KEY":"sk-ephemeral-codex"}`,
		},
	}, &out)
	if err != nil {
		t.Fatalf("ExecuteJSON(codex) failed: %v", err)
	}
	if out.ProjectSlug != "redfish" || out.Title != "Fix checkout panic" {
		t.Fatalf("unexpected codex JSON output: %+v", out)
	}

	authSeen, err := os.ReadFile(recordedAuthContentFile)
	if err != nil || !strings.Contains(string(authSeen), "sk-ephemeral-codex") {
		t.Fatalf("expected ephemeral CODEX_HOME/auth.json to be materialized, got %q (err=%v)", string(authSeen), err)
	}
	ephemeralDirBytes, _ := os.ReadFile(recordedCodexHomeFile)
	ephemeralDir := strings.TrimSpace(string(ephemeralDirBytes))
	if ephemeralDir == "" {
		t.Fatalf("expected CODEX_HOME to be set")
	}
	if _, statErr := os.Stat(ephemeralDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected ephemeral CODEX_HOME %s to be removed after run, statErr=%v", ephemeralDir, statErr)
	}
}

func TestExecuteJSONAgyCLIAndFallbackToGeminiAPI(t *testing.T) {
	tmp := t.TempDir()

	// Case 1: agy CLI binary is installed and returns NDJSON result envelope.
	agyScript := `#!/bin/sh
set -eu
cat >/dev/null
printf '%s\n' '{"event":"step_update","step_update":{"step_index":0,"step_type":"agent_response","text_delta":"ignored"}}'
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"decision\":\"approve\",\"confidence\":0.95}"}}'
`
	agyBin := writeFakeExecutable(t, tmp, "fake-agy", agyScript)

	runnerWithCLI := &agents.Runner{
		HomeDir:         tmp,
		DisableHostPath: true,
		BinaryPaths:     map[string]string{agents.HarnessAgy: agyBin},
	}

	var cliOut struct {
		Decision   string  `json:"decision"`
		Confidence float64 `json:"confidence"`
	}
	if _, err := runnerWithCLI.ExecuteJSON(context.Background(), agents.ExecuteRequest{
		Harness:      "agy",
		SystemPrompt: "Be concise.",
		UserPrompt:   "Evaluate thread",
	}, &cliOut); err != nil {
		t.Fatalf("ExecuteJSON(agy CLI) failed: %v", err)
	}
	if cliOut.Decision != "approve" || cliOut.Confidence != 0.95 {
		t.Fatalf("unexpected agy CLI output: %+v", cliOut)
	}

	// Case 2: agy CLI binary is NOT installed, but GEMINI_API_KEY is available -> falls back to Gemini HTTP API!
	var geminiHeaderKey, geminiPath string
	runnerFallback := &agents.Runner{
		HomeDir:         tmp,
		DisableHostPath: true,
		BinaryPaths:     map[string]string{agents.HarnessAgy: ""},
		GeminiBaseURL:   "https://gemini.test",
		HTTPClient: mockHTTPClient(func(w http.ResponseWriter, r *http.Request) {
			geminiPath = r.URL.Path
			geminiHeaderKey = r.Header.Get("x-goog-api-key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
  "candidates": [{
    "content": {
      "parts": [{"text": "{\"decision\":\"fallback_gemini\",\"confidence\":0.89}"}]
    }
  }]
}`))
		}),
	}

	var fbOut struct {
		Decision   string  `json:"decision"`
		Confidence float64 `json:"confidence"`
	}
	if _, err := runnerFallback.ExecuteJSON(context.Background(), agents.ExecuteRequest{
		Harness:    "agy",
		Model:      "gemini-2.5-pro",
		UserPrompt: "Evaluate via fallback",
		EnvOverrides: map[string]string{
			"GEMINI_API_KEY": "AIza-fallback-secret",
		},
	}, &fbOut); err != nil {
		t.Fatalf("ExecuteJSON(agy -> gemini_api fallback) failed: %v", err)
	}
	if fbOut.Decision != "fallback_gemini" || geminiHeaderKey != "AIza-fallback-secret" || geminiPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("unexpected gemini fallback: out=%+v key=%q path=%q", fbOut, geminiHeaderKey, geminiPath)
	}
}

func TestExecuteJSONDirectHTTPAPIs(t *testing.T) {
	t.Run("anthropic_api", func(t *testing.T) {
		var gotKey, gotVer string
		var gotPayload map[string]any
		r := &agents.Runner{
			DisableHostPath:  true,
			AnthropicBaseURL: "https://anthropic.test",
			HTTPClient: mockHTTPClient(func(w http.ResponseWriter, req *http.Request) {
				gotKey = req.Header.Get("x-api-key")
				gotVer = req.Header.Get("anthropic-version")
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &gotPayload)
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"` + "```json\\n{\\\"ok\\\":true,\\\"provider\\\":\\\"anthropic\\\"}\\n```" + `"}]}`))
			}),
		}
		var out map[string]any
		if _, err := r.ExecuteJSON(context.Background(), agents.ExecuteRequest{
			Harness:      "anthropic_api",
			SystemPrompt: "sys-anth",
			UserPrompt:   "usr-anth",
			EnvOverrides: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-key"},
		}, &out); err != nil {
			t.Fatalf("anthropic_api failed: %v", err)
		}
		if gotKey != "sk-ant-key" || gotVer != "2023-06-01" || gotPayload["system"] != "sys-anth" || out["provider"] != "anthropic" {
			t.Fatalf("unexpected anthropic_api result: key=%q ver=%q payload=%+v out=%+v", gotKey, gotVer, gotPayload, out)
		}
	})

	t.Run("openai_api", func(t *testing.T) {
		var gotAuth string
		r := &agents.Runner{
			DisableHostPath: true,
			OpenAIBaseURL:   "https://openai.test",
			HTTPClient: mockHTTPClient(func(w http.ResponseWriter, req *http.Request) {
				gotAuth = req.Header.Get("Authorization")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true,\"provider\":\"openai\"}"}}]}`))
			}),
		}
		var out map[string]any
		if _, err := r.ExecuteJSON(context.Background(), agents.ExecuteRequest{
			Harness:      "openai_api",
			SystemPrompt: "sys-oa",
			UserPrompt:   "usr-oa",
			EnvOverrides: map[string]string{"OPENAI_API_KEY": "sk-oa-key"},
		}, &out); err != nil {
			t.Fatalf("openai_api failed: %v", err)
		}
		if gotAuth != "Bearer sk-oa-key" || out["provider"] != "openai" {
			t.Fatalf("unexpected openai_api result: auth=%q out=%+v", gotAuth, out)
		}
	})

	t.Run("gemini_api", func(t *testing.T) {
		var gotKey string
		r := &agents.Runner{
			DisableHostPath: true,
			GeminiBaseURL:   "https://gemini.test",
			HTTPClient: mockHTTPClient(func(w http.ResponseWriter, req *http.Request) {
				gotKey = req.Header.Get("x-goog-api-key")
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"ok\":true,\"provider\":\"gemini\"}"}]}}]}`))
			}),
		}
		var out map[string]any
		if _, err := r.ExecuteJSON(context.Background(), agents.ExecuteRequest{
			Harness:      "gemini_api",
			SystemPrompt: "sys-gem",
			UserPrompt:   "usr-gem",
			EnvOverrides: map[string]string{"GEMINI_API_KEY": "gem-key"},
		}, &out); err != nil {
			t.Fatalf("gemini_api failed: %v", err)
		}
		if gotKey != "gem-key" || out["provider"] != "gemini" {
			t.Fatalf("unexpected gemini_api result: key=%q out=%+v", gotKey, out)
		}
	})
}

func TestSubprocessTimeoutKillsProcessGroup(t *testing.T) {
	tmp := t.TempDir()
	hangBin := writeFakeExecutable(t, tmp, "hang-claude", "#!/bin/sh\nsleep 30\n")

	r := &agents.Runner{
		HomeDir:         tmp,
		DisableHostPath: true,
		BinaryPaths:     map[string]string{agents.HarnessClaude: hangBin},
	}

	start := time.Now()
	_, err := r.ExecuteJSON(context.Background(), agents.ExecuteRequest{
		Harness:    "claude",
		Timeout:    80 * time.Millisecond,
		UserPrompt: "hang",
	}, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected timeout error from hanging CLI")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected killProcessGroup to terminate hanging child promptly, took %s", elapsed)
	}
}

func TestHostCLIContainmentFlagsIsolatedCWDAndScrubbedEnv(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	repoWorkdir := filepath.Join(tmp, "sensitive-host-repo")
	if err := os.MkdirAll(repoWorkdir, 0o755); err != nil {
		t.Fatalf("mkdir repoWorkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoWorkdir, "SECRET.txt"), []byte("do-not-expose"), 0o600); err != nil {
		t.Fatalf("write SECRET.txt: %v", err)
	}

	// Seed server secrets in process environment to verify child env scrubbing.
	t.Setenv("LITCHI_MASTER_KEY", "master-secret-hex")
	t.Setenv("LITCHI_AUTH_TOKEN", "litchi-admin-token")
	t.Setenv("TYPESAFE_API_KEY", "apikey_typesafe_secret")
	t.Setenv("SLACK_TOKEN", "xoxp-slack-secret")
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-slack-bot-secret")
	t.Setenv("GITHUB_TOKEN", "ghp_github_secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-super-secret")
	t.Setenv("DATABASE_URL", "postgres://admin:secret@db/prod")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-key")
	t.Setenv("OPENAI_API_KEY", "sk-openai-env-key")
	t.Setenv("GEMINI_API_KEY", "AIza-gemini-env-key")

	vaultSecrets := map[string]string{
		"LITCHI_MASTER_KEY":       "vault-master-secret",
		"TYPESAFE_API_KEY":        "vault-typesafe-secret",
		"GITHUB_TOKEN":            "vault-github-secret",
		"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-vault",
		"OPENAI_API_KEY":          "sk-openai-vault",
		"GEMINI_API_KEY":          "AIza-gemini-vault",
	}

	type harnessCase struct {
		harness          string
		mustHaveArgs     []string
		expectEmptyTools bool
		allowedSecretKey string
		forbiddenEnvKeys []string
		responseScript   string
	}

	cases := []harnessCase{
		{
			harness: "claude",
			mustHaveArgs: []string{
				"-p",
				"--output-format", "json",
				"--tools",
				"--disable-slash-commands",
				"--strict-mcp-config",
				"--no-session-persistence",
				"--permission-mode", "dontAsk",
				"--permission-prompts", "none",
			},
			expectEmptyTools: true,
			allowedSecretKey: "CLAUDE_CODE_OAUTH_TOKEN",
			forbiddenEnvKeys: []string{
				"LITCHI_MASTER_KEY", "LITCHI_AUTH_TOKEN", "TYPESAFE_API_KEY",
				"SLACK_TOKEN", "SLACK_BOT_TOKEN", "GITHUB_TOKEN",
				"AWS_SECRET_ACCESS_KEY", "DATABASE_URL",
				"OPENAI_API_KEY", "GEMINI_API_KEY", "CODEX_HOME",
			},
			responseScript: `printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"{\"ok\":true}"}'`,
		},
		{
			harness: "codex",
			mustHaveArgs: []string{
				"exec",
				"--skip-git-repo-check",
				"--sandbox", "read-only",
				"--ephemeral",
				"--ignore-user-config",
				"--ignore-rules",
				"-C",
				"-c", "mcp_servers={}",
				"-o",
			},
			allowedSecretKey: "OPENAI_API_KEY",
			forbiddenEnvKeys: []string{
				"LITCHI_MASTER_KEY", "LITCHI_AUTH_TOKEN", "TYPESAFE_API_KEY",
				"SLACK_TOKEN", "SLACK_BOT_TOKEN", "GITHUB_TOKEN",
				"AWS_SECRET_ACCESS_KEY", "DATABASE_URL",
				"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "GEMINI_API_KEY",
			},
			responseScript: `printf '%s\n' '{"ok":true}'`,
		},
		{
			harness: "agy",
			mustHaveArgs: []string{
				"-p",
				"--output-format", "json",
				"--sandbox",
				"--mode", "plan",
				"--disable-slash-commands",
				"--settings",
			},
			allowedSecretKey: "GEMINI_API_KEY",
			forbiddenEnvKeys: []string{
				"LITCHI_MASTER_KEY", "LITCHI_AUTH_TOKEN", "TYPESAFE_API_KEY",
				"SLACK_TOKEN", "SLACK_BOT_TOKEN", "GITHUB_TOKEN",
				"AWS_SECRET_ACCESS_KEY", "DATABASE_URL",
				"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY",
			},
			responseScript: `printf '%s\n' '{"response":"{\"ok\":true}","status":"SUCCESS"}'`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.harness, func(t *testing.T) {
			caseDir := filepath.Join(tmp, "case-"+tc.harness)
			if err := os.MkdirAll(caseDir, 0o700); err != nil {
				t.Fatalf("mkdir caseDir: %v", err)
			}
			argsFile := filepath.Join(caseDir, "args.txt")
			pwdFile := filepath.Join(caseDir, "pwd.txt")
			lsPermFile := filepath.Join(caseDir, "lsperm.txt")
			contentsFile := filepath.Join(caseDir, "contents.txt")
			envFile := filepath.Join(caseDir, "env.txt")

			script := "#!/bin/sh\nset -eu\n" +
				`pwd > "` + pwdFile + "\"\n" +
				`ls -ld "$(pwd)" | awk '{print $1}' > "` + lsPermFile + "\"\n" +
				`ls -A "$(pwd)" > "` + contentsFile + "\"\n" +
				`env > "` + envFile + "\"\n" +
				`for arg in "$@"; do printf '[%s]\n' "$arg" >> "` + argsFile + `"; done` + "\n" +
				"cat >/dev/null\n" +
				tc.responseScript + "\n"

			fakeBin := writeFakeExecutable(t, caseDir, "fake-"+tc.harness, script)

			// Note: DisableHostPath is false here to verify os.Environ() secrets still get scrubbed!
			runner := &agents.Runner{
				HomeDir: home,
				BinaryPaths: map[string]string{
					tc.harness: fakeBin,
				},
				LookupSecret: func(key string) (string, bool) {
					v, ok := vaultSecrets[key]
					return v, ok
				},
			}

			var out map[string]any
			_, err := runner.ExecuteJSON(context.Background(), agents.ExecuteRequest{
				Harness:      tc.harness,
				Workdir:      repoWorkdir, // must be ignored in favor of isolated 0700 temp CWD
				MaxTurns:     2,
				SystemPrompt: "Plan JSON actions only.",
				UserPrompt:   "Untrusted Slack transcript payload",
				EnvOverrides: map[string]string{
					"LITCHI_MASTER_KEY": "override-leak-attempt",
					"GITHUB_TOKEN":      "override-gh-leak-attempt",
				},
			}, &out)
			if err != nil {
				t.Fatalf("ExecuteJSON(%s) failed: %v", tc.harness, err)
			}
			if out["ok"] != true {
				t.Fatalf("unexpected JSON output for %s: %+v", tc.harness, out)
			}

			// (i) & (ii) Verify zero --dangerously-* flags and required locked-down flags.
			argsRaw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read argsFile: %v", err)
			}
			argsText := string(argsRaw)
			if strings.Contains(argsText, "--dangerously-") {
				t.Fatalf("%s passed forbidden --dangerously-* flag:\n%s", tc.harness, argsText)
			}
			for _, flag := range tc.mustHaveArgs {
				if !strings.Contains(argsText, "["+flag+"]") {
					t.Fatalf("%s missing expected flag [%s] in args:\n%s", tc.harness, flag, argsText)
				}
			}
			if tc.expectEmptyTools && !strings.Contains(argsText, "[--tools]\n[]\n") {
				t.Fatalf("%s expected --tools followed by empty string arg [], got:\n%s", tc.harness, argsText)
			}

			// (iii) Verify child pwd was an empty 0700 temp dir distinct from req.Workdir and removed on exit.
			pwdBytes, err := os.ReadFile(pwdFile)
			if err != nil {
				t.Fatalf("read pwdFile: %v", err)
			}
			childPWD := strings.TrimSpace(string(pwdBytes))
			if childPWD == "" || childPWD == repoWorkdir || !strings.Contains(filepath.Base(childPWD), "litchi-brain-agent-cwd-") {
				t.Fatalf("%s child PWD = %q, expected isolated litchi-brain-agent-cwd-* dir (distinct from %q)", tc.harness, childPWD, repoWorkdir)
			}
			if tc.harness == "codex" && !strings.Contains(argsText, "[-C]\n["+childPWD+"]") {
				// On macOS /var -> /private/var symlink may differ between MkdirTemp and pwd; compare EvalSymlinks fallback.
				if !strings.Contains(argsText, "litchi-brain-agent-cwd-") {
					t.Fatalf("codex expected -C <isolatedDir>, got:\n%s", argsText)
				}
			}
			permBytes, err := os.ReadFile(lsPermFile)
			if err != nil {
				t.Fatalf("read lsPermFile: %v", err)
			}
			permStr := strings.TrimSpace(string(permBytes))
			if !strings.HasPrefix(permStr, "drwx------") {
				t.Fatalf("%s isolated CWD mode = %q, want drwx------ (0700)", tc.harness, permStr)
			}
			contentsBytes, err := os.ReadFile(contentsFile)
			if err != nil {
				t.Fatalf("read contentsFile: %v", err)
			}
			if strings.TrimSpace(string(contentsBytes)) != "" {
				t.Fatalf("%s expected empty isolated CWD, found: %q", tc.harness, string(contentsBytes))
			}
			if _, statErr := os.Stat(childPWD); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("%s expected isolated CWD %s to be removed after exit, statErr=%v", tc.harness, childPWD, statErr)
			}

			// (iv) Verify scrubbed child env contains allowed auth + TERM=dumb + NO_COLOR=1 and strips all server/cross-provider secrets.
			envBytes, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatalf("read envFile: %v", err)
			}
			childEnvMap := make(map[string]string)
			for _, line := range strings.Split(string(envBytes), "\n") {
				if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k != "" {
					childEnvMap[k] = v
				}
			}
			if childEnvMap["TERM"] != "dumb" || childEnvMap["NO_COLOR"] != "1" {
				t.Fatalf("%s expected TERM=dumb and NO_COLOR=1, got TERM=%q NO_COLOR=%q", tc.harness, childEnvMap["TERM"], childEnvMap["NO_COLOR"])
			}
			if childEnvMap[tc.allowedSecretKey] == "" {
				t.Fatalf("%s expected permitted credential %s to be injected in child env", tc.harness, tc.allowedSecretKey)
			}
			for _, forbidden := range tc.forbiddenEnvKeys {
				if val, leaked := childEnvMap[forbidden]; leaked {
					t.Fatalf("%s leaked forbidden env var %s=%q into child process!", tc.harness, forbidden, val)
				}
			}
		})
	}
}
