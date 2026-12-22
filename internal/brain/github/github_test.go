package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

func openTestStore(t *testing.T) *brainstore.Store {
	t.Helper()
	base, err := l1store.Open(":memory:")
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })

	bs, err := brainstore.New(base)
	if err != nil {
		t.Fatalf("new brain store: %v", err)
	}
	return bs
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestRedactSecretsAndResolveToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	raw := "failed with token ghp_1234567890abcdef and pat github_pat_ABCDEFGHIJKLMNOP1234"
	redacted := braingithub.RedactSecrets(raw)
	if strings.Contains(redacted, "ghp_1234567890abcdef") || strings.Contains(redacted, "github_pat_ABCDEFGHIJKLMNOP1234") {
		t.Fatalf("expected tokens redacted, got: %s", redacted)
	}
	if strings.Count(redacted, "[REDACTED_GITHUB_TOKEN]") != 2 {
		t.Fatalf("expected 2 redaction placeholders, got: %s", redacted)
	}

	// Create a fake `gh` CLI script in temp dir.
	tmpDir := t.TempDir()
	fakeGH := filepath.Join(tmpDir, "gh")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"gh version 2.65.0\"; exit 0; fi\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"token\" ]; then echo \"gho_fromfakecli123456\"; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(fakeGH, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	vaultSecret := "ghp_fromvault987654321"
	cli := braingithub.NewClient(braingithub.ClientOptions{
		GHBinary: fakeGH,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" && vaultSecret != "" {
				return vaultSecret, true
			}
			return "", false
		},
	})

	ctx := context.Background()
	info := cli.DetectCLI(ctx)
	if !info.Installed || !info.LoggedIn || !strings.Contains(info.Version, "2.65.0") {
		t.Fatalf("unexpected DetectCLI info: %+v", info)
	}
	if !cli.HasVaultToken(ctx) {
		t.Fatalf("expected HasVaultToken=true")
	}

	// "auto" prefers vault when configured.
	tok, src, err := cli.ResolveToken(ctx, "auto")
	if err != nil || src != "vault" || tok != vaultSecret {
		t.Fatalf("expected auto->vault, got tok=%q src=%q err=%v", tok, src, err)
	}

	// "gh_cli" explicitly uses gh CLI token.
	tok, src, err = cli.ResolveToken(ctx, "gh_cli")
	if err != nil || src != "gh_cli" || tok != "gho_fromfakecli123456" {
		t.Fatalf("expected gh_cli token, got tok=%q src=%q err=%v", tok, src, err)
	}

	// Without vault and without gh CLI, auto returns ErrNoGitHubCredentials.
	vaultSecret = ""
	cliNoAuth := braingithub.NewClient(braingithub.ClientOptions{
		GHBinary: filepath.Join(tmpDir, "nonexistent-gh"),
	})
	if _, _, err := cliNoAuth.ResolveToken(ctx, "auto"); !errors.Is(err, braingithub.ErrNoGitHubCredentials) {
		t.Fatalf("expected ErrNoGitHubCredentials, got %v", err)
	}
}

func TestClientCombinedCIDeduplicationAndComments(t *testing.T) {
	var replyAttempts atomic.Int32
	var markedNotifID atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/commits/sha_rerun_green/check-runs":
			// First run failed at 10:00, re-run of same check name succeeded at 10:05 -> must deduplicate to success!
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 2,
				"check_runs": []map[string]any{
					{
						"id":           1,
						"name":         "unit-tests",
						"status":       "completed",
						"conclusion":   "failure",
						"completed_at": "2026-06-01T10:00:00Z",
						"html_url":     "https://github.com/acme/app/runs/1",
					},
					{
						"id":           2,
						"name":         "unit-tests",
						"status":       "completed",
						"conclusion":   "success",
						"completed_at": "2026-06-01T10:05:00Z",
						"html_url":     "https://github.com/acme/app/runs/2",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/commits/sha_rerun_green/status":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"state": "success",
				"statuses": []map[string]any{
					{
						"context":    "vercel/preview",
						"state":      "success",
						"target_url": "https://vercel.app/1",
						"updated_at": "2026-06-01T10:06:00Z",
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls/10/comments/555/replies":
			n := replyAttempts.Add(1)
			if n == 1 {
				writeJSONResp(w, http.StatusCreated, map[string]any{
					"id":         901,
					"body":       "Fixed inline!",
					"html_url":   "https://github.com/acme/app/pull/10#discussion_r901",
					"user":       map[string]any{"login": "gusdev"},
					"created_at": "2026-06-01T10:10:00Z",
				})
				return
			}
			// Simulate rejected inline reply on 2nd call to verify fallback to issue comment.
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/issues/10/comments":
			writeJSONResp(w, http.StatusCreated, map[string]any{
				"id":         902,
				"body":       "Fallback PR comment",
				"html_url":   "https://github.com/acme/app/pull/10#issuecomment-902",
				"user":       map[string]any{"login": "gusdev"},
				"created_at": "2026-06-01T10:11:00Z",
			})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/notifications/threads/"):
			markedNotifID.Store(strings.TrimPrefix(r.URL.Path, "/notifications/threads/"))
			w.WriteHeader(http.StatusResetContent)
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_validtoken123456", true
			}
			return "", false
		},
	})

	ctx := context.Background()
	ci, err := cli.GetCombinedCIStatus(ctx, srv.URL, "vault", "acme", "app", "sha_rerun_green")
	if err != nil {
		t.Fatalf("GetCombinedCIStatus: %v", err)
	}
	if ci.State != "success" || ci.TotalCount != 2 || ci.PassedCount != 2 || len(ci.FailedChecks) != 0 {
		t.Fatalf("expected deduplicated CI success with 2 passed checks, got %+v", ci)
	}

	c1, err := cli.PostComment(ctx, srv.URL, "vault", "acme", "app", 10, "Fixed inline!", 555)
	if err != nil || c1.ID != 901 {
		t.Fatalf("expected inline reply comment 901, got %+v (err=%v)", c1, err)
	}
	c2, err := cli.PostComment(ctx, srv.URL, "vault", "acme", "app", 10, "Fallback PR comment", 555)
	if err != nil || c2.ID != 902 {
		t.Fatalf("expected fallback issue comment 902, got %+v (err=%v)", c2, err)
	}

	if err := cli.MarkNotificationThreadRead(ctx, srv.URL, "vault", "notif_777"); err != nil {
		t.Fatalf("MarkNotificationThreadRead: %v", err)
	}
	if got, _ := markedNotifID.Load().(string); got != "notif_777" {
		t.Fatalf("expected notif_777 marked read, got %q", got)
	}
}

type upsertEvent struct {
	threadID string
	threadTS string
	kind     string
	stage    string
	removed  []string
	msgCount int
}

func TestManagerAuthMissingAndAutoDiscovery(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	ctx := context.Background()
	bs := openTestStore(t)

	var token atomic.Value
	token.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer ghp_secretgoodtoken999" {
			writeJSONResp(w, http.StatusUnauthorized, map[string]any{
				"message": "Bad credentials for ghp_leakedtoken12345678",
			})
			return
		}
		switch r.URL.Path {
		case "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"id":    10,
				"login": "gusdev",
				"name":  "Gustavo B",
			})
		case "/notifications":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/search/issues":
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		case "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []any{})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "not found"})
		}
	}))
	defer srv.Close()

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		GHBinary:       filepath.Join(t.TempDir(), "missing-gh"),
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				v, _ := token.Load().(string)
				return v, v != ""
			}
			return "", false
		},
	})

	var statusChanges atomic.Int32
	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{
		Store:  bs,
		Client: cli,
		OnStatusChange: func() {
			statusChanges.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Disabled profile reports StateDisabled.
	if st := mgr.RuntimeStatus("github"); st.State != braingithub.StateDisabled {
		t.Fatalf("expected StateDisabled before config, got %+v", st)
	}

	// Save enabled account with blank Login/Name and NO credentials yet.
	cfg := brainstore.DefaultGitHubAccountConfig("github", "", "")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	cfg.PollIntervalSec = 10
	if _, err := bs.UpsertGitHubAccountConfig(ctx, cfg); err != nil {
		t.Fatalf("UpsertGitHubAccountConfig: %v", err)
	}

	if _, err := mgr.ForceSync(ctx, "github"); err == nil {
		t.Fatalf("expected ForceSync error when credentials missing")
	}
	stMissing := mgr.RuntimeStatus("github")
	if stMissing.State != braingithub.StateAuthMissing {
		t.Fatalf("expected StateAuthMissing, got %+v", stMissing)
	}

	// Invalid token (HTTP 401) with embedded token in error message must redact token and set StateAuthMissing.
	token.Store("ghp_wrongtoken00000000")
	if _, err := mgr.ForceSync(ctx, "github"); err == nil || strings.Contains(err.Error(), "ghp_leakedtoken") {
		t.Fatalf("expected redacted HTTP 401 error, got %v", err)
	}
	st401 := mgr.RuntimeStatus("github")
	if st401.State != braingithub.StateAuthMissing || strings.Contains(st401.LastError, "ghp_leakedtoken") {
		t.Fatalf("expected StateAuthMissing with redacted LastError, got %+v", st401)
	}

	// Supply valid token -> Reconcile starts background worker, discovers Login & Name, and transitions to StateConnected.
	token.Store("ghp_secretgoodtoken999")
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.RuntimeStatus("github")
		if st.State == braingithub.StateConnected && st.PollsCompleted >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	stConn := mgr.RuntimeStatus("github")
	if stConn.State != braingithub.StateConnected || stConn.Login != "gusdev" || stConn.ResolvedAuth != "vault" || stConn.LastError != "" {
		t.Fatalf("expected StateConnected for gusdev via vault, got %+v", stConn)
	}
	if statusChanges.Load() == 0 {
		t.Fatalf("expected OnStatusChange callbacks to fire")
	}

	persisted, err := bs.GetGitHubAccountConfig(ctx, "github")
	if err != nil || persisted.Login != "gusdev" || persisted.Name != "Gustavo B" {
		t.Fatalf("expected discovered Login & Name persisted in SQLite, got %+v (err=%v)", persisted, err)
	}

	// Disable account and Reconcile -> stops worker and returns StateDisabled.
	persisted.Enabled = false
	if _, err := bs.UpsertGitHubAccountConfig(ctx, *persisted); err != nil {
		t.Fatalf("disable account: %v", err)
	}
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile after disable: %v", err)
	}
	if st := mgr.RuntimeStatus("github"); st.State != braingithub.StateDisabled {
		t.Fatalf("expected StateDisabled after disabling account, got %+v", st)
	}
}

