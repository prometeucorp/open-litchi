package slack_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
)

type writeRoundTripFunc func(req *http.Request) (*http.Response, error)

func (f writeRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mockSlackHTTPClient(h http.HandlerFunc) *http.Client {
	return &http.Client{
		Transport: writeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h(rec, req)
			return rec.Result(), nil
		}),
	}
}

func TestNormalizeEmoji(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"👀", "eyes"},
		{"👍", "+1"},
		{"👍🏽", "+1"},
		{"✅", "white_check_mark"},
		{"🙌", "raised_hands"},
		{"🛠️", "hammer_and_wrench"},
		{"🛠", "hammer_and_wrench"},
		{":eyes:", "eyes"},
		{"  :white_check_mark:  ", "white_check_mark"},
		{"shipit", "shipit"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := brainslack.NormalizeEmoji(tc.in); got != tc.want {
			t.Fatalf("NormalizeEmoji(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPostMessageAndAddReactionViaBrowserCreds(t *testing.T) {
	dir := t.TempDir()
	wsFile := filepath.Join(dir, "workspaces.json")
	wsJSON := `{
  "default_workspace": "T_CAPIM",
  "workspaces": {
    "T_CAPIM": {
      "workspace_id": "T_CAPIM",
      "workspace_name": "Capim",
      "workspace_url": "https://capim.slack.com",
      "auth_type": "browser",
      "xoxc_token": "xoxc-capim-123",
      "xoxd_token": "xoxd-cookie-456"
    }
  }
}`
	if err := os.WriteFile(wsFile, []byte(wsJSON), 0o600); err != nil {
		t.Fatalf("write workspaces.json: %v", err)
	}

	var requests []struct {
		Path   string
		Cookie string
		Form   url.Values
	}
	alreadyReactedNext := false

	cli := brainslack.NewClient()
	cli.WorkspacesPath = wsFile
	cli.HTTPClient = mockSlackHTTPClient(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		requests = append(requests, struct {
			Path   string
			Cookie string
			Form   url.Values
		}{
			Path:   r.URL.Path,
			Cookie: r.Header.Get("Cookie"),
			Form:   form,
		})

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/chat.postMessage":
			_, _ = w.Write([]byte(`{"ok":true,"channel":"C_ENG","ts":"1734500000.000900","message":{"ts":"1734500000.000900"}}`))
		case "/api/reactions.add":
			if alreadyReactedNext {
				_, _ = w.Write([]byte(`{"ok":false,"error":"already_reacted"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	})

	// 1. PostMessage in thread
	msgTS, err := cli.PostMessage(context.Background(), "T_CAPIM", "C_ENG", "1734500000.000100", "Investigating the checkout panic now!")
	if err != nil {
		t.Fatalf("PostMessage failed: %v", err)
	}
	if msgTS != "1734500000.000900" {
		t.Fatalf("PostMessage ts = %q, want 1734500000.000900", msgTS)
	}
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}
	if requests[0].Path != "/api/chat.postMessage" ||
		requests[0].Form.Get("channel") != "C_ENG" ||
		requests[0].Form.Get("thread_ts") != "1734500000.000100" ||
		requests[0].Form.Get("text") != "Investigating the checkout panic now!" ||
		requests[0].Form.Get("token") != "xoxc-capim-123" ||
		!strings.Contains(requests[0].Cookie, "d=xoxd-cookie-456") {
		t.Fatalf("unexpected chat.postMessage request: %+v", requests[0])
	}

	// 2. AddReaction with Unicode emoji 🛠️ -> hammer_and_wrench
	if err := cli.AddReaction(context.Background(), "T_CAPIM", "C_ENG", "1734500000.000100", "🛠️"); err != nil {
		t.Fatalf("AddReaction failed: %v", err)
	}
	if len(requests) != 2 || requests[1].Path != "/api/reactions.add" || requests[1].Form.Get("name") != "hammer_and_wrench" {
		t.Fatalf("unexpected reactions.add request: %+v", requests[len(requests)-1])
	}

	// 3. AddReaction ignores already_reacted gracefully
	alreadyReactedNext = true
	if err := cli.AddReaction(context.Background(), "T_CAPIM", "C_ENG", "1734500000.000100", "👀"); err != nil {
		t.Fatalf("expected AddReaction to ignore already_reacted, got: %v", err)
	}

	// 4. Unknown profile must return ErrProfileNotFound without leaking to default_workspace
	if _, err := cli.PostMessage(context.Background(), "T_UNKNOWN", "C_ENG", "", "hi"); !errors.Is(err, brainslack.ErrProfileNotFound) {
		t.Fatalf("expected ErrProfileNotFound for unknown profile, got: %v", err)
	}
}

func TestPostMessageAndAddReactionFallbackToSlackCLIForAppTokenProfile(t *testing.T) {
	dir := t.TempDir()
	wsFile := filepath.Join(dir, "workspaces.json")
	callsLog := filepath.Join(dir, "cli-calls.txt")
	stdinLog := filepath.Join(dir, "cli-stdin.txt")
	fakeBin := filepath.Join(dir, "fake-slackcli")

	wsJSON := `{
  "default_workspace": "bot-prof",
  "workspaces": {
    "bot-prof": {
      "workspace_id": "T_BOT",
      "workspace_name": "BotWorkspace",
      "auth_type": "standard",
      "token": "xoxb-bot-token",
      "token_type": "bot"
    }
  }
}`
	if err := os.WriteFile(wsFile, []byte(wsJSON), 0o600); err != nil {
		t.Fatalf("write workspaces.json: %v", err)
	}

	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "` + callsLog + `"
if [ "$1" = "messages" ] && [ "$2" = "send" ]; then
  cat > "` + stdinLog + `"
  printf '{"channel_id":"C_BOT","ts":"1734600000.000555"}\n'
  exit 0
fi
if [ "$1" = "messages" ] && [ "$2" = "react" ]; then
  printf '{"channel_id":"C_BOT","ts":"1734600000.000111","emoji":"white_check_mark"}\n'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-slackcli: %v", err)
	}

	cli := brainslack.NewClient()
	cli.WorkspacesPath = wsFile
	cli.BinaryPath = fakeBin

	ts, err := cli.PostMessage(context.Background(), "bot-prof", "C_BOT", "1734600000.000111", "Deployed fix to staging!")
	if err != nil {
		t.Fatalf("PostMessage CLI fallback failed: %v", err)
	}
	if ts != "1734600000.000555" {
		t.Fatalf("PostMessage ts = %q, want 1734600000.000555", ts)
	}

	stdinBytes, err := os.ReadFile(stdinLog)
	if err != nil || string(stdinBytes) != "Deployed fix to staging!" {
		t.Fatalf("expected message piped via stdin, got %q (err=%v)", string(stdinBytes), err)
	}

	if err := cli.AddReaction(context.Background(), "bot-prof", "C_BOT", "1734600000.000111", "✅"); err != nil {
		t.Fatalf("AddReaction CLI fallback failed: %v", err)
	}

	callsBytes, _ := os.ReadFile(callsLog)
	calls := string(callsBytes)
	if !strings.Contains(calls, "messages send --recipient-id C_BOT --message-file - --workspace bot-prof --json --thread-ts 1734600000.000111") {
		t.Fatalf("unexpected messages send args:\n%s", calls)
	}
	if !strings.Contains(calls, "messages react --channel-id C_BOT --timestamp 1734600000.000111 --emoji white_check_mark --workspace bot-prof --json") {
		t.Fatalf("unexpected messages react args:\n%s", calls)
	}
}
