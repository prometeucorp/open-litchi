package controlplane_test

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
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

func newCustomTestServer(t *testing.T, cfg controlplane.Config) (*controlplane.Server, *httptest.Server, *store.Store) {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	st, err := store.Open(":memory:", filepath.Join(cfg.DataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg.Store = st
	if cfg.CronInterval == 0 {
		cfg.CronInterval = -1
	}
	if cfg.IdleSweepInterval == 0 {
		cfg.IdleSweepInterval = -1
	}
	cp := controlplane.New(cfg)
	ts := httptest.NewServer(cp.Handler())
	t.Cleanup(func() {
		_ = cp.Close()
		ts.Close()
		_ = st.Close()
	})
	return cp, ts, st
}

func signHMAC(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestM2SchedulerTagRoutingSnapshotAffinityAndMemoryTieBreak(t *testing.T) {
	_, ts, st := newCustomTestServer(t, controlplane.Config{NodeToken: "sched-tok"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	nodeA := connectSimNode(t, ts.URL, "sched-tok", nil)
	defer nodeA.Close()
	nodeB := connectSimNode(t, ts.URL, "sched-tok", nil)
	defer nodeB.Close()
	nodeC := connectSimNode(t, ts.URL, "sched-tok", nil)
	defer nodeC.Close()

	startA := make(chan protocol.SessionStartParams, 2)
	startB := make(chan protocol.SessionStartParams, 2)
	startC := make(chan protocol.SessionStartParams, 2)

	nodeA.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startA <- p
		return protocol.SessionStartResult{InstanceName: "inst-a"}, nil
	})
	nodeB.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startB <- p
		return protocol.SessionStartResult{InstanceName: "inst-b"}, nil
	})
	nodeC.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startC <- p
		return protocol.SessionStartResult{InstanceName: "inst-c"}, nil
	})

	for _, reg := range []struct {
		n *simNode
		p protocol.NodeRegisterParams
	}{
		{nodeA, protocol.NodeRegisterParams{
			NodeID: "node-a", Name: "Node A", Tags: []string{"homelab"},
			Capabilities: protocol.NodeCapabilities{MemoryFreeMB: 4096},
		}},
		{nodeB, protocol.NodeRegisterParams{
			NodeID: "node-b", Name: "Node B", Tags: []string{"homelab"},
			Capabilities: protocol.NodeCapabilities{MemoryFreeMB: 16384},
		}},
		{nodeC, protocol.NodeRegisterParams{
			NodeID: "node-c", Name: "Node C", Tags: []string{"vps", "gpu"},
			Capabilities: protocol.NodeCapabilities{MemoryFreeMB: 32768},
		}},
	} {
		if err := reg.n.rpc.Call(ctx, "server.node.register", reg.p, nil); err != nil {
			t.Fatalf("register %s: %v", reg.p.NodeID, err)
		}
	}

	// Create project requiring "homelab" tag.
	rProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":           "homelab-app",
		"repo_url":       "https://github.com/org/homelab-app.git",
		"blueprint_yaml": "version: 1\nruntime:\n  type: vm\n  node_tags: [\"homelab\"]\n",
	}, nil, nil)
	var proj store.Project
	_ = json.NewDecoder(rProj.Body).Decode(&proj)
	rProj.Body.Close()

	// Seed a ready Golden Snapshot on node-a (lower free RAM than node-b).
	if err := st.CreateSnapshot(ctx, store.Snapshot{
		ID:                "snap-a",
		ProjectID:         proj.ID,
		NodeID:            "node-a",
		IncusSnapshotName: "litchi-tpl-homelab/snap-a",
		Status:            "ready",
	}); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}

	// 1. Session with proj must pick node-a due to Golden Snapshot affinity.
	rS1 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id": proj.ID,
		"prompt":     "Use snapshot",
	}, nil, nil)
	var s1 store.Session
	_ = json.NewDecoder(rS1.Body).Decode(&s1)
	rS1.Body.Close()
	if s1.NodeID != "node-a" || s1.SnapshotID != "snap-a" {
		t.Fatalf("expected snapshot affinity node-a/snap-a, got node=%s snap=%s", s1.NodeID, s1.SnapshotID)
	}
	select {
	case p := <-startA:
		if p.SnapshotSourceName != "litchi-tpl-homelab/snap-a" {
			t.Fatalf("expected SnapshotSourceName passed to node-a, got %q", p.SnapshotSourceName)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for start on node-a")
	}

	// 2. After deleting snapshot, next homelab session picks node-b (16384 MB > 4096 MB) and skips node-c (missing homelab tag).
	_ = st.DeleteSnapshot(ctx, "snap-a")
	rS2 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id": proj.ID,
		"prompt":     "Pick highest free RAM",
	}, nil, nil)
	var s2 store.Session
	_ = json.NewDecoder(rS2.Body).Decode(&s2)
	rS2.Body.Close()
	if s2.NodeID != "node-b" {
		t.Fatalf("expected node-b (highest free RAM matching homelab), got %s", s2.NodeID)
	}
	<-startB

	// 3. Session with gpu blueprint tag picks node-c.
	rS3 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":         "GPU job",
		"blueprint_yaml": "version: 1\nruntime:\n  node_tags: [\"gpu\"]\n",
	}, nil, nil)
	var s3 store.Session
	_ = json.NewDecoder(rS3.Body).Decode(&s3)
	rS3.Body.Close()
	if s3.NodeID != "node-c" {
		t.Fatalf("expected node-c for gpu tag, got %s", s3.NodeID)
	}
	<-startC

	// 4. Unsatisfiable tag returns 503.
	rS4 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":         "Impossible tag",
		"blueprint_yaml": "version: 1\nruntime:\n  node_tags: [\"arm64-only\"]\n",
	}, nil, nil)
	rS4.Body.Close()
	if rS4.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unmatched node_tags, got %d", rS4.StatusCode)
	}
}

