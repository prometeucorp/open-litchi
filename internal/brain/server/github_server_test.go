package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/brain/agents"
	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type fakeGitHubAPIServer struct {
	srv *httptest.Server

	mu                sync.Mutex
	failWithLeakToken bool
	issueComments     []map[string]any
	postedComments    []string
	markedReadNotifs  []string
}

func newFakeGitHubAPIServer(t *testing.T) *fakeGitHubAPIServer {
	t.Helper()
	baseTime := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)

	f := &fakeGitHubAPIServer{
		issueComments: []map[string]any{
			{
				"id":         5001,
				"body":       "Can we add a timeout guard before merging?",
				"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-5001",
				"user":       map[string]any{"id": 202, "login": "alice", "name": "Alice Silva", "type": "User"},
				"created_at": baseTime.Add(5 * time.Minute).Format(time.RFC3339),
				"updated_at": baseTime.Add(5 * time.Minute).Format(time.RFC3339),
			},
		},
	}

	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, status int, payload any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	}

	checkFail := func(w http.ResponseWriter) bool {
		f.mu.Lock()
		fail := f.failWithLeakToken
		f.mu.Unlock()
		if fail {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"message": "Bad credentials for token ghp_supersecrettoken1234567890",
			})
			return true
		}
		return false
	}

	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if checkFail(w) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":       101,
			"login":    "octocat",
			"name":     "Mona Octocat",
			"html_url": "https://github.com/octocat",
			"type":     "User",
		})
	})

	pr42UpdatedAt := func(baseOffsetMin int) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		latest := baseTime.Add(time.Duration(baseOffsetMin+len(f.issueComments)) * time.Minute)
		for _, c := range f.issueComments {
			for _, field := range []string{"updated_at", "created_at"} {
				if raw, ok := c[field].(string); ok {
					if parsed, err := time.Parse(time.RFC3339, raw); err == nil && parsed.After(latest) {
						latest = parsed
					}
				}
			}
		}
		return latest.UTC().Format(time.RFC3339)
	}

	mux.HandleFunc("/notifications", func(w http.ResponseWriter, r *http.Request) {
		if checkFail(w) {
			return
		}
		writeJSON(w, http.StatusOK, []map[string]any{
			{
				"id":         "notif_pr_42",
				"unread":     true,
				"reason":     "review_requested",
				"updated_at": pr42UpdatedAt(10),
				"repository": map[string]any{
					"full_name": "prometeucorp/open-litchi",
					"html_url":  "https://github.com/prometeucorp/open-litchi",
				},
				"subject": map[string]any{
					"title":              "Add GitHub Brain integration",
					"url":                f.srv.URL + "/repos/prometeucorp/open-litchi/pulls/42",
					"latest_comment_url": f.srv.URL + "/repos/prometeucorp/open-litchi/issues/comments/5001",
					"type":               "PullRequest",
				},
			},
		})
	})

	mux.HandleFunc("/notifications/threads/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		notifID := strings.TrimPrefix(r.URL.Path, "/notifications/threads/")
		f.mu.Lock()
		f.markedReadNotifs = append(f.markedReadNotifs, notifID)
		f.mu.Unlock()
		w.WriteHeader(http.StatusResetContent)
	})

	mux.HandleFunc("/search/issues", func(w http.ResponseWriter, r *http.Request) {
		if checkFail(w) {
			return
		}
		q := r.URL.Query().Get("q")
		if strings.Contains(q, "author:octocat") {
			writeJSON(w, http.StatusOK, map[string]any{
				"items": []map[string]any{
					{
						"number":         42,
						"title":          "Add GitHub Brain integration",
						"state":          "open",
						"draft":          false,
						"body":           "Integrates GitHub PRs, CI checks, and branches into Brain Inbox.",
						"html_url":       "https://github.com/prometeucorp/open-litchi/pull/42",
						"repository_url": f.srv.URL + "/repos/prometeucorp/open-litchi",
						"user":           map[string]any{"id": 101, "login": "octocat", "type": "User"},
						"created_at":     baseTime.Format(time.RFC3339),
						"updated_at":     pr42UpdatedAt(12),
						"pull_request":   map[string]any{"html_url": "https://github.com/prometeucorp/open-litchi/pull/42"},
					},
				},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		if checkFail(w) {
			return
		}
		f.mu.Lock()
		commentCount := len(f.issueComments)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"number":     42,
			"title":      "Add GitHub Brain integration",
			"body":       "Integrates GitHub PRs, CI checks, and branches into Brain Inbox.",
			"state":      "open",
			"draft":      false,
			"merged":     false,
			"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42",
			"user":       map[string]any{"id": 101, "login": "octocat", "name": "Mona Octocat", "type": "User"},
			"created_at": baseTime.Format(time.RFC3339),
			"updated_at": baseTime.Add(time.Duration(12+commentCount) * time.Minute).Format(time.RFC3339),
			"head":       map[string]any{"ref": "feat/github-brain", "sha": "abc1234567890def"},
			"base":       map[string]any{"ref": "main", "sha": "0001112223334445"},
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/issues/42/comments", func(w http.ResponseWriter, r *http.Request) {
		if checkFail(w) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			f.mu.Lock()
			cp := make([]map[string]any, len(f.issueComments))
			copy(cp, f.issueComments)
			f.mu.Unlock()
			writeJSON(w, http.StatusOK, cp)
		case http.MethodPost:
			var req struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			now := time.Now().UTC()
			f.mu.Lock()
			f.postedComments = append(f.postedComments, req.Body)
			newID := 6000 + len(f.postedComments)
			created := map[string]any{
				"id":         newID,
				"body":       req.Body,
				"html_url":   fmt.Sprintf("https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-%d", newID),
				"user":       map[string]any{"id": 101, "login": "octocat", "name": "Mona Octocat", "type": "User"},
				"created_at": now.Format(time.RFC3339),
				"updated_at": now.Format(time.RFC3339),
			}
			f.issueComments = append(f.issueComments, created)
			f.mu.Unlock()
			writeJSON(w, http.StatusCreated, created)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/pulls/42/reviews", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]any{
			{
				"id":           7001,
				"body":         "Please handle rate-limit retry backoff.",
				"state":        "CHANGES_REQUESTED",
				"html_url":     "https://github.com/prometeucorp/open-litchi/pull/42#pullrequestreview-7001",
				"user":         map[string]any{"id": 203, "login": "carlos", "type": "User"},
				"submitted_at": baseTime.Add(7 * time.Minute).Format(time.RFC3339),
			},
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/pulls/42/comments", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]any{
			{
				"id":         8001,
				"path":       "internal/brain/github/client.go",
				"line":       48,
				"diff_hunk":  "@@ -45,4 +45,6 @@\n+resp, err := c.httpClient.Do(req)",
				"body":       "Ensure response body is bounded with LimitReader.",
				"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#discussion_r8001",
				"user":       map[string]any{"id": 203, "login": "carlos", "type": "User"},
				"created_at": baseTime.Add(8 * time.Minute).Format(time.RFC3339),
				"updated_at": baseTime.Add(8 * time.Minute).Format(time.RFC3339),
			},
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/commits/abc1234567890def/check-runs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"total_count": 1,
			"check_runs": []map[string]any{
				{
					"id":           9001,
					"name":         "go-test",
					"status":       "completed",
					"conclusion":   "failure",
					"html_url":     "https://github.com/prometeucorp/open-litchi/actions/runs/9001",
					"completed_at": baseTime.Add(11 * time.Minute).Format(time.RFC3339),
					"output": map[string]any{
						"title":   "TestPoller failed",
						"summary": "timeout waiting for retry backoff",
					},
				},
			},
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/commits/abc1234567890def/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"state": "failure", "statuses": []any{}})
	})

	mux.HandleFunc("/users/octocat/events", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]any{
			{
				"id":         "ev_branch_1",
				"type":       "PushEvent",
				"created_at": baseTime.Add(9 * time.Minute).Format(time.RFC3339),
				"repo":       map[string]any{"name": "prometeucorp/open-litchi"},
				"payload": map[string]any{
					"ref":  "refs/heads/octocat/wip-feature",
					"head": "def9876543210abc",
				},
			},
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/pulls", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []any{})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"default_branch": "main",
			"html_url":       "https://github.com/prometeucorp/open-litchi",
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/branches/", func(w http.ResponseWriter, r *http.Request) {
		branchName := strings.TrimPrefix(r.URL.Path, "/repos/prometeucorp/open-litchi/branches/")
		writeJSON(w, http.StatusOK, map[string]any{
			"name": branchName,
			"commit": map[string]any{
				"sha":      "def9876543210abc",
				"html_url": "https://github.com/prometeucorp/open-litchi/commit/def9876543210abc",
				"author":   map[string]any{"login": "octocat"},
				"commit": map[string]any{
					"message": "wip: prototype branch polling",
					"author": map[string]any{
						"name": "Mona Octocat",
						"date": baseTime.Add(9 * time.Minute).Format(time.RFC3339),
					},
				},
			},
		})
	})

	mux.HandleFunc("/repos/prometeucorp/open-litchi/commits/def9876543210abc/check-runs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"total_count": 0, "check_runs": []any{}})
	})
	mux.HandleFunc("/repos/prometeucorp/open-litchi/commits/def9876543210abc/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func writeFakeGHCLI(t *testing.T, dir, token string) string {
	t.Helper()
	scriptPath := filepath.Join(dir, "gh")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "gh version 2.63.0 (2026-01-01)"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "token" ]; then
  echo "%s"
  exit 0