func TestManagerFullHydrationWatermarkCachingStageSemanticsAndBranchMerge(t *testing.T) {
	ctx := context.Background()
	bs := openTestStore(t)

	baseTime := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)

	var (
		mu sync.Mutex

		// PR #101: Authored by gusdev, terminal CI "success" on Poll 1 -> tests watermark cache hit on Poll 2!
		pr101UpdatedAt = baseTime.Add(5 * time.Minute)
		pr101GetCalls  atomic.Int32
		pr101SubCalls  atomic.Int32

		// PR #202: Review-requested on gusdev, CI starts as "pending" on Poll 1, transitions to "failure" on Poll 2
		// WITHOUT bumping pr202UpdatedAt -> tests pending-CI recheck & stage="hydrated"!
		// Then on Poll 4, pr202UpdatedAt bumps with a new CHANGES_REQUESTED review + inline diff comment!
		pr202UpdatedAt      = baseTime.Add(10 * time.Minute)
		pr202CIState        = "pending"
		pr202ExtraReview    = false
		pr202CommentCalls   atomic.Int32
		pr202CheckRunsCalls atomic.Int32

		// Active branch `feat/fast-index` in `acme/engine`: starts with no open PR on Poll 1,
		// then on Poll 2 an open PR #303 exists for `feat/fast-index` -> merges branch:feat/fast-index into pr:303!
		branchOpenPRExists = false
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		p101Upd := pr101UpdatedAt
		p202Upd := pr202UpdatedAt
		p202CI := pr202CIState
		p202Rev := pr202ExtraReview
		hasBranchPR := branchOpenPRExists
		mu.Unlock()

		switch {
		case r.URL.Path == "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"id":    1,
				"login": "gusdev",
				"name":  "Gustavo",
			})

		case r.URL.Path == "/notifications":
			// Include:
			// 1. Unread notification for Issue #55 in acme/engine (allowed)
			// 2. Read notification for PR #101 in acme/engine
			// 3. Unread notification in acme/ignored-repo (must be excluded by IgnoredRepos!)
			// 4. Unread notification in otherorg/outside (must be excluded by WatchedRepos!)
			notifs := []map[string]any{
				{
					"id":         "notif_issue_55",
					"unread":     true,
					"reason":     "mention",
					"updated_at": baseTime.Add(4 * time.Minute),
					"repository": map[string]any{"full_name": "acme/engine"},
					"subject": map[string]any{
						"title": "Panic on nil cursor",
						"url":   srvURL + "/repos/acme/engine/issues/55",
						"type":  "Issue",
					},
				},
				{
					"id":         "notif_ignored",
					"unread":     true,
					"reason":     "mention",
					"updated_at": baseTime.Add(4 * time.Minute),
					"repository": map[string]any{"full_name": "acme/ignored-repo"},
					"subject": map[string]any{
						"title": "Noise",
						"url":   srvURL + "/repos/acme/ignored-repo/issues/1",
						"type":  "Issue",
					},
				},
				{
					"id":         "notif_outside",
					"unread":     true,
					"reason":     "mention",
					"updated_at": baseTime.Add(4 * time.Minute),
					"repository": map[string]any{"full_name": "otherorg/outside"},
					"subject": map[string]any{
						"title": "Outside",
						"url":   srvURL + "/repos/otherorg/outside/pulls/9",
						"type":  "PullRequest",
					},
				},
			}
			if r.URL.Query().Get("all") == "true" {
				notifs = append(notifs, map[string]any{
					"id":         "notif_pr_101_read",
					"unread":     false,
					"reason":     "author",
					"updated_at": p101Upd,
					"repository": map[string]any{"full_name": "acme/engine"},
					"subject": map[string]any{
						"title": "Optimize WAL checkpoint",
						"url":   srvURL + "/repos/acme/engine/pulls/101",
						"type":  "PullRequest",
					},
				})
			}
			writeJSONResp(w, http.StatusOK, notifs)

		case r.URL.Path == "/search/issues":
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "author:gusdev"):
				items := []map[string]any{
					{
						"number":         101,
						"title":          "Optimize WAL checkpoint",
						"state":          "open",
						"html_url":       "https://github.com/acme/engine/pull/101",
						"repository_url": srvURL + "/repos/acme/engine",
						"user":           map[string]any{"login": "gusdev"},
						"created_at":     baseTime,
						"updated_at":     p101Upd,
						"pull_request":   map[string]any{"html_url": "https://github.com/acme/engine/pull/101"},
					},
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": items})

			case strings.Contains(q, "review-requested:gusdev"):
				items := []map[string]any{
					{
						"number":         202,
						"title":          "Add Raft snapshot streaming",
						"state":          "open",
						"html_url":       "https://github.com/acme/engine/pull/202",
						"repository_url": srvURL + "/repos/acme/engine",
						"user":           map[string]any{"login": "teammate"},
						"created_at":     baseTime.Add(1 * time.Minute),
						"updated_at":     p202Upd,
						"pull_request":   map[string]any{"html_url": "https://github.com/acme/engine/pull/202"},
					},
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": items})

			default:
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
			}

		// Issue #55
		case r.URL.Path == "/repos/acme/engine/issues/55":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     55,
				"title":      "Panic on nil cursor",
				"body":       "Hey @gusdev can you take a look at this stacktrace?",
				"state":      "open",
				"html_url":   "https://github.com/acme/engine/issues/55",
				"user":       map[string]any{"login": "reporter", "name": "Reporter"},
				"created_at": baseTime.Add(2 * time.Minute),
				"updated_at": baseTime.Add(4 * time.Minute),
			})
		case r.URL.Path == "/repos/acme/engine/issues/55/comments":
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":         5501,
					"body":       "Reproduced on v2.1.0",
					"html_url":   "https://github.com/acme/engine/issues/55#issuecomment-5501",
					"user":       map[string]any{"login": "ci-bot", "type": "Bot"},
					"created_at": baseTime.Add(3 * time.Minute),
					"updated_at": baseTime.Add(3 * time.Minute),
				},
			})

		// PR #101 (terminal green CI)
		case r.URL.Path == "/repos/acme/engine/pulls/101":
			pr101GetCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     101,
				"title":      "Optimize WAL checkpoint",
				"body":       "Reduces tail write latency by 40%.",
				"state":      "open",
				"html_url":   "https://github.com/acme/engine/pull/101",
				"user":       map[string]any{"login": "gusdev", "name": "Gustavo"},
				"created_at": baseTime,
				"updated_at": p101Upd,
				"head":       map[string]any{"ref": "perf/wal", "sha": "aaaa1111bbbb2222"},
				"base":       map[string]any{"ref": "main", "sha": "00001111"},
			})
		case r.URL.Path == "/repos/acme/engine/issues/101/comments":
			pr101SubCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/engine/pulls/101/reviews":
			pr101SubCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":           10101,
					"body":         "",
					"state":        "COMMENTED", // Empty COMMENTED review must be skipped!
					"user":         map[string]any{"login": "bob"},
					"submitted_at": baseTime.Add(2 * time.Minute),
				},
				{
					"id":           10102,
					"body":         "LGTM, clean benchmark numbers!",
					"state":        "APPROVED",
					"user":         map[string]any{"login": "bob", "name": "Bob"},
					"submitted_at": baseTime.Add(3 * time.Minute),
				},
			})
		case r.URL.Path == "/repos/acme/engine/pulls/101/comments":
			pr101SubCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/engine/commits/aaaa1111bbbb2222/check-runs":
			pr101SubCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 2,
				"check_runs": []map[string]any{
					{
						"id":           11,
						"name":         "go-test",
						"status":       "completed",
						"conclusion":   "success",
						"completed_at": baseTime.Add(4 * time.Minute),
					},
					{
						"id":           12,
						"name":         "lint",
						"status":       "completed",
						"conclusion":   "success",
						"completed_at": baseTime.Add(4 * time.Minute),
					},
				},
			})
		case r.URL.Path == "/repos/acme/engine/commits/aaaa1111bbbb2222/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "success", "statuses": []any{}})

		// PR #202 (pending CI -> failure CI -> new review + inline diff comment)
		case r.URL.Path == "/repos/acme/engine/pulls/202":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     202,
				"title":      "Add Raft snapshot streaming",
				"body":       "Streams chunks over gRPC.",
				"state":      "open",
				"html_url":   "https://github.com/acme/engine/pull/202",
				"user":       map[string]any{"login": "teammate", "name": "Teammate"},
				"created_at": baseTime.Add(1 * time.Minute),
				"updated_at": p202Upd,
				"head":       map[string]any{"ref": "feat/raft-stream", "sha": "cccc3333dddd4444"},
				"base":       map[string]any{"ref": "main", "sha": "00001111"},
			})
		case r.URL.Path == "/repos/acme/engine/issues/202/comments":
			pr202CommentCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/engine/pulls/202/reviews":
			var revs []map[string]any
			if p202Rev {
				revs = append(revs, map[string]any{
					"id":           20201,
					"body":         "Chunk checksum must be verified before commit.",
					"state":        "CHANGES_REQUESTED",
					"user":         map[string]any{"login": "alice", "name": "Alice"},
					"submitted_at": baseTime.Add(20 * time.Minute),
				})
			}
			writeJSONResp(w, http.StatusOK, revs)
		case r.URL.Path == "/repos/acme/engine/pulls/202/comments":
			var rcs []map[string]any
			if p202Rev {
				hunkLines := strings.Join([]string{
					"@@ -40,8 +40,10 @@ func applySnapshot() {",
					" line1",
					" line2",
					" line3",
					" line4",
					" line5",
					"-oldWrite(buf)",
					"+streamWrite(buf) // missing crc32 check",
				}, "\n")
				rcs = append(rcs, map[string]any{
					"id":         20299,
					"path":       "internal/raft/snapshot.go",
					"line":       47,
					"diff_hunk":  hunkLines,
					"body":       "Verify CRC32 here before flushing to disk.",
					"html_url":   "https://github.com/acme/engine/pull/202#discussion_r20299",
					"user":       map[string]any{"login": "alice", "name": "Alice"},
					"created_at": baseTime.Add(20*time.Minute + 5*time.Second),
					"updated_at": baseTime.Add(20*time.Minute + 5*time.Second),
				})
			}
			writeJSONResp(w, http.StatusOK, rcs)
		case r.URL.Path == "/repos/acme/engine/commits/cccc3333dddd4444/check-runs":
			pr202CheckRunsCalls.Add(1)
			if p202CI == "pending" {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"total_count": 1,
					"check_runs": []map[string]any{
						{
							"id":         21,
							"name":       "race-detector",
							"status":     "in_progress",
							"conclusion": "",
						},
					},
				})
			} else {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"total_count": 2,
					"check_runs": []map[string]any{
						{
							"id":           21,
							"name":         "race-detector",
							"status":       "completed",
							"conclusion":   "failure",
							"html_url":     "https://github.com/acme/engine/runs/21",
							"completed_at": baseTime.Add(12 * time.Minute),
							"output": map[string]any{
								"title":   "DATA RACE in streamWrite",
								"summary": "Write at 0x00c00012 by goroutine 18",
							},
						},
						{
							"id":           22,
							"name":         "build",
							"status":       "completed",
							"conclusion":   "success",
							"completed_at": baseTime.Add(11 * time.Minute),
						},
					},
				})
			}
		case r.URL.Path == "/repos/acme/engine/commits/cccc3333dddd4444/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": p202CI, "statuses": []any{}})

		// User events & active branch `feat/fast-index`
		case r.URL.Path == "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					// Default branch main -> must be skipped!
					"id":         "ev_main",
					"type":       "PushEvent",
					"created_at": baseTime.Add(6 * time.Minute),
					"repo":       map[string]any{"name": "acme/engine"},
					"payload":    map[string]any{"ref": "refs/heads/main", "head": "00001111"},
				},
				{
					// Deleted branch -> must be skipped!
					"id":         "ev_deleted",
					"type":       "PushEvent",
					"created_at": baseTime.Add(6 * time.Minute),
					"repo":       map[string]any{"name": "acme/engine"},
					"payload":    map[string]any{"ref": "refs/heads/old-spike", "deleted": true},
				},
				{
					// Active feature branch with slash in name!
					"id":         "ev_feat",
					"type":       "PushEvent",
					"created_at": baseTime.Add(7 * time.Minute),
					"repo":       map[string]any{"name": "acme/engine"},
					"payload":    map[string]any{"ref": "refs/heads/feat/fast-index", "head": "eeee5555ffff6666"},
				},
			})

		case r.URL.Path == "/repos/acme/engine":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"default_branch": "main",
				"html_url":       "https://github.com/acme/engine",
			})

		case r.URL.Path == "/repos/acme/engine/branches/feat/fast-index":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"name": "feat/fast-index",
				"commit": map[string]any{
					"sha":      "eeee5555ffff6666",
					"html_url": "https://github.com/acme/engine/commit/eeee5555ffff6666",
					"author":   map[string]any{"login": "gusdev"},
					"commit": map[string]any{
						"message": "Implement B-tree prefix compression",
						"author": map[string]any{
							"name": "Gustavo",
							"date": baseTime.Add(7 * time.Minute),
						},
					},
				},
			})
		case r.URL.Path == "/repos/acme/engine/commits/eeee5555ffff6666/check-runs":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{
					{
						"id":           31,
						"name":         "bench-compile",
						"status":       "completed",
						"conclusion":   "success",
						"completed_at": baseTime.Add(8 * time.Minute),
					},
				},
			})
		case r.URL.Path == "/repos/acme/engine/commits/eeee5555ffff6666/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "success", "statuses": []any{}})

		case r.URL.Path == "/repos/acme/engine/pulls" && r.URL.Query().Get("head") == "acme:feat/fast-index":
			if !hasBranchPR {
				writeJSONResp(w, http.StatusOK, []any{})
				return
			}
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"number":     303,
					"title":      "Fast B-tree index prefix compression",
					"body":       "Ready for review.",
					"state":      "open",
					"html_url":   "https://github.com/acme/engine/pull/303",
					"user":       map[string]any{"login": "gusdev", "name": "Gustavo"},
					"created_at": baseTime.Add(15 * time.Minute),
					"updated_at": baseTime.Add(15 * time.Minute),
					"head":       map[string]any{"ref": "feat/fast-index", "sha": "eeee5555ffff6666"},
					"base":       map[string]any{"ref": "main", "sha": "00001111"},
				},
			})
		case r.URL.Path == "/repos/acme/engine/pulls/303":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     303,
				"title":      "Fast B-tree index prefix compression",
				"body":       "Ready for review.",
				"state":      "open",
				"html_url":   "https://github.com/acme/engine/pull/303",
				"user":       map[string]any{"login": "gusdev", "name": "Gustavo"},
				"created_at": baseTime.Add(15 * time.Minute),
				"updated_at": baseTime.Add(15 * time.Minute),
				"head":       map[string]any{"ref": "feat/fast-index", "sha": "eeee5555ffff6666"},
				"base":       map[string]any{"ref": "main", "sha": "00001111"},
			})
		case r.URL.Path == "/repos/acme/engine/issues/303/comments",
			r.URL.Path == "/repos/acme/engine/pulls/303/reviews",
			r.URL.Path == "/repos/acme/engine/pulls/303/comments":
			writeJSONResp(w, http.StatusOK, []any{})

		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_testtoken123456789", true
			}
			return "", false
		},
	})

	var eventsMu sync.Mutex
	var events []upsertEvent

	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{
		Store:  bs,
		Client: cli,
		ListProjectRepos: func(_ context.Context) ([]string, error) {
			return []string{"https://github.com/acme/engine.git"}, nil
		},
		OnThreadUpsert: func(th *brainstore.IncomingThread, msgs []brainstore.ThreadMessage, removed []string, stage string) {
			eventsMu.Lock()
			events = append(events, upsertEvent{
				threadID: th.ID,
				threadTS: th.ThreadTS,
				kind:     th.ChannelKind,
				stage:    stage,
				removed:  append([]string(nil), removed...),
				msgCount: len(msgs),
			})
			eventsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	cfg.WatchedRepos = []string{"acme/*"}
	cfg.IgnoredRepos = []string{"acme/ignored-repo"}
	if _, err := bs.UpsertGitHubAccountConfig(ctx, cfg); err != nil {
		t.Fatalf("UpsertGitHubAccountConfig: %v", err)
	}

	// -----------------------------------------------------------------------
	// POLL 1: Initial SyncRecent backfill -> ALL emitted events MUST be stage="sync",
	// and only unread notification (Issue #55) gets UnreadCount > 0!
	// -----------------------------------------------------------------------
	synced1, err := mgr.SyncRecent(ctx, "github:gusdev", 20)
	if err != nil {
		t.Fatalf("SyncRecent (Poll 1): %v", err)
	}
	if synced1 != 4 {
		t.Fatalf("expected 4 threads synced on Poll 1 (Issue #55, PR #101, PR #202, Branch feat/fast-index), got %d", synced1)
	}

	eventsMu.Lock()
	poll1Events := append([]upsertEvent(nil), events...)
	events = nil
	eventsMu.Unlock()

	if len(poll1Events) != 4 {
		t.Fatalf("expected 4 OnThreadUpsert callbacks on Poll 1, got %+v", poll1Events)
	}
	for _, ev := range poll1Events {
		if ev.stage != "sync" {
			t.Fatalf("expected stage='sync' on initial backfill, got %+v", ev)
		}
	}

	allThreads, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Source: "github"})
	if err != nil || len(allThreads) != 4 {
		t.Fatalf("expected 4 stored github threads, got %d (err=%v)", len(allThreads), err)
	}

	byTS := make(map[string]brainstore.IncomingThread)
	for _, th := range allThreads {
		if th.ChannelID != "acme/engine" {
			t.Fatalf("unexpected repo %s passed WatchedRepos/IgnoredRepos filter", th.ChannelID)
		}
		byTS[th.ThreadTS] = th
	}

	// Verify Issue #55 (unread mention notification -> UnreadCount > 0, MentionsSelf == true)
	iss55 := byTS["issue:55"]
	if iss55.UnreadCount == 0 || !iss55.MentionsSelf || iss55.CaptureReason != "mention" {
		t.Fatalf("expected Issue #55 unread & mentions_self=true, got %+v", iss55)
	}

	// Verify PR #101 (read notification + authored PR -> UnreadCount == 0 on initial sync, Approved + CI success)
	pr101 := byTS["pr:101"]
	if pr101.UnreadCount != 0 {
		t.Fatalf("expected read authored PR #101 to have UnreadCount=0 on initial sync, got %d", pr101.UnreadCount)
	}
	if pr101.GitHub == nil || !pr101.GitHub.IsAuthoredByMe || pr101.GitHub.ReviewDecision != "APPROVED" || pr101.GitHub.CIStatus != "success" {
		t.Fatalf("unexpected PR #101 GitHub meta: %+v", pr101.GitHub)
	}
	_, pr101Msgs, err := bs.GetThreadDetail(ctx, pr101.ID)
	if err != nil || len(pr101Msgs) != 3 {
		// Root opened + 1 APPROVED review (empty COMMENTED skipped!) + 1 CI success = 3 messages.
		t.Fatalf("expected 3 messages on PR #101 (empty COMMENTED review skipped), got %d (err=%v)", len(pr101Msgs), err)
	}
	if pr101Msgs[0].Source != "gh_pr_opened" || !pr101Msgs[0].IsSelf ||
		pr101Msgs[1].Source != "gh_review_approved" || !strings.Contains(pr101Msgs[1].RenderedText, "✅ Approved PR") ||
		pr101Msgs[2].Source != "gh_ci_success" || !strings.Contains(pr101Msgs[2].RenderedText, "✅ CI passed on commit aaaa111 (2 checks)") {
		t.Fatalf("unexpected PR #101 messages: %+v", pr101Msgs)
	}

	// Verify PR #202 (review_requested, CI pending)
	pr202 := byTS["pr:202"]
	if pr202.UnreadCount != 0 || pr202.GitHub == nil || pr202.GitHub.Reason != "review_requested" || pr202.GitHub.CIStatus != "pending" {
		t.Fatalf("unexpected PR #202 state on Poll 1: %+v (gh=%+v)", pr202, pr202.GitHub)
	}

	// Verify Branch thread `branch:feat/fast-index` (and attach a 1:1 workspace before PR #303 opens!)
	brThread := byTS["branch:feat/fast-index"]
	if brThread.ChannelKind != brainstore.ChannelKindGitHubBranch || brThread.ChannelName != "engine@feat/fast-index" {
		t.Fatalf("unexpected branch thread: %+v", brThread)
	}
	if _, err := bs.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
		ThreadID:      brThread.ID,
		ProjectID:     "p_eng",
		ProjectSlug:   "engine",
		EnvironmentID: "env_fast_index",
	}); err != nil {
		t.Fatalf("bind workspace to branch thread: %v", err)
	}

	// -----------------------------------------------------------------------
	// POLL 2: Smart Watermark Caching + Pending CI Recheck + Branch -> PR Merge!
	// - PR #101 has terminal CI "success" and unchanged UpdatedAt -> MUST make 0 GET/sub-endpoint calls!
	// - PR #202 has unchanged UpdatedAt, but CI was "pending" and now finishes as "failure" ->
	//   MUST skip comments/reviews (0 comment calls) while rechecking check-runs (1 call),
	//   appending `gh_ci_failure` with `stage = "hydrated"`!
	// - Branch `feat/fast-index` now has open PR #303 -> merges `branch:feat/fast-index` into `pr:303`!
	// -----------------------------------------------------------------------
	pr101GetCalls.Store(0)
	pr101SubCalls.Store(0)
	pr202CommentCalls.Store(0)
	pr202CheckRunsCalls.Store(0)

	mu.Lock()
	pr202CIState = "failure"
	branchOpenPRExists = true
	mu.Unlock()

	if _, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil {
		t.Fatalf("ForceSync (Poll 2): %v", err)
	}

	if pr101GetCalls.Load() != 0 || pr101SubCalls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for watermark-cached PR #101 with terminal CI, got get=%d sub=%d",
			pr101GetCalls.Load(), pr101SubCalls.Load())
	}
	if pr202CommentCalls.Load() != 0 || pr202CheckRunsCalls.Load() != 1 {
		t.Fatalf("expected PR #202 pending-CI recheck to skip comments (got %d) and call check-runs once (got %d)",
			pr202CommentCalls.Load(), pr202CheckRunsCalls.Load())
	}

	eventsMu.Lock()
	poll2Events := append([]upsertEvent(nil), events...)
	events = nil
	eventsMu.Unlock()

	var sawPR202Hydrated, sawBranchMergedIntoPR303 bool
	for _, ev := range poll2Events {
		if ev.threadTS == "pr:202" && ev.stage == "hydrated" {
			sawPR202Hydrated = true
		}
		if ev.threadTS == "pr:303" && len(ev.removed) == 1 && ev.removed[0] == brThread.ID {
			sawBranchMergedIntoPR303 = true
		}
	}
	if !sawPR202Hydrated {
		t.Fatalf("expected PR #202 CI failure on Poll 2 to emit stage='hydrated', events=%+v", poll2Events)
	}
	if !sawBranchMergedIntoPR303 {
		t.Fatalf("expected branch:feat/fast-index (%s) merged into pr:303 on Poll 2, events=%+v", brThread.ID, poll2Events)
	}

	// Verify PR #202 now has CIStatus="failure", UnreadCount incremented, and rich gh_ci_failure message!
	pr202AfterCI, pr202MsgsAfterCI, err := bs.GetThreadDetail(ctx, pr202.ID)
	if err != nil {
		t.Fatalf("GetThreadDetail PR #202: %v", err)
	}
	if pr202AfterCI.GitHub.CIStatus != "failure" || pr202AfterCI.UnreadCount != 1 {
		t.Fatalf("expected PR #202 CIStatus=failure & UnreadCount=1, got %+v (gh=%+v)", pr202AfterCI, pr202AfterCI.GitHub)
	}
	lastCIMsg := pr202MsgsAfterCI[len(pr202MsgsAfterCI)-1]
	if lastCIMsg.Source != "gh_ci_failure" || lastCIMsg.AuthorID != "github-actions" || !lastCIMsg.IsBot ||
		!strings.Contains(lastCIMsg.RenderedText, "race-detector") ||
		!strings.Contains(lastCIMsg.RenderedText, "DATA RACE in streamWrite") ||
		!strings.Contains(lastCIMsg.RenderedText, "https://github.com/acme/engine/runs/21") {
		t.Fatalf("unexpected gh_ci_failure message: %+v", lastCIMsg)
	}

	// Verify PR #303 absorbed the linked workspace from `branch:feat/fast-index`.
	pr303List, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Query: "Fast B-tree index"})
	if err != nil || len(pr303List) != 1 {
		t.Fatalf("expected PR #303 in store, got %+v (err=%v)", pr303List, err)
	}
	ws303, err := bs.GetThreadWorkspace(ctx, pr303List[0].ID)
	if err != nil || ws303.EnvironmentID != "env_fast_index" {
		t.Fatalf("expected workspace env_fast_index migrated to PR #303, got %+v (err=%v)", ws303, err)
	}

	// -----------------------------------------------------------------------
	// POLL 3: PR #202 now also has terminal CI ("failure") -> 0 check-run calls!
	// -----------------------------------------------------------------------
	pr202CheckRunsCalls.Store(0)
	if _, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil {
		t.Fatalf("ForceSync (Poll 3): %v", err)
	}
	if pr202CheckRunsCalls.Load() != 0 {
		t.Fatalf("expected 0 check-run calls once PR #202 CI reached terminal failure, got %d", pr202CheckRunsCalls.Load())
	}

	// -----------------------------------------------------------------------
	// POLL 4: Reviewer posts CHANGES_REQUESTED review + inline diff comment on PR #202
	// (UpdatedAt advances) -> hydrates review & inline comment with stage="hydrated"!
	// -----------------------------------------------------------------------
	mu.Lock()
	pr202ExtraReview = true
	pr202UpdatedAt = baseTime.Add(21 * time.Minute)
	mu.Unlock()

	if _, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil {
		t.Fatalf("ForceSync (Poll 4): %v", err)
	}

	pr202Final, pr202FinalMsgs, err := bs.GetThreadDetail(ctx, pr202.ID)
	if err != nil {
		t.Fatalf("GetThreadDetail PR #202 after review: %v", err)
	}
	if pr202Final.GitHub.ReviewDecision != "CHANGES_REQUESTED" {
		t.Fatalf("expected ReviewDecision=CHANGES_REQUESTED, got %+v", pr202Final.GitHub)
	}
	var foundReview, foundInline bool
	for _, m := range pr202FinalMsgs {
		if m.Source == "gh_review_changes_requested" && strings.Contains(m.RenderedText, "⚠️ Changes requested") {
			foundReview = true
		}
		if m.Source == "gh_review_comment" &&
			strings.Contains(m.RenderedText, "📄 `internal/raft/snapshot.go:47`") &&
			strings.Contains(m.RenderedText, "```diff\n") &&
			!strings.Contains(m.RenderedText, "line1") && // compacted to last 6 lines of 8-line hunk!
			strings.Contains(m.RenderedText, "+streamWrite(buf)") &&
			len(m.Attachments) == 1 &&
			m.Attachments[0].Title == "review_comment:20299" &&
			m.Attachments[0].FromURL == "https://github.com/acme/engine/pull/202#discussion_r20299" {
			foundInline = true
		}
	}
	if !foundReview || !foundInline {
		t.Fatalf("expected both gh_review_changes_requested (%v) and rich gh_review_comment (%v), msgs=%+v",
			foundReview, foundInline, pr202FinalMsgs)
	}

	// -----------------------------------------------------------------------
	// HydrateThread / HydrateThreadEx MUST always bypass watermark cache!
	// -----------------------------------------------------------------------
	pr101GetCalls.Store(0)
	pr101SubCalls.Store(0)
	hydTh, hydMsgs, err := mgr.HydrateThread(ctx, pr101.ID)
	if err != nil {
		t.Fatalf("HydrateThread(pr101): %v", err)
	}
	if pr101GetCalls.Load() != 1 || pr101SubCalls.Load() == 0 {
		t.Fatalf("expected HydrateThread to bypass watermark cache and hit GitHub API, got get=%d sub=%d",
			pr101GetCalls.Load(), pr101SubCalls.Load())
	}
	if hydTh.ID != pr101.ID || len(hydMsgs) != 3 {
		t.Fatalf("unexpected HydrateThread result: th=%+v msgs=%d", hydTh, len(hydMsgs))
	}

	st := mgr.RuntimeStatus("github:gusdev")
	if st.State != braingithub.StateConnected || st.ActivePRsTracked != 3 || st.PollsCompleted < 4 {
		t.Fatalf("expected ActivePRsTracked=3 (PR #101, #202, #303) and PollsCompleted>=4, got %+v", st)
	}

	// HydrateThreadEx on Issue #55 refreshes cleanly as well.
	issHyd, err := mgr.HydrateThreadEx(ctx, iss55.ID)
	if err != nil || issHyd.Thread.ID != iss55.ID || len(issHyd.Messages) != 2 {
		t.Fatalf("expected HydrateThreadEx(iss55) with 2 messages (opened + bot comment), got %+v (err=%v)", issHyd, err)
	}
	if !issHyd.Messages[1].IsBot || issHyd.Messages[1].Source != "gh_issue_comment" {
		t.Fatalf("expected bot issue comment on Issue #55, got %+v", issHyd.Messages[1])
	}
}