func TestM2SnapshotsBuildAndDeleteWithoutSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GIT_TOKEN", "")
	_, ts, _ := newCustomTestServer(t, controlplane.Config{NodeToken: "snap-tok"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Store a secret in Vault to verify snapshot builds NEVER receive secrets.
	rSec := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "TOP_SECRET_KEY",
		"value": "never-in-snapshot",
	}, nil, nil)
	rSec.Body.Close()
	if rSec.StatusCode != http.StatusCreated {
		t.Fatalf("POST /secrets = %d", rSec.StatusCode)
	}

	buildSeen := make(chan string, 1)
	delSeen := make(chan protocol.SnapshotDeleteParams, 1)

	node := connectSimNode(t, ts.URL, "snap-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.snapshot.build", func(ctx context.Context, raw json.RawMessage) (any, error) {
		buildSeen <- string(raw)
		return protocol.SnapshotBuildResult{
			IncusSourceName: "litchi-tpl-p1/snap-1",
			BaseCommitSHA:   "deadbeef",
			SizeBytes:       1234567,
		}, nil
	})
	node.rpc.Handle("node.snapshot.delete", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SnapshotDeleteParams
		_ = json.Unmarshal(raw, &p)
		delSeen <- p
		return map[string]bool{"ok": true}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "snap-node", Name: "Snap Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":     "snap-proj",
		"repo_url": "https://github.com/org/snap-proj.git",
	}, nil, nil)
	var proj store.Project
	_ = json.NewDecoder(rProj.Body).Decode(&proj)
	rProj.Body.Close()

	// Test PATCH /api/v1/projects/{id}.
	rPatch := doJSONReq(t, http.MethodPatch, ts.URL+"/api/v1/projects/"+proj.ID, map[string]any{
		"blueprint_yaml": "version: 1\nbuild:\n  commands:\n    - echo ok\n",
	}, nil, nil)
	rPatch.Body.Close()
	if rPatch.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /projects = %d", rPatch.StatusCode)
	}

	rBuild := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects/"+proj.ID+"/snapshots/build", map[string]any{}, nil, nil)
	if rBuild.StatusCode != http.StatusCreated {
		t.Fatalf("POST snapshot build = %d", rBuild.StatusCode)
	}
	var snap store.Snapshot
	_ = json.NewDecoder(rBuild.Body).Decode(&snap)
	rBuild.Body.Close()

	select {
	case rawParams := <-buildSeen:
		if strings.Contains(rawParams, "never-in-snapshot") || strings.Contains(rawParams, "TOP_SECRET_KEY") {
			t.Fatalf("SECURITY VIOLATION: secret leaked into snapshot build params: %s", rawParams)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for node.snapshot.build")
	}

	// Poll GET /api/v1/projects/{id}/snapshots until status == ready.
	deadline := time.Now().Add(3 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		rList := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/projects/"+proj.ID+"/snapshots", nil, nil, nil)
		var list []store.Snapshot
		_ = json.NewDecoder(rList.Body).Decode(&list)
		rList.Body.Close()
		if len(list) == 1 && list[0].Status == "ready" && list[0].BaseCommitSHA == "deadbeef" {
			ready = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatal("snapshot did not become ready")
	}

	rDel := doJSONReq(t, http.MethodDelete, ts.URL+"/api/v1/snapshots/"+snap.ID, nil, nil, nil)
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE snapshot = %d", rDel.StatusCode)
	}
	select {
	case dp := <-delSeen:
		if dp.IncusSourceName != "litchi-tpl-p1/snap-1" {
			t.Fatalf("unexpected delete params: %+v", dp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected node.snapshot.delete RPC")
	}
}

func TestM2HibernationResumeAutoResumeAndIdleSweeper(t *testing.T) {
	_, ts, st := newCustomTestServer(t, controlplane.Config{
		NodeToken:         "hib-tok",
		IdleSweepInterval: 50 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Seed a Vault secret so we confirm resume re-injects runtime secrets.
	rSec := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "RUNTIME_TOKEN",
		"value": "fresh-secret-val",
	}, nil, nil)
	rSec.Body.Close()

	var (
		mu          sync.Mutex
		hibernated  []string
		resumed     []protocol.SessionResumeParams
		messagesGot []protocol.SessionMessageParams
	)

	node := connectSimNode(t, ts.URL, "hib-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return protocol.SessionStartResult{InstanceName: "litchi-hib"}, nil
	})
	node.rpc.Handle("node.session.hibernate", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionHibernateParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		hibernated = append(hibernated, p.SessionID)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.resume", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionResumeParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		resumed = append(resumed, p)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.send_message", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionMessageParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		messagesGot = append(messagesGot, p)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "hib-node", Name: "Hib Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Create session 1 (manual hibernate + auto-resume on message).
	bpYAML := "version: 1\nname: hib-app\nresume:\n  commands:\n    - \"echo resumed\"\n"
	rS1 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":         "Hibernate me",
		"blueprint_yaml": bpYAML,
	}, nil, nil)
	var s1 store.Session
	_ = json.NewDecoder(rS1.Body).Decode(&s1)
	rS1.Body.Close()

	rHib := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+s1.ID+"/hibernate", nil, nil, nil)
	var s1Hib store.Session
	_ = json.NewDecoder(rHib.Body).Decode(&s1Hib)
	rHib.Body.Close()
	if rHib.StatusCode != http.StatusOK || s1Hib.State != protocol.StateHibernated || s1Hib.HibernatedAt == nil {
		t.Fatalf("unexpected hibernate response: code=%d sess=%+v", rHib.StatusCode, s1Hib)
	}

	// Posting a message while hibernated must auto-resume (injecting Vault secret + blueprint_yaml) and deliver the message.
	rMsg := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+s1.ID+"/messages", map[string]any{
		"message": "Wake up and fix lint",
	}, nil, nil)
	rMsg.Body.Close()
	if rMsg.StatusCode != http.StatusOK {
		t.Fatalf("POST /messages auto-resume failed: %d", rMsg.StatusCode)
	}

	mu.Lock()
	if len(resumed) != 1 || resumed[0].RuntimeEnv["RUNTIME_TOKEN"] != "fresh-secret-val" {
		t.Fatalf("expected auto-resume with Vault runtime secret, got %+v", resumed)
	}
	if resumed[0].BlueprintYAML != bpYAML {
		t.Fatalf("expected auto-resume BlueprintYAML=%q, got %q", bpYAML, resumed[0].BlueprintYAML)
	}
	if len(messagesGot) != 1 || messagesGot[0].Message != "Wake up and fix lint" {
		t.Fatalf("expected message delivered after auto-resume, got %+v", messagesGot)
	}
	mu.Unlock()

	// Explicit hibernate + explicit POST /resume.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+s1.ID+"/hibernate", nil, nil, nil).Body.Close()
	rRes := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+s1.ID+"/resume", nil, nil, nil)
	var s1Res store.Session
	_ = json.NewDecoder(rRes.Body).Decode(&s1Res)
	rRes.Body.Close()
	if rRes.StatusCode != http.StatusOK || s1Res.State != protocol.StateReadyForReview || s1Res.HibernatedAt != nil || s1Res.FinishedAt != nil {
		t.Fatalf("unexpected resume response: code=%d sess=%+v", rRes.StatusCode, s1Res)
	}
	mu.Lock()
	if len(resumed) != 2 || resumed[1].BlueprintYAML != bpYAML {
		t.Fatalf("expected explicit resume BlueprintYAML=%q, got %+v", bpYAML, resumed)
	}
	mu.Unlock()

	// Resuming a failed session (e.g., stopped after timeout) must return cleanly to ready_for_review
	// and clear finished_at + pending_human_request_id.
	if err := st.UpdateSessionState(ctx, s1.ID, protocol.StateFailed, "stale-req", ""); err != nil {
		t.Fatalf("UpdateSessionState(failed): %v", err)
	}
	rResFailed := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+s1.ID+"/resume", nil, nil, nil)
	var s1ResFailed store.Session
	_ = json.NewDecoder(rResFailed.Body).Decode(&s1ResFailed)
	rResFailed.Body.Close()
	if rResFailed.StatusCode != http.StatusOK ||
		s1ResFailed.State != protocol.StateReadyForReview ||
		s1ResFailed.FinishedAt != nil ||
		s1ResFailed.HibernatedAt != nil ||
		s1ResFailed.PendingHumanRequestID != "" {
		t.Fatalf("unexpected resume-from-failed response: code=%d sess=%+v", rResFailed.StatusCode, s1ResFailed)
	}

	// Background idle sweeper: create an ephemeral session (idle_timeout_sec=1) and a persistent session (idle_timeout_sec=1).
	rIdle := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":           "Idle session",
		"idle_timeout_sec": 1,
		"persistent":       false,
	}, nil, nil)
	var sIdle store.Session
	_ = json.NewDecoder(rIdle.Body).Decode(&sIdle)
	rIdle.Body.Close()

	rPers := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":           "Persistent session",
		"idle_timeout_sec": 1,
		"persistent":       true,
	}, nil, nil)
	var sPers store.Session
	_ = json.NewDecoder(rPers.Body).Decode(&sPers)
	rPers.Body.Close()

	// Transition both to ready_for_review.
	_ = node.rpc.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: sIdle.ID, State: protocol.StateReadyForReview,
	}, nil)
	_ = node.rpc.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: sPers.ID, State: protocol.StateReadyForReview,
	}, nil)

	// Wait for sweeper to hibernate sIdle (non-persistent) while leaving sPers untouched.
	deadline := time.Now().Add(4 * time.Second)
	swept := false
	for time.Now().Before(deadline) {
		rD := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sIdle.ID, nil, nil, nil)
		var det struct{ Session store.Session }
		_ = json.NewDecoder(rD.Body).Decode(&det)
		rD.Body.Close()
		if det.Session.State == protocol.StateHibernated {
			swept = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !swept {
		t.Fatal("idle sweeper did not hibernate non-persistent ready_for_review session")
	}

	rDP := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sPers.ID, nil, nil, nil)
	var detP struct{ Session store.Session }
	_ = json.NewDecoder(rDP.Body).Decode(&detP)
	rDP.Body.Close()
	if detP.Session.State != protocol.StateReadyForReview {
		t.Fatalf("persistent session should NOT be auto-hibernated, got state=%s", detP.Session.State)
	}
}

func TestM2SweepIdleSessionsSkipsRecentActivity(t *testing.T) {
	cp, ts, st := newCustomTestServer(t, controlplane.Config{
		NodeToken:         "act-tok",
		IdleSweepInterval: -1,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		mu         sync.Mutex
		hibernated []string
	)
	node := connectSimNode(t, ts.URL, "act-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return protocol.SessionStartResult{InstanceName: "litchi-act"}, nil
	})
	node.rpc.Handle("node.session.hibernate", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionHibernateParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		hibernated = append(hibernated, p.SessionID)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "act-node", Name: "Activity Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":           "Active operator session",
		"idle_timeout_sec": 2,
		"persistent":       false,
	}, nil, nil)
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions = %d, want 201", rSess.StatusCode)
	}

	if err := node.rpc.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID: sess.ID, State: protocol.StateReadyForReview,
	}, nil); err != nil {
		t.Fatalf("server.session.state: %v", err)
	}

	// Wait until the store considers the session idle based on its persisted event timestamps.
	deadline := time.Now().Add(4 * time.Second)
	dbIdle := false
	for time.Now().Before(deadline) {
		list, err := st.ListIdleSessionsForHibernation(ctx, time.Now().UTC())
		if err != nil {
			t.Fatalf("ListIdleSessionsForHibernation: %v", err)
		}
		if len(list) == 1 && list[0].ID == sess.ID {
			dbIdle = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !dbIdle {
		t.Fatal("session did not become idle in store within 4s")
	}

	// Touch in-memory activity (simulating live terminal input / preview traffic / takeover toggle).
	cp.TouchSessionActivityForTest(sess.ID)
	if cp.LastSessionActivityForTest(sess.ID).IsZero() {
		t.Fatal("expected non-zero lastActivity after touchSessionActivity")
	}

	// Sweeping at current time MUST skip the session due to recent in-memory activity.
	now := time.Now().UTC()
	cp.SweepIdleSessionsOnceForTest(now)

	mu.Lock()
	hibCount := len(hibernated)
	mu.Unlock()
	if hibCount != 0 {
		t.Fatalf("expected sweepIdleSessionsOnce to skip recently active session, got hibernated=%v", hibernated)
	}
	got, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.State != protocol.StateReadyForReview {
		t.Fatalf("expected session to remain ready_for_review, got %s", got.State)
	}

	// Once idle_timeout_sec elapses past the in-memory activity timestamp, sweeper hibernates and cleans up activity.
	cp.SweepIdleSessionsOnceForTest(now.Add(5 * time.Second))

	mu.Lock()
	hibCount = len(hibernated)
	mu.Unlock()
	if hibCount != 1 || hibernated[0] != sess.ID {
		t.Fatalf("expected session hibernated after activity expired, got hibernated=%v", hibernated)
	}
	if !cp.LastSessionActivityForTest(sess.ID).IsZero() {
		t.Fatal("expected lastActivity entry cleared after hibernation")
	}
}

func TestM3VaultPersistenceMetadataAndOverride(t *testing.T) {
	dataDir := t.TempDir()
	cp, ts, st := newCustomTestServer(t, controlplane.Config{
		DataDir:   dataDir,
		NodeToken: "vault-tok",
	})

	// Master key file must be auto-created with 0600 permissions.
	keyPath := filepath.Join(dataDir, "master.key")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("expected master.key created at %s: %v", keyPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("master.key mode = %o, want 0600", perm)
	}

	rProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":     "vault-proj",
		"repo_url": "https://github.com/org/vault-proj.git",
	}, nil, nil)
	var proj store.Project
	_ = json.NewDecoder(rProj.Body).Decode(&proj)
	rProj.Body.Close()

	// Insert global and project-override secrets.
	r1 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global", "key": "DATABASE_URL", "value": "postgres://global",
	}, nil, nil)
	r1.Body.Close()
	r2 := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "project", "project_id": proj.ID, "key": "DATABASE_URL", "value": "postgres://project-override",
	}, nil, nil)
	var sec2 store.Secret
	_ = json.NewDecoder(r2.Body).Decode(&sec2)
	r2.Body.Close()

	// GET /api/v1/secrets must never leak plaintext, ciphertext, or nonce.
	rList := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/secrets", nil, nil, nil)
	rawList, _ := io.ReadAll(rList.Body)
	rList.Body.Close()
	if strings.Contains(string(rawList), "postgres://") || strings.Contains(string(rawList), "ciphertext") || strings.Contains(string(rawList), "nonce") {
		t.Fatalf("GET /api/v1/secrets leaked sensitive material: %s", string(rawList))
	}

	// Reload vault from disk master.key and verify project overrides global.
	reloadedVault, err := controlplane.NewVault(st, dataDir, "")
	if err != nil {
		t.Fatalf("reload Vault: %v", err)
	}
	env, err := reloadedVault.SessionEnv(context.Background(), proj.ID)
	if err != nil {
		t.Fatalf("SessionEnv: %v", err)
	}
	if env["DATABASE_URL"] != "postgres://project-override" {
		t.Fatalf("expected project secret override, got %q", env["DATABASE_URL"])
	}
	_ = cp

	// Delete secret.
	rDel := doJSONReq(t, http.MethodDelete, ts.URL+"/api/v1/secrets/"+sec2.ID, nil, nil, nil)
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /secrets = %d", rDel.StatusCode)
	}
}