fi
exit 1
`, token)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake gh cli: %v", err)
	}
	return scriptPath
}

func TestBrainGitHubServerEndpointsWebSocketHydrationAndOversee(t *testing.T) {
	tmpDir := t.TempDir()
	brainDir := filepath.Join(tmpDir, "brain")

	fakeGH := newFakeGitHubAPIServer(t)
	fakeGHBin := writeFakeGHCLI(t, tmpDir, "ghp_testcli1234567890")
	fakeSlackBin := writeFakeSlackCLI(t, tmpDir)

	slackCli := brainslack.NewClient()
	slackCli.BinaryPath = fakeSlackBin
	slackCli.WorkspacesPath = filepath.Join(tmpDir, "empty-workspaces.json")

	ghCli := braingithub.NewClient(braingithub.ClientOptions{
		GHBinary:       fakeGHBin,
		DefaultAPIBase: fakeGH.srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_vaulttoken1234567890", true
			}
			return "", false
		},
	})

	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		AutonomousEnabled: false,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	bridge := &fakeServerWorkspaceBridge{}
	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:        brainDir,
		WorkspaceBridge: bridge,
		SlackClient:     slackCli,
		GitHubClient:    ghCli,
		AgentRunner:     &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	if mod.GitHubManager() == nil {
		t.Fatalf("expected non-nil GitHubManager on brain server Module")
	}

	apiSrv := httptest.NewServer(h.Handler())
	defer apiSrv.Close()

	doJSON := func(method, path string, reqBody any, wantStatus int, dst any) string {
		t.Helper()
		var bodyReader *bytes.Reader
		if reqBody != nil {
			b, mErr := json.Marshal(reqBody)
			if mErr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, mErr)
			}
			bodyReader = bytes.NewReader(b)
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		req, rErr := http.NewRequest(method, apiSrv.URL+path, bodyReader)
		if rErr != nil {
			t.Fatalf("new request %s %s: %v", method, path, rErr)
		}
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			t.Fatalf("do %s %s: %v", method, path, dErr)
		}
		defer resp.Body.Close()
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(resp.Body)
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s %s returned HTTP %d, want %d: %s", method, path, resp.StatusCode, wantStatus, raw.String())
		}
		if dst != nil {
			if uErr := json.Unmarshal(raw.Bytes(), dst); uErr != nil {
				t.Fatalf("decode %s %s (%s): %v", method, path, raw.String(), uErr)
			}
		}
		return raw.String()
	}

	// 1. Auto-discovery on GET /api/v1/brain/github/status before any SQLite account is saved:
	// surfaces DetectedUser (@octocat) + virtual disabled account "github:octocat".
	var initialGH brainserver.GitHubStatusResponse
	doJSON(http.MethodGet, "/api/v1/brain/github/status", nil, http.StatusOK, &initialGH)
	if !initialGH.CLI.Installed || !initialGH.CLI.LoggedIn || !initialGH.VaultConfigured {
		t.Fatalf("expected cli.installed, cli.logged_in, and vault_configured=true, got %+v", initialGH)
	}
	if initialGH.DetectedUser == nil || initialGH.DetectedUser.Login != "octocat" || initialGH.DetectedAuth != "vault" {
		t.Fatalf("expected detected_user=octocat via vault, got user=%+v auth=%q", initialGH.DetectedUser, initialGH.DetectedAuth)
	}
	if len(initialGH.Accounts) != 1 || initialGH.Accounts[0].Profile != "github:octocat" || initialGH.Accounts[0].Enabled {
		t.Fatalf("expected 1 virtual disabled account github:octocat, got %+v", initialGH.Accounts)
	}

	// 2. Connect WebSocket /ws/v1/brain/events and verify initial handshake includes github_status.
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	wsURL := "ws" + strings.TrimPrefix(apiSrv.URL, "http") + "/ws/v1/brain/events"
	uiWS, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{apiSrv.URL}},
	})
	if err != nil {
		t.Fatalf("dial /ws/v1/brain/events: %v", err)
	}
	defer uiWS.Close(websocket.StatusNormalClosure, "")
	uiWS.SetReadLimit(4 * 1024 * 1024)

	sawSubscribed := false
	sawSlackStatus := false
	sawGitHubStatus := false
	for i := 0; i < 6; i++ {
		rCtx, rCancel := context.WithTimeout(wsCtx, 2*time.Second)
		_, raw, rErr := uiWS.Read(rCtx)
		rCancel()
		if rErr != nil {
			t.Fatalf("read initial ws frame %d: %v", i, rErr)
		}
		var env brainserver.BrainStreamEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal ws frame: %v", err)
		}
		switch env.Kind {
		case "subscribed":
			sawSubscribed = true
		case "slack_status":
			sawSlackStatus = true
		case "github_status":
			sawGitHubStatus = true
			if env.GitHubStatus == nil || len(env.GitHubStatus.Accounts) != 1 {
				t.Fatalf("expected github_status payload on ws handshake, got %+v", env.GitHubStatus)
			}
		}
		if sawSubscribed && sawSlackStatus && sawGitHubStatus {
			break
		}
	}
	if !sawSubscribed || !sawSlackStatus || !sawGitHubStatus {
		t.Fatalf("missing initial ws handshake frames: subscribed=%v slack_status=%v github_status=%v", sawSubscribed, sawSlackStatus, sawGitHubStatus)
	}

	// 3. Verify POST /api/v1/brain/github/accounts/{profile}/verify & token redaction on auth errors.
	var verifyResp struct {
		User         braingithub.GitHubUser `json:"user"`
		ResolvedAuth string                 `json:"resolved_auth"`
	}
	doJSON(http.MethodPost, "/api/v1/brain/github/accounts/github:octocat/verify", nil, http.StatusOK, &verifyResp)
	if verifyResp.User.Login != "octocat" || verifyResp.ResolvedAuth != "vault" {
		t.Fatalf("unexpected verify response: %+v", verifyResp)
	}

	fakeGH.mu.Lock()
	fakeGH.failWithLeakToken = true
	fakeGH.mu.Unlock()
	errRaw := doJSON(http.MethodPost, "/api/v1/brain/github/accounts/github:octocat/verify", nil, http.StatusBadGateway, nil)
	fakeGH.mu.Lock()
	fakeGH.failWithLeakToken = false
	fakeGH.mu.Unlock()
	if strings.Contains(errRaw, "ghp_supersecrettoken") || !strings.Contains(errRaw, "[REDACTED_GITHUB_TOKEN]") {
		t.Fatalf("expected leaked token to be redacted in verify error response, got: %s", errRaw)
	}

	// 4. Enable account via PATCH /api/v1/brain/github/accounts/github:octocat
	// (with blank login initially on "github:octocat" or custom APIBase) and verify:
	// - EnsureStarterFlow("35-github-prs") ensures starter flow on disk
	// - Account transitions to enabled and syncs PR #42 + active branch threads.
	var enabledStatus brainserver.GitHubStatusResponse
	doJSON(http.MethodPatch, "/api/v1/brain/github/accounts/github:octocat", map[string]any{
		"api_base":            fakeGH.srv.URL,
		"enabled":             true,
		"poll_interval_sec":   30,
		"mark_read_on_github": true,
	}, http.StatusOK, &enabledStatus)
	if len(enabledStatus.Accounts) != 1 || !enabledStatus.Accounts[0].Enabled || !enabledStatus.Accounts[0].MarkReadOnGitHub {
		t.Fatalf("expected enabled github:octocat account, got %+v", enabledStatus.Accounts)
	}

	var flowsResp struct {
		Flows []struct {
			ID string `json:"id"`
		} `json:"flows"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/flows", nil, http.StatusOK, &flowsResp)
	found35 := false
	for _, fl := range flowsResp.Flows {
		if fl.ID == "35-github-prs" {
			found35 = true
			break
		}
	}
	if !found35 {
		t.Fatalf("expected starter flow 35-github-prs to be ensured on enabling GitHub account, got %+v", flowsResp.Flows)
	}

	// Wait for automatic background initial poll + initial SyncRecent triggered by first-time account enable.
	var ghThreads struct {
		Threads     []brainserver.ThreadView `json:"threads"`
		UnreadTotal int                      `json:"unread_total"`
	}
	syncDeadline := time.Now().Add(4 * time.Second)
	for {
		var curSt brainserver.GitHubStatusResponse
		doJSON(http.MethodGet, "/api/v1/brain/github/status", nil, http.StatusOK, &curSt)
		doJSON(http.MethodGet, "/api/v1/brain/threads?source=github", nil, http.StatusOK, &ghThreads)
		if len(ghThreads.Threads) >= 1 && len(curSt.Accounts) == 1 && curSt.Accounts[0].Runtime.PollsCompleted >= 2 {
			break
		}
		if time.Now().After(syncDeadline) {
			t.Fatalf("timed out waiting for automatic initial GitHub sync on enable, got threads=%+v status=%+v", ghThreads, curSt)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Simulate fresh activity before testing ForceSync, github/sync-recent, and unified slack/sync-recent
	// (since smart watermark caching skips unchanged PRs).
	bumpComment := func(id int, body string, offsetMin int) {
		ts := time.Date(2026, 12, 19, 20, offsetMin, 0, 0, time.UTC).Format(time.RFC3339)
		fakeGH.mu.Lock()
		fakeGH.issueComments = append(fakeGH.issueComments, map[string]any{
			"id":         id,
			"body":       body,
			"html_url":   fmt.Sprintf("https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-%d", id),
			"user":       map[string]any{"id": 202, "login": "alice", "name": "Alice Silva", "type": "User"},
			"created_at": ts,
			"updated_at": ts,
		})
		fakeGH.mu.Unlock()
	}

	var syncResp struct {
		OK            bool `json:"ok"`
		ThreadsSynced int  `json:"threads_synced"`
	}
	bumpComment(5010, "Ping before ForceSync", 16)
	doJSON(http.MethodPost, "/api/v1/brain/github/accounts/github:octocat/sync", nil, http.StatusOK, &syncResp)
	if !syncResp.OK || syncResp.ThreadsSynced < 1 {
		t.Fatalf("expected >=1 synced thread from ForceSync after new activity, got %+v", syncResp)
	}

	bumpComment(5011, "Ping before github/sync-recent", 18)
	doJSON(http.MethodPost, "/api/v1/brain/github/sync-recent", map[string]any{
		"profile": "github:octocat",
		"limit":   15,
	}, http.StatusOK, &syncResp)
	if !syncResp.OK || syncResp.ThreadsSynced < 1 {
		t.Fatalf("expected >=1 synced thread from github/sync-recent, got %+v", syncResp)
	}

	bumpComment(5012, "Ping before unified sync-recent", 20)
	doJSON(http.MethodPost, "/api/v1/brain/slack/sync-recent", map[string]any{}, http.StatusOK, &syncResp)
	if !syncResp.OK || syncResp.ThreadsSynced < 1 {
		t.Fatalf("expected unified /slack/sync-recent with empty source/profile to sync GitHub threads too, got %+v", syncResp)
	}

	// 5. Query GET /api/v1/brain/threads with ?source=github, ?kind=prs, and ?kind=ci.
	doJSON(http.MethodGet, "/api/v1/brain/threads?source=github", nil, http.StatusOK, &ghThreads)
	if len(ghThreads.Threads) < 1 {
		t.Fatalf("expected >=1 github thread, got %+v", ghThreads)
	}

	var prThreads struct {
		Threads []brainserver.ThreadView `json:"threads"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/threads?kind=prs", nil, http.StatusOK, &prThreads)
	if len(prThreads.Threads) != 1 {
		t.Fatalf("expected 1 github_pr thread, got %d (%+v)", len(prThreads.Threads), prThreads.Threads)
	}
	prThread := prThreads.Threads[0]
	if prThread.Source != brainstore.ThreadSourceGitHub || prThread.GitHub == nil || prThread.GitHub.Number != 42 {
		t.Fatalf("unexpected PR thread metadata: %+v (github=%+v)", prThread, prThread.GitHub)
	}
	if prThread.GitHub.CIStatus != "failure" {
		t.Fatalf("expected PR #42 ci_status=failure, got %q", prThread.GitHub.CIStatus)
	}

	var ciThreads struct {
		Threads []brainserver.ThreadView `json:"threads"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/threads?kind=ci", nil, http.StatusOK, &ciThreads)
	if len(ciThreads.Threads) < 1 {
		t.Fatalf("expected ?kind=ci to return failing CI PR thread, got 0")
	}

	// 5b. Verify combined ?oversee_only=true&kind=prs (and ?source=slack scoped clear) over HTTP:
	// Before any Oversee action exists on PR #42, ?oversee_only=true&kind=prs returns 0 rows.
	var overseePRThreads struct {
		Threads []brainserver.ThreadView `json:"threads"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/threads?source=github&oversee_only=true&kind=prs", nil, http.StatusOK, &overseePRThreads)
	if len(overseePRThreads.Threads) != 0 {
		t.Fatalf("expected 0 oversee PR threads before action item, got %d", len(overseePRThreads.Threads))
	}
	// Seed a Slack DM with a pending Oversee action and verify:
	// - ?oversee_only=true&kind=prs STILL returns 0 (does not leak Slack DM into PR filter!)
	// - ?oversee_only=true&kind=dms returns 1 (the Slack DM)
	// - DELETE /api/v1/brain/threads?source=slack clears ONLY the Slack DM while preserving GitHub PR #42!
	slackSeedRes, err := mod.Store().UpsertThreadWithMessages(context.Background(), brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceSlack,
		Profile:         "T_SEED",
		ChannelID:       "D_SEED",
		ChannelName:     "Seed DM",
		ChannelKind:     brainstore.ChannelKindDM,
		ThreadTS:        "1750000999.000100",
		IncrementUnread: true,
		Messages: []brainstore.ThreadMessage{
			{
				MessageTS:    "1750000999.000100",
				AuthorID:     "U_SEED",
				RenderedText: "Slack DM needing oversee",
			},
		},
	})
	if err != nil || slackSeedRes.Thread == nil {
		t.Fatalf("seed slack DM: %v", err)
	}
	if _, err := mod.Store().InsertActionItem(context.Background(), brainstore.ActionItem{
		ThreadID: slackSeedRes.Thread.ID,
		Kind:     brainstore.ActionKindSlackReply,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Reply to Seed DM",
	}); err != nil {
		t.Fatalf("seed slack DM oversee action: %v", err)
	}

	doJSON(http.MethodGet, "/api/v1/brain/threads?oversee_only=true&kind=prs", nil, http.StatusOK, &overseePRThreads)
	if len(overseePRThreads.Threads) != 0 {
		t.Fatalf("expected ?oversee_only=true&kind=prs to exclude Slack oversee DM, got %+v", overseePRThreads.Threads)
	}
	var overseeDMThreads struct {
		Threads []brainserver.ThreadView `json:"threads"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/threads?oversee_only=true&kind=dms", nil, http.StatusOK, &overseeDMThreads)
	if len(overseeDMThreads.Threads) != 1 || overseeDMThreads.Threads[0].ID != slackSeedRes.Thread.ID {
		t.Fatalf("expected ?oversee_only=true&kind=dms -> [slackSeed], got %+v", overseeDMThreads.Threads)
	}
	doJSON(http.MethodDelete, "/api/v1/brain/threads?source=slack", nil, http.StatusOK, nil)
	doJSON(http.MethodGet, "/api/v1/brain/threads?kind=prs", nil, http.StatusOK, &prThreads)
	if len(prThreads.Threads) != 1 || prThreads.Threads[0].ID != prThread.ID {
		t.Fatalf("expected DELETE /api/v1/brain/threads?source=slack to preserve GitHub PR #42, got %+v", prThreads.Threads)
	}

	// 6. Unified POST /api/v1/brain/threads/{id}/hydrate delegates GitHub threads to githubMgr.HydrateThreadEx.
	fakeGH.mu.Lock()
	fakeGH.issueComments = append(fakeGH.issueComments, map[string]any{
		"id":         5002,
		"body":       "Follow-up review note added on GitHub",
		"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-5002",
		"user":       map[string]any{"id": 202, "login": "alice", "name": "Alice Silva", "type": "User"},
		"created_at": time.Date(2026, 12, 19, 20, 25, 0, 0, time.UTC).Format(time.RFC3339),
		"updated_at": time.Date(2026, 12, 19, 20, 25, 0, 0, time.UTC).Format(time.RFC3339),
	})
	fakeGH.mu.Unlock()

	var hydratedDetail struct {
		Thread   brainserver.ThreadView     `json:"thread"`
		Messages []brainstore.ThreadMessage `json:"messages"`
	}
	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/hydrate", nil, http.StatusOK, &hydratedDetail)
	foundNewComment := false
	for _, msg := range hydratedDetail.Messages {
		if strings.Contains(msg.RenderedText, "Follow-up review note added on GitHub") {
			foundNewComment = true
			break
		}
	}
	if !foundNewComment {
		t.Fatalf("expected hydrated PR thread to include newly added GitHub comment, got messages: %+v", hydratedDetail.Messages)
	}

	// 7. POST /api/v1/brain/threads/{id}/read marks notification read on GitHub when mark_read_on_github=true.
	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/read", nil, http.StatusOK, nil)
	deadline := time.Now().Add(3 * time.Second)
	for {
		fakeGH.mu.Lock()
		marked := append([]string(nil), fakeGH.markedReadNotifs...)
		fakeGH.mu.Unlock()
		if len(marked) > 0 && marked[0] == "notif_pr_42" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for MarkNotificationThreadRead(notif_pr_42), got %+v", marked)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 8. POST /api/v1/brain/flows/simulate supports custom GitHub TestInput (Source: "github", ChannelKind: "github_pr").
	var simResp struct {
		Run             brainstore.FlowRun      `json:"run"`
		ProposedActions []brainstore.ActionItem `json:"proposed_actions"`
	}
	doJSON(http.MethodPost, "/api/v1/brain/flows/simulate", map[string]any{
		"flow_id": "35-github-prs",
		"test_input": map[string]any{
			"source":          "github",
			"channel_kind":    "github_pr",
			"channel_name":    "prometeucorp/open-litchi",
			"author_name":     "carlos",
			"ci_status":       "failure",
			"review_decision": "CHANGES_REQUESTED",
			"text":            "go-test check failed and review requested retry fix.",
		},
	}, http.StatusOK, &simResp)
	if simResp.Run.Status != "completed" || len(simResp.Run.NodeTraces) == 0 {
		t.Fatalf("expected completed simulation run on 35-github-prs, got %+v", simResp.Run)
	}
	if simResp.Run.NodeTraces[0].Status != brainstore.NodeStatusActivated {
		t.Fatalf("expected 35-github-prs trigger node to activate on GitHub PR test_input, got %+v", simResp.Run.NodeTraces[0])
	}

	// 9. Process PR #42 thread with 35-github-prs, approve github_comment Oversee action,
	// and verify self-message hydration supersedes pending github_comment drafts.
	var procResp struct {
		Run     brainstore.FlowRun      `json:"run"`
		Actions []brainstore.ActionItem `json:"actions"`
	}
	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/process", map[string]any{
		"flow_id": "35-github-prs",
	}, http.StatusOK, &procResp)

	var commentActionID string
	for _, act := range procResp.Actions {
		if act.Kind == brainstore.ActionKindGitHubComment && act.Status == brainstore.ActionStatusPendingOversee {
			commentActionID = act.ID
			break
		}
	}
	if commentActionID == "" {
		// Ensure we deterministically test Oversee approval even if fallback synthesis chose workspace-only.
		inserted, iErr := mod.Store().InsertActionItem(context.Background(), brainstore.ActionItem{
			ThreadID: prThread.ID,
			Kind:     brainstore.ActionKindGitHubComment,
			Policy:   brainstore.ActionPolicyOversee,
			Status:   brainstore.ActionStatusPendingOversee,
			Title:    "Comment on PR #42",
			Payload: map[string]any{
				"repo":   "prometeucorp/open-litchi",
				"number": 42,
				"text":   "Draft PR reply",
			},
		})
		if iErr != nil || inserted == nil {
			t.Fatalf("insert test github_comment action: %v", iErr)
		}
		commentActionID = inserted.ID
	}

	var approveResp struct {
		Action brainstore.ActionItem `json:"action"`
	}
	doJSON(http.MethodPost, "/api/v1/brain/actions/"+commentActionID+"/approve", map[string]any{
		"payload": map[string]any{
			"repo":   "prometeucorp/open-litchi",
			"number": 42,
			"text":   "Addressed the LimitReader and backoff review comments — rerunning CI now!",
		},
	}, http.StatusOK, &approveResp)
	if approveResp.Action.Status != brainstore.ActionStatusExecuted {
		t.Fatalf("expected approved github_comment action to be executed, got %+v", approveResp.Action)
	}
	fakeGH.mu.Lock()
	posted := append([]string(nil), fakeGH.postedComments...)
	fakeGH.mu.Unlock()
	if len(posted) != 1 || !strings.Contains(posted[0], "Addressed the LimitReader") {
		t.Fatalf("expected comment posted to fake GitHub server, got %+v", posted)
	}

	// Insert another pending github_comment draft, then hydrate when latest PR comment is self-authored ("octocat")
	// and verify supersedePendingRepliesOnSelfMessage marks the pending github_comment as superseded.
	staleItem, err := mod.Store().InsertActionItem(context.Background(), brainstore.ActionItem{
		ThreadID: prThread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Stale PR comment draft",
		Payload:  map[string]any{"text": "Old draft"},
	})
	if err != nil || staleItem == nil {
		t.Fatalf("insert stale github_comment draft: %v", err)
	}
	fakeGH.mu.Lock()
	fakeGH.issueComments = append(fakeGH.issueComments, map[string]any{
		"id":         5099,
		"body":       "Direct reply posted by octocat on GitHub web UI",
		"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-5099",
		"user":       map[string]any{"id": 101, "login": "octocat", "name": "Mona Octocat", "type": "User"},
		"created_at": time.Now().UTC().Add(1 * time.Minute).Format(time.RFC3339),
		"updated_at": time.Now().UTC().Add(1 * time.Minute).Format(time.RFC3339),
	})
	fakeGH.mu.Unlock()

	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/hydrate", nil, http.StatusOK, nil)
	supersededCheck, err := mod.Store().GetActionItem(context.Background(), staleItem.ID)
	if err != nil {
		t.Fatalf("get stale github_comment item: %v", err)
	}
	if supersededCheck.Status != brainstore.ActionStatusSuperseded {
		t.Fatalf("expected pending github_comment to be superseded on self GitHub comment, got status=%s", supersededCheck.Status)
	}

	// 9a-bis. Direct 1-click GitHub comment endpoint: POST /api/v1/brain/threads/{id}/github/comment
	// validates PR/Issue threads, posts via thread profile credentials, hydrates immediately without duplicates,
	// supersedes pending github_comment drafts, broadcasts thread_upsert/thread_updated, and returns enriched ThreadDetailPayload (including ci_checks)!
	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/github/comment", map[string]any{
		"body": "   ",
	}, http.StatusBadRequest, nil)
	doJSON(http.MethodPost, "/api/v1/brain/threads/thr_missing_404/github/comment", map[string]any{
		"body": "hello",
	}, http.StatusNotFound, nil)

	// Branch threads (number == 0) cannot receive PR/Issue comments -> 400 Bad Request.
	var branchThreads struct {
		Threads []brainserver.ThreadView `json:"threads"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/threads?kind=branches", nil, http.StatusOK, &branchThreads)
	if len(branchThreads.Threads) == 1 {
		doJSON(http.MethodPost, "/api/v1/brain/threads/"+branchThreads.Threads[0].ID+"/github/comment", map[string]any{
			"body": "cannot comment on standalone branch",
		}, http.StatusBadRequest, nil)
	}

	pendingBeforeDirectComment, err := mod.Store().InsertActionItem(context.Background(), brainstore.ActionItem{
		ThreadID: prThread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Policy:   brainstore.ActionPolicyOversee,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Pending comment draft before direct comment",
		Payload:  map[string]any{"text": "Superseded by 1-click comment"},
	})
	if err != nil {
		t.Fatalf("insert pending comment draft: %v", err)
	}

	var commentDetailResp struct {
		Thread   brainserver.ThreadView     `json:"thread"`
		Messages []brainstore.ThreadMessage `json:"messages"`
		Actions  []brainstore.ActionItem    `json:"actions"`
	}
	directBody := "Shipped the fix and verified `go test -race` locally!"
	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/github/comment", map[string]any{
		"body": directBody,
	}, http.StatusOK, &commentDetailResp)

	if commentDetailResp.Thread.GitHub == nil ||
		commentDetailResp.Thread.GitHub.HTMLURL != "https://github.com/prometeucorp/open-litchi/pull/42" ||
		commentDetailResp.Thread.GitHub.CITotalCount != 1 ||
		commentDetailResp.Thread.GitHub.CIFailedCount != 1 ||
		len(commentDetailResp.Thread.GitHub.CIChecks) != 1 ||
		commentDetailResp.Thread.GitHub.CIChecks[0].Name != "go-test" {
		t.Fatalf("expected enriched GitHubThreadMeta with CIChecks & HTMLURL in comment response, got %+v", commentDetailResp.Thread.GitHub)
	}
	matchCount := 0
	for _, msg := range commentDetailResp.Messages {
		if strings.TrimSpace(msg.RenderedText) == directBody {
			matchCount++
		}
	}
	if matchCount != 1 {
		t.Fatalf("expected newly posted comment ingested exactly once (no duplicate), found %d in %+v", matchCount, commentDetailResp.Messages)
	}
	afterDirectAct, err := mod.Store().GetActionItem(context.Background(), pendingBeforeDirectComment.ID)
	if err != nil || afterDirectAct.Status != brainstore.ActionStatusSuperseded {
		t.Fatalf("expected pending github_comment draft superseded after direct comment, got %+v (err=%v)", afterDirectAct, err)
	}

	// 9b. Single-thread deletion: DELETE /api/v1/brain/threads/{id} returns 200 OK, broadcasts WS
	// `thread_deleted` with `removed_thread_ids`, returns 404 on unknown/already-deleted ID,
	// suppresses re-ingestion on unchanged ForceSync, and resurrects cleanly on genuinely newer comment.
	doJSON(http.MethodDelete, "/api/v1/brain/threads/thr_unknown_404", nil, http.StatusNotFound, nil)

	var delResp struct {
		OK                  bool   `json:"ok"`
		DeletedID           string `json:"deleted_id"`
		UnreadTotal         int    `json:"unread_total"`
		PendingOverseeTotal int    `json:"pending_oversee_total"`
	}
	doJSON(http.MethodDelete, "/api/v1/brain/threads/"+prThread.ID, nil, http.StatusOK, &delResp)
	if !delResp.OK || delResp.DeletedID != prThread.ID {
		t.Fatalf("unexpected DELETE /api/v1/brain/threads/%s response: %+v", prThread.ID, delResp)
	}

	// Second DELETE and POST /hydrate on deleted thread ID both return 404.
	doJSON(http.MethodDelete, "/api/v1/brain/threads/"+prThread.ID, nil, http.StatusNotFound, nil)
	doJSON(http.MethodPost, "/api/v1/brain/threads/"+prThread.ID+"/hydrate", nil, http.StatusNotFound, nil)

	// Read WS frames until we observe `kind == "thread_deleted"` carrying `removed_thread_ids: [prThread.ID]`.
	sawThreadDeletedWS := false
	delWSDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(delWSDeadline) {
		rCtx, rCancel := context.WithTimeout(wsCtx, 500*time.Millisecond)
		_, raw, rErr := uiWS.Read(rCtx)
		rCancel()
		if rErr != nil {
			break
		}
		var env brainserver.BrainStreamEnvelope
		if json.Unmarshal(raw, &env) == nil && env.Kind == "thread_deleted" {
			if len(env.RemovedThreadIDs) == 1 && env.RemovedThreadIDs[0] == prThread.ID && env.PendingOverseeTotal != nil {
				sawThreadDeletedWS = true
				break
			}
		}
	}
	if !sawThreadDeletedWS {
		t.Fatalf("expected WS frame kind='thread_deleted' with removed_thread_ids=[%s]", prThread.ID)
	}

	// Immediate ForceSync with NO new activity on PR #42 MUST NOT resurrect the deleted PR!
	doJSON(http.MethodPost, "/api/v1/brain/github/accounts/github:octocat/sync", nil, http.StatusOK, &syncResp)
	doJSON(http.MethodGet, "/api/v1/brain/threads?kind=prs", nil, http.StatusOK, &prThreads)
	if len(prThreads.Threads) != 0 {
		t.Fatalf("expected dismissed PR #42 to stay suppressed on unchanged ForceSync, got %+v", prThreads.Threads)
	}

	// Now a genuinely newer comment arrives on PR #42 -> next ForceSync resurrects PR #42 with UnreadCount=1!
	freshTS := time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339)
	fakeGH.mu.Lock()
	fakeGH.issueComments = append(fakeGH.issueComments, map[string]any{
		"id":         5105,
		"body":       "Brand-new review question after dismissal",
		"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-5105",
		"user":       map[string]any{"id": 202, "login": "alice", "name": "Alice Silva", "type": "User"},
		"created_at": freshTS,
		"updated_at": freshTS,
	})
	fakeGH.mu.Unlock()

	doJSON(http.MethodPost, "/api/v1/brain/github/accounts/github:octocat/sync", nil, http.StatusOK, &syncResp)
	doJSON(http.MethodGet, "/api/v1/brain/threads?kind=prs", nil, http.StatusOK, &prThreads)
	if len(prThreads.Threads) != 1 || prThreads.Threads[0].UnreadCount != 1 {
		t.Fatalf("expected PR #42 resurrected with UnreadCount=1 after new comment, got %+v", prThreads.Threads)
	}

	// Bulk DELETE /api/v1/brain/threads also writes tombstones and clears watermarks so ForceSync does not resurrect!
	doJSON(http.MethodDelete, "/api/v1/brain/threads", nil, http.StatusOK, nil)
	doJSON(http.MethodPost, "/api/v1/brain/github/accounts/github:octocat/sync", nil, http.StatusOK, &syncResp)
	doJSON(http.MethodGet, "/api/v1/brain/threads?source=github", nil, http.StatusOK, &ghThreads)
	if len(ghThreads.Threads) != 0 {
		t.Fatalf("expected bulk-cleared GitHub threads not to resurrect on next ForceSync, got %+v", ghThreads.Threads)
	}

	// 10. DELETE /api/v1/brain/github/accounts/github:octocat removes saved config and returns virtual discovered item.
	var afterDelete brainserver.GitHubStatusResponse
	doJSON(http.MethodDelete, "/api/v1/brain/github/accounts/github:octocat", nil, http.StatusOK, &afterDelete)
	if len(afterDelete.Accounts) != 1 || afterDelete.Accounts[0].Enabled {
		t.Fatalf("expected deleted account to revert to disabled virtual discovered account, got %+v", afterDelete.Accounts)
	}
}

func TestPostGitHubThreadCommentInlineReplyAndApproveNoDuplicates(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	baseT := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var (
		mu             sync.Mutex
		issueComments  []map[string]any
		reviewComments = []map[string]any{{
			"id":         8001,
			"path":       "internal/server.go",
			"line":       55,
			"body":       "Please guard nil context.",
			"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#discussion_r8001",
			"user":       map[string]any{"login": "reviewer"},
			"created_at": baseT.Add(time.Minute).Format(time.RFC3339),
			"updated_at": baseT.Add(time.Minute).Format(time.RFC3339),
		}}
	)

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 101, "login": "octocat", "name": "Mona Octocat"})
		case r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":     42,
				"title":      "Guard nil context",
				"state":      "open",
				"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42",
				"user":       map[string]any{"login": "octocat"},
				"created_at": baseT.Format(time.RFC3339),
				"updated_at": baseT.Add(5 * time.Minute).Format(time.RFC3339),
				"head":       map[string]any{"ref": "fix/ctx", "sha": "abc1234"},
				"base":       map[string]any{"ref": "main", "sha": "0000000"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/42/comments/8001/replies":
			var req struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			// Intentionally omit "#discussion_r" in html_url to verify IsReviewComment deduplication
			// works even on GitHub Enterprise URLs without "#discussion_r"!
			created := map[string]any{
				"id":         8002,
				"path":       "internal/server.go",
				"line":       55,
				"body":       req.Body,
				"html_url":   "https://ghe.example.com/prometeucorp/open-litchi/pull/42#r8002",
				"user":       map[string]any{"login": "octocat", "name": "Mona Octocat"},
				"created_at": baseT.Add(2 * time.Minute).Format(time.RFC3339),
				"updated_at": baseT.Add(2 * time.Minute).Format(time.RFC3339),
			}
			mu.Lock()
			reviewComments = append(reviewComments, created)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(created)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/prometeucorp/open-litchi/issues/42/comments":
			var req struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			created := map[string]any{
				"id":         9001,
				"body":       req.Body,
				"html_url":   "https://github.com/prometeucorp/open-litchi/pull/42#issuecomment-9001",
				"user":       map[string]any{"login": "octocat", "name": "Mona Octocat"},
				"created_at": baseT.Add(3 * time.Minute).Format(time.RFC3339),
				"updated_at": baseT.Add(3 * time.Minute).Format(time.RFC3339),
			}
			mu.Lock()
			issueComments = append(issueComments, created)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(created)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/prometeucorp/open-litchi/issues/42/comments":
			mu.Lock()
			cp := append([]map[string]any(nil), issueComments...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/42/comments":
			mu.Lock()
			cp := append([]map[string]any(nil), reviewComments...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/42/reviews":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_runs": []any{}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/status"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "", "statuses": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghSrv.Close()

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	ghCli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     ghSrv.Client(),
		DefaultAPIBase: ghSrv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})
	fakeSlack := filepath.Join(tmpDir, "slackcli")
	_ = os.WriteFile(fakeSlack, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	sCli := brainslack.NewClient()
	sCli.BinaryPath = fakeSlack

	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:     tmpDir + "/brain",
		SlackClient:  sCli,
		GitHubClient: ghCli,
		AgentRunner:  &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	ctx := context.Background()

	_, _ = mod.Store().UpsertGitHubAccountConfig(ctx, brainstore.GitHubAccountConfig{
		Profile:    "github:octocat",
		Login:      "octocat",
		APIBase:    ghSrv.URL,
		AuthSource: "vault",
		Enabled:    false,
	})

	seeded, err := mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:         brainstore.ThreadSourceGitHub,
		Profile:        "github:octocat",
		ChannelID:      "prometeucorp/open-litchi",
		ChannelName:    "open-litchi#42",
		ChannelKind:    brainstore.ChannelKindGitHubPR,
		ThreadTS:       "pr:42",
		IsActualThread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName: "prometeucorp/open-litchi",
			SubjectType:  "PullRequest",
			Number:       42,
			State:        "open",
		},
	})
	if err != nil {
		t.Fatalf("seed PR #42: %v", err)
	}

	// 1. Reply to inline review comment 8001 via REST endpoint (which immediately hydrates).
	reqInline := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/threads/"+seeded.Thread.ID+"/github/comment",
		bytes.NewReader([]byte(`{"body":"Guarded nil context in server.go!","in_reply_to_comment_id":8001}`)),
	)
	reqInline.Header.Set("Content-Type", "application/json")
	recInline := httptest.NewRecorder()
	h.Handler().ServeHTTP(recInline, reqInline)
	if recInline.Code != http.StatusOK {
		t.Fatalf("POST inline reply failed: %d %s", recInline.Code, recInline.Body.String())
	}

	// 2. Approve a workflow github_comment action via Oversee approve endpoint, then hydrate!
	act, err := mod.Store().InsertActionItem(ctx, brainstore.ActionItem{
		ThreadID: seeded.Thread.ID,
		Kind:     brainstore.ActionKindGitHubComment,
		Status:   brainstore.ActionStatusPendingOversee,
		Title:    "Workflow PR comment",
		Payload:  map[string]any{"text": "All unit tests green now."},
	})
	if err != nil {
		t.Fatalf("insert github_comment action: %v", err)
	}
	reqApprove := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/brain/actions/"+act.ID+"/approve",
		bytes.NewReader([]byte(`{}`)),
	)
	reqApprove.Header.Set("Content-Type", "application/json")
	recApprove := httptest.NewRecorder()
	h.Handler().ServeHTTP(recApprove, reqApprove)
	if recApprove.Code != http.StatusOK {
		t.Fatalf("approve github_comment failed: %d %s", recApprove.Code, recApprove.Body.String())
	}

	reqHydrate := httptest.NewRequest(http.MethodPost, "/api/v1/brain/threads/"+seeded.Thread.ID+"/hydrate", nil)
	recHydrate := httptest.NewRecorder()
	h.Handler().ServeHTTP(recHydrate, reqHydrate)
	if recHydrate.Code != http.StatusOK {
		t.Fatalf("POST /hydrate failed: %d %s", recHydrate.Code, recHydrate.Body.String())
	}

	_, finalMsgs, err := mod.Store().GetThreadDetail(ctx, seeded.Thread.ID)
	if err != nil {
		t.Fatalf("GetThreadDetail: %v", err)
	}
	// Expect exact 4 messages: 1 PR opened + 1 reviewer inline comment (8001) + 1 inline reply (8002) + 1 workflow comment (9001).
	if len(finalMsgs) != 4 {
		t.Fatalf("expected 4 deduplicated messages (zero duplicates!), got %d: %+v", len(finalMsgs), finalMsgs)
	}
}

func TestMarkAllThreadsReadSyncsGitHubNotificationsAndSearchPreservesNotificationID(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	baseT := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	var (
		mu               sync.Mutex
		markedNotifIDs   []string
		emitNotifs       = true
		pr88UpdatedAt    = baseT.Add(2 * time.Minute)
		pr88ExtraComment = false
	)

	var srvURL string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		withNotifs := emitNotifs
		upd88 := pr88UpdatedAt
		extra88 := pr88ExtraComment
		mu.Unlock()

		switch {
		case r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 101, "login": "octocat", "name": "Mona Octocat"})
		case r.URL.Path == "/notifications":
			if !withNotifs {
				_ = json.NewEncoder(w).Encode([]any{})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         "notif_pr_88",
					"unread":     true,
					"reason":     "review_requested",
					"updated_at": upd88.Format(time.RFC3339),
					"repository": map[string]any{"full_name": "prometeucorp/open-litchi"},
					"subject": map[string]any{
						"title": "Preserve notif ID",
						"url":   srvURL + "/repos/prometeucorp/open-litchi/pulls/88",
						"type":  "PullRequest",
					},
				},
				{
					"id":         "notif_issue_89",
					"unread":     true,
					"reason":     "mention",
					"updated_at": baseT.Add(3 * time.Minute).Format(time.RFC3339),
					"repository": map[string]any{"full_name": "prometeucorp/open-litchi"},
					"subject": map[string]any{
						"title": "Unread issue for read-all",
						"url":   srvURL + "/repos/prometeucorp/open-litchi/issues/89",
						"type":  "Issue",
					},
				},
			})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/notifications/threads/"):
			id := strings.TrimPrefix(r.URL.Path, "/notifications/threads/")
			mu.Lock()
			markedNotifIDs = append(markedNotifIDs, id)
			mu.Unlock()
			w.WriteHeader(http.StatusResetContent)
		case r.URL.Path == "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "author:octocat") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"number":         88,
						"title":          "Preserve notif ID",
						"state":          "open",
						"html_url":       "https://github.com/prometeucorp/open-litchi/pull/88",
						"repository_url": srvURL + "/repos/prometeucorp/open-litchi",
						"user":           map[string]any{"login": "octocat"},
						"created_at":     baseT.Format(time.RFC3339),
						"updated_at":     upd88.Format(time.RFC3339),
						"pull_request":   map[string]any{"html_url": "https://github.com/prometeucorp/open-litchi/pull/88"},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/88":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":     88,
				"title":      "Preserve notif ID",
				"state":      "open",
				"html_url":   "https://github.com/prometeucorp/open-litchi/pull/88",
				"user":       map[string]any{"login": "alice"},
				"created_at": baseT.Format(time.RFC3339),
				"updated_at": upd88.Format(time.RFC3339),
				"head":       map[string]any{"ref": "fix/notif", "sha": "sha88", "repo": map[string]any{"full_name": "prometeucorp/open-litchi"}},
				"base":       map[string]any{"ref": "main", "sha": "0000", "repo": map[string]any{"full_name": "prometeucorp/open-litchi"}},
			})
		case r.URL.Path == "/repos/prometeucorp/open-litchi/issues/88/comments":
			var comments []map[string]any
			if extra88 {
				comments = append(comments, map[string]any{
					"id":         8801,
					"body":       "New comment discovered via Search",
					"user":       map[string]any{"login": "alice"},
					"created_at": upd88.Format(time.RFC3339),
					"updated_at": upd88.Format(time.RFC3339),
				})
			}
			_ = json.NewEncoder(w).Encode(comments)
		case r.URL.Path == "/repos/prometeucorp/open-litchi/issues/89":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":     89,
				"title":      "Unread issue for read-all",
				"body":       "Ping @octocat",
				"state":      "open",
				"html_url":   "https://github.com/prometeucorp/open-litchi/issues/89",
				"user":       map[string]any{"login": "bob"},
				"created_at": baseT.Format(time.RFC3339),
				"updated_at": baseT.Add(3 * time.Minute).Format(time.RFC3339),
			})
		case r.URL.Path == "/repos/prometeucorp/open-litchi/issues/89/comments",
			r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/88/reviews",
			r.URL.Path == "/repos/prometeucorp/open-litchi/pulls/88/comments",
			r.URL.Path == "/users/octocat/events":
			_ = json.NewEncoder(w).Encode([]any{})
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_runs": []any{}})
		case strings.HasSuffix(r.URL.Path, "/status"):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "", "statuses": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghSrv.Close()
	srvURL = ghSrv.URL

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		BrainEnabled:      true,
		IdleSweepInterval: -1,
	})
	defer h.Close()

	ghCli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     ghSrv.Client(),
		DefaultAPIBase: ghSrv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})
	fakeSlack := filepath.Join(tmpDir, "slackcli")
	_ = os.WriteFile(fakeSlack, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	sCli := brainslack.NewClient()
	sCli.BinaryPath = fakeSlack

	mod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir:     tmpDir + "/brain",
		SlackClient:  sCli,
		GitHubClient: ghCli,
		AgentRunner:  &agents.Runner{DisableHostPath: true},
	})
	if err != nil {
		t.Fatalf("attach brain server: %v", err)
	}
	ctx := context.Background()

	// Configure primary account with MarkReadOnGitHub=true and a second profile with MarkReadOnGitHub=false.
	cfgMain := brainstore.DefaultGitHubAccountConfig("github:octocat", "octocat", "Mona")
	cfgMain.APIBase = ghSrv.URL
	cfgMain.AuthSource = "vault"
	cfgMain.MarkReadOnGitHub = true
	_, _ = mod.Store().UpsertGitHubAccountConfig(ctx, cfgMain)

	cfgNoMark := brainstore.DefaultGitHubAccountConfig("github:nomark", "nomark", "NoMark")
	cfgNoMark.APIBase = ghSrv.URL
	cfgNoMark.AuthSource = "vault"
	cfgNoMark.MarkReadOnGitHub = false
	_, _ = mod.Store().UpsertGitHubAccountConfig(ctx, cfgNoMark)

	// Seed an unread thread on github:nomark (must NOT call MarkNotificationThreadRead).
	_, _ = mod.Store().UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         "github:nomark",
		ChannelID:       "prometeucorp/open-litchi",
		ChannelName:     "open-litchi#99",
		ChannelKind:     brainstore.ChannelKindGitHubIssue,
		ThreadTS:        "issue:99",
		IsActualThread:  true,
		IncrementUnread: true,
		GitHub: &brainstore.GitHubThreadMeta{
			RepoFullName:   "prometeucorp/open-litchi",
			SubjectType:    "Issue",
			Number:         99,
			NotificationID: "notif_should_not_sync",
		},
		Messages: []brainstore.ThreadMessage{{
			MessageTS:    brainstore.FormatGitHubEventTS(baseT, "gh:issue:99"),
			ThreadTS:     "issue:99",
			AuthorID:     "alice",
			RenderedText: "Unread on nomark profile",
		}},
	})

	// Poll 1: ingest PR #88 (notif_pr_88) and Issue #89 (notif_issue_89) via Notifications.
	if _, err := mod.GitHubManager().ForceSync(ctx, "github:octocat"); err != nil {
		t.Fatalf("ForceSync 1: %v", err)
	}

	// Poll 2: /notifications returns empty while /search/issues updates PR #88 with a new comment!
	// NotificationID ("notif_pr_88") MUST survive in SQLite.
	mu.Lock()
	emitNotifs = false
	pr88ExtraComment = true
	pr88UpdatedAt = baseT.Add(10 * time.Minute)
	mu.Unlock()
	if _, err := mod.GitHubManager().ForceSync(ctx, "github:octocat"); err != nil {
		t.Fatalf("ForceSync 2 (search update): %v", err)
	}

	// Slack-scoped read-all MUST NOT mark GitHub notifications read.
	reqSlackReadAll := httptest.NewRequest(http.MethodPost, "/api/v1/brain/threads/read-all", bytes.NewReader([]byte(`{"source":"slack"}`)))
	reqSlackReadAll.Header.Set("Content-Type", "application/json")
	recSlackReadAll := httptest.NewRecorder()
	h.Handler().ServeHTTP(recSlackReadAll, reqSlackReadAll)
	if recSlackReadAll.Code != http.StatusOK {
		t.Fatalf("read-all slack failed: %d %s", recSlackReadAll.Code, recSlackReadAll.Body.String())
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(markedNotifIDs) != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 GitHub notifications marked read on source=slack read-all, got %+v", markedNotifIDs)
	}
	mu.Unlock()

	// Global/GitHub read-all MUST call MarkNotificationThreadRead for BOTH notif_pr_88 (preserved across Search!)
	// and notif_issue_89, while excluding notif_should_not_sync (MarkReadOnGitHub=false)!
	reqGHReadAll := httptest.NewRequest(http.MethodPost, "/api/v1/brain/threads/read-all", bytes.NewReader([]byte(`{"source":"github"}`)))
	reqGHReadAll.Header.Set("Content-Type", "application/json")
	recGHReadAll := httptest.NewRecorder()
	h.Handler().ServeHTTP(recGHReadAll, reqGHReadAll)
	if recGHReadAll.Code != http.StatusOK {
		t.Fatalf("read-all github failed: %d %s", recGHReadAll.Code, recGHReadAll.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := append([]string(nil), markedNotifIDs...)
		mu.Unlock()
		if len(got) >= 2 {
			seen := make(map[string]bool, len(got))
			for _, id := range got {
				seen[id] = true
			}
			if !seen["notif_pr_88"] || !seen["notif_issue_89"] || seen["notif_should_not_sync"] || len(got) != 2 {
				t.Fatalf("expected exact marked notifications [notif_pr_88, notif_issue_89], got %+v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for MarkAllThreadsRead GitHub sync, got %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