func TestManagerHydrateBranchPromotionAndIssueToPRUpgrade(t *testing.T) {
	ctx := context.Background()
	bs := openTestStore(t)
	baseTime := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)

	var branchHasPR atomic.Bool
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev", "name": "Gustavo"})
		case r.URL.Path == "/notifications":
			// Notification whose subject.url points to /issues/88 with type="Issue",
			// while /issues/88 actually carries a `pull_request` object -> must upgrade to github_pr!
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":         "notif_88",
					"unread":     true,
					"reason":     "comment",
					"updated_at": baseTime,
					"repository": map[string]any{"full_name": "acme/web"},
					"subject": map[string]any{
						"title": "PR disguised as issue URL",
						"url":   srvURL + "/repos/acme/web/issues/88",
						"type":  "Issue",
					},
				},
			})
		case r.URL.Path == "/repos/acme/web/issues/88":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":       88,
				"title":        "PR disguised as issue URL",
				"state":        "open",
				"html_url":     "https://github.com/acme/web/pull/88",
				"user":         map[string]any{"login": "alice"},
				"created_at":   baseTime,
				"updated_at":   baseTime,
				"pull_request": map[string]any{"html_url": "https://github.com/acme/web/pull/88"},
			})
		case r.URL.Path == "/repos/acme/web/pulls/88":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     88,
				"title":      "PR disguised as issue URL",
				"body":       "Upgraded cleanly",
				"state":      "open",
				"html_url":   "https://github.com/acme/web/pull/88",
				"user":       map[string]any{"login": "alice"},
				"created_at": baseTime,
				"updated_at": baseTime,
				"head":       map[string]any{"ref": "fix/ui", "sha": "8888aaaa"},
				"base":       map[string]any{"ref": "main", "sha": "00001111"},
			})
		case r.URL.Path == "/repos/acme/web/issues/88/comments",
			r.URL.Path == "/repos/acme/web/pulls/88/reviews",
			r.URL.Path == "/repos/acme/web/pulls/88/comments":
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/web/commits/8888aaaa/check-runs":
			writeJSONResp(w, http.StatusOK, map[string]any{"total_count": 0, "check_runs": []any{}})
		case r.URL.Path == "/repos/acme/web/commits/8888aaaa/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})

		case r.URL.Path == "/search/issues":
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})

		case r.URL.Path == "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":         "ev_create_branch",
					"type":       "CreateEvent",
					"created_at": baseTime.Add(time.Minute),
					"repo":       map[string]any{"name": "acme/web"},
					"payload":    map[string]any{"ref_type": "branch", "ref": "feat/dark-mode", "master_branch": "main"},
				},
			})
		case r.URL.Path == "/repos/acme/web":
			writeJSONResp(w, http.StatusOK, map[string]any{"default_branch": "main", "html_url": "https://github.com/acme/web"})
		case r.URL.Path == "/repos/acme/web/branches/feat/dark-mode":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"name": "feat/dark-mode",
				"commit": map[string]any{
					"sha":    "9999bbbb",
					"author": map[string]any{"login": "gusdev"},
					"commit": map[string]any{
						"message": "Add dark theme tokens",
						"author":  map[string]any{"name": "Gustavo", "date": baseTime.Add(time.Minute)},
					},
				},
			})
		case r.URL.Path == "/repos/acme/web/commits/9999bbbb/check-runs":
			writeJSONResp(w, http.StatusOK, map[string]any{"total_count": 0, "check_runs": []any{}})
		case r.URL.Path == "/repos/acme/web/commits/9999bbbb/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})

		case r.URL.Path == "/repos/acme/web/pulls" && r.URL.Query().Get("head") == "acme:feat/dark-mode":
			if !branchHasPR.Load() {
				writeJSONResp(w, http.StatusOK, []any{})
				return
			}
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"number":     89,
					"title":      "Dark mode tokens",
					"state":      "open",
					"html_url":   "https://github.com/acme/web/pull/89",
					"user":       map[string]any{"login": "gusdev"},
					"created_at": baseTime.Add(5 * time.Minute),
					"updated_at": baseTime.Add(5 * time.Minute),
					"head":       map[string]any{"ref": "feat/dark-mode", "sha": "9999bbbb"},
					"base":       map[string]any{"ref": "main", "sha": "00001111"},
				},
			})
		case r.URL.Path == "/repos/acme/web/issues/89/comments",
			r.URL.Path == "/repos/acme/web/pulls/89/reviews",
			r.URL.Path == "/repos/acme/web/pulls/89/comments":
			writeJSONResp(w, http.StatusOK, []any{})

		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_tok1234567890", true
			}
			return "", false
		},
	})

	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{Store: bs, Client: cli})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	if _, err := bs.UpsertGitHubAccountConfig(ctx, cfg); err != nil {
		t.Fatalf("UpsertGitHubAccountConfig: %v", err)
	}

	if _, err := mgr.ForceSync(ctx, "github"); err != nil {
		t.Fatalf("ForceSync: %v", err)
	}

	// Verify #88 was upgraded to github_pr (`pr:88`) rather than stored as github_issue!
	prs, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "prs"})
	if err != nil || len(prs) != 1 || prs[0].ThreadTS != "pr:88" {
		t.Fatalf("expected #88 upgraded to pr:88, got %+v (err=%v)", prs, err)
	}

	// Verify CreateEvent created branch thread `branch:feat/dark-mode`, then HydrateThreadEx promotes it when PR #89 opens!
	branches, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Kind: "branches"})
	if err != nil || len(branches) != 1 || branches[0].ThreadTS != "branch:feat/dark-mode" {
		t.Fatalf("expected branch:feat/dark-mode, got %+v (err=%v)", branches, err)
	}
	brID := branches[0].ID

	// Refreshing branch before PR opens keeps it as github_branch.
	hydBr, err := mgr.HydrateThreadEx(ctx, brID)
	if err != nil || hydBr.Thread.ID != brID || hydBr.Thread.ChannelKind != brainstore.ChannelKindGitHubBranch {
		t.Fatalf("expected HydrateThreadEx to keep branch before PR opens, got %+v (err=%v)", hydBr, err)
	}

	// Now PR #89 opens for feat/dark-mode; HydrateThreadEx on the branch thread ID promotes & merges it into pr:89!
	branchHasPR.Store(true)
	promoted, err := mgr.HydrateThreadEx(ctx, brID)
	if err != nil {
		t.Fatalf("HydrateThreadEx promote branch->PR: %v", err)
	}
	if promoted.Thread.ThreadTS != "pr:89" || promoted.Thread.ChannelKind != brainstore.ChannelKindGitHubPR {
		t.Fatalf("expected branch thread promoted to pr:89, got %+v", promoted.Thread)
	}
	if len(promoted.RemovedThreadIDs) != 1 || promoted.RemovedThreadIDs[0] != brID {
		t.Fatalf("expected old branch ID %s in RemovedThreadIDs, got %+v", brID, promoted.RemovedThreadIDs)
	}
}

