package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
)

func TestRedactSecretsAndSanitizeWSURL(t *testing.T) {
	dirty := "failed with token=xoxc-12345-abcdef; Cookie: d=xoxd-99999-secret; dbd=abc at wss://wss-primary.slack.com/websocket/superSecretPath?token=xoxc-123"
	clean := brainslack.RedactSecrets(dirty)
	if strings.Contains(clean, "xoxc-12345") || strings.Contains(clean, "xoxd-99999") || strings.Contains(clean, "superSecretPath") {
		t.Fatalf("expected all tokens/cookies/paths redacted, got: %s", clean)
	}

	safeURL := brainslack.SanitizeWSURL("wss://wss-primary.slack.com/websocket/secret123?token=xoxc-abc")
	if strings.Contains(safeURL, "secret123") || strings.Contains(safeURL, "xoxc-abc") {
		t.Fatalf("expected sanitized WS URL, got: %s", safeURL)
	}
}

func TestFormatSlackTextAndMentions(t *testing.T) {
	raw := "Hey <@U_GUS> &amp; <@U_UNKNOWN|luiza>, check <#C123|eng-backend> and <!here> at <https://example.com/pr/42|PR #42>!"
	formatted := brainslack.FormatSlackText(raw, func(uid string) string {
		if uid == "U_GUS" {
			return "Gustavo"
		}
		return uid
	})
	want := "Hey @Gustavo & @luiza, check #eng-backend and @here at PR #42 (https://example.com/pr/42)!"
	if formatted != want {
		t.Fatalf("FormatSlackText:\n got: %q\nwant: %q", formatted, want)
	}
	if !brainslack.MentionsUser(raw, "U_GUS") {
		t.Fatalf("expected MentionsUser(U_GUS)=true")
	}
	if brainslack.MentionsUser(raw, "U_OTHER") {
		t.Fatalf("expected MentionsUser(U_OTHER)=false")
	}
}

func TestLoadBrowserCredsStrictWorkspaceIsolation(t *testing.T) {
	dir := t.TempDir()
	wsFile := filepath.Join(dir, "workspaces.json")
	content := `{
  "default_workspace": "T_CAPIM",
  "workspaces": {
    "T_CAPIM": {
      "workspace_id": "T_CAPIM",
      "workspace_name": "Capim",
      "workspace_url": "https://capim.slack.com",
      "xoxc_token": "xoxc-capim",
      "xoxd_token": "xoxd-capim"
    },
    "T_PROM": {
      "workspace_id": "T_PROM",
      "workspace_name": "Prometeu",
      "workspace_url": "https://prometeu.slack.com",
      "xoxc_token": "xoxc-prom",
      "xoxd_token": "xoxd-prom"
    }
  }
}`
	if err := os.WriteFile(wsFile, []byte(content), 0o600); err != nil {
		t.Fatalf("write workspaces.json: %v", err)
	}

	cli := brainslack.NewClient()
	cli.WorkspacesPath = wsFile

	prom, err := cli.LoadBrowserCreds("T_PROM")
	if err != nil {
		t.Fatalf("load T_PROM: %v", err)
	}
	if prom.WorkspaceName != "Prometeu" || prom.XoxcToken != "xoxc-prom" {
		t.Fatalf("unexpected T_PROM creds: %+v", prom)
	}

	// Asking for a nonexistent profile must NOT silently fall back to default_workspace (T_CAPIM).
	if _, err := cli.LoadBrowserCreds("T_MISSING"); err == nil {
		t.Fatalf("expected error loading nonexistent profile T_MISSING")
	}

	link := brainslack.BuildSlackDeepLink("T_PROM", "C_ARCH", "1734123.001", "1734123.005")
	if link != "slack://channel?team=T_PROM&id=C_ARCH&message=1734123.005&thread_ts=1734123.001" {
		t.Fatalf("unexpected deep link: %s", link)
	}
}

