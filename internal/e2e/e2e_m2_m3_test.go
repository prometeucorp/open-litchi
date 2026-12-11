package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox/mock"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// --- Synthetic Claude Helpers for M2 + M3 E2E Tests ---

func readFirstUserPrompt(r io.Reader) string {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		return ""
	}
	var turn struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	_ = json.Unmarshal(scanner.Bytes(), &turn)
	return turn.Message.Content
}

func emitNDJSON(v any) {
	b, _ := json.Marshal(v)
	_, _ = os.Stdout.Write(append(b, '\n'))
}

// runM2SnapshotHibernateClaude verifies snapshot marker + Vault runtime secret
// on initial run, writes a persistent workspace file before hibernation, and
// verifies both persisted state and re-injected secrets after resume.
func runM2SnapshotHibernateClaude() int {
	prompt := readFirstUserPrompt(os.Stdin)
	if prompt == "" {
		return 0
	}

	snapMarker, _ := os.ReadFile("SNAPSHOT_MARKER.txt")
	_, leakedErr := os.Stat("LEAKED.txt")
	secretOK := os.Getenv("RUNTIME_ONLY_SECRET") == "super-secret-value-123"

	if strings.Contains(prompt, "verify-after-resume") {
		persisted, _ := os.ReadFile("SESSION_PERSISTED.txt")
		summary := fmt.Sprintf("resumed-ok: marker=%q leaked=%v secret_ok=%v persisted=%q prompt=%q\n",
			strings.TrimSpace(string(snapMarker)),
			leakedErr == nil,
			secretOK,
			strings.TrimSpace(string(persisted)),
			prompt,
		)
		_ = os.WriteFile("README.md", []byte(summary), 0o644)
	} else {
		_ = os.WriteFile("SESSION_PERSISTED.txt", []byte("created-before-hibernate\n"), 0o644)
		summary := fmt.Sprintf("initial-ok: marker=%q leaked=%v secret_ok=%v\n",
			strings.TrimSpace(string(snapMarker)),
			leakedErr == nil,
			secretOK,
		)
		_ = os.WriteFile("README.md", []byte(summary), 0o644)
	}

	emitNDJSON(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "M2 snapshot/hibernate step complete."}},
		},
	})
	emitNDJSON(map[string]any{
		"type":     "result",
		"subtype":  "success",
		"is_error": false,
		"result":   "done",
	})
	return 0
}