func TestManagerDismissedThreadQuotaSkipAndResurrection(t *testing.T) {
	ctx := context.Background()
	bs := openTestStore(t)
	baseTime := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

	var (
		mu              sync.Mutex
		pr10UpdatedAt   = baseTime.Add(5 * time.Minute)
		pr10SHA         = "aaaa1111"
		pr10CIState     = "success"
		pr10ExtraComm   = false
		pr20CIState     = "pending"
		branchSHA       = "bbbb2222"
		branchTime      = baseTime.Add(4 * time.Minute)
		pr10DetailCalls atomic.Int32
		pr20DetailCalls atomic.Int32
		branchCalls     atomic.Int32
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		p10Upd := pr10UpdatedAt
		p10SHA := pr10SHA
		p10CI := pr10CIState
		p10Comm := pr10ExtraComm
		p20CI := pr20CIState
		bSHA := branchSHA
		bTime := branchTime
		mu.Unlock()

		switch {
		case r.URL.Path == "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev", "name": "Gustavo"})
		case r.URL.Path == "/notifications":
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "author:gusdev") {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []map[string]any{
						{
							"number":         10,
							"title":          "Terminal CI PR",
							"state":          "open",
							"html_url":       "https://github.com/acme/repo/pull/10",
							"repository_url": srvURL + "/repos/acme/repo",
							"user":           map[string]any{"login": "gusdev"},
							"created_at":     baseTime,
							"updated_at":     p10Upd,
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/repo/pull/10"},
						},
						{
							"number":         20,
							"title":          "Pending CI PR",
							"state":          "open",
							"html_url":       "https://github.com/acme/repo/pull/20",
							"repository_url": srvURL + "/repos/acme/repo",
							"user":           map[string]any{"login": "gusdev"},
							"created_at":     baseTime,
							"updated_at":     baseTime.Add(3 * time.Minute),
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/repo/pull/20"},
						},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})

		case r.URL.Path == "/repos/acme/repo/pulls/10":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     10,
				"title":      "Terminal CI PR",
				"state":      "open",
				"html_url":   "https://github.com/acme/repo/pull/10",
				"user":       map[string]any{"login": "gusdev"},
				"created_at": baseTime,
				"updated_at": p10Upd,
				"head":       map[string]any{"ref": "feat/pr10", "sha": p10SHA},
				"base":       map[string]any{"ref": "main", "sha": "0000"},
			})
		case r.URL.Path == "/repos/acme/repo/issues/10/comments":
			pr10DetailCalls.Add(1)
			comms := []map[string]any{
				{
					"id":         1001,
					"body":       "Initial comment on PR 10",
					"user":       map[string]any{"login": "alice"},
					"created_at": baseTime.Add(5 * time.Minute),
					"updated_at": baseTime.Add(5 * time.Minute),
				},
			}
			if p10Comm {
				comms = append(comms, map[string]any{
					"id":         1002,
					"body":       "New post-dismissal comment!",
					"user":       map[string]any{"login": "bob"},
					"created_at": baseTime.Add(15 * time.Minute),
					"updated_at": baseTime.Add(15 * time.Minute),
				})
			}
			writeJSONResp(w, http.StatusOK, comms)
		case r.URL.Path == "/repos/acme/repo/pulls/10/reviews",
			r.URL.Path == "/repos/acme/repo/pulls/10/comments":
			pr10DetailCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/repo/commits/"+p10SHA+"/check-runs":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{
					{
						"id":           11,
						"name":         "lint",
						"status":       "completed",
						"conclusion":   p10CI,
						"completed_at": baseTime.Add(5 * time.Minute),
					},
				},
			})
		case r.URL.Path == "/repos/acme/repo/commits/"+p10SHA+"/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": p10CI, "statuses": []any{}})

		case r.URL.Path == "/repos/acme/repo/pulls/20":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     20,
				"title":      "Pending CI PR",
				"state":      "open",
				"html_url":   "https://github.com/acme/repo/pull/20",
				"user":       map[string]any{"login": "gusdev"},
				"created_at": baseTime,
				"updated_at": baseTime.Add(3 * time.Minute),
				"head":       map[string]any{"ref": "feat/pr20", "sha": "cccc3333"},
				"base":       map[string]any{"ref": "main", "sha": "0000"},
			})
		case r.URL.Path == "/repos/acme/repo/issues/20/comments",
			r.URL.Path == "/repos/acme/repo/pulls/20/reviews",
			r.URL.Path == "/repos/acme/repo/pulls/20/comments":
			pr20DetailCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/repo/commits/cccc3333/check-runs":
			if p20CI == "pending" {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"total_count": 1,
					"check_runs": []map[string]any{
						{"id": 21, "name": "e2e", "status": "in_progress"},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{
					{
						"id":           21,
						"name":         "e2e",
						"status":       "completed",
						"conclusion":   p20CI,
						"completed_at": baseTime.Add(12 * time.Minute),
					},
				},
			})
		case r.URL.Path == "/repos/acme/repo/commits/cccc3333/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})

		case r.URL.Path == "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":         "ev_br_1",
					"type":       "PushEvent",
					"created_at": bTime,
					"repo":       map[string]any{"name": "acme/repo"},
					"payload":    map[string]any{"ref": "refs/heads/feat/solo-branch", "head": bSHA},
				},
			})
		case r.URL.Path == "/repos/acme/repo/pulls":
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/repo":
			writeJSONResp(w, http.StatusOK, map[string]any{"default_branch": "main", "html_url": "https://github.com/acme/repo"})
		case r.URL.Path == "/repos/acme/repo/branches/feat/solo-branch":
			branchCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{
				"name": "feat/solo-branch",
				"commit": map[string]any{
					"sha":    bSHA,
					"author": map[string]any{"login": "gusdev"},
					"commit": map[string]any{
						"message": "Solo branch commit",
						"author":  map[string]any{"name": "Gustavo", "date": bTime},
					},
				},
			})
		case r.URL.Path == "/repos/acme/repo/commits/"+bSHA+"/check-runs":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{
					{"id": 31, "name": "build", "status": "completed", "conclusion": "success", "completed_at": bTime},
				},
			})
		case r.URL.Path == "/repos/acme/repo/commits/"+bSHA+"/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "success", "statuses": []any{}})

		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_tok1234567890", true
			}
			return "", false
		},
	})

	var upsertCallbacks atomic.Int32
	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{
		Store:  bs,
		Client: cli,
		OnThreadUpsert: func(th *brainstore.IncomingThread, _ []brainstore.ThreadMessage, _ []string, _ string) {
			if th == nil {
				t.Errorf("OnThreadUpsert called with nil thread")
			}
			upsertCallbacks.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	if _, err := bs.UpsertGitHubAccountConfig(ctx, cfg); err != nil {
		t.Fatalf("UpsertGitHubAccountConfig: %v", err)
	}

	// Poll 1: ingests PR #10 (terminal CI success), PR #20 (pending CI), and branch:feat/solo-branch (terminal CI success).
	synced, err := mgr.ForceSync(ctx, "github:gusdev")
	if err != nil || synced != 3 {
		t.Fatalf("Poll 1 expected 3 synced threads, got %d (err=%v)", synced, err)
	}

	// Clear all threads for github:gusdev + ClearProfileWatermarks -> writes tombstones for all 3!
	if err := bs.ClearThreads(ctx, "github:gusdev"); err != nil {
		t.Fatalf("ClearThreads: %v", err)
	}
	mgr.ClearProfileWatermarks("github:gusdev")

	// Poll 2 (no changes on GitHub):
	// - PR #10 & branch:feat/solo-branch have terminal CI and unchanged discovery time/SHA -> 0 detail calls!
	// - PR #20 has pending CI -> rechecks CI only, skips comment/review detail calls, and stays suppressed!
	pr10DetailCalls.Store(0)
	pr20DetailCalls.Store(0)
	branchCalls.Store(0)
	upsertCallbacks.Store(0)

	synced, err = mgr.ForceSync(ctx, "github:gusdev")
	if err != nil || synced != 0 {
		t.Fatalf("Poll 2 expected 0 resurrected threads after ClearThreads, got %d (err=%v)", synced, err)
	}
	if pr10DetailCalls.Load() != 0 || pr20DetailCalls.Load() != 0 || branchCalls.Load() != 0 {
		t.Fatalf("expected 0 detail REST calls for dismissed candidates, got pr10=%d pr20=%d branch=%d",
			pr10DetailCalls.Load(), pr20DetailCalls.Load(), branchCalls.Load())
	}
	if upsertCallbacks.Load() != 0 {
		t.Fatalf("expected 0 OnThreadUpsert callbacks when all dismissed candidates are suppressed, got %d", upsertCallbacks.Load())
	}

	// Poll 3: PR #20 CI transitions pending -> failure AND PR #10 receives a new comment!
	mu.Lock()
	pr20CIState = "failure"
	pr10ExtraComm = true
	pr10UpdatedAt = baseTime.Add(15 * time.Minute)
	mu.Unlock()

	synced, err = mgr.ForceSync(ctx, "github:gusdev")
	if err != nil || synced != 2 {
		t.Fatalf("Poll 3 expected PR #10 and PR #20 to resurrect (synced=2), got %d (err=%v)", synced, err)
	}
	threads, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if err != nil || len(threads) != 2 {
		t.Fatalf("expected 2 resurrected PR threads (branch still suppressed), got %+v (err=%v)", threads, err)
	}
	for _, th := range threads {
		if th.UnreadCount != 1 {
			t.Fatalf("expected resurrected thread %s UnreadCount=1 (no historical inflation), got %d", th.ThreadTS, th.UnreadCount)
		}
	}

	// Delete single thread PR #10 + ForgetThreadWatermark -> stays suppressed on Poll 4 until new HeadSHA arrives!
	var pr10ID string
	for _, th := range threads {
		if th.ThreadTS == "pr:10" {
			pr10ID = th.ID
			break
		}
	}
	if _, err := bs.DeleteThread(ctx, pr10ID); err != nil {
		t.Fatalf("DeleteThread(pr10): %v", err)
	}
	mgr.ForgetThreadWatermark("github:gusdev", "acme/repo", "pr:10")

	pr10DetailCalls.Store(0)
	if synced, err = mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 0 {
		t.Fatalf("Poll 4 expected 0 synced threads after single delete, got %d (err=%v)", synced, err)
	}
	if pr10DetailCalls.Load() != 0 {
		t.Fatalf("expected 0 detail calls on Poll 4 for dismissed PR #10, got %d", pr10DetailCalls.Load())
	}

	// Poll 5: new HeadSHA pushed to PR #10 -> resurrects PR #10 cleanly!
	mu.Lock()
	pr10SHA = "dddd4444"
	pr10UpdatedAt = baseTime.Add(20 * time.Minute)
	mu.Unlock()

	if synced, err = mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 1 {
		t.Fatalf("Poll 5 expected PR #10 resurrected on new HeadSHA (synced=1), got %d (err=%v)", synced, err)
	}
}

func TestCombinedCIChecksSortingDurationCapAndManagerMetadata(t *testing.T) {
	ctx := context.Background()
	bs := openTestStore(t)

	startT := time.Date(2026, 7, 10, 14, 0, 0, 0, time.UTC)
	mergedT := startT.Add(30 * time.Minute)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev", "name": "Gustavo"})
		case r.URL.Path == "/notifications":
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":         "notif_iss_9",
					"unread":     true,
					"reason":     "mention",
					"updated_at": startT.Add(5 * time.Minute),
					"repository": map[string]any{"full_name": "acme/orca"},
					"subject": map[string]any{
						"title": "Track CI metadata",
						"url":   srvURL + "/repos/acme/orca/issues/9",
						"type":  "Issue",
					},
				},
			})
		case r.URL.Path == "/search/issues":
			q := r.URL.Query().Get("q")
			if strings.Contains(q, "author:gusdev") {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []map[string]any{
						{
							"number":         55,
							"title":          "Orca PR Thread View",
							"state":          "closed",
							"html_url":       "https://github.com/acme/orca/pull/55",
							"repository_url": srvURL + "/repos/acme/orca",
							"user":           map[string]any{"login": "gusdev"},
							"updated_at":     mergedT,
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/orca/pull/55"},
						},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		case r.URL.Path == "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{
					"id":         "ev_branch_99",
					"type":       "PushEvent",
					"created_at": startT.Add(10 * time.Minute),
					"repo":       map[string]any{"name": "acme/orca"},
					"payload":    map[string]any{"ref": "refs/heads/feat/ci-drawer", "head": "sha_branch_99"},
				},
			})
		case r.URL.Path == "/repos/acme/orca/pulls":
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/orca":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"default_branch": "main",
				"html_url":       "https://github.com/acme/orca",
			})
		case r.URL.Path == "/repos/acme/orca/branches/feat/ci-drawer":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"name": "feat/ci-drawer",
				"commit": map[string]any{
					"sha":      "sha_branch_99",
					"html_url": "https://github.com/acme/orca/commit/sha_branch_99",
					"author":   map[string]any{"login": "gusdev"},
					"commit": map[string]any{
						"message": "feat: add CI checks list",
						"author":  map[string]any{"name": "Gustavo", "date": startT.Add(10 * time.Minute)},
					},
				},
			})
		case r.URL.Path == "/repos/acme/orca/pulls/55":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     55,
				"title":      "Orca PR Thread View",
				"body":       "Adds individual CI checks & PR actions.",
				"state":      "closed",
				"merged":     true,
				"merged_at":  mergedT.Format(time.RFC3339),
				"html_url":   "https://github.com/acme/orca/pull/55",
				"user":       map[string]any{"login": "gusdev"},
				"created_at": startT,
				"updated_at": mergedT,
				"head":       map[string]any{"ref": "feat/orca-pr", "sha": "sha_mixed_65"},
				"base":       map[string]any{"ref": "main", "sha": "0000"},
			})
		case r.URL.Path == "/repos/acme/orca/issues/55/comments",
			r.URL.Path == "/repos/acme/orca/pulls/55/reviews",
			r.URL.Path == "/repos/acme/orca/pulls/55/comments",
			r.URL.Path == "/repos/acme/orca/issues/9/comments":
			writeJSONResp(w, http.StatusOK, []any{})
		case r.URL.Path == "/repos/acme/orca/issues/9":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     9,
				"title":      "Track CI metadata",
				"body":       "Please include HTMLURL on issues too.",
				"state":      "open",
				"html_url":   "https://github.com/acme/orca/issues/9",
				"user":       map[string]any{"login": "alice"},
				"created_at": startT,
				"updated_at": startT.Add(5 * time.Minute),
			})
		case r.URL.Path == "/repos/acme/orca/commits/sha_mixed_65/check-runs",
			r.URL.Path == "/repos/acme/orca/commits/sha_branch_99/check-runs":
			runs := []map[string]any{
				// Passed check listed first in raw response -> should sort AFTER failed & pending!
				{
					"id":           1,
					"name":         "lint",
					"status":       "completed",
					"conclusion":   "success",
					"html_url":     "https://github.com/acme/orca/runs/1",
					"started_at":   startT.Format(time.RFC3339),
					"completed_at": startT.Add(42 * time.Second).Format(time.RFC3339),
					"output":       map[string]any{"title": "0 warnings"},
				},
				// Queued/in_progress check -> should sort SECOND!
				{
					"id":         2,
					"name":       "e2e-playwright",
					"status":     "in_progress",
					"html_url":   "https://github.com/acme/orca/runs/2",
					"started_at": startT.Add(10 * time.Second).Format(time.RFC3339),
				},
				// Failed check -> should sort FIRST with exact DurationSec!
				{
					"id":           3,
					"name":         "go-test-race",
					"status":       "completed",
					"conclusion":   "failure",
					"html_url":     "https://github.com/acme/orca/runs/3",
					"started_at":   startT.Format(time.RFC3339),
					"completed_at": startT.Add(95 * time.Second).Format(time.RFC3339),
					"output":       map[string]any{"title": "1 test failed"},
				},
			}
			// Append 62 extra passed checks (total 65 + 2 commit statuses = 67) to verify the 60-item cap!
			for i := 0; i < 62; i++ {
				runs = append(runs, map[string]any{
					"id":           100 + i,
					"name":         "matrix-job-" + strings.Repeat("0", 2-len(string(rune('0'+i/10)))) + jsonNumberStr(i),
					"status":       "completed",
					"conclusion":   "success",
					"started_at":   startT.Format(time.RFC3339),
					"completed_at": startT.Add(15 * time.Second).Format(time.RFC3339),
				})
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": len(runs),
				"check_runs":  runs,
			})
		case r.URL.Path == "/repos/acme/orca/commits/sha_mixed_65/status",
			r.URL.Path == "/repos/acme/orca/commits/sha_branch_99/status":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"state": "failure",
				"statuses": []map[string]any{
					{
						"context":     "buildkite/deploy",
						"state":       "error",
						"description": "Deploy preview errored",
						"target_url":  "https://buildkite.com/acme/1",
						"updated_at":  startT.Add(2 * time.Minute).Format(time.RFC3339),
					},
					{
						"context":     "vercel/edge",
						"state":       "pending",
						"description": "Building preview",
						"target_url":  "https://vercel.com/acme/2",
						"updated_at":  startT.Add(1 * time.Minute).Format(time.RFC3339),
					},
				},
			})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_tok1234567890", true
			}
			return "", false
		},
	})

	ci, err := cli.GetCombinedCIStatus(ctx, srv.URL, "vault", "acme", "orca", "sha_mixed_65")
	if err != nil {
		t.Fatalf("GetCombinedCIStatus: %v", err)
	}
	if ci.TotalCount != 67 || len(ci.FailedChecks) != 2 || ci.PendingCount != 2 || ci.PassedCount != 63 {
		t.Fatalf("unexpected CI counts: total=%d failed=%d pending=%d passed=%d",
			ci.TotalCount, len(ci.FailedChecks), ci.PendingCount, ci.PassedCount)
	}
	if len(ci.Checks) != 60 {
		t.Fatalf("expected Checks capped at 60 items, got %d", len(ci.Checks))
	}
	// First 2 MUST be failed checks ("go-test-race" and "buildkite/deploy").
	if ci.Checks[0].Name != "go-test-race" || ci.Checks[0].Conclusion != "failure" || ci.Checks[0].DurationSec != 95 ||
		ci.Checks[0].StartedAt == nil || ci.Checks[0].CompletedAt == nil {
		t.Fatalf("expected failed check 'go-test-race' first with DurationSec=95, got %+v", ci.Checks[0])
	}
	if ci.Checks[1].Name != "buildkite/deploy" || ci.Checks[1].Conclusion != "error" || ci.Checks[1].CompletedAt == nil {
		t.Fatalf("expected failed commit status 'buildkite/deploy' second with CompletedAt=UpdatedAt, got %+v", ci.Checks[1])
	}
	// Next 2 MUST be pending/in_progress checks ("e2e-playwright" and "vercel/edge").
	if ci.Checks[2].Name != "e2e-playwright" || ci.Checks[2].Status != "in_progress" || ci.Checks[2].Conclusion != "pending" {
		t.Fatalf("expected in_progress check third, got %+v", ci.Checks[2])
	}
	if ci.Checks[3].Name != "vercel/edge" || ci.Checks[3].Conclusion != "pending" || ci.Checks[3].CompletedAt == nil {
		t.Fatalf("expected pending commit status fourth, got %+v", ci.Checks[3])
	}
	// 5th MUST be passed check ("lint" with DurationSec=42).
	if ci.Checks[4].Name != "lint" || ci.Checks[4].Conclusion != "success" || ci.Checks[4].DurationSec != 42 {
		t.Fatalf("expected passed check 'lint' fifth with DurationSec=42, got %+v", ci.Checks[4])
	}

	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{
		Store:  bs,
		Client: cli,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	if _, err := bs.UpsertGitHubAccountConfig(ctx, cfg); err != nil {
		t.Fatalf("UpsertGitHubAccountConfig: %v", err)
	}

	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 3 {
		t.Fatalf("ForceSync expected 3 threads, got %d (err=%v)", synced, err)
	}

	threads, err := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if err != nil || len(threads) != 3 {
		t.Fatalf("ListThreads expected 3, got %d (err=%v)", len(threads), err)
	}

	for _, th := range threads {
		if th.GitHub == nil {
			t.Fatalf("thread %s missing GitHub meta", th.ThreadTS)
		}
		switch th.ThreadTS {
		case "pr:55":
			if th.GitHub.HTMLURL != "https://github.com/acme/orca/pull/55" ||
				th.GitHub.MergedAt == nil || !th.GitHub.MergedAt.Equal(mergedT) ||
				th.GitHub.CITotalCount != 67 || th.GitHub.CIPassedCount != 63 ||
				th.GitHub.CIFailedCount != 2 || th.GitHub.CIPendingCount != 2 ||
				len(th.GitHub.CIChecks) != 60 {
				t.Fatalf("PR #55 poll metadata mismatch: %+v", th.GitHub)
			}
			// Also verify HydrateThreadEx preserves all rich CI & PR metadata!
			hRes, hErr := mgr.HydrateThreadEx(ctx, th.ID)
			if hErr != nil || hRes == nil || hRes.Thread == nil || hRes.Thread.GitHub == nil {
				t.Fatalf("HydrateThreadEx(pr:55): %v", hErr)
			}
			if hRes.Thread.GitHub.HTMLURL != "https://github.com/acme/orca/pull/55" ||
				hRes.Thread.GitHub.MergedAt == nil ||
				len(hRes.Thread.GitHub.CIChecks) != 60 ||
				hRes.Thread.GitHub.CIChecks[0].Name != "go-test-race" {
				t.Fatalf("PR #55 hydrated metadata mismatch: %+v", hRes.Thread.GitHub)
			}
		case "issue:9":
			if th.GitHub.HTMLURL != "https://github.com/acme/orca/issues/9" {
				t.Fatalf("Issue #9 expected HTMLURL, got %+v", th.GitHub)
			}
		case "branch:feat/ci-drawer":
			if th.GitHub.HTMLURL != "https://github.com/acme/orca/tree/feat/ci-drawer" ||
				th.GitHub.CITotalCount != 67 || len(th.GitHub.CIChecks) != 60 {
				t.Fatalf("Branch metadata mismatch: %+v", th.GitHub)
			}
		default:
			t.Fatalf("unexpected thread %s", th.ThreadTS)
		}
	}
}