func TestM3LLMProxyStreamAndHTTPBudgetCapAndNotifications(t *testing.T) {
	// Fake Anthropic SSE upstream verifying real API key injection.
	var (
		upMu         sync.Mutex
		anthKeySeen  string
		openaiKeySee string
	)
	fakeAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upMu.Lock()
		anthKeySeen = r.Header.Get("x-api-key")
		upMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// 100k input tokens ($0.30) + 10k output tokens ($0.15) at Sonnet ($3/$15 per M) = $0.45.
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":100000}}}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":10000}}\n\n")
	}))
	defer fakeAnthropic.Close()

	// Fake OpenAI JSON upstream verifying real Bearer key injection.
	fakeOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upMu.Lock()
		openaiKeySee = r.Header.Get("Authorization")
		upMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// 100k prompt ($0.25) + 50k completion ($0.50) = $0.75 (pushes total to $1.20 > $1.00 budget).
		_, _ = io.WriteString(w, `{"model":"gpt-4o","usage":{"prompt_tokens":100000,"completion_tokens":50000}}`)
	}))
	defer fakeOpenAI.Close()

	// Fake notification webhook receiver.
	notifCh := make(chan map[string]any, 4)
	fakeWebhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["_sig"] = r.Header.Get("X-Litchi-Signature-256")
		notifCh <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer fakeWebhook.Close()

	_, ts, _ := newCustomTestServer(t, controlplane.Config{
		NodeToken:         "llm-tok",
		PublicURL:         "https://vps.tailnet.ts.net:8448",
		AnthropicUpstream: fakeAnthropic.URL,
		OpenAIUpstream:    fakeOpenAI.URL,
	})

	// Put real provider keys in Vault.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global", "key": "ANTHROPIC_API_KEY", "value": "sk-ant-real-vault",
	}, nil, nil).Body.Close()
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global", "key": "OPENAI_API_KEY", "value": "sk-openai-real-vault",
	}, nil, nil).Body.Close()

	// Register webhook notification channel and test POST /notifications/{id}/test.
	rNotif := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/notifications", map[string]any{
		"name":   "Ops Alert",
		"kind":   "webhook",
		"config": map[string]string{"url": fakeWebhook.URL, "secret": "wh-sec"},
		"events": []string{"budget_exceeded", "needs_human"},
	}, nil, nil)
	if rNotif.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(rNotif.Body)
		t.Fatalf("POST /notifications = %d body=%s", rNotif.StatusCode, string(b))
	}
	var ch store.NotificationChannel
	_ = json.NewDecoder(rNotif.Body).Decode(&ch)
	rNotif.Body.Close()

	rTestNotif := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/notifications/"+ch.ID+"/test", nil, nil, nil)
	rTestNotif.Body.Close()
	if rTestNotif.StatusCode != http.StatusOK {
		t.Fatalf("POST /notifications/test = %d", rTestNotif.StatusCode)
	}
	select {
	case got := <-notifCh:
		if got["event"] != "test" || !strings.HasPrefix(fmt.Sprint(got["_sig"]), "sha256=") {
			t.Fatalf("unexpected test notification: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test webhook")
	}

	// Connect simulated node and capture SessionStartParams.
	startCh := make(chan protocol.SessionStartParams, 1)
	node := connectSimNode(t, ts.URL, "llm-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startCh <- p
		return protocol.SessionStartResult{InstanceName: "litchi-llm"}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "llm-node", Name: "LLM Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Create session with $1.00 budget.
	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":     "Budgeted task",
		"budget_usd": 1.00,
	}, nil, nil)
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()

	var sp protocol.SessionStartParams
	select {
	case sp = <-startCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for start params")
	}
	if sp.LLMProxy == nil || !sp.LLMProxy.Enabled || sp.LLMProxy.Token == "" {
		t.Fatalf("expected LLMProxy enabled with ephemeral token, got %+v", sp.LLMProxy)
	}
	if _, leaked := sp.Env["ANTHROPIC_API_KEY"]; leaked {
		t.Fatal("ANTHROPIC_API_KEY must NOT be placed in SessionStartParams.Env when LLMProxy is active")
	}
	if _, leaked := sp.Env["OPENAI_API_KEY"]; leaked {
		t.Fatal("OPENAI_API_KEY must NOT be placed in SessionStartParams.Env when LLMProxy is active")
	}

	// 1. Send Anthropic SSE request THROUGH yamux StreamLLMProxy from the simulated node!
	llmStream, err := node.ymx.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream StreamLLMProxy: %v", err)
	}
	if err := protocol.WriteStreamHeader(llmStream, protocol.StreamHeader{
		Kind:      protocol.StreamLLMProxy,
		SessionID: sess.ID,
	}); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}
	rawHTTPReq := fmt.Sprintf("POST /llm-proxy/anthropic/v1/messages HTTP/1.1\r\nHost: 127.0.0.1:9102\r\nx-api-key: %s\r\nContent-Type: application/json\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}", sp.LLMProxy.Token)
	if _, err := io.WriteString(llmStream, rawHTTPReq); err != nil {
		t.Fatalf("write raw HTTP over StreamLLMProxy: %v", err)
	}
	streamResp, err := http.ReadResponse(bufio.NewReader(llmStream), nil)
	if err != nil {
		t.Fatalf("ReadResponse over StreamLLMProxy: %v", err)
	}
	streamBody, _ := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	_ = llmStream.Close()
	if streamResp.StatusCode != http.StatusOK || !strings.Contains(string(streamBody), "message_delta") {
		t.Fatalf("unexpected StreamLLMProxy response: status=%d body=%s", streamResp.StatusCode, string(streamBody))
	}

	upMu.Lock()
	if anthKeySeen != "sk-ant-real-vault" {
		t.Fatalf("upstream anthropic saw key %q, want sk-ant-real-vault", anthKeySeen)
	}
	upMu.Unlock()

	// 2. Send OpenAI JSON request over HTTP pushing spend over $1.00 budget ($0.45 + $0.75 = $1.20).
	rOpenAI := doJSONReq(t, http.MethodPost, ts.URL+"/llm-proxy/openai/v1/chat/completions", map[string]any{
		"model": "gpt-4o",
	}, map[string]string{
		"Authorization": "Bearer " + sp.LLMProxy.Token,
	}, nil)
	rOpenAI.Body.Close()
	if rOpenAI.StatusCode != http.StatusOK {
		t.Fatalf("OpenAI proxy call = %d, want 200", rOpenAI.StatusCode)
	}
	upMu.Lock()
	if openaiKeySee != "Bearer sk-openai-real-vault" {
		t.Fatalf("upstream openai saw auth %q, want Bearer sk-openai-real-vault", openaiKeySee)
	}
	upMu.Unlock()

	// Verify budget_exceeded notification fired with PublicURL deep link.
	select {
	case notif := <-notifCh:
		if notif["event"] != "budget_exceeded" {
			t.Fatalf("expected budget_exceeded notification, got %+v", notif)
		}
		wantLink := "https://vps.tailnet.ts.net:8448/sessions/" + sess.ID
		if notif["url"] != wantLink {
			t.Fatalf("notification url = %v, want %s", notif["url"], wantLink)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for budget_exceeded notification")
	}

	// Verify session transitioned to needs_human and spent_usd >= 1.00.
	rDet := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID, nil, nil, nil)
	var det struct{ Session store.Session }
	_ = json.NewDecoder(rDet.Body).Decode(&det)
	rDet.Body.Close()
	if det.Session.State != protocol.StateNeedsHuman || det.Session.SpentUSD < 1.19 {
		t.Fatalf("expected needs_human and spent>=1.20, got state=%s spent=%f", det.Session.State, det.Session.SpentUSD)
	}

	// 3. Subsequent LLM proxy request must be blocked with 429 Too Many Requests!
	rBlocked := doJSONReq(t, http.MethodPost, ts.URL+"/llm-proxy/openai/v1/chat/completions", map[string]any{
		"model": "gpt-4o",
	}, map[string]string{
		"Authorization": "Bearer " + sp.LLMProxy.Token,
	}, nil)
	rBlocked.Body.Close()
	if rBlocked.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after budget exceeded, got %d", rBlocked.StatusCode)
	}
}