func TestRefreshSessionHeadlessSingleAttemptPerExpiredToken(t *testing.T) {
	dir := t.TempDir()
	wsFile := filepath.Join(dir, "workspaces.json")
	counterFile := filepath.Join(dir, "calls.log")
	binFile := filepath.Join(dir, "fake-slackcli")

	var authOK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authOK.Load() {
			_, _ = w.Write([]byte(`{"ok":true,"team_id":"T_CAPIM"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
	}))
	defer srv.Close()

	writeWS := func(xoxc string) {
		t.Helper()
		raw := `{
  "default_workspace": "T_CAPIM",
  "workspaces": {
    "T_CAPIM": {
      "workspace_id": "T_CAPIM",
      "workspace_name": "Capim",
      "workspace_url": "` + srv.URL + `",
      "xoxc_token": "` + xoxc + `",
      "xoxd_token": "xoxd-cookie-1"
    }
  }
}`
		if err := os.WriteFile(wsFile, []byte(raw), 0o600); err != nil {
			t.Fatalf("write workspaces.json: %v", err)
		}
	}
	writeWS("xoxc-expired-1")

	// Fake slackcli: exits 0 without changing workspaces.json (simulating stale localStorage
	// when the browser profile is no longer signed in), recording every invocation.
	script := "#!/bin/sh\necho \"$@\" >> \"" + counterFile + "\"\nexit 0\n"
	if err := os.WriteFile(binFile, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-slackcli: %v", err)
	}

	cli := brainslack.NewClient()
	cli.BinaryPath = binFile
	cli.WorkspacesPath = wsFile

	// First refresh attempt runs fake-slackcli once and detects unchanged expired token.
	err := cli.RefreshSessionHeadlessForProfile(context.Background(), "T_CAPIM")
	if !errors.Is(err, brainslack.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired when token is unchanged, got: %v", err)
	}

	// Second attempt with the exact same expired token must NOT spawn headless browser again.
	err2 := cli.RefreshSessionHeadlessForProfile(context.Background(), "T_CAPIM")
	if !errors.Is(err2, brainslack.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on circuit-broken retry, got: %v", err2)
	}

	callsRaw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read calls.log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(callsRaw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected fake-slackcli to be invoked once, got %d (%q)", len(lines), string(callsRaw))
	}
	if !strings.Contains(lines[0], "--headless") || !strings.Contains(lines[0], "--timeout 20") {
		t.Fatalf("expected --headless --timeout 20 args, got: %s", lines[0])
	}

	// Now update fake-slackcli to actually rotate the token when re-invoked after new creds / reset.
	rotateScript := "#!/bin/sh\necho \"$@\" >> \"" + counterFile + "\"\n" +
		"cat <<'EOF' > \"" + wsFile + "\"\n" +
		`{"default_workspace":"T_CAPIM","workspaces":{"T_CAPIM":{"workspace_id":"T_CAPIM","workspace_name":"Capim","workspace_url":"` + srv.URL + `","xoxc_token":"xoxc-fresh-2","xoxd_token":"xoxd-cookie-2"}}}` +
		"\nEOF\nexit 0\n"
	if err := os.WriteFile(binFile, []byte(rotateScript), 0o755); err != nil {
		t.Fatalf("write rotating fake-slackcli: %v", err)
	}

	cli.ResetRefreshFailures("T_CAPIM")
	if err := cli.RefreshSessionHeadlessForProfile(context.Background(), "T_CAPIM"); err != nil {
		t.Fatalf("expected refresh to succeed after reset + token rotation, got: %v", err)
	}
	refreshed, err := cli.LoadBrowserCreds("T_CAPIM")
	if err != nil || refreshed.XoxcToken != "xoxc-fresh-2" {
		t.Fatalf("expected rotated xoxc-fresh-2, got %+v (err=%v)", refreshed, err)
	}

	// Unchanged tokens that Slack still accepts (transient auth error) must not count as expired.
	authOK.Store(true)
	if err := cli.RefreshSessionHeadlessForProfile(context.Background(), "T_CAPIM"); err != nil {
		t.Fatalf("expected unchanged-but-valid tokens to pass refresh, got: %v", err)
	}
}

func TestLoginTokensNeverSpawnSubprocessesAndCachesStatusCalls(t *testing.T) {
	dir := t.TempDir()
	wsFile := filepath.Join(dir, "workspaces.json")
	callsLog := filepath.Join(dir, "cli-calls.log")
	binFile := filepath.Join(dir, "fake-slackcli")

	script := `#!/bin/sh
echo "$@" >> "` + callsLog + `"
if [ "$1" = "--version" ]; then
  echo "0.21.0"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "list" ]; then
  echo '{"default":"capim-custom","workspaces":[{"profile":"capim-custom","workspace_id":"T_CAPIM","workspace_name":"Capim Custom","auth_type":"browser","is_default":true,"secret_backend":"file"}]}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(binFile, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-slackcli: %v", err)
	}

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth.test" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer xoxb-") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"team_id": "T_BOTWS",
				"team":    "BotTeam",
				"user_id": "U_BOT1",
				"bot_id":  "B_BOT1",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"team_id": "T_CAPIM",
			"team":    "Capim",
			"user_id": "U_GUS",
		})
	}))
	defer authSrv.Close()

	cli := brainslack.NewClient()
	cli.BinaryPath = binFile
	cli.WorkspacesPath = wsFile
	cli.SlackAPIBaseURL = authSrv.URL
	cli.AllowTestLoopbackURLs = true

	// 1. LoginBrowserTokens with custom profile & workspace_name must NOT spawn any child process.
	if err := cli.LoginBrowserTokens(context.Background(), brainslack.BrowserLoginParams{
		WorkspaceURL:  authSrv.URL,
		WorkspaceName: "Capim Custom",
		Profile:       "capim-custom",
		XoxcToken:     "xoxc-secret-browser-tok",
		XoxdToken:     "xoxd-secret-cookie-tok",
	}); err != nil {
		t.Fatalf("LoginBrowserTokens: %v", err)
	}

	// 2. Profile collision against a different team_id must fail cleanly.
	if err := cli.LoginAppToken(context.Background(), "xoxb-secret-bot-tok", "Bot Label", "capim-custom"); err == nil {
		t.Fatalf("expected profile collision error when reusing capim-custom for T_BOTWS")
	}

	// 3. LoginAppToken under its own profile must also verify over HTTP with 0 subprocesses.
	if err := cli.LoginAppToken(context.Background(), "xoxb-secret-bot-tok", "Bot Label", "bot-prof"); err != nil {
		t.Fatalf("LoginAppToken: %v", err)
	}

	if _, err := os.Stat(callsLog); !errors.Is(err, os.ErrNotExist) {
		raw, _ := os.ReadFile(callsLog)
		t.Fatalf("expected zero slackcli subprocesses during token logins, got: %s", string(raw))
	}

	st, err := os.Stat(wsFile)
	if err != nil {
		t.Fatalf("stat workspaces.json: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("expected workspaces.json mode 0600, got %o", st.Mode().Perm())
	}

	creds, err := cli.LoadBrowserCreds("capim-custom")
	if err != nil || creds.WorkspaceName != "Capim Custom" || creds.XoxcToken != "xoxc-secret-browser-tok" {
		t.Fatalf("unexpected stored browser creds: %+v (err=%v)", creds, err)
	}

	// 4. Repeated DetectCLI + ListProfiles calls must hit cache without spawning repeated CLI processes.
	for i := 0; i < 5; i++ {
		info := cli.DetectCLI(context.Background())
		if !info.Installed || info.Version != "0.21.0" {
			t.Fatalf("unexpected CLI info: %+v", info)
		}
		_, profs, lErr := cli.ListProfiles(context.Background())
		if lErr != nil || len(profs) != 1 {
			t.Fatalf("unexpected profiles: %+v (err=%v)", profs, lErr)
		}
	}
	callsRaw, err := os.ReadFile(callsLog)
	if err != nil {
		t.Fatalf("read cli-calls.log: %v", err)
	}
	callLines := strings.Split(strings.TrimSpace(string(callsRaw)), "\n")
	if len(callLines) != 2 {
		t.Fatalf("expected exactly 2 cached subprocess calls (--version and auth list), got %d: %q", len(callLines), string(callsRaw))
	}
}