func jsonNumberStr(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestClientPaginationNewestWindowAndCheckRunsMultiPage(t *testing.T) {
	ctx := context.Background()
	baseT := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)

	var (
		deepCommentPagesMu sync.Mutex
		deepCommentPages   []string
		evilHostHits       atomic.Int32
	)

	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHostHits.Add(1)
		writeJSONResp(w, http.StatusOK, []any{})
	}))
	defer evilSrv.Close()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if p := strings.TrimSpace(r.URL.Query().Get("page")); p != "" {
			_ = json.Unmarshal([]byte(p), &page)
		}
		switch r.URL.Path {
		// 1. 3-page sequential Link rel="next" pagination (230 issue comments total).
		case "/repos/acme/app/issues/1/comments":
			const total = 230
			start := (page - 1) * 100
			end := start + 100
			if end > total {
				end = total
			}
			var out []map[string]any
			for i := start; i < end; i++ {
				id := i + 1
				out = append(out, map[string]any{
					"id":         id,
					"body":       "comment-" + jsonNumberStr(id),
					"user":       map[string]any{"login": "user"},
					"created_at": baseT.Add(time.Duration(id) * time.Second).Format(time.RFC3339),
				})
			}
			if end < total {
				w.Header().Set("Link", `<`+srvURL+`/repos/acme/app/issues/1/comments?per_page=100&page=`+jsonNumberStr(page+1)+`>; rel="next"`)
			}
			writeJSONResp(w, http.StatusOK, out)

		// 2. 15-page (>10 maxPages) bounded jump pagination (1,420 comments -> page 1 + pages 7..15 = 10 requests!).
		case "/repos/acme/app/issues/2/comments":
			deepCommentPagesMu.Lock()
			deepCommentPages = append(deepCommentPages, r.URL.Query().Get("page"))
			deepCommentPagesMu.Unlock()

			const total = 1420
			const lastPage = 15
			start := (page - 1) * 100
			end := start + 100
			if end > total {
				end = total
			}
			var out []map[string]any
			for i := start; i < end; i++ {
				id := i + 1
				out = append(out, map[string]any{
					"id":         id,
					"body":       "deep-comment-" + jsonNumberStr(id),
					"user":       map[string]any{"login": "user"},
					"created_at": baseT.Add(time.Duration(id) * time.Second).Format(time.RFC3339),
				})
			}
			if page < lastPage {
				w.Header().Set("Link",
					`<`+srvURL+`/repos/acme/app/issues/2/comments?per_page=100&page=`+jsonNumberStr(page+1)+`>; rel="next", `+
						`<`+srvURL+`/repos/acme/app/issues/2/comments?per_page=100&page=15>; rel="last"`)
			}
			writeJSONResp(w, http.StatusOK, out)

		// 3. Reviews & inline review comments across 2 pages (120 items each).
		case "/repos/acme/app/pulls/3/reviews":
			var out []map[string]any
			if page == 1 {
				for i := 1; i <= 100; i++ {
					out = append(out, map[string]any{
						"id":           i,
						"body":         "review-" + jsonNumberStr(i),
						"state":        "COMMENTED",
						"user":         map[string]any{"login": "rev1"},
						"submitted_at": baseT.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
					})
				}
				w.Header().Set("Link", `<`+srvURL+`/repos/acme/app/pulls/3/reviews?per_page=100&page=2>; rel="next", <`+srvURL+`/repos/acme/app/pulls/3/reviews?per_page=100&page=2>; rel="last"`)
			} else {
				out = append(out, map[string]any{
					"id":           101,
					"body":         "blocking change request on page 2",
					"state":        "CHANGES_REQUESTED",
					"user":         map[string]any{"login": "rev2"},
					"submitted_at": baseT.Add(200 * time.Second).Format(time.RFC3339),
				})
			}
			writeJSONResp(w, http.StatusOK, out)

		case "/repos/acme/app/pulls/3/comments":
			var out []map[string]any
			if page == 1 {
				for i := 1; i <= 100; i++ {
					out = append(out, map[string]any{
						"id":         i,
						"path":       "main.go",
						"line":       i,
						"body":       "inline-" + jsonNumberStr(i),
						"user":       map[string]any{"login": "rev1"},
						"created_at": baseT.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
					})
				}
				w.Header().Set("Link", `<`+srvURL+`/repos/acme/app/pulls/3/comments?per_page=100&page=2>; rel="next"`)
			} else {
				out = append(out, map[string]any{
					"id":         101,
					"path":       "handler.go",
					"line":       42,
					"body":       "newest-inline-on-page-2",
					"user":       map[string]any{"login": "rev2"},
					"created_at": baseT.Add(200 * time.Second).Format(time.RFC3339),
				})
			}
			writeJSONResp(w, http.StatusOK, out)

		// 4. Cross-origin Link header defense: must NEVER forward bearer token to evilSrv.URL!
		case "/repos/acme/app/issues/4/comments":
			w.Header().Set("Link", `<`+evilSrv.URL+`/repos/acme/app/issues/4/comments?page=2>; rel="next"`)
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{"id": 1, "body": "safe-page-1", "user": map[string]any{"login": "alice"}, "created_at": baseT.Format(time.RFC3339)},
			})

		// 5. Multi-page /check-runs: 100 passing checks on page 1, 1 failing check on page 2!
		case "/repos/acme/app/commits/sha_101_checks/check-runs":
			if page == 1 {
				runs := make([]map[string]any, 0, 100)
				for i := 1; i <= 100; i++ {
					runs = append(runs, map[string]any{
						"id":           i,
						"name":         "job-" + jsonNumberStr(i),
						"status":       "completed",
						"conclusion":   "success",
						"completed_at": baseT.Format(time.RFC3339),
					})
				}
				w.Header().Set("Link", `<`+srvURL+`/repos/acme/app/commits/sha_101_checks/check-runs?per_page=100&page=2>; rel="next"`)
				writeJSONResp(w, http.StatusOK, map[string]any{
					"total_count": 101,
					"check_runs":  runs,
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 101,
				"check_runs": []map[string]any{
					{
						"id":           101,
						"name":         "page2-critical-e2e",
						"status":       "completed",
						"conclusion":   "failure",
						"completed_at": baseT.Add(time.Minute).Format(time.RFC3339),
					},
				},
			})
		case "/repos/acme/app/commits/sha_101_checks/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})

		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			if key == "GITHUB_TOKEN" {
				return "ghp_pagetoken12345678", true
			}
			return "", false
		},
	})

	// 1. Requesting limit=50 on a 230-comment issue returns the NEWEST 50 comments (#181..#230)!
	newest50, err := cli.ListIssueComments(ctx, srv.URL, "vault", "acme", "app", 1, 50)
	if err != nil || len(newest50) != 50 {
		t.Fatalf("expected 50 comments, got len=%d err=%v", len(newest50), err)
	}
	if newest50[0].ID != 181 || newest50[49].ID != 230 {
		t.Fatalf("expected newest window [181..230], got first=%d last=%d", newest50[0].ID, newest50[49].ID)
	}

	// Requesting limit=250 returns all 230 comments.
	all230, err := cli.ListIssueComments(ctx, srv.URL, "vault", "acme", "app", 1, 250)
	if err != nil || len(all230) != 230 || all230[0].ID != 1 || all230[229].ID != 230 {
		t.Fatalf("expected all 230 comments, got len=%d err=%v", len(all230), err)
	}

	// 2. 15-page thread jumps from page 1 directly to page 7..15 (10 bounded requests) and includes newest comment #1420!
	deep, err := cli.ListIssueComments(ctx, srv.URL, "vault", "acme", "app", 2, 250)
	if err != nil || len(deep) != 250 {
		t.Fatalf("expected 250 newest comments from 15-page thread, got len=%d err=%v", len(deep), err)
	}
	if deep[len(deep)-1].ID != 1420 {
		t.Fatalf("expected newest comment #1420 included, got %d", deep[len(deep)-1].ID)
	}
	deepCommentPagesMu.Lock()
	fetchedPages := append([]string(nil), deepCommentPages...)
	deepCommentPagesMu.Unlock()
	if len(fetchedPages) != 10 || fetchedPages[0] != "1" || fetchedPages[1] != "7" || fetchedPages[9] != "15" {
		t.Fatalf("expected bounded 10-page jump [1, 7..15], got %v", fetchedPages)
	}

	// 3. Reviews & inline comments fetch page 2 so newest blocking review and inline feedback are included!
	revs, err := cli.ListPullReviews(ctx, srv.URL, "vault", "acme", "app", 3, 250)
	if err != nil || len(revs) != 101 || revs[100].State != "CHANGES_REQUESTED" {
		t.Fatalf("expected 101 reviews including page-2 CHANGES_REQUESTED, got len=%d err=%v", len(revs), err)
	}
	rcs, err := cli.ListPullReviewComments(ctx, srv.URL, "vault", "acme", "app", 3, 250)
	if err != nil || len(rcs) != 101 || rcs[100].Body != "newest-inline-on-page-2" {
		t.Fatalf("expected 101 inline review comments including page 2, got len=%d err=%v", len(rcs), err)
	}

	// 4. Cross-origin Link header never receives requests.
	safeComms, err := cli.ListIssueComments(ctx, srv.URL, "vault", "acme", "app", 4, 50)
	if err != nil || len(safeComms) != 1 || evilHostHits.Load() != 0 {
		t.Fatalf("expected cross-origin Link ignored (evilHits=%d), len=%d err=%v", evilHostHits.Load(), len(safeComms), err)
	}

	// 5. Multi-page /check-runs catches failing job on page 2!
	ci, err := cli.GetCombinedCIStatus(ctx, srv.URL, "vault", "acme", "app", "sha_101_checks")
	if err != nil {
		t.Fatalf("GetCombinedCIStatus multi-page: %v", err)
	}
	if ci.State != "failure" || ci.TotalCount != 101 || len(ci.FailedChecks) != 1 || ci.FailedChecks[0].Name != "page2-critical-e2e" {
		t.Fatalf("expected page-2 failing check captured, got %+v", ci)
	}
}