func TestM3CronMatcherAutomationsPersistentReuseAndWebhooks(t *testing.T) {
	// 1. Cron matcher tests.
	tMon930 := time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC) // Monday
	if ok, err := controlplane.MatchCron("*/15 9-17 * * 1-5", tMon930); err != nil || !ok {
		t.Fatalf("expected cron match, got ok=%v err=%v", ok, err)
	}
	if ok, err := controlplane.MatchCron("0 10 * * *", tMon930); err != nil || ok {
		t.Fatalf("expected cron non-match, got ok=%v err=%v", ok, err)
	}
	tSunMid := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC) // Sunday
	if ok, err := controlplane.MatchCron("0 0 * * 7", tSunMid); err != nil || !ok {
		t.Fatalf("expected sunday=7 match, got ok=%v err=%v", ok, err)
	}
	if _, err := controlplane.MatchCron("bad cron", tMon930); err == nil {
		t.Fatal("expected error for invalid cron")
	}

	// 2. Persistent webhook automation with HMAC signature + session reuse.
	_, ts, _ := newCustomTestServer(t, controlplane.Config{NodeToken: "auto-tok"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		mu         sync.Mutex
		startCount int
		msgCount   int
	)
	node := connectSimNode(t, ts.URL, "auto-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		mu.Lock()
		startCount++
		mu.Unlock()
		return protocol.SessionStartResult{InstanceName: "litchi-pers"}, nil
	})
	node.rpc.Handle("node.session.send_message", func(ctx context.Context, raw json.RawMessage) (any, error) {
		mu.Lock()
		msgCount++
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "auto-node", Name: "Auto Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rAuto := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/automations", map[string]any{
		"name":            "Alert Triage",
		"kind":            "webhook",
		"config":          map[string]string{"secret": "hook-secret"},
		"prompt_template": "Investigate alert: {{title}}",
		"persistent":      true,
	}, nil, nil)
	if rAuto.StatusCode != http.StatusCreated {
		t.Fatalf("POST /automations = %d", rAuto.StatusCode)
	}
	var auto store.Automation
	_ = json.NewDecoder(rAuto.Body).Decode(&auto)
	rAuto.Body.Close()

	// Unsigned webhook rejected with 401.
	body1 := []byte(`{"title":"High CPU on API"}`)
	reqBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/"+auto.ID, bytes.NewReader(body1))
	rBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("unsigned webhook: %v", err)
	}
	rBad.Body.Close()
	if rBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned webhook, got %d", rBad.StatusCode)
	}

	// First signed webhook creates a persistent session (201).
	req1, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/"+auto.ID, bytes.NewReader(body1))
	req1.Header.Set("X-Litchi-Signature-256", signHMAC(body1, "hook-secret"))
	rWH1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("signed webhook 1: %v", err)
	}
	var s1 store.Session
	_ = json.NewDecoder(rWH1.Body).Decode(&s1)
	rWH1.Body.Close()
	if rWH1.StatusCode != http.StatusCreated || !s1.Persistent {
		t.Fatalf("webhook 1 expected 201 persistent session, got code=%d sess=%+v", rWH1.StatusCode, s1)
	}

	// Second signed webhook reuses the SAME persistent session (200) via send_message!
	body2 := []byte(`{"title":"Latency spike"}`)
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/"+auto.ID, bytes.NewReader(body2))
	req2.Header.Set("X-Litchi-Signature-256", signHMAC(body2, "hook-secret"))
	rWH2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("signed webhook 2: %v", err)
	}
	var s2 store.Session
	_ = json.NewDecoder(rWH2.Body).Decode(&s2)
	rWH2.Body.Close()
	if rWH2.StatusCode != http.StatusOK || s2.ID != s1.ID {
		t.Fatalf("webhook 2 expected 200 reusing session %s, got code=%d id=%s", s1.ID, rWH2.StatusCode, s2.ID)
	}
	mu.Lock()
	if msgCount != 1 {
		t.Fatalf("expected 1 send_message to reused persistent session, got %d", msgCount)
	}
	mu.Unlock()

	// Disable automation via PATCH and verify webhook returns 403.
	rPatch := doJSONReq(t, http.MethodPatch, ts.URL+"/api/v1/automations/"+auto.ID, map[string]any{
		"enabled": false,
	}, nil, nil)
	rPatch.Body.Close()
	if rPatch.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /automations = %d", rPatch.StatusCode)
	}
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/"+auto.ID, bytes.NewReader(body2))
	req3.Header.Set("X-Litchi-Signature-256", signHMAC(body2, "hook-secret"))
	rWH3, _ := http.DefaultClient.Do(req3)
	rWH3.Body.Close()
	if rWH3.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled webhook automation, got %d", rWH3.StatusCode)
	}
}

func TestM3GitHubPRCreationAndWebhooks(t *testing.T) {
	// Fake GitHub REST API server.
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ghp_test_token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "[]")
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"number":77,"html_url":"https://github.com/acme/demo/pull/77"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeGH.Close()

	_, ts, _ := newCustomTestServer(t, controlplane.Config{
		NodeToken:           "gh-tok",
		GitHubWebhookSecret: "gh-wh-secret",
		GitHubAPIBase:       fakeGH.URL,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Store GITHUB_TOKEN in Vault.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global", "key": "GITHUB_TOKEN", "value": "ghp_test_token",
	}, nil, nil).Body.Close()

	var (
		mu           sync.Mutex
		pushGot      *protocol.SessionPushParams
		resumedIDs   []string
		deliveredMsg string
	)
	node := connectSimNode(t, ts.URL, "gh-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return protocol.SessionStartResult{InstanceName: "litchi-gh"}, nil
	})
	node.rpc.Handle("node.session.push", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionPushParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		pushGot = &p
		mu.Unlock()
		return protocol.SessionPushResult{
			Branch:    p.RemoteBranch,
			CommitSHA: "abcdef123456",
			Pushed:    true,
		}, nil
	})
	node.rpc.Handle("node.session.hibernate", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.resume", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionResumeParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		resumedIDs = append(resumedIDs, p.SessionID)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.send_message", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionMessageParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		deliveredMsg = p.Message
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})

	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "gh-node", Name: "GH Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Create session against acme/demo.
	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"repo_url": "https://github.com/acme/demo.git",
		"prompt":   "Add billing page",
	}, nil, nil)
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()

	// 1. Open PR via POST /api/v1/sessions/{id}/pr.
	rPR := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/pr", map[string]any{
		"title": "feat: billing page",
	}, nil, nil)
	if rPR.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(rPR.Body)
		t.Fatalf("POST /pr = %d body=%s", rPR.StatusCode, string(b))
	}
	var prRes struct {
		PRURL     string `json:"pr_url"`
		Branch    string `json:"branch"`
		CommitSHA string `json:"commit_sha"`
	}
	_ = json.NewDecoder(rPR.Body).Decode(&prRes)
	rPR.Body.Close()
	if prRes.PRURL != "https://github.com/acme/demo/pull/77" || prRes.CommitSHA != "abcdef123456" {
		t.Fatalf("unexpected PR response: %+v", prRes)
	}
	mu.Lock()
	if pushGot == nil || pushGot.GitToken != "ghp_test_token" {
		t.Fatalf("expected node.session.push with GITHUB_TOKEN, got %+v", pushGot)
	}
	mu.Unlock()

	// 2. Hibernate session, then send GitHub issue_comment webhook -> auto-resumes & delivers comment!
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/hibernate", nil, nil, nil).Body.Close()

	commentBody := []byte(`{
		"action": "created",
		"comment": {"body": "Please add a unit test for refunds", "user": {"login": "reviewer"}},
		"issue": {
			"number": 77,
			"html_url": "https://github.com/acme/demo/pull/77",
			"pull_request": {"html_url": "https://github.com/acme/demo/pull/77"}
		},
		"repository": {"full_name": "acme/demo", "clone_url": "https://github.com/acme/demo.git"}
	}`)

	// Bad signature rejected with 401.
	reqBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/github", bytes.NewReader(commentBody))
	reqBad.Header.Set("X-GitHub-Event", "issue_comment")
	reqBad.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	rBad, _ := http.DefaultClient.Do(reqBad)
	rBad.Body.Close()
	if rBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad GitHub signature, got %d", rBad.StatusCode)
	}

	reqGood, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/github", bytes.NewReader(commentBody))
	reqGood.Header.Set("X-GitHub-Event", "issue_comment")
	reqGood.Header.Set("X-Hub-Signature-256", signHMAC(commentBody, "gh-wh-secret"))
	rGood, err := http.DefaultClient.Do(reqGood)
	if err != nil {
		t.Fatalf("github comment webhook: %v", err)
	}
	var commentRes map[string]any
	_ = json.NewDecoder(rGood.Body).Decode(&commentRes)
	rGood.Body.Close()
	if rGood.StatusCode != http.StatusOK || commentRes["resumed"] != true || commentRes["delivered"] != true {
		t.Fatalf("unexpected github comment response: code=%d body=%+v", rGood.StatusCode, commentRes)
	}
	mu.Lock()
	if len(resumedIDs) != 1 || resumedIDs[0] != sess.ID {
		t.Fatalf("expected session %s auto-resumed, got %v", sess.ID, resumedIDs)
	}
	if !strings.Contains(deliveredMsg, "Please add a unit test for refunds") || !strings.Contains(deliveredMsg, "@reviewer") {
		t.Fatalf("unexpected delivered comment message: %q", deliveredMsg)
	}
	mu.Unlock()

	// 3. GitHub issues labeled event triggers matching github_issue automation.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/automations", map[string]any{
		"name":            "Issue Solver",
		"kind":            "github_issue",
		"config":          map[string]string{"label": "litchi", "repo": "acme/demo"},
		"prompt_template": "Solve issue #{{issue_number}}: {{title}}\n{{body}}",
	}, nil, nil).Body.Close()

	issueBody := []byte(`{
		"action": "labeled",
		"label": {"name": "litchi"},
		"issue": {"number": 12, "title": "Fix typo", "body": "In README", "html_url": "https://github.com/acme/demo/issues/12"},
		"repository": {"full_name": "acme/demo", "clone_url": "https://github.com/acme/demo.git"}
	}`)
	reqIssue, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/github", bytes.NewReader(issueBody))
	reqIssue.Header.Set("X-GitHub-Event", "issues")
	reqIssue.Header.Set("X-Hub-Signature-256", signHMAC(issueBody, "gh-wh-secret"))
	rIssue, err := http.DefaultClient.Do(reqIssue)
	if err != nil {
		t.Fatalf("github issues webhook: %v", err)
	}
	var issueRes struct {
		Triggered int             `json:"triggered"`
		Sessions  []store.Session `json:"sessions"`
	}
	_ = json.NewDecoder(rIssue.Body).Decode(&issueRes)
	rIssue.Body.Close()
	if rIssue.StatusCode != http.StatusCreated || issueRes.Triggered != 1 || len(issueRes.Sessions) != 1 {
		t.Fatalf("expected 1 triggered session on issue label, got code=%d res=%+v", rIssue.StatusCode, issueRes)
	}
	if !strings.Contains(issueRes.Sessions[0].Prompt, "Solve issue #12: Fix typo") {
		t.Fatalf("unexpected rendered prompt: %q", issueRes.Sessions[0].Prompt)
	}
}