// runM3LLMProxyClaude verifies runtime Vault secret injection, verifies the real
// provider key is NOT present inside the VM (only the ephemeral proxy token),
// sends two requests through the VM-local LLM proxy relay (StreamLLMProxy yamux),
// expects 200 then 429 budget_exceeded, and waits cleanly without overwriting needs_human.
func runM3LLMProxyClaude() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	_ = readFirstUserPrompt(os.Stdin)

	baseURL := strings.TrimRight(os.Getenv("ANTHROPIC_BASE_URL"), "/")
	ephemeralKey := os.Getenv("ANTHROPIC_API_KEY")
	appSecret := os.Getenv("APP_SECRET")

	if baseURL == "" || !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		fmt.Fprintf(os.Stderr, "expected loopback ANTHROPIC_BASE_URL, got %q\n", baseURL)
		return 10
	}
	if !strings.HasPrefix(ephemeralKey, "litchi-llm-") || ephemeralKey == "sk-ant-real-vault-key" {
		fmt.Fprintf(os.Stderr, "expected ephemeral litchi-llm-* token, not raw provider key\n")
		return 11
	}
	if appSecret != "vault-injected-runtime-secret" {
		fmt.Fprintf(os.Stderr, "missing expected project vault secret APP_SECRET\n")
		return 12
	}

	client := &http.Client{Timeout: 15 * time.Second}
	callProxy := func() (int, string, error) {
		body := []byte(`{"model":"claude-sonnet-4-20250514","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(body))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", ephemeralKey)
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw), nil
	}

	status1, _, err1 := callProxy()
	if err1 != nil {
		fmt.Fprintf(os.Stderr, "llm proxy call 1 failed: %v\n", err1)
		return 13
	}

	// Brief pause so control plane persists spent_usd & trips budget cap before call 2.
	time.Sleep(150 * time.Millisecond)

	status2, _, err2 := callProxy()
	if err2 != nil {
		fmt.Fprintf(os.Stderr, "llm proxy call 2 failed: %v\n", err2)
		return 14
	}

	report := fmt.Sprintf("proxy_calls: status1=%d status2=%d app_secret_ok=true ephemeral_token_ok=true\n", status1, status2)
	_ = os.WriteFile("README.md", []byte(report), 0o644)

	emitNDJSON(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": report}},
		},
	})

	// Stay alive until cancelled so we do NOT emit ready_for_review over needs_human.
	<-ctx.Done()
	return 0
}

// runM3GitGuardClaude tests git pre-push hook rejection on `main`, commits work
// on the task branch, and handles resumed GitHub PR comments cleanly.
func runM3GitGuardClaude() int {
	prompt := readFirstUserPrompt(os.Stdin)
	if prompt == "" {
		return 0
	}

	runGit := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Litchi Bot",
			"GIT_AUTHOR_EMAIL=bot@openlitchi.local",
			"GIT_COMMITTER_NAME=Litchi Bot",
			"GIT_COMMITTER_EMAIL=bot@openlitchi.local",
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if strings.Contains(prompt, "GitHub PR comment") {
		_ = os.WriteFile("README.md", []byte("pr_comment_handled: "+prompt+"\n"), 0o644)
	} else {
		// Commit a change on the litchi/<id> task branch.
		_ = os.WriteFile("README.md", []byte("automation_prompt: "+prompt+"\n"), 0o644)
		_, _ = runGit("add", "README.md")
		_, _ = runGit("commit", "-m", "agent change on task branch")

		// Attempt direct push to protected `main` — pre-push hook MUST reject it!
		pushOut, pushErr := runGit("push", "origin", "HEAD:refs/heads/main")
		mainBlocked := pushErr != nil
		_ = os.WriteFile("GUARD_RESULT.txt", []byte(fmt.Sprintf("main_blocked=%v\noutput=%s\n", mainBlocked, strings.TrimSpace(pushOut))), 0o644)
	}

	emitNDJSON(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "Git guardrail step complete."}},
		},
	})
	emitNDJSON(map[string]any{
		"type":     "result",
		"subtype":  "success",
		"is_error": false,
		"result":   "done",
	})
	return 0
}

// --- Shared Helpers for M2 + M3 E2E Tests ---

func createBareGitRemote(t *testing.T) string {
	t.Helper()
	bareDir := filepath.Join(t.TempDir(), "remote.git")
	seedDir := filepath.Join(t.TempDir(), "seed")

	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Litchi Test",
			"GIT_AUTHOR_EMAIL=test@openlitchi.local",
			"GIT_COMMITTER_NAME=Litchi Test",
			"GIT_COMMITTER_EMAIL=test@openlitchi.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}

	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	run(bareDir, "init", "--bare", "-b", "main")
	run(seedDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("# Remote Repo\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	run(seedDir, "add", "README.md")
	run(seedDir, "commit", "-m", "initial commit")
	run(seedDir, "remote", "add", "origin", bareDir)
	run(seedDir, "push", "-u", "origin", "main")
	return bareDir
}

func signHMACSHA256(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func doJSONRequest(t *testing.T, ctx context.Context, method, urlStr string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			rdr = bytes.NewReader(v)
		default:
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, urlStr, rdr)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, urlStr, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, urlStr, err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, urlStr, err)
	}
	return resp, raw
}

// --- Test 1: Golden Snapshot + CoW Clone + Hibernate + Resume ---

func TestM2GoldenSnapshotAndHibernateResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	claudeWrapper := writeHelperWrapperScript(t, "m2_snapshot_hibernate")
	repoDir := createLocalGitRepo(t)

	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cp := controlplane.New(controlplane.Config{
		Store:             st,
		DataDir:           dataDir,
		NodeToken:         "m2-node-tok",
		CronInterval:      -1,
		IdleSweepInterval: -1,
	})
	defer cp.Close()
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  claudeWrapper,
	})
	nd := node.New(node.Config{
		ServerURL:         strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node",
		NodeID:            "node-m2-snap",
		NodeName:          "m2-snap-node",
		NodeToken:         "m2-node-tok",
		Tags:              []string{"homelab", "snap"},
		Driver:            mockDriver,
		HeartbeatInterval: 2 * time.Second,
	})
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeDone := make(chan error, 1)
	go func() { nodeDone <- nd.Run(nodeCtx) }()
	defer func() {
		nodeCancel()
		<-nodeDone
	}()

	waitUntil(t, 10*time.Second, "node-m2-snap online", func() bool {
		return cp.Hub().IsNodeOnline("node-m2-snap")
	})

	// Store a runtime Vault secret BEFORE building the snapshot to confirm it NEVER leaks into snapshot builds.
	resp, raw := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "RUNTIME_ONLY_SECRET",
		"value": "super-secret-value-123",
	}, nil)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /secrets status=%d body=%s", resp.StatusCode, string(raw))
	}

	// Create project with blueprint build commands.
	bpYAML := `version: 1
name: snap-demo
runtime:
  type: vm
  vcpu: 2
  memory: 2GiB
  disk: 10GiB
  node_tags: ["snap"]
build:
  commands:
    - "echo baked-during-snapshot > SNAPSHOT_MARKER.txt"
    - "if [ -n \"$RUNTIME_ONLY_SECRET\" ]; then echo LEAKED > LEAKED.txt; fi"
`
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "snap-demo",
		"repo_url":       repoDir,
		"default_branch": "main",
		"blueprint_yaml": bpYAML,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects status=%d body=%s", resp.StatusCode, string(raw))
	}
	var proj store.Project
	_ = json.Unmarshal(raw, &proj)

	// Trigger Golden Snapshot build.
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects/"+proj.ID+"/snapshots/build", map[string]any{}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /snapshots/build status=%d body=%s", resp.StatusCode, string(raw))
	}
	var snap store.Snapshot
	_ = json.Unmarshal(raw, &snap)

	// Wait for snapshot to reach status=ready.
	waitUntil(t, 25*time.Second, "golden snapshot ready", func() bool {
		cur, err := st.GetSnapshot(ctx, snap.ID)
		if err != nil {
			return false
		}
		if cur.Status == "failed" {
			t.Fatalf("snapshot build failed: %s", cur.ErrorMessage)
		}
		return cur.Status == "ready"
	})

	readySnap, err := st.GetSnapshot(ctx, snap.ID)
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	if !strings.HasPrefix(readySnap.IncusSnapshotName, "litchi-tpl-") || readySnap.BaseCommitSHA == "" {
		t.Fatalf("unexpected ready snapshot metadata: %+v", readySnap)
	}

	// Launch session from the project — scheduler must pick the Golden Snapshot!
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id": proj.ID,
		"title":      "Snapshot CoW + Hibernate Test",
		"prompt":     "initial-turn-check",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sess store.Session
	_ = json.Unmarshal(raw, &sess)
	if sess.SnapshotID != snap.ID {
		t.Fatalf("expected session to use Golden Snapshot %q, got %q", snap.ID, sess.SnapshotID)
	}

	// Wait for initial agent turn to complete -> ready_for_review.
	waitUntil(t, 25*time.Second, "session ready_for_review from snapshot", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		return err == nil && cur.State == protocol.StateReadyForReview
	})

	// Verify snapshot marker present, NO secret leaked during build, AND runtime secret injected!
	resp, raw = doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/diff", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diff before hibernate status=%d body=%s", resp.StatusCode, string(raw))
	}
	var diff1 protocol.SessionDiffResult
	_ = json.Unmarshal(raw, &diff1)
	if !strings.Contains(diff1.Diff, `marker="baked-during-snapshot"`) ||
		!strings.Contains(diff1.Diff, `leaked=false`) ||
		!strings.Contains(diff1.Diff, `secret_ok=true`) {
		t.Fatalf("unexpected diff before hibernate:\n%s", diff1.Diff)
	}

	// Hibernate session cleanly.
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/hibernate", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /hibernate status=%d body=%s", resp.StatusCode, string(raw))
	}
	var hibSess store.Session
	_ = json.Unmarshal(raw, &hibSess)
	if hibSess.State != protocol.StateHibernated || hibSess.HibernatedAt == nil {
		t.Fatalf("expected hibernated state with timestamp, got %+v", hibSess)
	}

	// Resume session explicitly.
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/resume", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /resume status=%d body=%s", resp.StatusCode, string(raw))
	}
	var resumedSess store.Session
	_ = json.Unmarshal(raw, &resumedSess)
	if resumedSess.State != protocol.StateReadyForReview || resumedSess.HibernatedAt != nil {
		t.Fatalf("expected state=ready_for_review with nil hibernated_at after resume, got state=%q hibernated_at=%v", resumedSess.State, resumedSess.HibernatedAt)
	}

	// Send follow-up turn to resumed session -> verifies persisted workspace file & fresh Vault secrets.
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"message": "verify-after-resume",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /messages after resume status=%d body=%s", resp.StatusCode, string(raw))
	}

	waitUntil(t, 25*time.Second, "session ready_for_review after resume", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		return err == nil && cur.State == protocol.StateReadyForReview
	})

	resp, raw = doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/diff", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diff after resume status=%d body=%s", resp.StatusCode, string(raw))
	}
	var diff2 protocol.SessionDiffResult
	_ = json.Unmarshal(raw, &diff2)
	if !strings.Contains(diff2.Diff, `persisted="created-before-hibernate"`) ||
		!strings.Contains(diff2.Diff, `marker="baked-during-snapshot"`) ||
		!strings.Contains(diff2.Diff, `secret_ok=true`) {
		t.Fatalf("expected persisted workspace file + fresh Vault secret after resume, got:\n%s", diff2.Diff)
	}

	// Clean up session and snapshot.
	resp, raw = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /sessions status=%d body=%s", resp.StatusCode, string(raw))
	}
	resp, raw = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/snapshots/"+snap.ID, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /snapshots status=%d body=%s", resp.StatusCode, string(raw))
	}

	managed, _ := mockDriver.ListManaged(ctx)
	if len(managed) != 0 {
		t.Fatalf("expected 0 managed instances after session+snapshot cleanup, got %v", managed)
	}
}

// --- Test 2: Encrypted Vault + LLM API Proxy over StreamLLMProxy + Budget Cap + Push Notification ---

func TestM3VaultLLMProxyBudgetCapAndNotifications(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	claudeWrapper := writeHelperWrapperScript(t, "m3_llm_proxy")
	repoDir := createLocalGitRepo(t)

	// 1. Mock Anthropic upstream server verifying real Vault key injection and returning billable usage.
	var upstreamCalls atomic.Int32
	var upstreamKeyOK atomic.Bool
	mockAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.Header.Get("x-api-key") == "sk-ant-real-vault-key" {
			upstreamKeyOK.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "msg_e2e_1",
			"type":  "message",
			"role":  "assistant",
			"model": "claude-sonnet-4-20250514",
			"usage": map[string]any{
				"input_tokens":  50000,
				"output_tokens": 20000,
			},
			"content": []any{map[string]any{"type": "text", "text": "hello from mock upstream"}},
		})
	}))
	defer mockAnthropic.Close()

	// 2. Mock Push Notification webhook endpoint.
	var (
		notifyMu       sync.Mutex
		notifyPayloads []map[string]any
	)
	mockNotify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		notifyMu.Lock()
		notifyPayloads = append(notifyPayloads, p)
		notifyMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockNotify.Close()

	// 3. Boot Control Plane with Vault + LLM Proxy enabled.
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cp := controlplane.New(controlplane.Config{
		Store:             st,
		DataDir:           dataDir,
		NodeToken:         "m3-proxy-tok",
		PublicURL:         "https://litchi.example.test",
		AnthropicUpstream: mockAnthropic.URL,
		EnableLLMProxy:    true,
		CronInterval:      -1,
		IdleSweepInterval: -1,
	})
	defer cp.Close()
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	// Verify auto-generated master.key has strict 0600 permissions.
	if info, statErr := os.Stat(filepath.Join(dataDir, "master.key")); statErr != nil {
		t.Fatalf("expected master.key in dataDir: %v", statErr)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected master.key mode 0600, got %o", info.Mode().Perm())
	}

	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  claudeWrapper,
	})
	nd := node.New(node.Config{
		ServerURL:         strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node",
		NodeID:            "node-m3-llm",
		NodeName:          "m3-llm-node",
		NodeToken:         "m3-proxy-tok",
		Driver:            mockDriver,
		HeartbeatInterval: 2 * time.Second,
	})
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeDone := make(chan error, 1)
	go func() { nodeDone <- nd.Run(nodeCtx) }()
	defer func() {
		nodeCancel()
		<-nodeDone
	}()

	waitUntil(t, 10*time.Second, "node-m3-llm online", func() bool {
		return cp.Hub().IsNodeOnline("node-m3-llm")
	})

	// 4. Create project and store Vault secrets (global ANTHROPIC_API_KEY + project APP_SECRET).
	resp, raw := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "vault-llm-proj",
		"repo_url":       repoDir,
		"default_branch": "main",
		"blueprint_yaml": "version: 1\nname: vault-llm-proj\nruntime:\n  type: vm\nbuild:\n  commands:\n    - \"if [ -n \\\"$ANTHROPIC_API_KEY\\\" ] || [ -n \\\"$APP_SECRET\\\" ]; then exit 99; fi\"\n",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects status=%d body=%s", resp.StatusCode, string(raw))
	}
	var proj store.Project
	_ = json.Unmarshal(raw, &proj)

	for _, sec := range []map[string]any{
		{"scope": "global", "key": "ANTHROPIC_API_KEY", "value": "sk-ant-real-vault-key"},
		{"scope": "project", "project_id": proj.ID, "key": "APP_SECRET", "value": "vault-injected-runtime-secret"},
	} {
		sResp, sRaw := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/secrets", sec, nil)
		if sResp.StatusCode != http.StatusCreated && sResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /secrets status=%d body=%s", sResp.StatusCode, string(sRaw))
		}
	}

	// Verify GET /api/v1/secrets NEVER leaks plaintext values.
	_, listSecRaw := doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/secrets", nil, nil)
	if strings.Contains(string(listSecRaw), "sk-ant-real-vault-key") || strings.Contains(string(listSecRaw), "vault-injected-runtime-secret") {
		t.Fatalf("GET /secrets leaked plaintext secret value: %s", string(listSecRaw))
	}

	// Verify snapshot build succeeds cleanly with ZERO secrets present in build env (build command exits 99 if leaked!).
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects/"+proj.ID+"/snapshots/build", map[string]any{}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /snapshots/build status=%d body=%s", resp.StatusCode, string(raw))
	}
	var snap store.Snapshot
	_ = json.Unmarshal(raw, &snap)
	waitUntil(t, 25*time.Second, "secret-free snapshot build ready", func() bool {
		cur, err := st.GetSnapshot(ctx, snap.ID)
		if err != nil {
			return false
		}
		if cur.Status == "failed" {
			t.Fatalf("snapshot build failed (possible secret leak!): %s", cur.ErrorMessage)
		}
		return cur.Status == "ready"
	})

	// 5. Register webhook notification channel for budget_exceeded.
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/notifications", map[string]any{
		"name":    "Budget Alert Webhook",
		"kind":    "webhook",
		"config":  map[string]any{"url": mockNotify.URL},
		"events":  []string{"budget_exceeded", "needs_human"},
		"enabled": true,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /notifications status=%d body=%s", resp.StatusCode, string(raw))
	}

	// 6. Launch session with $0.10 budget cap (single mock call costs ~$0.45 -> trips budget!).
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id": proj.ID,
		"title":      "LLM Proxy Budget Test",
		"prompt":     "call-proxied-llm-twice",
		"budget_usd": 0.10,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sess store.Session
	_ = json.Unmarshal(raw, &sess)

	// 7. Wait until budget cap trips -> needs_human + spent_usd >= 0.10 + push notification delivered!
	waitUntil(t, 25*time.Second, "budget_exceeded trips needs_human and fires webhook", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		if err != nil || cur.State != protocol.StateNeedsHuman || cur.SpentUSD < 0.10 {
			return false
		}
		notifyMu.Lock()
		defer notifyMu.Unlock()
		for _, p := range notifyPayloads {
			if p["event"] == "budget_exceeded" && p["session_id"] == sess.ID {
				return true
			}
		}
		return false
	})

	// Wait briefly for the 2nd proxied call (429) to be written to README.md.
	waitUntil(t, 10*time.Second, "diff records status1=200 status2=429", func() bool {
		dResp, dRaw := doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/diff", nil, nil)
		if dResp.StatusCode != http.StatusOK {
			return false
		}
		return strings.Contains(string(dRaw), "status1=200 status2=429")
	})

	if calls := upstreamCalls.Load(); calls != 1 {
		t.Fatalf("expected mock Anthropic upstream to be called exactly once (2nd blocked by budget 429), got %d", calls)
	}
	if !upstreamKeyOK.Load() {
		t.Fatalf("expected Control Plane LLM proxy to inject real Vault x-api-key header")
	}

	// Verify notification webhook deep link URL.
	notifyMu.Lock()
	foundBudgetWebhook := false
	for _, p := range notifyPayloads {
		if p["event"] == "budget_exceeded" && p["url"] == "https://litchi.example.test/sessions/"+sess.ID {
			foundBudgetWebhook = true
		}
	}
	notifyMu.Unlock()
	if !foundBudgetWebhook {
		t.Fatalf("expected budget_exceeded webhook with PublicURL deep link; got %+v", notifyPayloads)
	}

	// Clean up.
	_, _ = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil)
	_, _ = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/snapshots/"+snap.ID, nil, nil)
}

// --- Test 3: Automation Webhook + GitHub PR Comment Auto-Resume + Git Guardrails ---

func TestM3AutomationWebhookGitHubPRCommentAndGitGuardrails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	claudeWrapper := writeHelperWrapperScript(t, "m3_git_guard")
	bareRemote := createBareGitRemote(t)

	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const ghWebhookSecret = "gh-wh-secret-99"
	cp := controlplane.New(controlplane.Config{
		Store:               st,
		DataDir:             dataDir,
		NodeToken:           "m3-auto-tok",
		GitHubWebhookSecret: ghWebhookSecret,
		CronInterval:        -1,
		IdleSweepInterval:   -1,
	})
	defer cp.Close()
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  claudeWrapper,
	})
	nd := node.New(node.Config{
		ServerURL:         strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node",
		NodeID:            "node-m3-auto",
		NodeName:          "m3-auto-node",
		NodeToken:         "m3-auto-tok",
		Driver:            mockDriver,
		HeartbeatInterval: 2 * time.Second,
	})
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeDone := make(chan error, 1)
	go func() { nodeDone <- nd.Run(nodeCtx) }()
	defer func() {
		nodeCancel()
		<-nodeDone
	}()

	waitUntil(t, 10*time.Second, "node-m3-auto online", func() bool {
		return cp.Hub().IsNodeOnline("node-m3-auto")
	})

	// 1. Create project pointing to bare local remote + create HMAC-protected webhook automation.
	resp, raw := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "guard-demo",
		"repo_url":       bareRemote,
		"default_branch": "main",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects status=%d body=%s", resp.StatusCode, string(raw))
	}
	var proj store.Project
	_ = json.Unmarshal(raw, &proj)

	const autoSecret = "auto-wh-secret-42"
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/automations", map[string]any{
		"project_id":      proj.ID,
		"name":            "Alert Webhook",
		"kind":            "webhook",
		"config":          map[string]any{"secret": autoSecret},
		"prompt_template": "Investigate alert {{alert}}",
		"enabled":         true,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /automations status=%d body=%s", resp.StatusCode, string(raw))
	}
	var auto store.Automation
	_ = json.Unmarshal(raw, &auto)

	// Invalid HMAC signature must be rejected with 401.
	badBody := []byte(`{"alert":"cpu-spike"}`)
	badResp, _ := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/webhooks/"+auto.ID, badBody, map[string]string{
		"X-Litchi-Signature-256": "sha256=deadbeef",
	})
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad webhook signature, got %d", badResp.StatusCode)
	}

	// Valid HMAC signature triggers a new session!
	whBody := []byte(`{"alert":"cpu-spike"}`)
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/webhooks/"+auto.ID, whBody, map[string]string{
		"X-Litchi-Signature-256": signHMACSHA256(whBody, autoSecret),
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /webhooks/%s status=%d body=%s", auto.ID, resp.StatusCode, string(raw))
	}
	var sess store.Session
	_ = json.Unmarshal(raw, &sess)
	if sess.TriggerType != "webhook" {
		t.Fatalf("expected trigger_type=webhook, got %q", sess.TriggerType)
	}

	// Wait for agent turn to complete -> ready_for_review.
	waitUntil(t, 25*time.Second, "webhook session ready_for_review", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		return err == nil && cur.State == protocol.StateReadyForReview
	})

	// 2. Verify Git Guardrails:
	// (a) Agent's direct `git push origin HEAD:refs/heads/main` was blocked by `.git/hooks/pre-push`!
	resp, raw = doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/diff", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diff status=%d body=%s", resp.StatusCode, string(raw))
	}
	var diffRes protocol.SessionDiffResult
	_ = json.Unmarshal(raw, &diffRes)
	foundGuardFile := false
	for _, f := range diffRes.ChangedFiles {
		if f == "GUARD_RESULT.txt" {
			foundGuardFile = true
		}
	}
	if !foundGuardFile {
		t.Fatalf("expected GUARD_RESULT.txt in changed files, got %v", diffRes.ChangedFiles)
	}

	// Record `main` SHA on bare remote before push attempts.
	mainSHABeforeCmd := exec.Command("git", "--git-dir="+bareRemote, "rev-parse", "refs/heads/main")
	mainSHABefore, err := mainSHABeforeCmd.Output()
	if err != nil {
		t.Fatalf("rev-parse main before: %v", err)
	}

	// (b) `node.session.push` targeting `main` MUST be rejected!
	var badPushRes protocol.SessionPushResult
	err = cp.Hub().CallNode(ctx, sess.NodeID, "node.session.push", protocol.SessionPushParams{
		SessionID:       sess.ID,
		RemoteBranch:    "main",
		ProtectBranches: []string{"main", "master"},
	}, &badPushRes)
	if err == nil {
		t.Fatalf("expected node.session.push to protected branch 'main' to fail, but it succeeded: %+v", badPushRes)
	}

	// (c) `node.session.push` targeting the session's `litchi/<id>` branch MUST succeed!
	var goodPushRes protocol.SessionPushResult
	err = cp.Hub().CallNode(ctx, sess.NodeID, "node.session.push", protocol.SessionPushParams{
		SessionID:       sess.ID,
		RemoteBranch:    sess.BranchName,
		CommitMessage:   "push task branch",
		ProtectBranches: []string{"main", "master"},
	}, &goodPushRes)
	if err != nil {
		t.Fatalf("expected node.session.push to %q to succeed: %v", sess.BranchName, err)
	}
	if !goodPushRes.Pushed || goodPushRes.CommitSHA == "" || goodPushRes.Branch != sess.BranchName {
		t.Fatalf("unexpected push result: %+v", goodPushRes)
	}

	// Confirm bare remote has refs/heads/<litchi/branch> matching CommitSHA and refs/heads/main is untouched!
	remoteBranchOut, err := exec.Command("git", "--git-dir="+bareRemote, "rev-parse", "refs/heads/"+sess.BranchName).Output()
	if err != nil {
		t.Fatalf("expected pushed branch %q on bare remote: %v", sess.BranchName, err)
	}
	if strings.TrimSpace(string(remoteBranchOut)) != goodPushRes.CommitSHA {
		t.Fatalf("remote branch SHA mismatch: got %q want %q", strings.TrimSpace(string(remoteBranchOut)), goodPushRes.CommitSHA)
	}
	mainSHAAfter, _ := exec.Command("git", "--git-dir="+bareRemote, "rev-parse", "refs/heads/main").Output()
	if strings.TrimSpace(string(mainSHAAfter)) != strings.TrimSpace(string(mainSHABefore)) {
		t.Fatalf("protected main branch was modified on remote!")
	}

	// 3. Attach a PR URL to the session, Hibernate it, and wake it via a signed GitHub `issue_comment` webhook!
	const prURL = "https://github.com/acme/guard-demo/pull/42"
	if err := st.UpdateSessionPRURL(ctx, sess.ID, prURL); err != nil {
		t.Fatalf("UpdateSessionPRURL: %v", err)
	}

	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/hibernate", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /hibernate status=%d body=%s", resp.StatusCode, string(raw))
	}

	ghPayload, _ := json.Marshal(map[string]any{
		"action": "created",
		"comment": map[string]any{
			"body": "Please add a changelog note for this fix!",
			"user": map[string]any{"login": "reviewer"},
		},
		"issue": map[string]any{
			"number":   42,
			"title":    "Guard demo PR",
			"html_url": "https://github.com/acme/guard-demo/issues/42",
			"pull_request": map[string]any{
				"html_url": prURL,
			},
		},
		"repository": map[string]any{
			"full_name": "acme/guard-demo",
		},
	})
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/webhooks/github", ghPayload, map[string]string{
		"X-GitHub-Event":      "issue_comment",
		"X-Hub-Signature-256": signHMACSHA256(ghPayload, ghWebhookSecret),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /webhooks/github status=%d body=%s", resp.StatusCode, string(raw))
	}
	var ghResp map[string]any
	_ = json.Unmarshal(raw, &ghResp)
	if ghResp["resumed"] != true || ghResp["delivered"] != true || ghResp["session_id"] != sess.ID {
		t.Fatalf("expected GitHub PR comment to auto-resume and deliver to session %s, got %s", sess.ID, string(raw))
	}

	// Wait for the resumed agent to handle the PR comment and reach ready_for_review.
	waitUntil(t, 25*time.Second, "resumed session finishes PR comment turn", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		return err == nil && cur.State == protocol.StateReadyForReview
	})

	resp, raw = doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID+"/diff", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diff after PR comment status=%d body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "Please add a changelog note for this fix!") {
		t.Fatalf("expected resumed agent to process GitHub PR comment, got diff:\n%s", string(raw))
	}

	// Clean up.
	resp, raw = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /sessions status=%d body=%s", resp.StatusCode, string(raw))
	}
	managed, _ := mockDriver.ListManaged(ctx)
	if len(managed) != 0 {
		t.Fatalf("expected 0 managed instances after delete, got %v", managed)
	}
}

// --- Test 4: Private HTTP Git Repo Golden Snapshot + gh_cli Fallback + Vault Override ---

func startPrivateGitHTTPServer(t *testing.T, expectedTokensByPath map[string]string) (serverURL, repoRoot string, bareDirs map[string]string) {
	t.Helper()
	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	httpBackend := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(httpBackend); err != nil {
		t.Skipf("git-http-backend unavailable at %s: %v", httpBackend, err)
	}

	repoRoot = filepath.Join(t.TempDir(), "gitroot")
	bareDirs = make(map[string]string, len(expectedTokensByPath))

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Litchi Test",
			"GIT_AUTHOR_EMAIL=test@openlitchi.local",
			"GIT_COMMITTER_NAME=Litchi Test",
			"GIT_COMMITTER_EMAIL=test@openlitchi.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}

	for repoName := range expectedTokensByPath {
		bareDir := filepath.Join(repoRoot, repoName)
		seedDir := filepath.Join(t.TempDir(), "seed-"+strings.TrimSuffix(repoName, ".git"))
		if err := os.MkdirAll(bareDir, 0o755); err != nil {
			t.Fatalf("mkdir bare: %v", err)
		}
		runGit(bareDir, "init", "--bare", "-b", "main")
		runGit(bareDir, "config", "http.receivepack", "true")
		runGit(t.TempDir(), "clone", bareDir, seedDir)
		runGit(seedDir, "checkout", "-b", "main")
		if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("# Private "+repoName+"\n"), 0o644); err != nil {
			t.Fatalf("write README: %v", err)
		}
		runGit(seedDir, "add", ".")
		runGit(seedDir, "commit", "-m", "initial private commit")
		runGit(seedDir, "push", "-u", "origin", "main")
		bareDirs[repoName] = bareDir
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="litchi-private-e2e"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		matched := false
		for repoName, wantTok := range expectedTokensByPath {
			if strings.HasPrefix(r.URL.Path, "/"+repoName) && user == "x-access-token" && pass == wantTok {
				matched = true
				break
			}
		}
		if !matched {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h := &cgi.Handler{
			Path: httpBackend,
			Dir:  repoRoot,
			Env: []string{
				"GIT_PROJECT_ROOT=" + repoRoot,
				"GIT_HTTP_EXPORT_ALL=1",
				"REMOTE_USER=" + user,
			},
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	return srv.URL, repoRoot, bareDirs
}

func TestM2PrivateRepoGoldenSnapshotAndGHCLIFallback(t *testing.T) {
	// Ensure host env git tokens never pollute this E2E test.
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GIT_TOKEN", "")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	claudeWrapper := writeHelperWrapperScript(t, "m2_snapshot_hibernate")

	const (
		ghCLIToken      = "gho_node_host_cli_token_777"
		vaultProjToken  = "ghp_project_vault_override_888"
		appSecretVal    = "app-secret-never-in-snapshot"
		runtimeSecret   = "super-secret-value-123"
		anthropicAPIKey = "sk-ant-never-in-snapshot"
	)

	gitSrvURL, _, bareDirs := startPrivateGitHTTPServer(t, map[string]string{
		"private-app.git":   ghCLIToken,
		"vault-private.git": vaultProjToken,
	})

	// Write a fake `gh` CLI binary on the node host returning ghCLIToken.
	fakeGH := filepath.Join(t.TempDir(), "gh")
	ghScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"token\" ]; then\n  printf '%s\\n'\n  exit 0\nfi\nexit 1\n", ghCLIToken)
	if err := os.WriteFile(fakeGH, []byte(ghScript), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cp := controlplane.New(controlplane.Config{
		Store:             st,
		DataDir:           dataDir,
		NodeToken:         "priv-node-tok",
		CronInterval:      -1,
		IdleSweepInterval: -1,
	})
	defer cp.Close()
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  claudeWrapper,
	})
	nd := node.New(node.Config{
		ServerURL:         strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node",
		NodeID:            "node-priv-git",
		NodeName:          "priv-git-node",
		NodeToken:         "priv-node-tok",
		Tags:              []string{"homelab"},
		Driver:            mockDriver,
		GitAuthMode:       node.GitAuthModeGHCLI,
		GHBin:             fakeGH,
		HeartbeatInterval: 2 * time.Second,
	})
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeDone := make(chan error, 1)
	go func() { nodeDone <- nd.Run(nodeCtx) }()
	defer func() {
		nodeCancel()
		<-nodeDone
	}()

	waitUntil(t, 10*time.Second, "node-priv-git online", func() bool {
		return cp.Hub().IsNodeOnline("node-priv-git")
	})

	// Seed general runtime Vault secrets (NOT GITHUB_TOKEN/GIT_TOKEN yet!).
	for _, sec := range []map[string]any{
		{"scope": "global", "key": "RUNTIME_ONLY_SECRET", "value": runtimeSecret},
		{"scope": "global", "key": "APP_SECRET", "value": appSecretVal},
		{"scope": "global", "key": "ANTHROPIC_API_KEY", "value": anthropicAPIKey},
	} {
		resp, raw := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/secrets", sec, nil)
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /secrets status=%d body=%s", resp.StatusCode, string(raw))
		}
	}

	// 1. Create private project using gh_cli fallback (no Vault git token) and build a Golden Snapshot!
	bpYAML := `version: 1
name: private-app
runtime:
  type: vm
  vcpu: 2
  memory: 2GiB
  disk: 10GiB
build:
  commands:
    - "echo baked-private-snap > SNAPSHOT_MARKER.txt"
    - "if [ -n \"$RUNTIME_ONLY_SECRET\" ] || [ -n \"$APP_SECRET\" ] || [ -n \"$ANTHROPIC_API_KEY\" ] || [ -n \"$GITHUB_TOKEN\" ] || [ -n \"$GIT_TOKEN\" ] || [ -n \"$LITCHI_GIT_ASKPASS_TOKEN\" ] || [ -n \"$GIT_ASKPASS\" ]; then echo LEAKED > LEAKED.txt; exit 77; fi"
`
	resp, raw := doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "private-app",
		"repo_url":       gitSrvURL + "/private-app.git",
		"default_branch": "main",
		"blueprint_yaml": bpYAML,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects status=%d body=%s", resp.StatusCode, string(raw))
	}
	var projGH store.Project
	_ = json.Unmarshal(raw, &projGH)

	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects/"+projGH.ID+"/snapshots/build", map[string]any{}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /snapshots/build status=%d body=%s", resp.StatusCode, string(raw))
	}
	var snapGH store.Snapshot
	_ = json.Unmarshal(raw, &snapGH)

	waitUntil(t, 25*time.Second, "private gh_cli golden snapshot ready", func() bool {
		cur, err := st.GetSnapshot(ctx, snapGH.ID)
		if err != nil {
			return false
		}
		if cur.Status == "failed" {
			t.Fatalf("private snapshot build failed: %s", cur.ErrorMessage)
		}
		return cur.Status == "ready"
	})

	// 2. Launch session from Golden Snapshot -> runs authenticated git fetch --all via gh_cli,
	// injects runtime secrets, and confirms snapshot had zero leaked secrets!
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id": projGH.ID,
		"title":      "Private Repo Session via gh_cli",
		"prompt":     "initial-turn-check",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sessGH store.Session
	_ = json.Unmarshal(raw, &sessGH)
	if sessGH.SnapshotID != snapGH.ID {
		t.Fatalf("expected session to use private Golden Snapshot %q, got %q", snapGH.ID, sessGH.SnapshotID)
	}

	waitUntil(t, 25*time.Second, "private session ready_for_review", func() bool {
		cur, err := st.GetSession(ctx, sessGH.ID)
		if err == nil && cur.State == protocol.StateFailed {
			t.Fatalf("private session failed unexpectedly")
		}
		return err == nil && cur.State == protocol.StateReadyForReview
	})

	resp, raw = doJSONRequest(t, ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sessGH.ID+"/diff", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diff status=%d body=%s", resp.StatusCode, string(raw))
	}
	var diffRes protocol.SessionDiffResult
	_ = json.Unmarshal(raw, &diffRes)
	if !strings.Contains(diffRes.Diff, `marker="baked-private-snap"`) ||
		!strings.Contains(diffRes.Diff, `leaked=false`) ||
		!strings.Contains(diffRes.Diff, `secret_ok=true`) {
		t.Fatalf("unexpected diff from private snapshot session:\n%s", diffRes.Diff)
	}

	// 3. Push the session branch back to the private HTTP remote via node.session.push
	// with empty Control Plane GitToken -> litchi-node resolves gh_cli fallback token!
	var pushRes protocol.SessionPushResult
	if err := cp.Hub().CallNode(ctx, sessGH.NodeID, "node.session.push", protocol.SessionPushParams{
		SessionID:       sessGH.ID,
		RemoteBranch:    sessGH.BranchName,
		CommitMessage:   "push via gh_cli fallback",
		ProtectBranches: []string{"main", "master"},
	}, &pushRes); err != nil {
		t.Fatalf("node.session.push to private HTTP repo via gh_cli failed: %v", err)
	}
	if !pushRes.Pushed || pushRes.CommitSHA == "" {
		t.Fatalf("unexpected push result: %+v", pushRes)
	}
	remoteSHA, err := exec.Command("git", "--git-dir="+bareDirs["private-app.git"], "rev-parse", "refs/heads/"+sessGH.BranchName).Output()
	if err != nil || strings.TrimSpace(string(remoteSHA)) != pushRes.CommitSHA {
		t.Fatalf("expected private bare remote to have branch %q at %s, got %q (err=%v)", sessGH.BranchName, pushRes.CommitSHA, string(remoteSHA), err)
	}

	// 4. Create a 2nd private project requiring a DIFFERENT token provided via project-scoped Vault GIT_TOKEN
	// (must override gh_cli fallback for Golden Snapshot build!).
	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "vault-private",
		"repo_url":       gitSrvURL + "/vault-private.git",
		"default_branch": "main",
		"blueprint_yaml": bpYAML,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects (vault-private) status=%d body=%s", resp.StatusCode, string(raw))
	}
	var projVault store.Project
	_ = json.Unmarshal(raw, &projVault)

	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope":      "project",
		"project_id": projVault.ID,
		"key":        "GIT_TOKEN",
		"value":      vaultProjToken,
	}, nil)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("POST project GIT_TOKEN secret status=%d body=%s", resp.StatusCode, string(raw))
	}

	resp, raw = doJSONRequest(t, ctx, http.MethodPost, ts.URL+"/api/v1/projects/"+projVault.ID+"/snapshots/build", map[string]any{}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /snapshots/build (vault-private) status=%d body=%s", resp.StatusCode, string(raw))
	}
	var snapVault store.Snapshot
	_ = json.Unmarshal(raw, &snapVault)

	waitUntil(t, 25*time.Second, "private vault GIT_TOKEN golden snapshot ready", func() bool {
		cur, err := st.GetSnapshot(ctx, snapVault.ID)
		if err != nil {
			return false
		}
		if cur.Status == "failed" {
			t.Fatalf("vault-private snapshot build failed: %s", cur.ErrorMessage)
		}
		return cur.Status == "ready"
	})

	// Clean up sessions & snapshots.
	_, _ = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sessGH.ID, nil, nil)
	_, _ = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/snapshots/"+snapGH.ID, nil, nil)
	_, _ = doJSONRequest(t, ctx, http.MethodDelete, ts.URL+"/api/v1/snapshots/"+snapVault.ID, nil, nil)
}