func TestComputeCombinedReviewDecisionAndForkMetadata(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	pr := &braingithub.PullRequest{
		Number: 42,
		User:   braingithub.GitHubUser{Login: "author"},
	}

	// 1. Reviewer A requests changes at t1, Reviewer B approves later at t2 -> MUST stay CHANGES_REQUESTED!
	got := braingithub.ComputeCombinedReviewDecision(pr, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "alice"}, State: "CHANGES_REQUESTED", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{Login: "bob"}, State: "APPROVED", SubmittedAt: t0.Add(time.Minute)},
	})
	if got != "CHANGES_REQUESTED" {
		t.Fatalf("expected blocked PR to report CHANGES_REQUESTED, got %q", got)
	}

	// 2. Reviewer A requests changes, then leaves a COMMENTED review -> MUST NOT overwrite CHANGES_REQUESTED!
	got = braingithub.ComputeCombinedReviewDecision(pr, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "alice"}, State: "CHANGES_REQUESTED", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{Login: "alice"}, State: "COMMENTED", Body: "Follow-up note", SubmittedAt: t0.Add(time.Minute)},
	})
	if got != "CHANGES_REQUESTED" {
		t.Fatalf("expected COMMENTED not to clear CHANGES_REQUESTED, got %q", got)
	}

	// 3. Reviewer A's CHANGES_REQUESTED is DISMISSED, Reviewer B APPROVED -> APPROVED!
	got = braingithub.ComputeCombinedReviewDecision(pr, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "alice"}, State: "CHANGES_REQUESTED", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{Login: "alice"}, State: "DISMISSED", SubmittedAt: t0.Add(time.Minute)},
		{ID: 3, User: braingithub.GitHubUser{Login: "bob"}, State: "APPROVED", SubmittedAt: t0.Add(2 * time.Minute)},
	})
	if got != "APPROVED" {
		t.Fatalf("expected DISMISSED change-request + Bob's approval to yield APPROVED, got %q", got)
	}

	// 4. Reviewer B APPROVED, then DISMISSED with no other reviewers -> "" (not stale APPROVED!).
	got = braingithub.ComputeCombinedReviewDecision(pr, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "bob"}, State: "APPROVED", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{Login: "bob"}, State: "DISMISSED", SubmittedAt: t0.Add(time.Minute)},
	})
	if got != "" {
		t.Fatalf("expected sole dismissed approval to yield empty decision, got %q", got)
	}

	// 5. Reviewer B APPROVED earlier, then author re-requested review from Bob -> REVIEW_REQUIRED!
	prReRequested := &braingithub.PullRequest{
		Number:             42,
		User:               braingithub.GitHubUser{Login: "author"},
		RequestedReviewers: []braingithub.GitHubUser{{Login: "bob"}},
	}
	got = braingithub.ComputeCombinedReviewDecision(prReRequested, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "bob"}, State: "APPROVED", SubmittedAt: t0},
	})
	if got != "REVIEW_REQUIRED" {
		t.Fatalf("expected re-requested sole approver to yield REVIEW_REQUIRED, got %q", got)
	}

	// 6. Reviewer A CHANGES_REQUESTED (and re-requested) + Reviewer B APPROVED -> still CHANGES_REQUESTED!
	prBlockedReReq := &braingithub.PullRequest{
		Number:             42,
		User:               braingithub.GitHubUser{Login: "author"},
		RequestedReviewers: []braingithub.GitHubUser{{Login: "alice"}},
	}
	got = braingithub.ComputeCombinedReviewDecision(prBlockedReReq, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "alice"}, State: "CHANGES_REQUESTED", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{Login: "bob"}, State: "APPROVED", SubmittedAt: t0.Add(time.Minute)},
	})
	if got != "CHANGES_REQUESTED" {
		t.Fatalf("expected re-requested blocking reviewer to keep CHANGES_REQUESTED, got %q", got)
	}

	// 7. Requested team with only author self-comment -> REVIEW_REQUIRED!
	prTeamReq := &braingithub.PullRequest{
		Number:         42,
		User:           braingithub.GitHubUser{Login: "author"},
		RequestedTeams: []braingithub.PullRequestTeam{{ID: 9, Slug: "core-eng", Name: "Core Eng"}},
	}
	got = braingithub.ComputeCombinedReviewDecision(prTeamReq, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{Login: "author"}, State: "COMMENTED", Body: "Self note", SubmittedAt: t0},
	})
	if got != "REVIEW_REQUIRED" {
		t.Fatalf("expected requested team to yield REVIEW_REQUIRED, got %q", got)
	}

	// 8. End-to-end Manager hydration of Fork PR, Same-Repo PR, and Deleted-Fork PR + combined ReviewDecision!
	ctx := context.Background()
	bs := openTestStore(t)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev"})
		case "/notifications":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "author:gusdev") {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []map[string]any{
						{
							"number":         501,
							"title":          "Fork PR",
							"state":          "open",
							"html_url":       "https://github.com/acme/core/pull/501",
							"repository_url": srvURL + "/repos/acme/core",
							"user":           map[string]any{"login": "contributor"},
							"updated_at":     t0,
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/501"},
						},
						{
							"number":         502,
							"title":          "Deleted fork PR",
							"state":          "open",
							"html_url":       "https://github.com/acme/core/pull/502",
							"repository_url": srvURL + "/repos/acme/core",
							"user":           map[string]any{"login": "ghost"},
							"updated_at":     t0,
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/502"},
						},
						{
							"number":         503,
							"title":          "Same-repo PR",
							"state":          "open",
							"html_url":       "https://github.com/acme/core/pull/503",
							"repository_url": srvURL + "/repos/acme/core",
							"user":           map[string]any{"login": "gusdev"},
							"updated_at":     t0,
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/503"},
						},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		case "/repos/acme/core/pulls/501":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     501,
				"title":      "Fork PR",
				"state":      "open",
				"html_url":   "https://github.com/acme/core/pull/501",
				"user":       map[string]any{"login": "contributor"},
				"created_at": t0,
				"updated_at": t0,
				"head": map[string]any{
					"ref": "fix/from-fork",
					"sha": "fork501sha",
					"repo": map[string]any{
						"full_name": "contributor/core",
						"clone_url": "https://github.com/contributor/core.git",
					},
				},
				"base": map[string]any{
					"ref": "main",
					"sha": "base000",
					"repo": map[string]any{
						"full_name": "acme/core",
						"clone_url": "https://github.com/acme/core.git",
					},
				},
			})
		case "/repos/acme/core/pulls/501/reviews":
			// Alice requested changes first, Bob approved later -> MUST hydrate as CHANGES_REQUESTED!
			writeJSONResp(w, http.StatusOK, []map[string]any{
				{"id": 1, "state": "CHANGES_REQUESTED", "body": "Blocking bug", "user": map[string]any{"login": "alice"}, "submitted_at": t0.Add(time.Minute)},
				{"id": 2, "state": "APPROVED", "body": "Looks good to me", "user": map[string]any{"login": "bob"}, "submitted_at": t0.Add(2 * time.Minute)},
			})
		case "/repos/acme/core/pulls/502":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     502,
				"title":      "Deleted fork PR",
				"state":      "open",
				"html_url":   "https://github.com/acme/core/pull/502",
				"user":       map[string]any{"login": "ghost"},
				"created_at": t0,
				"updated_at": t0,
				"head":       map[string]any{"ref": "patch-1", "sha": "deleted502sha", "repo": nil},
				"base":       map[string]any{"ref": "main", "sha": "base000", "repo": map[string]any{"full_name": "acme/core"}},
			})
		case "/repos/acme/core/pulls/503":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     503,
				"title":      "Same-repo PR",
				"state":      "open",
				"html_url":   "https://github.com/acme/core/pull/503",
				"user":       map[string]any{"login": "gusdev"},
				"created_at": t0,
				"updated_at": t0,
				"head":       map[string]any{"ref": "feat/internal", "sha": "same503sha", "repo": map[string]any{"full_name": "acme/core", "clone_url": "https://github.com/acme/core.git"}},
				"base":       map[string]any{"ref": "main", "sha": "base000", "repo": map[string]any{"full_name": "acme/core"}},
			})
		default:
			if strings.HasSuffix(r.URL.Path, "/comments") || strings.HasSuffix(r.URL.Path, "/reviews") {
				writeJSONResp(w, http.StatusOK, []any{})
				return
			}
			if strings.HasSuffix(r.URL.Path, "/check-runs") {
				writeJSONResp(w, http.StatusOK, map[string]any{"total_count": 0, "check_runs": []any{}})
				return
			}
			if strings.HasSuffix(r.URL.Path, "/status") {
				writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})
				return
			}
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})
	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{Store: bs, Client: cli})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	_, _ = bs.UpsertGitHubAccountConfig(ctx, cfg)

	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 3 {
		t.Fatalf("expected 3 PRs synced, got %d err=%v", synced, err)
	}
	threads, _ := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	byTS := make(map[string]brainstore.IncomingThread, len(threads))
	for _, th := range threads {
		byTS[th.ThreadTS] = th
	}

	p501 := byTS["pr:501"]
	if p501.GitHub == nil || !p501.GitHub.IsFork ||
		p501.GitHub.HeadRepoFullName != "contributor/core" ||
		p501.GitHub.HeadRepoCloneURL != "https://github.com/contributor/core.git" ||
		p501.GitHub.ReviewDecision != "CHANGES_REQUESTED" {
		t.Fatalf("unexpected fork PR #501 meta: %+v", p501.GitHub)
	}
	p502 := byTS["pr:502"]
	if p502.GitHub == nil || !p502.GitHub.IsFork || p502.GitHub.HeadRepoFullName != "" || p502.GitHub.HeadRepoCloneURL != "" {
		t.Fatalf("unexpected deleted-fork PR #502 meta: %+v", p502.GitHub)
	}
	p503 := byTS["pr:503"]
	if p503.GitHub == nil || p503.GitHub.IsFork || p503.GitHub.HeadRepoFullName != "acme/core" {
		t.Fatalf("expected same-repo PR #503 IsFork=false, got %+v", p503.GitHub)
	}
}