func TestM2SnapshotAndSessionGitTokenPrecedenceWithoutLeakingGeneralSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "env-github-token-fallback")
	t.Setenv("GIT_TOKEN", "")

	_, ts, _ := newCustomTestServer(t, controlplane.Config{NodeToken: "git-tok"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Seed general runtime Vault secrets that MUST NEVER leak into snapshot builds.
	for _, sec := range []map[string]any{
		{"scope": "global", "key": "APP_SECRET", "value": "app-secret-must-never-leak"},
		{"scope": "global", "key": "ANTHROPIC_API_KEY", "value": "sk-ant-must-never-leak"},
	} {
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", sec, nil, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("POST /secrets = %d", r.StatusCode)
		}
	}

	buildSeen := make(chan struct {
		raw    string
		params protocol.SnapshotBuildParams
	}, 4)
	startSeen := make(chan protocol.SessionStartParams, 4)

	node := connectSimNode(t, ts.URL, "git-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.snapshot.build", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SnapshotBuildParams
		_ = json.Unmarshal(raw, &p)
		buildSeen <- struct {
			raw    string
			params protocol.SnapshotBuildParams
		}{raw: string(raw), params: p}
		return protocol.SnapshotBuildResult{
			IncusSourceName: "litchi-tpl-g/snap-1",
			BaseCommitSHA:   "abc1234",
		}, nil
	})
	node.rpc.Handle("node.session.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startSeen <- p
		return protocol.SessionStartResult{InstanceName: "litchi-git"}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "git-node", Name: "Git Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	createProj := func(name string) store.Project {
		t.Helper()
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
			"name":     name,
			"repo_url": "https://github.com/org/" + name + ".git",
		}, nil, nil)
		var p store.Project
		_ = json.NewDecoder(r.Body).Decode(&p)
		r.Body.Close()
		return p
	}
	projEnv := createProj("proj-env")
	projGlobal := createProj("proj-global")
	projScoped := createProj("proj-scoped")

	expectBuildToken := func(projectID, wantToken string) {
		t.Helper()
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects/"+projectID+"/snapshots/build", map[string]any{}, nil, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("POST snapshot build = %d", r.StatusCode)
		}
		select {
		case got := <-buildSeen:
			if strings.Contains(got.raw, "app-secret-must-never-leak") ||
				strings.Contains(got.raw, "APP_SECRET") ||
				strings.Contains(got.raw, "sk-ant-must-never-leak") ||
				strings.Contains(got.raw, "ANTHROPIC_API_KEY") {
				t.Fatalf("SECURITY VIOLATION: general secret leaked into SnapshotBuildParams: %s", got.raw)
			}
			if got.params.GitToken != wantToken {
				t.Fatalf("SnapshotBuildParams.GitToken = %q, want %q", got.params.GitToken, wantToken)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for node.snapshot.build")
		}
	}

	expectSessionToken := func(projectID, wantToken string) {
		t.Helper()
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
			"project_id": projectID,
			"prompt":     "check git token",
		}, nil, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("POST /sessions = %d", r.StatusCode)
		}
		select {
		case got := <-startSeen:
			if got.GitToken != wantToken {
				t.Fatalf("SessionStartParams.GitToken = %q, want %q", got.GitToken, wantToken)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for node.session.start")
		}
	}

	// 1. With no Vault git token, falls back to os.Getenv("GITHUB_TOKEN").
	expectBuildToken(projEnv.ID, "env-github-token-fallback")
	expectSessionToken(projEnv.ID, "env-github-token-fallback")

	// 2. Global Vault GITHUB_TOKEN overrides env fallback.
	rGlob := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global", "key": "GITHUB_TOKEN", "value": "vault-global-gh-token",
	}, nil, nil)
	rGlob.Body.Close()
	expectBuildToken(projGlobal.ID, "vault-global-gh-token")
	expectSessionToken(projGlobal.ID, "vault-global-gh-token")

	// 3. Project-scoped Vault GIT_TOKEN overrides global Vault GITHUB_TOKEN.
	rProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "project", "project_id": projScoped.ID, "key": "GIT_TOKEN", "value": "vault-project-git-token",
	}, nil, nil)
	rProj.Body.Close()
	expectBuildToken(projScoped.ID, "vault-project-git-token")
	expectSessionToken(projScoped.ID, "vault-project-git-token")
}

func TestM3ClaudeOAuthTokenVaultFlowAndSnapshotHygiene(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GIT_TOKEN", "")

	_, ts, _ := newCustomTestServer(t, controlplane.Config{NodeToken: "oauth-tok"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const oauthToken = "sk-ant-oat01-global-vault-subscription-token"
	const openaiKey = "sk-openai-vault-codex-key"

	// Store CLAUDE_CODE_OAUTH_TOKEN + OPENAI_API_KEY as global Vault secrets.
	for _, sec := range []map[string]any{
		{"scope": "global", "key": "CLAUDE_CODE_OAUTH_TOKEN", "value": oauthToken},
		{"scope": "global", "key": "OPENAI_API_KEY", "value": openaiKey},
	} {
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", sec, nil, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("POST /secrets (%v) = %d", sec["key"], r.StatusCode)
		}
	}

	buildSeen := make(chan string, 2)
	startSeen := make(chan protocol.SessionStartParams, 4)
	resumeSeen := make(chan protocol.SessionResumeParams, 2)

	node := connectSimNode(t, ts.URL, "oauth-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.snapshot.build", func(_ context.Context, raw json.RawMessage) (any, error) {
		buildSeen <- string(raw)
		return protocol.SnapshotBuildResult{
			IncusSourceName: "litchi-tpl-oauth/snap-1",
			BaseCommitSHA:   "cafe1234",
		}, nil
	})
	node.rpc.Handle("node.session.start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startSeen <- p
		return protocol.SessionStartResult{InstanceName: "litchi-oauth"}, nil
	})
	node.rpc.Handle("node.session.hibernate", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	node.rpc.Handle("node.session.resume", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionResumeParams
		_ = json.Unmarshal(raw, &p)
		resumeSeen <- p
		return map[string]bool{"ok": true}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "oauth-node", Name: "OAuth Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":     "oauth-proj",
		"repo_url": "https://github.com/org/oauth-proj.git",
	}, nil, nil)
	var proj store.Project
	_ = json.NewDecoder(rProj.Body).Decode(&proj)
	rProj.Body.Close()

	// 1. Snapshot build must NEVER receive CLAUDE_CODE_OAUTH_TOKEN or OPENAI_API_KEY.
	rBuild := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects/"+proj.ID+"/snapshots/build", map[string]any{}, nil, nil)
	rBuild.Body.Close()
	if rBuild.StatusCode != http.StatusCreated {
		t.Fatalf("POST snapshot build = %d", rBuild.StatusCode)
	}
	select {
	case raw := <-buildSeen:
		if strings.Contains(raw, oauthToken) || strings.Contains(raw, "CLAUDE_CODE_OAUTH_TOKEN") || strings.Contains(raw, openaiKey) {
			t.Fatalf("SECURITY VIOLATION: CLAUDE_CODE_OAUTH_TOKEN/OPENAI_API_KEY leaked into SnapshotBuildParams: %s", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for node.snapshot.build")
	}

	// 2. Claude Code session receives CLAUDE_CODE_OAUTH_TOKEN with LLMProxy disabled
	//    (even when OPENAI_API_KEY is also present in Vault for Codex!).
	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id":  proj.ID,
		"prompt":      "Run with subscription OAuth token",
		"cli_adapter": "claude-code",
	}, nil, nil)
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions = %d", rSess.StatusCode)
	}
	select {
	case sp := <-startSeen:
		if sp.Env["CLAUDE_CODE_OAUTH_TOKEN"] != oauthToken {
			t.Fatalf("SessionStartParams.Env[CLAUDE_CODE_OAUTH_TOKEN] = %q, want %q", sp.Env["CLAUDE_CODE_OAUTH_TOKEN"], oauthToken)
		}
		if sp.LLMProxy != nil && sp.LLMProxy.Enabled {
			t.Fatalf("expected LLMProxy disabled for claude-code subscription session, got %+v", sp.LLMProxy)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for node.session.start")
	}

	// 3. Hibernate + Resume re-injects CLAUDE_CODE_OAUTH_TOKEN into SessionResumeParams.RuntimeEnv.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/hibernate", nil, nil, nil).Body.Close()
	rRes := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/resume", nil, nil, nil)
	rRes.Body.Close()
	if rRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /resume = %d", rRes.StatusCode)
	}
	select {
	case rp := <-resumeSeen:
		if rp.RuntimeEnv["CLAUDE_CODE_OAUTH_TOKEN"] != oauthToken {
			t.Fatalf("SessionResumeParams.RuntimeEnv[CLAUDE_CODE_OAUTH_TOKEN] = %q, want %q", rp.RuntimeEnv["CLAUDE_CODE_OAUTH_TOKEN"], oauthToken)
		}
		if rp.LLMProxy != nil && rp.LLMProxy.Enabled {
			t.Fatalf("expected LLMProxy disabled on resume for subscription session, got %+v", rp.LLMProxy)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for node.session.resume")
	}

	// 4. Codex session still activates LLMProxy for OPENAI_API_KEY and strips raw OPENAI_API_KEY.
	rCodex := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id":  proj.ID,
		"prompt":      "Run codex",
		"cli_adapter": "codex",
	}, nil, nil)
	rCodex.Body.Close()
	if rCodex.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (codex) = %d", rCodex.StatusCode)
	}
	select {
	case sp := <-startSeen:
		if sp.LLMProxy == nil || !sp.LLMProxy.Enabled {
			t.Fatalf("expected LLMProxy enabled for codex with OPENAI_API_KEY in Vault, got %+v", sp.LLMProxy)
		}
		if _, leaked := sp.Env["OPENAI_API_KEY"]; leaked {
			t.Fatal("OPENAI_API_KEY must be stripped from Env when LLMProxy is enabled")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for codex node.session.start")
	}

	// 5. Adding ANTHROPIC_API_KEY + budget_usd > 0 preserves existing LLMProxy + budget behavior.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global", "key": "ANTHROPIC_API_KEY", "value": "sk-ant-api03-budgeted",
	}, nil, nil).Body.Close()
	rBudget := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id":  proj.ID,
		"prompt":      "Budgeted Claude task",
		"cli_adapter": "claude-code",
		"budget_usd":  2.5,
	}, nil, nil)
	rBudget.Body.Close()
	if rBudget.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (budgeted) = %d", rBudget.StatusCode)
	}
	select {
	case sp := <-startSeen:
		if sp.LLMProxy == nil || !sp.LLMProxy.Enabled || sp.LLMProxy.Token == "" {
			t.Fatalf("expected LLMProxy enabled for budgeted session with ANTHROPIC_API_KEY, got %+v", sp.LLMProxy)
		}
		if _, leaked := sp.Env["ANTHROPIC_API_KEY"]; leaked {
			t.Fatal("ANTHROPIC_API_KEY must be stripped when LLMProxy is active")
		}
		if _, conflict := sp.Env["CLAUDE_CODE_OAUTH_TOKEN"]; conflict {
			t.Fatal("CLAUDE_CODE_OAUTH_TOKEN must not conflict when LLMProxy + ANTHROPIC_API_KEY is active")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for budgeted node.session.start")
	}
}

func TestM3ProviderTokenSanitizationStripsTerminalWrapWhitespace(t *testing.T) {
	dataDir := t.TempDir()
	_, ts, st := newCustomTestServer(t, controlplane.Config{
		DataDir:   dataDir,
		NodeToken: "san-tok",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// All 5 known single-token provider keys must strip terminal line-wraps, embedded spaces,
	// tabs, CR/LF, optional shell assignment prefixes, and matching surrounding quotes before encrypting.
	cases := []struct {
		key  string
		raw  string
		want string
	}{
		{
			key:  "CLAUDE_CODE_OAUTH_TOKEN",
			raw:  "  export CLAUDE_CODE_OAUTH_TOKEN=\"sk-ant-oat01-part1 part2\n\tpart3\r\npart4\"  ",
			want: "sk-ant-oat01-part1part2part3part4",
		},
		{
			key:  "ANTHROPIC_API_KEY",
			raw:  "ANTHROPIC_API_KEY='sk-ant-api03-abc   def\nghi'",
			want: "sk-ant-api03-abcdefghi",
		},
		{
			key:  "OPENAI_API_KEY",
			raw:  "sk-proj-line1 \n line2\tline3",
			want: "sk-proj-line1line2line3",
		},
		{
			key:  "GITHUB_TOKEN",
			raw:  "ghp_1234 5678\nabcd",
			want: "ghp_12345678abcd",
		},
		{
			key:  "GIT_TOKEN",
			raw:  "  github_pat_foo  bar\nbaz  ",
			want: "github_pat_foobarbaz",
		},
	}

	for _, tc := range cases {
		r := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
			"scope": "global",
			"key":   tc.key,
			"value": tc.raw,
		}, nil, nil)
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("POST /secrets (%s) = %d, want 201", tc.key, r.StatusCode)
		}
	}

	// Whitespace-only provider token must be rejected with 400.
	rBlank := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "CLAUDE_CODE_OAUTH_TOKEN",
		"value": "   \n\t  ",
	}, nil, nil)
	rBlank.Body.Close()
	if rBlank.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /secrets whitespace-only = %d, want 400", rBlank.StatusCode)
	}

	// Non-provider secrets (such as PEM keys or values with spaces) MUST be preserved verbatim.
	const pemVal = "-----BEGIN KEY-----\nline one\nline two\n-----END KEY-----\n"
	rPem := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "APP_PRIVATE_KEY",
		"value": pemVal,
	}, nil, nil)
	rPem.Body.Close()
	if rPem.StatusCode != http.StatusCreated {
		t.Fatalf("POST /secrets (APP_PRIVATE_KEY) = %d, want 201", rPem.StatusCode)
	}

	// Verify decrypted raw ciphertext directly in SQLite (before any read-time sanitization).
	reloadedVault, err := controlplane.NewVault(st, dataDir, "")
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	storedSecrets, err := st.ListSecrets(ctx)
	if err != nil {
		t.Fatalf("ListSecrets: %v", err)
	}
	rawDecrypted := make(map[string]string, len(storedSecrets))
	for _, sec := range storedSecrets {
		plain, err := reloadedVault.Decrypt(sec.Ciphertext, sec.Nonce)
		if err != nil {
			t.Fatalf("Decrypt(%s): %v", sec.Key, err)
		}
		rawDecrypted[sec.Key] = string(plain)
	}
	for _, tc := range cases {
		if got := rawDecrypted[tc.key]; got != tc.want {
			t.Fatalf("stored ciphertext plaintext for %s = %q, want %q", tc.key, got, tc.want)
		}
	}
	if got := rawDecrypted["APP_PRIVATE_KEY"]; got != pemVal {
		t.Fatalf("non-provider secret APP_PRIVATE_KEY was mutated: got %q, want %q", got, pemVal)
	}

	// Also verify buildRuntimeInjection sanitizes wrapped provider tokens passed via per-session extra env.
	startSeen := make(chan protocol.SessionStartParams, 1)
	node := connectSimNode(t, ts.URL, "san-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startSeen <- p
		return protocol.SessionStartResult{InstanceName: "litchi-san"}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "san-node", Name: "San Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":      "Verify extra env sanitization",
		"cli_adapter": "claude-code",
		"env": map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-extra\n wrapped  token",
			"GITHUB_TOKEN":            "ghp_extra  wrapped\n",
		},
	}, nil, nil)
	rSess.Body.Close()
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions = %d, want 201", rSess.StatusCode)
	}
	select {
	case sp := <-startSeen:
		if sp.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-extrawrappedtoken" {
			t.Fatalf("extraEnv CLAUDE_CODE_OAUTH_TOKEN = %q, want sanitized", sp.Env["CLAUDE_CODE_OAUTH_TOKEN"])
		}
		if sp.GitToken != "ghp_extrawrapped" {
			t.Fatalf("extraEnv GitToken = %q, want ghp_extrawrapped", sp.GitToken)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for node.session.start")
	}
}