func TestManagerCIRerunPeriodicRecheckOnPRAndBranch(t *testing.T) {
	ctx := context.Background()
	bs := openTestStore(t)

	baseT := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
	var (
		mu            sync.Mutex
		nowClock      = baseT
		prConclusion  = "failure"
		prCompletedAt = baseT.Add(2 * time.Minute)
		brConclusion  = "failure"
		brCompletedAt = baseT.Add(2 * time.Minute)
		emitBranchEv  = true
		prCheckCalls  atomic.Int32
		brCheckCalls  atomic.Int32
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pConc := prConclusion
		pComp := prCompletedAt
		bConc := brConclusion
		bComp := brCompletedAt
		withBrEv := emitBranchEv
		mu.Unlock()

		switch r.URL.Path {
		case "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev"})
		case "/notifications":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "author:gusdev") {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []map[string]any{{
						"number":         601,
						"title":          "Rerun CI PR",
						"state":          "open",
						"html_url":       "https://github.com/acme/app/pull/601",
						"repository_url": srvURL + "/repos/acme/app",
						"user":           map[string]any{"login": "gusdev"},
						"created_at":     baseT,
						"updated_at":     baseT.Add(2 * time.Minute), // NEVER changes across reruns!
						"pull_request":   map[string]any{"html_url": "https://github.com/acme/app/pull/601"},
					}},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		case "/repos/acme/app/pulls/601":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     601,
				"title":      "Rerun CI PR",
				"state":      "open",
				"html_url":   "https://github.com/acme/app/pull/601",
				"user":       map[string]any{"login": "gusdev"},
				"created_at": baseT,
				"updated_at": baseT.Add(2 * time.Minute), // NEVER changes across reruns!
				"head":       map[string]any{"ref": "feat/rerun-pr", "sha": "sha_pr_rerun_same", "repo": map[string]any{"full_name": "acme/app"}},
				"base":       map[string]any{"ref": "main", "sha": "0000", "repo": map[string]any{"full_name": "acme/app"}},
			})
		case "/repos/acme/app/issues/601/comments",
			"/repos/acme/app/pulls/601/reviews",
			"/repos/acme/app/pulls/601/comments":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/repos/acme/app/commits/sha_pr_rerun_same/check-runs":
			prCheckCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{{
					"id":           1,
					"name":         "flaky-e2e",
					"status":       "completed",
					"conclusion":   pConc,
					"completed_at": pComp.Format(time.RFC3339),
				}},
			})
		case "/repos/acme/app/commits/sha_pr_rerun_same/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})

		case "/users/gusdev/events":
			if !withBrEv {
				writeJSONResp(w, http.StatusOK, []any{})
				return
			}
			writeJSONResp(w, http.StatusOK, []map[string]any{{
				"id":         "ev_br_rerun",
				"type":       "PushEvent",
				"created_at": baseT.Add(time.Minute),
				"repo":       map[string]any{"name": "acme/app"},
				"payload":    map[string]any{"ref": "refs/heads/feat/rerun-branch", "head": "sha_br_rerun_same"},
			}})
		case "/repos/acme/app/pulls":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/repos/acme/app":
			writeJSONResp(w, http.StatusOK, map[string]any{"default_branch": "main", "html_url": "https://github.com/acme/app"})
		case "/repos/acme/app/branches/feat/rerun-branch":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"name": "feat/rerun-branch",
				"commit": map[string]any{
					"sha":    "sha_br_rerun_same",
					"author": map[string]any{"login": "gusdev"},
					"commit": map[string]any{
						"message": "Branch commit",
						"author":  map[string]any{"name": "Gustavo", "date": baseT.Add(time.Minute)},
					},
				},
			})
		case "/repos/acme/app/commits/sha_br_rerun_same/check-runs":
			brCheckCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{{
					"id":           2,
					"name":         "unit-suite",
					"status":       "completed",
					"conclusion":   bConc,
					"completed_at": bComp.Format(time.RFC3339),
				}},
			})
		case "/repos/acme/app/commits/sha_br_rerun_same/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})

	var stagesMu sync.Mutex
	var hydratedTS []string
	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{
		Store:                 bs,
		Client:                cli,
		CIFailureRecheckTTL:   60 * time.Second,
		CICompletedRecheckTTL: 180 * time.Second,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return nowClock
		},
		OnThreadUpsert: func(th *brainstore.IncomingThread, _ []brainstore.ThreadMessage, _ []string, stage string) {
			if stage == "hydrated" {
				stagesMu.Lock()
				hydratedTS = append(hydratedTS, th.ThreadTS)
				stagesMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	_, _ = bs.UpsertGitHubAccountConfig(ctx, cfg)

	// Poll 1 (t=0): Both PR #601 and branch:feat/rerun-branch ingest with CIStatus="failure".
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 2 {
		t.Fatalf("Poll 1 expected 2 synced threads, got %d err=%v", synced, err)
	}

	// Poll 2 (t+15s, < 60s failure TTL): 0 check-run calls while inside TTL!
	prCheckCalls.Store(0)
	brCheckCalls.Store(0)
	mu.Lock()
	nowClock = baseT.Add(15 * time.Second)
	mu.Unlock()
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 0 {
		t.Fatalf("Poll 2 expected 0 synced inside TTL, got %d err=%v", synced, err)
	}
	if prCheckCalls.Load() != 0 || brCheckCalls.Load() != 0 {
		t.Fatalf("expected 0 CI calls inside 60s failure TTL, got pr=%d br=%d", prCheckCalls.Load(), brCheckCalls.Load())
	}

	// Workflow rerun on the SAME SHA turns both PR #601 and branch green WITHOUT touching UpdatedAt,
	// AND branch push event ages out of /users/gusdev/events (testing stale watermark CI sweep too!).
	mu.Lock()
	prConclusion = "success"
	prCompletedAt = baseT.Add(5 * time.Minute)
	brConclusion = "success"
	brCompletedAt = baseT.Add(5 * time.Minute)
	emitBranchEv = false
	nowClock = baseT.Add(65 * time.Second) // >= 60s failure TTL
	mu.Unlock()

	stagesMu.Lock()
	hydratedTS = nil
	stagesMu.Unlock()

	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 2 {
		t.Fatalf("Poll 3 expected both PR and branch CI reruns detected (synced=2), got %d err=%v", synced, err)
	}
	if prCheckCalls.Load() != 1 || brCheckCalls.Load() != 1 {
		t.Fatalf("expected 1 CI recheck each after 60s TTL, got pr=%d br=%d", prCheckCalls.Load(), brCheckCalls.Load())
	}

	threads, _ := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	for _, th := range threads {
		if th.GitHub == nil || th.GitHub.CIStatus != "success" || th.GitHub.CIFailedCount != 0 || th.GitHub.CIPassedCount != 1 {
			t.Fatalf("expected %s updated to CIStatus=success after rerun, got %+v", th.ThreadTS, th.GitHub)
		}
		_, msgs, _ := bs.GetThreadDetail(ctx, th.ID)
		last := msgs[len(msgs)-1]
		if last.Source != "gh_ci_success" || !strings.Contains(last.RenderedText, "✅ CI passed") {
			t.Fatalf("expected latest message on %s to be gh_ci_success, got %+v", th.ThreadTS, last)
		}
	}
	stagesMu.Lock()
	gotHydrated := len(hydratedTS)
	stagesMu.Unlock()
	if gotHydrated != 2 {
		t.Fatalf("expected 2 stage='hydrated' notifications on rerun recovery, got %v", hydratedTS)
	}
}

func TestManagerDismissedTombstoneWakeupsZeroLoopAndNotificationIDSurvival(t *testing.T) {
	ctx := context.Background()
	bs := openTestStore(t)

	baseT := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	var (
		mu             sync.Mutex
		prTitle        = "Initial PR title"
		prBody         = "Initial body without handle"
		prState        = "open"
		prUpdatedAt    = baseT.Add(2 * time.Minute)
		reviewReqLogin = ""
		emitNotifs     = true
		detailCalls    atomic.Int32
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		title := prTitle
		body := prBody
		state := prState
		updAt := prUpdatedAt
		reqRev := reviewReqLogin
		withNotifs := emitNotifs
		mu.Unlock()

		switch r.URL.Path {
		case "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev", "name": "Gustavo"})
		case "/notifications":
			if !withNotifs {
				writeJSONResp(w, http.StatusOK, []any{})
				return
			}
			writeJSONResp(w, http.StatusOK, []map[string]any{{
				"id":         "notif_pr_707",
				"unread":     true,
				"reason":     "comment",
				"updated_at": updAt.Format(time.RFC3339),
				"repository": map[string]any{"full_name": "acme/core"},
				"subject": map[string]any{
					"title": title,
					"url":   srvURL + "/repos/acme/core/pulls/707",
					"type":  "PullRequest",
				},
			}})
		case "/search/issues":
			q := r.URL.Query().Get("q")
			if strings.Contains(q, "review-requested:gusdev") {
				if reqRev == "gusdev" && state == "open" {
					writeJSONResp(w, http.StatusOK, map[string]any{
						"items": []map[string]any{{
							"number":         707,
							"title":          title,
							"state":          state,
							"html_url":       "https://github.com/acme/core/pull/707",
							"repository_url": srvURL + "/repos/acme/core",
							"user":           map[string]any{"login": "teammate"},
							"created_at":     baseT.Format(time.RFC3339),
							"updated_at":     updAt.Format(time.RFC3339),
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/707"},
						}},
					})
					return
				}
				writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
				return
			}
			if strings.Contains(q, "author:gusdev") {
				// Return PR #707 in search as well so Search-only polls (with notifications empty) exercise discovery!
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []map[string]any{{
						"number":         707,
						"title":          title,
						"state":          state,
						"html_url":       "https://github.com/acme/core/pull/707",
						"repository_url": srvURL + "/repos/acme/core",
						"user":           map[string]any{"login": "teammate"},
						"created_at":     baseT.Format(time.RFC3339),
						"updated_at":     updAt.Format(time.RFC3339),
						"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/707"},
					}},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})
		case "/repos/acme/core/pulls/707":
			detailCalls.Add(1)
			var reqReviewers []map[string]any
			if reqRev != "" {
				reqReviewers = []map[string]any{{"login": reqRev}}
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":              707,
				"title":               title,
				"body":                body,
				"state":               state,
				"html_url":            "https://github.com/acme/core/pull/707",
				"user":                map[string]any{"login": "teammate", "name": "Teammate"},
				"requested_reviewers": reqReviewers,
				"created_at":          baseT.Format(time.RFC3339),
				"updated_at":          updAt.Format(time.RFC3339),
				"head":                map[string]any{"ref": "feat/tombstone", "sha": "sha_707_v1", "repo": map[string]any{"full_name": "acme/core"}},
				"base":                map[string]any{"ref": "main", "sha": "0000", "repo": map[string]any{"full_name": "acme/core"}},
			})
		case "/repos/acme/core/issues/707/comments",
			"/repos/acme/core/pulls/707/reviews",
			"/repos/acme/core/pulls/707/comments":
			detailCalls.Add(1)
			writeJSONResp(w, http.StatusOK, []any{})
		case "/repos/acme/core/commits/sha_707_v1/check-runs":
			detailCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{
				"total_count": 1,
				"check_runs": []map[string]any{{
					"id":           1,
					"name":         "unit",
					"status":       "completed",
					"conclusion":   "success",
					"completed_at": baseT.Add(time.Minute).Format(time.RFC3339),
				}},
			})
		case "/repos/acme/core/commits/sha_707_v1/status":
			detailCalls.Add(1)
			writeJSONResp(w, http.StatusOK, map[string]any{"state": "success", "statuses": []any{}})
		case "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []any{})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})
	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{
		Store:  bs,
		Client: cli,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	_, _ = bs.UpsertGitHubAccountConfig(ctx, cfg)

	// 1. Initial sync via Notification -> NotificationID="notif_pr_707" stored in SQLite.
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 1 {
		t.Fatalf("Poll 1 expected synced=1, got %d err=%v", synced, err)
	}
	threads, _ := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if len(threads) != 1 || threads[0].GitHub == nil || threads[0].GitHub.NotificationID != "notif_pr_707" {
		t.Fatalf("expected PR #707 with NotificationID=notif_pr_707, got %+v", threads)
	}

	// 2. Subsequent Search-only update (/notifications returns empty, PR title updated):
	// NotificationID MUST survive in SQLite!
	mu.Lock()
	emitNotifs = false
	prTitle = "Updated PR title via Search"
	prUpdatedAt = baseT.Add(5 * time.Minute)
	mu.Unlock()
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 1 {
		t.Fatalf("Poll 2 expected synced=1 on search update, got %d err=%v", synced, err)
	}
	threads, _ = bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if len(threads) != 1 || threads[0].GitHub == nil || threads[0].GitHub.NotificationID != "notif_pr_707" {
		t.Fatalf("expected NotificationID=notif_pr_707 preserved after search update, got %+v", threads[0].GitHub)
	}

	// 3. Dismiss PR #707, then trigger a benign title/label bump (UpdatedAt advances, no new comment/SHA/CI/mention/review_request).
	if _, err := bs.DeleteThread(ctx, threads[0].ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	mgr.ForgetThreadWatermark("github:gusdev", "acme/core", "pr:707")

	mu.Lock()
	prTitle = "Benign label/title edit while dismissed"
	prUpdatedAt = baseT.Add(10 * time.Minute)
	mu.Unlock()

	// First poll after benign bump inspects PR once, keeps it suppressed, and advances DismissedEventNs.
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 0 {
		t.Fatalf("expected synced=0 on benign update of dismissed PR, got %d err=%v", synced, err)
	}
	if list, _ := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"}); len(list) != 0 {
		t.Fatalf("expected dismissed PR to stay suppressed after benign bump, got %+v", list)
	}
	dAfterBenign, _ := bs.GetDismissedThread(ctx, "github:gusdev", "acme/core", "pr:707")
	if dAfterBenign == nil || dAfterBenign.DismissedEventNs != baseT.Add(10*time.Minute).UnixNano() {
		t.Fatalf("expected tombstone DismissedEventNs advanced to 10m, got %+v", dAfterBenign)
	}

	// Next poll (and even after evicting in-memory watermarks!) MUST make 0 detail API calls!
	detailCalls.Store(0)
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 0 {
		t.Fatalf("expected synced=0 on repeat poll, got %d err=%v", synced, err)
	}
	if got := detailCalls.Load(); got != 0 {
		t.Fatalf("expected 0 detail API calls on repeat poll after benign bump, got %d", got)
	}
	mgr.ClearProfileWatermarks("github:gusdev")
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 0 {
		t.Fatalf("expected synced=0 after watermark clear, got %d err=%v", synced, err)
	}
	if got := detailCalls.Load(); got != 0 {
		t.Fatalf("expected 0 detail API calls via SQLite DismissedEventNs after watermark clear, got %d", got)
	}

	// 4. Wakeup on review_requested!
	mu.Lock()
	reviewReqLogin = "gusdev"
	prUpdatedAt = baseT.Add(15 * time.Minute)
	mu.Unlock()
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 1 {
		t.Fatalf("expected dismissed PR to wake on review_requested (synced=1), got %d err=%v", synced, err)
	}
	threads, _ = bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if len(threads) != 1 || threads[0].UnreadCount != 1 || threads[0].GitHub.Reason != "review_requested" {
		t.Fatalf("unexpected woken PR after review_requested: %+v (gh=%+v)", threads, threads[0].GitHub)
	}

	// 5. Dismiss again, then edit @gusdev into PR body -> wakes on @mention!
	_, _ = bs.DeleteThread(ctx, threads[0].ID)
	mgr.ForgetThreadWatermark("github:gusdev", "acme/core", "pr:707")
	mu.Lock()
	prBody = "CC @gusdev please verify edge case"
	prUpdatedAt = baseT.Add(20 * time.Minute)
	mu.Unlock()
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 1 {
		t.Fatalf("expected dismissed PR to wake on body @mention (synced=1), got %d err=%v", synced, err)
	}
	threads, _ = bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if len(threads) != 1 || !threads[0].MentionsSelf || threads[0].UnreadCount != 1 {
		t.Fatalf("unexpected woken PR after @mention: %+v", threads)
	}

	// 6. Close PR, sync, dismiss while closed, then reopen (closed -> open) -> wakes on reopen!
	mu.Lock()
	prState = "closed"
	prUpdatedAt = baseT.Add(25 * time.Minute)
	mu.Unlock()
	if _, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil {
		t.Fatalf("sync closed PR: %v", err)
	}
	threads, _ = bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	_, _ = bs.DeleteThread(ctx, threads[0].ID)
	mgr.ForgetThreadWatermark("github:gusdev", "acme/core", "pr:707")

	mu.Lock()
	prState = "open"
	prUpdatedAt = baseT.Add(30 * time.Minute)
	mu.Unlock()
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 1 {
		t.Fatalf("expected dismissed closed PR to wake on reopen (synced=1), got %d err=%v", synced, err)
	}
	threads, _ = bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
	if len(threads) != 1 || threads[0].GitHub.State != "open" || threads[0].UnreadCount != 1 {
		t.Fatalf("unexpected woken PR after reopen: %+v (gh=%+v)", threads, threads[0].GitHub)
	}
}