func TestM3AntigravityGeminiLLMProxySanitizationAndADCBypass(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	// Fake Gemini Developer API upstream verifying:
	// - real Vault GEMINI_API_KEY injected via x-goog-api-key
	// - ?key= stripped from upstream query while preserving ?alt=sse
	// - SSE response streaming + usageMetadata token accounting
	var (
		upMu           sync.Mutex
		geminiKeysSeen []string
		geminiQueries  []string
		geminiPaths    []string
	)
	fakeGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upMu.Lock()
		geminiKeysSeen = append(geminiKeysSeen, r.Header.Get("x-goog-api-key"))
		geminiQueries = append(geminiQueries, r.URL.RawQuery)
		geminiPaths = append(geminiPaths, r.URL.Path)
		upMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		// Model gemini-3.1-pro-preview ($2/M input, $12/M output, cached 10%):
		// promptTokenCount=100000 (with cachedContentTokenCount=50000 -> 50k non-cached = $0.10 + 50k cached = $0.01)
		// candidatesTokenCount=30000 + thoughtsTokenCount=20000 = 50k output ($0.60)
		// Total per call = $0.71 USD.
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hello\"}]}}],\"usageMetadata\":{\"promptTokenCount\":100000,\"candidatesTokenCount\":10000}}\n\n")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\" world\"}]}}],\"usageMetadata\":{\"promptTokenCount\":100000,\"cachedContentTokenCount\":50000,\"candidatesTokenCount\":30000,\"thoughtsTokenCount\":20000}}\n\n")
	}))
	defer fakeGemini.Close()

	dataDir := t.TempDir()
	_, ts, st := newCustomTestServer(t, controlplane.Config{
		DataDir:        dataDir,
		NodeToken:      "agy-tok",
		GeminiUpstream: fakeGemini.URL,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Store wrapped GEMINI_API_KEY -> sanitized before encryption.
	rGem := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "GEMINI_API_KEY",
		"value": "  export GEMINI_API_KEY='AIzaSyTest\nWrapped  Key123'  ",
	}, nil, nil)
	rGem.Body.Close()
	if rGem.StatusCode != http.StatusCreated {
		t.Fatalf("POST /secrets GEMINI_API_KEY = %d, want 201", rGem.StatusCode)
	}

	// 2. Store multi-line GOOGLE_APPLICATION_CREDENTIALS_JSON -> preserved verbatim (NOT whitespace-stripped).
	const rawADCJSON = "{\n  \"type\": \"service_account\",\n  \"project_id\": \"demo-vertex\",\n  \"private_key\": \"-----BEGIN TEST FIXTURE-----\\nLINE1\\n-----END TEST FIXTURE-----\\n\"\n}\n"
	rProjADC := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"name":     "vertex-proj",
		"repo_url": "https://github.com/org/vertex-proj.git",
	}, nil, nil)
	var projADC store.Project
	_ = json.NewDecoder(rProjADC.Body).Decode(&projADC)
	rProjADC.Body.Close()

	rADC := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope":      "project",
		"project_id": projADC.ID,
		"key":        "GOOGLE_APPLICATION_CREDENTIALS_JSON",
		"value":      rawADCJSON,
	}, nil, nil)
	rADC.Body.Close()
	if rADC.StatusCode != http.StatusCreated {
		t.Fatalf("POST /secrets GOOGLE_APPLICATION_CREDENTIALS_JSON = %d, want 201", rADC.StatusCode)
	}

	reloadedVault, err := controlplane.NewVault(st, dataDir, "")
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	envADC, err := reloadedVault.SessionEnv(ctx, projADC.ID)
	if err != nil {
		t.Fatalf("SessionEnv: %v", err)
	}
	if envADC["GEMINI_API_KEY"] != "AIzaSyTestWrappedKey123" {
		t.Fatalf("sanitized GEMINI_API_KEY = %q, want AIzaSyTestWrappedKey123", envADC["GEMINI_API_KEY"])
	}
	if envADC["GOOGLE_APPLICATION_CREDENTIALS_JSON"] != rawADCJSON {
		t.Fatalf("GOOGLE_APPLICATION_CREDENTIALS_JSON was mutated!\ngot:  %q\nwant: %q", envADC["GOOGLE_APPLICATION_CREDENTIALS_JSON"], rawADCJSON)
	}

	// Connect simulated node capturing SessionStartParams.
	startCh := make(chan protocol.SessionStartParams, 4)
	node := connectSimNode(t, ts.URL, "agy-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startCh <- p
		return protocol.SessionStartResult{InstanceName: "litchi-agy"}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "agy-node", Name: "Agy Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	// 3. Create session with alias cli_adapter="agy" and budget_usd=1.00 (no ADC project):
	//    Must normalize to "antigravity", activate LLMProxy with ProviderBaseURLGemini, and strip raw GEMINI_API_KEY.
	rSessGem := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":      "Run Antigravity via Gemini proxy",
		"cli_adapter": "agy",
		"budget_usd":  1.00,
	}, nil, nil)
	var sessGem store.Session
	_ = json.NewDecoder(rSessGem.Body).Decode(&sessGem)
	rSessGem.Body.Close()
	if rSessGem.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (agy) = %d, want 201", rSessGem.StatusCode)
	}
	if sessGem.CLIAdapter != "antigravity" {
		t.Fatalf("stored Session.CLIAdapter = %q, want antigravity", sessGem.CLIAdapter)
	}

	var spGem protocol.SessionStartParams
	select {
	case spGem = <-startCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for agy node.session.start")
	}
	if spGem.CLIAdapter != "antigravity" {
		t.Fatalf("SessionStartParams.CLIAdapter = %q, want antigravity", spGem.CLIAdapter)
	}
	if spGem.LLMProxy == nil || !spGem.LLMProxy.Enabled || spGem.LLMProxy.Token == "" {
		t.Fatalf("expected LLMProxy enabled, got %+v", spGem.LLMProxy)
	}
	if spGem.LLMProxy.ProviderBaseURLGemini != "http://127.0.0.1:9102/llm-proxy/gemini" {
		t.Fatalf("ProviderBaseURLGemini = %q, want http://127.0.0.1:9102/llm-proxy/gemini", spGem.LLMProxy.ProviderBaseURLGemini)
	}
	if _, leaked := spGem.Env["GEMINI_API_KEY"]; leaked {
		t.Fatal("raw GEMINI_API_KEY must be stripped from Env when LLMProxy is active")
	}

	// 4. Send Gemini SSE request THROUGH yamux StreamLLMProxy using x-goog-api-key header ($0.71 spent).
	llmStream, err := node.ymx.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream StreamLLMProxy: %v", err)
	}
	if err := protocol.WriteStreamHeader(llmStream, protocol.StreamHeader{
		Kind:      protocol.StreamLLMProxy,
		SessionID: sessGem.ID,
	}); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}
	rawHTTPReq := fmt.Sprintf("POST /llm-proxy/gemini/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse HTTP/1.1\r\nHost: 127.0.0.1:9102\r\nx-goog-api-key: %s\r\nContent-Type: application/json\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}", spGem.LLMProxy.Token)
	if _, err := io.WriteString(llmStream, rawHTTPReq); err != nil {
		t.Fatalf("write raw HTTP over StreamLLMProxy: %v", err)
	}
	streamResp, err := http.ReadResponse(bufio.NewReader(llmStream), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	streamBody, _ := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	_ = llmStream.Close()
	if streamResp.StatusCode != http.StatusOK || !strings.Contains(string(streamBody), "thoughtsTokenCount") {
		t.Fatalf("unexpected Gemini StreamLLMProxy response: status=%d body=%s", streamResp.StatusCode, string(streamBody))
	}

	// 5. Send second Gemini request via HTTP using ?key=<ephemeral>&alt=sse -> strips ?key=, adds $0.71 -> total $1.42 > $1.00 budget!
	rGem2 := doJSONReq(t, http.MethodPost, ts.URL+"/llm-proxy/gemini/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse&key="+spGem.LLMProxy.Token, map[string]any{
		"contents": []any{},
	}, nil, nil)
	gem2Body, _ := io.ReadAll(rGem2.Body)
	rGem2.Body.Close()
	if rGem2.StatusCode != http.StatusOK || !strings.Contains(string(gem2Body), "thoughtsTokenCount") {
		t.Fatalf("second Gemini proxy call = %d body=%s, want 200 SSE", rGem2.StatusCode, string(gem2Body))
	}

	upMu.Lock()
	if len(geminiKeysSeen) != 2 || geminiKeysSeen[0] != "AIzaSyTestWrappedKey123" || geminiKeysSeen[1] != "AIzaSyTestWrappedKey123" {
		t.Fatalf("upstream Gemini x-goog-api-key seen = %v, want real Vault key twice", geminiKeysSeen)
	}
	if geminiPaths[0] != "/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent" {
		t.Fatalf("upstream Gemini path = %q", geminiPaths[0])
	}
	if geminiQueries[0] != "alt=sse" || geminiQueries[1] != "alt=sse" {
		t.Fatalf("expected upstream query 'alt=sse' with ?key= stripped, got %v", geminiQueries)
	}
	upMu.Unlock()

	// Verify spend accounting ($1.42) and needs_human budget enforcement.
	rDet := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sessGem.ID, nil, nil, nil)
	var det struct{ Session store.Session }
	_ = json.NewDecoder(rDet.Body).Decode(&det)
	rDet.Body.Close()
	if det.Session.State != protocol.StateNeedsHuman || det.Session.SpentUSD < 1.40 || det.Session.SpentUSD > 1.45 {
		t.Fatalf("expected needs_human with spent~$1.42, got state=%s spent=%f", det.Session.State, det.Session.SpentUSD)
	}

	// Third Gemini request must be blocked with 429 Too Many Requests.
	rBlocked := doJSONReq(t, http.MethodPost, ts.URL+"/llm-proxy/gemini/v1beta/models/gemini-3.1-pro-preview:generateContent", map[string]any{}, map[string]string{
		"x-goog-api-key": spGem.LLMProxy.Token,
	}, nil)
	rBlocked.Body.Close()
	if rBlocked.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after Gemini budget exceeded, got %d", rBlocked.StatusCode)
	}

	// 6. Antigravity session on ADC project (no budget_usd, no forceLLMProxy) MUST bypass Gemini LLMProxy
	//    even though GeminiUpstream and global GEMINI_API_KEY are configured!
	rSessADC := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id":  projADC.ID,
		"prompt":      "Run Antigravity via Vertex ADC",
		"cli_adapter": "antigravity",
	}, nil, nil)
	rSessADC.Body.Close()
	if rSessADC.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (ADC) = %d, want 201", rSessADC.StatusCode)
	}
	select {
	case spADC := <-startCh:
		if spADC.LLMProxy != nil && spADC.LLMProxy.Enabled {
			t.Fatalf("expected ADC session to bypass Gemini API LLMProxy, got %+v", spADC.LLMProxy)
		}
		if spADC.Env["GOOGLE_APPLICATION_CREDENTIALS_JSON"] != rawADCJSON {
			t.Fatalf("expected raw ADC JSON in SessionStartParams.Env, got %q", spADC.Env["GOOGLE_APPLICATION_CREDENTIALS_JSON"])
		}
		if _, conflict := spADC.Env["GEMINI_API_KEY"]; conflict {
			t.Fatal("expected raw GEMINI_API_KEY stripped when ADC auth is active")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ADC node.session.start")
	}

	// 7. Antigravity session on ADC project WITH budget_usd > 0 + Vault GEMINI_API_KEY activates Gemini LLMProxy cleanly.
	rSessADCBudget := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"project_id":  projADC.ID,
		"prompt":      "Run Antigravity with budget cap",
		"cli_adapter": "antigravity",
		"budget_usd":  2.0,
	}, nil, nil)
	rSessADCBudget.Body.Close()
	if rSessADCBudget.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (ADC + budget) = %d, want 201", rSessADCBudget.StatusCode)
	}
	select {
	case spBudget := <-startCh:
		if spBudget.LLMProxy == nil || !spBudget.LLMProxy.Enabled || spBudget.LLMProxy.ProviderBaseURLGemini == "" {
			t.Fatalf("expected Gemini LLMProxy enabled for budgeted session, got %+v", spBudget.LLMProxy)
		}
		if _, leaked := spBudget.Env["GEMINI_API_KEY"]; leaked {
			t.Fatal("GEMINI_API_KEY must be stripped when LLMProxy is active")
		}
		if _, conflict := spBudget.Env["GOOGLE_APPLICATION_CREDENTIALS_JSON"]; conflict {
			t.Fatal("GOOGLE_APPLICATION_CREDENTIALS_JSON must be stripped when budgeted Gemini LLMProxy is active")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for budgeted ADC node.session.start")
	}
}

func TestM3AntigravityPersonalOAuthNoGlobalLLMProxyLeakage(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS_JSON", "")
	t.Setenv("AGY_ADC_AUTH", "")

	// Enable global LLMProxy + Anthropic upstream (typical Claude setup), with NO
	// GeminiUpstream and NO Vault GEMINI_API_KEY.
	_, ts, _ := newCustomTestServer(t, controlplane.Config{
		NodeToken:         "agy-oauth-tok",
		EnableLLMProxy:    true,
		AnthropicUpstream: "http://127.0.0.1:19999",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Store only an Anthropic API key in Vault (none for Gemini/ADC).
	rKey := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/secrets", map[string]any{
		"scope": "global",
		"key":   "ANTHROPIC_API_KEY",
		"value": "sk-ant-test-only",
	}, nil, nil)
	rKey.Body.Close()
	if rKey.StatusCode != http.StatusCreated {
		t.Fatalf("POST /secrets ANTHROPIC_API_KEY = %d, want 201", rKey.StatusCode)
	}

	startCh := make(chan protocol.SessionStartParams, 8)
	node := connectSimNode(t, ts.URL, "agy-oauth-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionStartParams
		_ = json.Unmarshal(raw, &p)
		startCh <- p
		return protocol.SessionStartResult{InstanceName: "litchi-agy-oauth"}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "agy-oauth-node", Name: "Agy OAuth Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	// 1. Personal OAuth Antigravity session (and "agy" alias) MUST NOT inherit global EnableLLMProxy.
	for _, adapterName := range []string{"antigravity", "agy"} {
		rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
			"prompt":      "Sign in with personal Google OAuth",
			"cli_adapter": adapterName,
		}, nil, nil)
		rSess.Body.Close()
		if rSess.StatusCode != http.StatusCreated {
			t.Fatalf("POST /sessions (%s) = %d, want 201", adapterName, rSess.StatusCode)
		}
		select {
		case sp := <-startCh:
			if sp.LLMProxy != nil && sp.LLMProxy.Enabled {
				t.Fatalf("adapter %q personal-OAuth session must NOT inherit global EnableLLMProxy; got %+v", adapterName, sp.LLMProxy)
			}
			if strings.TrimSpace(sp.Env["GEMINI_API_KEY"]) != "" {
				t.Fatalf("adapter %q personal-OAuth session must NOT inject GEMINI_API_KEY; got %q", adapterName, sp.Env["GEMINI_API_KEY"])
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for node.session.start (%s)", adapterName)
		}
	}

	// 2. Claude session on the exact same server still receives global LLMProxy.
	rClaude := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":      "Use Claude with global proxy",
		"cli_adapter": "claude-code",
	}, nil, nil)
	rClaude.Body.Close()
	if rClaude.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (claude-code) = %d, want 201", rClaude.StatusCode)
	}
	select {
	case spClaude := <-startCh:
		if spClaude.LLMProxy == nil || !spClaude.LLMProxy.Enabled {
			t.Fatalf("expected Claude session to keep global EnableLLMProxy enabled, got %+v", spClaude.LLMProxy)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Claude node.session.start")
	}

	// 3. Explicit per-session use_llm_proxy=true on Antigravity still honors opt-in.
	rForced := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":        "Explicitly force proxy",
		"cli_adapter":   "antigravity",
		"use_llm_proxy": true,
	}, nil, nil)
	rForced.Body.Close()
	if rForced.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions (force proxy) = %d, want 201", rForced.StatusCode)
	}
	select {
	case spForced := <-startCh:
		if spForced.LLMProxy == nil || !spForced.LLMProxy.Enabled {
			t.Fatalf("expected explicit use_llm_proxy=true to enable LLMProxy, got %+v", spForced.LLMProxy)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for forced-proxy node.session.start")
	}
}

func TestM3AntigravityAuthHumanReplyRedaction(t *testing.T) {
	_, ts, st := newCustomTestServer(t, controlplane.Config{
		NodeToken: "agy-redact-tok",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		rpcMu        sync.Mutex
		humanReplies []protocol.SessionHumanReplyParams
	)
	node := connectSimNode(t, ts.URL, "agy-redact-tok", nil)
	defer node.Close()
	node.rpc.Handle("node.session.start", func(_ context.Context, _ json.RawMessage) (any, error) {
		return protocol.SessionStartResult{InstanceName: "litchi-agy-redact"}, nil
	})
	node.rpc.Handle("node.session.human_reply", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p protocol.SessionHumanReplyParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		rpcMu.Lock()
		humanReplies = append(humanReplies, p)
		rpcMu.Unlock()
		return map[string]any{"ok": true}, nil
	})
	if err := node.rpc.Call(ctx, "server.node.register", protocol.NodeRegisterParams{
		NodeID: "agy-redact-node", Name: "Agy Redact Node",
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}

	rSess := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions", map[string]any{
		"prompt":      "Test auth redaction",
		"cli_adapter": "antigravity",
	}, nil, nil)
	var sess store.Session
	_ = json.NewDecoder(rSess.Body).Decode(&sess)
	rSess.Body.Close()
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions = %d, want 201", rSess.StatusCode)
	}

	// Subscribe to live WS event stream so we also assert broadcasted frames never leak secrets.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/sessions/" + sess.ID + "/events"
	evWS, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/sessions: %v", err)
	}
	defer evWS.Close(websocket.StatusNormalClosure, "")

	wsFrames := make(chan string, 64)
	wsHumanReplies := make(chan *store.SessionEvent, 16)
	go func() {
		for {
			_, data, rErr := evWS.Read(ctx)
			if rErr != nil {
				return
			}
			wsFrames <- string(data)
			var env controlplane.StreamEnvelope
			if json.Unmarshal(data, &env) == nil && env.Kind == "event" && env.Event != nil && env.Event.Type == protocol.EventHumanReply {
				wsHumanReplies <- env.Event
			}
		}
	}()

	// Put session in needs_human with an agy-auth-* request ID.
	const reqID1 = "agy-auth-req-1"
	if err := node.rpc.Call(ctx, "server.session.event", protocol.SessionEventNotification{
		SessionID: sess.ID,
		Type:      protocol.EventHumanRequest,
		Payload:   json.RawMessage(`{"request_id":"agy-auth-req-1","kind":"auth_login","provider":"antigravity","auth_url":"https://accounts.google.com/o/oauth2/auth?state=s1"}`),
		Timestamp: time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("emit human_request: %v", err)
	}
	if err := node.rpc.Call(ctx, "server.session.state", protocol.SessionStateNotification{
		SessionID:             sess.ID,
		State:                 protocol.StateNeedsHuman,
		PendingHumanRequestID: reqID1,
	}, nil); err != nil {
		t.Fatalf("emit needs_human: %v", err)
	}

	// 1. Send raw callback URL with secret authorization code (without passing request_id explicitly
	//    to also verify PendingHumanRequestID resolution).
	const rawSecretCallback = "https://antigravity.google/oauth-callback?code=4/0ASecretOAuthCodeXYZ987&state=pkce-state-777"
	rCode := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"message": rawSecretCallback,
	}, nil, nil)
	codeBody, _ := io.ReadAll(rCode.Body)
	rCode.Body.Close()
	if rCode.StatusCode != http.StatusOK {
		t.Fatalf("POST code reply = %d body=%s, want 200", rCode.StatusCode, string(codeBody))
	}
	if strings.Contains(string(codeBody), "0ASecretOAuthCodeXYZ987") || strings.Contains(string(codeBody), "pkce-state-777") {
		t.Fatalf("HTTP response leaked raw OAuth callback/code: %s", string(codeBody))
	}

	// Verify WS live broadcast event is redacted and never carries raw secret.
	var wsEv *store.SessionEvent
	select {
	case wsEv = <-wsHumanReplies:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WS human_reply event")
	}
	var wsPayload map[string]any
	if err := json.Unmarshal(wsEv.Payload, &wsPayload); err != nil {
		t.Fatalf("unmarshal WS payload: %v", err)
	}
	if wsPayload["reply"] != "Authorization code submitted (redacted)" ||
		wsPayload["redacted"] != true ||
		wsPayload["kind"] != "auth_login" ||
		wsPayload["request_id"] != reqID1 {
		t.Fatalf("unexpected redacted WS human_reply payload: %+v", wsPayload)
	}

	// 2. Send retry and cancel replies with explicit agy-auth-* request IDs (English and legacy aliases).
	for _, tc := range []struct {
		reqID    string
		rawReply string
		wantText string
	}{
		{"agy-auth-req-2", "retry", "Requested a new sign-in link"},
		{"agy-auth-req-2b", "new link", "Requested a new sign-in link"},
		{"agy-auth-req-3", "gerar novo link", "Requested a new sign-in link"},
		{"agy-auth-req-4", "cancel", "Cancelled Antigravity sign-in"},
		{"agy-auth-req-4b", "cancelar", "Cancelled Antigravity sign-in"},
	} {
		resp := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"request_id": tc.reqID,
			"message":    tc.rawReply,
		}, nil, nil)
		var respDoc struct {
			OK    bool               `json:"ok"`
			Event store.SessionEvent `json:"event"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&respDoc)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %q reply = %d, want 200", tc.rawReply, resp.StatusCode)
		}
		var payload map[string]any
		_ = json.Unmarshal(respDoc.Event.Payload, &payload)
		if payload["reply"] != tc.wantText || payload["kind"] != "auth_login" {
			t.Fatalf("reply %q payload = %+v, want reply=%q kind=auth_login", tc.rawReply, payload, tc.wantText)
		}
	}

	// 3. Also test non-prefixed request_id whose EventHumanRequest has kind="auth_login" -> MUST redact!
	if err := node.rpc.Call(ctx, "server.session.event", protocol.SessionEventNotification{
		SessionID: sess.ID,
		Type:      protocol.EventHumanRequest,
		Payload:   json.RawMessage(`{"request_id":"custom-auth-req-9","kind":"auth_login","provider":"antigravity"}`),
		Timestamp: time.Now().UTC(),
	}, nil); err != nil {
		t.Fatalf("emit custom auth human_request: %v", err)
	}
	rCustom := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"request_id": "custom-auth-req-9",
		"message":    "4/0ANonPrefixedSecretCode555",
	}, nil, nil)
	rCustom.Body.Close()
	if rCustom.StatusCode != http.StatusOK {
		t.Fatalf("POST custom auth reply = %d, want 200", rCustom.StatusCode)
	}

	// 4. Normal non-auth human_reply MUST NOT be redacted.
	rNormal := doJSONReq(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"request_id": "hr-regular-1",
		"message":    "Proceed with deploy",
	}, nil, nil)
	rNormal.Body.Close()
	if rNormal.StatusCode != http.StatusOK {
		t.Fatalf("POST regular human reply = %d, want 200", rNormal.StatusCode)
	}

	// Verify RPC node.session.human_reply received EVERY RAW secret verbatim!
	rpcMu.Lock()
	if len(humanReplies) != 8 {
		t.Fatalf("expected 8 node.session.human_reply RPC calls, got %d: %+v", len(humanReplies), humanReplies)
	}
	if humanReplies[0].RequestID != reqID1 || humanReplies[0].Reply != rawSecretCallback {
		t.Fatalf("RPC[0] = %+v, want raw callback URL verbatim", humanReplies[0])
	}
	if humanReplies[1].Reply != "retry" || humanReplies[2].Reply != "new link" || humanReplies[3].Reply != "gerar novo link" || humanReplies[4].Reply != "cancel" || humanReplies[5].Reply != "cancelar" {
		t.Fatalf("unexpected retry/cancel RPC replies: %+v", humanReplies[1:6])
	}
	if humanReplies[6].RequestID != "custom-auth-req-9" || humanReplies[6].Reply != "4/0ANonPrefixedSecretCode555" {
		t.Fatalf("RPC[6] = %+v, want raw secret code verbatim", humanReplies[6])
	}
	if humanReplies[7].RequestID != "hr-regular-1" || humanReplies[7].Reply != "Proceed with deploy" {
		t.Fatalf("RPC[7] = %+v, want normal reply verbatim", humanReplies[7])
	}
	rpcMu.Unlock()

	// Verify SQLite events NEVER contain ANY raw OAuth code or callback URL!
	events, err := st.ListEvents(ctx, sess.ID, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var sawRedacted1, sawRedactedCustom, sawRegular bool
	for _, ev := range events {
		raw := string(ev.Payload)
		for _, secret := range []string{"0ASecretOAuthCodeXYZ987", "pkce-state-777", "0ANonPrefixedSecretCode555", "oauth-callback"} {
			if strings.Contains(raw, secret) {
				t.Fatalf("SQLite event seq=%d type=%s leaked secret %q: %s", ev.Seq, ev.Type, secret, raw)
			}
		}
		if ev.Type == protocol.EventHumanReply {
			var m map[string]any
			_ = json.Unmarshal(ev.Payload, &m)
			switch m["request_id"] {
			case reqID1:
				if m["redacted"] == true && m["kind"] == "auth_login" {
					sawRedacted1 = true
				}
			case "custom-auth-req-9":
				if m["redacted"] == true && m["kind"] == "auth_login" {
					sawRedactedCustom = true
				}
			case "hr-regular-1":
				if m["reply"] == "Proceed with deploy" && m["redacted"] == nil {
					sawRegular = true
				}
			}
		}
	}
	if !sawRedacted1 || !sawRedactedCustom || !sawRegular {
		t.Fatalf("missing expected human_reply events in SQLite: redacted1=%v redactedCustom=%v regular=%v", sawRedacted1, sawRedactedCustom, sawRegular)
	}

	// Drain buffered WS frames and ensure zero raw secrets were ever broadcast.
	for {
		select {
		case frame := <-wsFrames:
			for _, secret := range []string{"0ASecretOAuthCodeXYZ987", "pkce-state-777", "0ANonPrefixedSecretCode555"} {
				if strings.Contains(frame, secret) {
					t.Fatalf("WS frame leaked secret %q: %s", secret, frame)
				}
			}
		default:
			return
		}
	}
}