func TestMultiPageEffectiveReviewRetentionDismissalRenameAndTransientError(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	// 1. Direct ComputeCombinedReviewDecision identity tests across GitHub login renames (User.ID):
	//    - Reviewer ID=42 requests changes as "alice-old", then approves as "alice-new" -> APPROVED.
	prRename := &braingithub.PullRequest{
		Number: 900,
		User:   braingithub.GitHubUser{ID: 99, Login: "author-current"},
	}
	got := braingithub.ComputeCombinedReviewDecision(prRename, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{ID: 99, Login: "author-old"}, State: "COMMENTED", Body: "self note", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{ID: 42, Login: "alice-old"}, State: "CHANGES_REQUESTED", SubmittedAt: t0.Add(time.Minute)},
		{ID: 3, User: braingithub.GitHubUser{ID: 42, Login: "alice-new"}, State: "APPROVED", SubmittedAt: t0.Add(2 * time.Minute)},
	})
	if got != "APPROVED" {
		t.Fatalf("expected renamed reviewer's newer APPROVED to clear older CHANGES_REQUESTED via User.ID, got %q", got)
	}

	//    - Re-requesting review from renamed approver (even when fixture only populates new login) invalidates stale APPROVED.
	prRenameReReq := &braingithub.PullRequest{
		Number:             900,
		User:               braingithub.GitHubUser{ID: 99, Login: "author-current"},
		RequestedReviewers: []braingithub.GitHubUser{{Login: "alice-new"}},
	}
	got = braingithub.ComputeCombinedReviewDecision(prRenameReReq, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{ID: 42, Login: "alice-old"}, State: "APPROVED", SubmittedAt: t0},
		{ID: 2, User: braingithub.GitHubUser{ID: 42, Login: "alice-new"}, State: "COMMENTED", Body: "nit", SubmittedAt: t0.Add(time.Minute)},
	})
	if got != "REVIEW_REQUIRED" {
		t.Fatalf("expected re-request on renamed approver to invalidate stale APPROVED, got %q", got)
	}

	//    - Author who renamed mid-PR is still excluded as self-reviewer by User.ID.
	got = braingithub.ComputeCombinedReviewDecision(prRename, []braingithub.PullReview{
		{ID: 1, User: braingithub.GitHubUser{ID: 99, Login: "author-old"}, State: "COMMENTED", Body: "old handle self note", SubmittedAt: t0},
	})
	if got != "" {
		t.Fatalf("expected renamed PR author self-comment to yield empty decision, got %q", got)
	}

	// 2. End-to-end 12-page / 1,150-review PRs (lastPage = 12 > defaultGitHubMaxPages=10):
	//    - PR #901:
	//      * Page 1 (#1): Reviewer A (ID=501, "alice") submits CHANGES_REQUESTED.
	//      * Page 3 (#205, middle page!): Reviewer C (ID=503, "charlie") submits CHANGES_REQUESTED.
	//      * Pages 1..12: 1,147 bot COMMENTED reviews.
	//      * Page 12 (#1150): Reviewer B (ID=502, "bob") submits APPROVED.
	//    - PR #902:
	//      * Page 1 (#1): Reviewer A (ID=501, "alice") submits CHANGES_REQUESTED.
	//      * Pages 2..11: 1,000+ bot COMMENTED reviews.
	//      * Page 12 (#1149): Reviewer A's review is DISMISSED.
	//      * Page 12 (#1150): Reviewer B (ID=502, "bob") submits APPROVED.
	ctx := context.Background()
	bs := openTestStore(t)

	var (
		mu                sync.Mutex
		pr901UpdatedAt    = t0.Add(30 * time.Minute)
		pr901FailReviews  = false
		pr901Unblocked    = false
		pr901PagesFetched []int
	)

	buildPR901Reviews := func(unblocked bool) []map[string]any {
		total := 1150
		if unblocked {
			total = 1152
		}
		all := make([]map[string]any, 0, total)
		for id := 1; id <= 1150; id++ {
			ts := t0.Add(time.Duration(id) * time.Second).Format(time.RFC3339)
			switch id {
			case 1:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "CHANGES_REQUESTED",
					"body":         "Page-1 blocking race condition in WAL flush",
					"user":         map[string]any{"id": 501, "login": "alice", "name": "Alice"},
					"submitted_at": ts,
				})
			case 205:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "CHANGES_REQUESTED",
					"body":         "Page-3 middle-page auth check blocker",
					"user":         map[string]any{"id": 503, "login": "charlie", "name": "Charlie"},
					"submitted_at": ts,
				})
			case 1150:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "APPROVED",
					"body":         "Page-12 LGTM from Bob",
					"user":         map[string]any{"id": 502, "login": "bob", "name": "Bob"},
					"submitted_at": ts,
				})
			default:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "COMMENTED",
					"body":         "Bot lint comment #" + jsonNumberStr(id),
					"user":         map[string]any{"id": 900, "login": "lint-bot[bot]", "type": "Bot"},
					"submitted_at": ts,
				})
			}
		}
		if unblocked {
			// Alice's page-1 CHANGES_REQUESTED is DISMISSED, and Charlie approves under a renamed login (same User.ID=503)!
			all = append(all,
				map[string]any{
					"id":           1151,
					"state":        "DISMISSED",
					"body":         "Dismissed stale WAL review after refactor",
					"user":         map[string]any{"id": 501, "login": "alice", "name": "Alice"},
					"submitted_at": t0.Add(1151 * time.Second).Format(time.RFC3339),
				},
				map[string]any{
					"id":           1152,
					"state":        "APPROVED",
					"body":         "Auth check fixed, approving!",
					"user":         map[string]any{"id": 503, "login": "charlie-renamed", "name": "Charlie"},
					"submitted_at": t0.Add(1152 * time.Second).Format(time.RFC3339),
				},
			)
		}
		return all
	}

	buildPR902Reviews := func() []map[string]any {
		const total = 1150
		all := make([]map[string]any, 0, total)
		for id := 1; id <= total; id++ {
			ts := t0.Add(time.Duration(id) * time.Second).Format(time.RFC3339)
			switch id {
			case 1:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "CHANGES_REQUESTED",
					"body":         "Initial page-1 change request later dismissed",
					"user":         map[string]any{"id": 501, "login": "alice", "name": "Alice"},
					"submitted_at": ts,
				})
			case 1149:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "DISMISSED",
					"body":         "Reviewer A change request dismissed on page 12",
					"user":         map[string]any{"id": 501, "login": "alice", "name": "Alice"},
					"submitted_at": ts,
				})
			case 1150:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "APPROVED",
					"body":         "Approved on page 12 by Reviewer B",
					"user":         map[string]any{"id": 502, "login": "bob", "name": "Bob"},
					"submitted_at": ts,
				})
			default:
				all = append(all, map[string]any{
					"id":           id,
					"state":        "COMMENTED",
					"body":         "PR 902 bot comment #" + jsonNumberStr(id),
					"user":         map[string]any{"id": 900, "login": "lint-bot[bot]", "type": "Bot"},
					"submitted_at": ts,
				})
			}
		}
		return all
	}

	var srvURL string
	servePaginatedReviews := func(w http.ResponseWriter, r *http.Request, path string, items []map[string]any, recordPages *[]int) {
		page := 1
		if p := strings.TrimSpace(r.URL.Query().Get("page")); p != "" {
			_ = json.Unmarshal([]byte(p), &page)
		}
		if recordPages != nil {
			mu.Lock()
			*recordPages = append(*recordPages, page)
			mu.Unlock()
		}
		const perPage = 100
		lastPage := (len(items) + perPage - 1) / perPage
		if lastPage < 1 {
			lastPage = 1
		}
		start := (page - 1) * perPage
		if start > len(items) {
			start = len(items)
		}
		end := start + perPage
		if end > len(items) {
			end = len(items)
		}
		if page < lastPage {
			w.Header().Set("Link",
				`<`+srvURL+path+`?per_page=100&page=`+jsonNumberStr(page+1)+`>; rel="next", `+
					`<`+srvURL+path+`?per_page=100&page=`+jsonNumberStr(lastPage)+`>; rel="last"`)
		}
		writeJSONResp(w, http.StatusOK, items[start:end])
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		p901Upd := pr901UpdatedAt
		fail901Revs := pr901FailReviews
		unblocked901 := pr901Unblocked
		mu.Unlock()

		switch r.URL.Path {
		case "/user":
			writeJSONResp(w, http.StatusOK, map[string]any{"id": 1, "login": "gusdev", "name": "Gustavo"})
		case "/notifications":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/users/gusdev/events":
			writeJSONResp(w, http.StatusOK, []any{})
		case "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "author:gusdev") {
				writeJSONResp(w, http.StatusOK, map[string]any{
					"items": []map[string]any{
						{
							"number":         901,
							"title":          "High-volume blocked PR across 12 review pages",
							"state":          "open",
							"html_url":       "https://github.com/acme/core/pull/901",
							"repository_url": srvURL + "/repos/acme/core",
							"user":           map[string]any{"id": 1, "login": "gusdev"},
							"created_at":     t0,
							"updated_at":     p901Upd,
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/901"},
						},
						{
							"number":         902,
							"title":          "High-volume dismissed-then-approved PR across 12 review pages",
							"state":          "open",
							"html_url":       "https://github.com/acme/core/pull/902",
							"repository_url": srvURL + "/repos/acme/core",
							"user":           map[string]any{"id": 1, "login": "gusdev"},
							"created_at":     t0,
							"updated_at":     t0.Add(30 * time.Minute),
							"pull_request":   map[string]any{"html_url": "https://github.com/acme/core/pull/902"},
						},
					},
				})
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"items": []any{}})

		case "/repos/acme/core/pulls/901":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     901,
				"title":      "High-volume blocked PR across 12 review pages",
				"state":      "open",
				"html_url":   "https://github.com/acme/core/pull/901",
				"user":       map[string]any{"id": 1, "login": "gusdev"},
				"created_at": t0,
				"updated_at": p901Upd,
				"head":       map[string]any{"ref": "feat/wal-12p", "sha": "sha901", "repo": map[string]any{"full_name": "acme/core"}},
				"base":       map[string]any{"ref": "main", "sha": "base0", "repo": map[string]any{"full_name": "acme/core"}},
			})

		case "/repos/acme/core/pulls/901/reviews":
			if fail901Revs {
				writeJSONResp(w, http.StatusBadGateway, map[string]any{"message": "upstream gateway error"})
				return
			}
			servePaginatedReviews(w, r, "/repos/acme/core/pulls/901/reviews", buildPR901Reviews(unblocked901), &pr901PagesFetched)

		case "/repos/acme/core/pulls/902":
			writeJSONResp(w, http.StatusOK, map[string]any{
				"number":     902,
				"title":      "High-volume dismissed-then-approved PR across 12 review pages",
				"state":      "open",
				"html_url":   "https://github.com/acme/core/pull/902",
				"user":       map[string]any{"id": 1, "login": "gusdev"},
				"created_at": t0,
				"updated_at": t0.Add(30 * time.Minute),
				"head":       map[string]any{"ref": "feat/dismissed-12p", "sha": "sha902", "repo": map[string]any{"full_name": "acme/core"}},
				"base":       map[string]any{"ref": "main", "sha": "base0", "repo": map[string]any{"full_name": "acme/core"}},
			})

		case "/repos/acme/core/pulls/902/reviews":
			servePaginatedReviews(w, r, "/repos/acme/core/pulls/902/reviews", buildPR902Reviews(), nil)

		default:
			if strings.HasSuffix(r.URL.Path, "/comments") {
				writeJSONResp(w, http.StatusOK, []any{})
				return
			}
			if strings.HasSuffix(r.URL.Path, "/check-runs") {
				writeJSONResp(w, http.StatusOK, map[string]any{"total_count": 0, "check_runs": []any{}})
				return
			}
			if strings.HasSuffix(r.URL.Path, "/status") {
				writeJSONResp(w, http.StatusOK, map[string]any{"state": "", "statuses": []any{}})
				return
			}
			writeJSONResp(w, http.StatusNotFound, map[string]any{"message": "unhandled " + r.URL.Path})
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	cli := braingithub.NewClient(braingithub.ClientOptions{
		HTTPClient:     srv.Client(),
		DefaultAPIBase: srv.URL,
		LookupSecret: func(_ context.Context, key string) (string, bool) {
			return "ghp_tok1234567890", key == "GITHUB_TOKEN"
		},
	})

	// Verify ListPullReviews(..., 0) walks all 12 pages sequentially (1..12) without skipping middle pages or truncating at 250.
	allRevs, err := cli.ListPullReviews(ctx, srv.URL, "vault", "acme", "core", 901, 0)
	if err != nil || len(allRevs) != 1150 {
		t.Fatalf("expected ListPullReviews(..., 0) to return all 1150 reviews across 12 pages, got len=%d err=%v", len(allRevs), err)
	}
	if allRevs[0].ID != 1 || allRevs[0].State != "CHANGES_REQUESTED" || allRevs[204].ID != 205 || allRevs[1149].ID != 1150 {
		t.Fatalf("unexpected review positions in full 12-page fetch: first=%+v mid=%+v last=%+v", allRevs[0], allRevs[204], allRevs[1149])
	}
	mu.Lock()
	gotPages := append([]int(nil), pr901PagesFetched...)
	pr901PagesFetched = nil
	mu.Unlock()
	if len(gotPages) != 12 {
		t.Fatalf("expected sequential fetch of all 12 pages, got %v", gotPages)
	}
	for i := 0; i < 12; i++ {
		if gotPages[i] != i+1 {
			t.Fatalf("expected sequential page %d at index %d, got %v", i+1, i, gotPages)
		}
	}

	mgr, err := braingithub.NewManager(ctx, braingithub.ManagerOptions{Store: bs, Client: cli})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	cfg := brainstore.DefaultGitHubAccountConfig("github:gusdev", "gusdev", "Gustavo")
	cfg.APIBase = srv.URL
	cfg.Enabled = true
	_, _ = bs.UpsertGitHubAccountConfig(ctx, cfg)

	// Poll 1: Hydrate PR #901 (blocked on page 1 + page 3 despite page 12 approval) and PR #902 (page 1 dismissed on page 12 + approved).
	if synced, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil || synced != 2 {
		t.Fatalf("Poll 1 expected 2 PRs synced, got %d err=%v", synced, err)
	}

	findThreads := func() map[string]brainstore.IncomingThread {
		list, lErr := bs.ListThreads(ctx, brainstore.ThreadFilter{Profile: "github:gusdev"})
		if lErr != nil {
			t.Fatalf("ListThreads: %v", lErr)
		}
		m := make(map[string]brainstore.IncomingThread, len(list))
		for _, th := range list {
			m[th.ThreadTS] = th
		}
		return m
	}

	byTS := findThreads()
	th901 := byTS["pr:901"]
	if th901.GitHub == nil || th901.GitHub.ReviewDecision != "CHANGES_REQUESTED" {
		t.Fatalf("PR #901 MUST report ReviewDecision=CHANGES_REQUESTED (not APPROVED!), got %+v", th901.GitHub)
	}
	_, msgs901, err := bs.GetThreadDetail(ctx, th901.ID)
	if err != nil {
		t.Fatalf("GetThreadDetail(pr:901): %v", err)
	}
	// Expected messages: 1 root PR message + 2 older active blocking reviews (#1 on page 1, #205 on page 3) + 250 newest reviews (#901..#1150) = 253!
	if len(msgs901) != 253 {
		t.Fatalf("expected bounded 253 messages on PR #901 (1 root + 2 older blocking reviews + 250 newest), got %d", len(msgs901))
	}
	var sawPage1Block, sawPage3Block, sawPage12Approve bool
	for _, m := range msgs901 {
		if strings.Contains(m.RenderedText, "Page-1 blocking race condition in WAL flush") {
			sawPage1Block = true
		}
		if strings.Contains(m.RenderedText, "Page-3 middle-page auth check blocker") {
			sawPage3Block = true
		}
		if strings.Contains(m.RenderedText, "Page-12 LGTM from Bob") {
			sawPage12Approve = true
		}
	}
	if !sawPage1Block || !sawPage3Block || !sawPage12Approve {
		t.Fatalf("expected page-1 blocker (%v), page-3 blocker (%v), and page-12 approval (%v) in thread messages",
			sawPage1Block, sawPage3Block, sawPage12Approve)
	}

	th902 := byTS["pr:902"]
	if th902.GitHub == nil || th902.GitHub.ReviewDecision != "APPROVED" {
		t.Fatalf("PR #902 (page-1 CHANGES_REQUESTED + page-12 DISMISSED + Reviewer B APPROVED) expected APPROVED, got %+v", th902.GitHub)
	}
	_, msgs902, err := bs.GetThreadDetail(ctx, th902.ID)
	if err != nil {
		t.Fatalf("GetThreadDetail(pr:902): %v", err)
	}
	// On PR #902, Reviewer A's page-1 CHANGES_REQUESTED was DISMISSED on page 12, so 0 older active reviews + 250 newest + 1 root = 251!
	if len(msgs902) != 251 {
		t.Fatalf("expected bounded 251 messages on PR #902 (1 root + 250 newest), got %d", len(msgs902))
	}
	var sawDismissed902 bool
	for _, m := range msgs902 {
		if m.Source == "gh_review_dismissed" && strings.Contains(m.RenderedText, "💬 Review dismissed") {
			sawDismissed902 = true
		}
	}
	if !sawDismissed902 {
		t.Fatalf("expected page-12 DISMISSED review rendered in PR #902 thread messages")
	}

	// Poll 2: Simulate transient HTTP 502 on /pulls/901/reviews after clearing watermarks and advancing pr.UpdatedAt.
	// Stored ReviewDecision="CHANGES_REQUESTED" MUST survive in SQLite instead of being wiped to ""!
	mgr.ClearProfileWatermarks("github:gusdev")
	mu.Lock()
	pr901UpdatedAt = t0.Add(35 * time.Minute)
	pr901FailReviews = true
	pr901Unblocked = true
	mu.Unlock()

	if _, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil {
		t.Fatalf("Poll 2 ForceSync during transient reviews failure: %v", err)
	}
	th901AfterTransient := findThreads()["pr:901"]
	if th901AfterTransient.GitHub == nil || th901AfterTransient.GitHub.ReviewDecision != "CHANGES_REQUESTED" {
		t.Fatalf("expected stored ReviewDecision=CHANGES_REQUESTED preserved across transient ListPullReviews error, got %+v", th901AfterTransient.GitHub)
	}

	// Poll 3: /pulls/901/reviews recovers WITHOUT another pr.UpdatedAt bump -> watermark retry fetches all 12 pages
	// (including page-12 DISMISSED for Alice and APPROVED for renamed Charlie) and updates ReviewDecision to APPROVED!
	mu.Lock()
	pr901FailReviews = false
	mu.Unlock()

	if _, err := mgr.ForceSync(ctx, "github:gusdev"); err != nil {
		t.Fatalf("Poll 3 ForceSync after reviews recovery: %v", err)
	}
	th901Unblocked := findThreads()["pr:901"]
	if th901Unblocked.GitHub == nil || th901Unblocked.GitHub.ReviewDecision != "APPROVED" {
		t.Fatalf("expected PR #901 to transition to ReviewDecision=APPROVED after recovery, got %+v", th901Unblocked.GitHub)
	}
}
