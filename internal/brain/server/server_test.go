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
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

type mockSlackWorkspaceServer struct {
	t           *testing.T
	workspaceID string
	selfUserID  string
	srv         *httptest.Server

	mu    sync.Mutex
	conns []*websocket.Conn
}

func newMockSlackWorkspaceServer(t *testing.T, workspaceID, selfUserID string) *mockSlackWorkspaceServer {
	t.Helper()
	m := &mockSlackWorkspaceServer{
		t:           t,
		workspaceID: workspaceID,
		selfUserID:  selfUserID,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/rtm.connect", func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws" + strings.TrimPrefix(m.srv.URL, "http") + "/rtm"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":  true,
			"url": wsURL,
			"self": map[string]any{
				"id": m.selfUserID,
			},
		})
	})
	mux.HandleFunc("/api/users.conversations", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"channels": []map[string]any{
				{
					"id":          "C_ENG",
					"name":        "eng-backend",
					"is_channel":  true,
					"is_member":   true,
					"num_members": 18,
				},
				{
					"id":          "C_GENERAL",
					"name":        "general",
					"is_channel":  true,
					"is_member":   true,
					"num_members": 85,
				},
			},
		})
	})
	mux.HandleFunc("/api/client.counts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/users.prefs.get", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/users.list", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"members": []map[string]any{
				{"id": m.selfUserID, "name": "gustavo", "real_name": "Gustavo Brancaglione"},
				{"id": "U_ALICE", "name": "alice", "real_name": "Alice Silva"},
				{"id": "U_CARLOS", "name": "carlos", "real_name": "Carlos Rocha"},
			},
		})
	})
	mux.HandleFunc("/rtm", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conns = append(m.conns, ws)
		m.mu.Unlock()

		ctx := r.Context()
		_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"hello"}`))
		for {
			_, raw, rErr := ws.Read(ctx)
			if rErr != nil {
				return
			}
			var ping struct {
				ID   int64  `json:"id"`
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &ping) == nil && ping.Type == "ping" {
				pong, _ := json.Marshal(map[string]any{"type": "pong", "reply_to": ping.ID})
				_ = ws.Write(ctx, websocket.MessageText, pong)
			}
		}
	})

	m.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		m.mu.Lock()
		conns := append([]*websocket.Conn(nil), m.conns...)
		m.mu.Unlock()
		for _, c := range conns {
			_ = c.Close(websocket.StatusNormalClosure, "")
		}
		m.srv.Close()
	})
	return m
}

func (m *mockSlackWorkspaceServer) BroadcastEvent(ev map[string]any) {
	m.t.Helper()
	b, err := json.Marshal(ev)
	if err != nil {
		m.t.Fatalf("marshal mock slack event: %v", err)
	}
	m.mu.Lock()
	conns := append([]*websocket.Conn(nil), m.conns...)
	m.mu.Unlock()
	for _, c := range conns {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.Write(ctx, websocket.MessageText, b)
		cancel()
	}
}

func writeFakeSlackCLI(t *testing.T, dir string) string {
	t.Helper()
	scriptPath := filepath.Join(dir, "slackcli")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "0.21.0"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "list" ]; then
  cat <<'EOF'
{
  "default": "T_CAPIM",
  "workspaces": [
    {"profile":"T_CAPIM","workspace_id":"T_CAPIM","workspace_name":"Capim","auth_type":"browser","is_default":true,"secret_backend":"file"},
    {"profile":"T_PROM","workspace_id":"T_PROM","workspace_name":"Prometeu","auth_type":"browser","is_default":false,"secret_backend":"file"},
    {"profile":"T_OTHER","workspace_id":"T_OTHER","workspace_name":"SideGroup","auth_type":"browser","is_default":false,"secret_backend":"file"}
  ]
}
EOF
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "whoami" ]; then
  echo '{"status":"ok","profile":"T_CAPIM","workspace_id":"T_CAPIM","workspace_name":"Capim","auth_type":"browser","user":"gustavo","user_id":"U_GUS"}'
  exit 0
fi
if [ "$1" = "conversations" ] && [ "$2" = "read" ]; then
  CHAN="$3"
  if [ "$CHAN" = "D_ALICE" ]; then
    cat <<EOF
{
  "channel_id": "D_ALICE",
  "message_count": 4,
  "next_oldest": null,
  "has_more": false,
  "messages": [
    {"ts":"1734300090.000100","user":"U_ALICE","text":"Earlier message in same DM burst","reply_count":1},
    {"ts":"1734300100.000200","user":"U_ALICE","text":"Live DM message"},
    {"ts":"1734300110.000300","thread_ts":"1734300090.000100","user":"U_CARLOS","text":"Threaded side reply that must be excluded"},
    {"ts":"1734309900.000400","user":"U_ALICE","text":"Separate DM conversation hours later"}
  ],
  "users": [
    {"id":"U_ALICE","name":"alice","real_name":"Alice Silva"},
    {"id":"U_CARLOS","name":"carlos","real_name":"Carlos Rocha"}
  ]
}
EOF
    exit 0
  fi
  cat <<EOF
{
  "channel_id": "$CHAN",
  "message_count": 2,
  "next_oldest": null,
  "has_more": false,
  "messages": [
    {"ts":"1734300000.000100","thread_ts":"1734300000.000100","user":"U_CARLOS","text":"Root deployment thread started earlier","reply_count":1},
    {"ts":"1734300020.000200","thread_ts":"1734300000.000100","user":"U_ALICE","text":"Hey <@U_GUS> check staging deploy"}
  ],
  "users": [
    {"id":"U_GUS","name":"gustavo","real_name":"Gustavo Brancaglione"},
    {"id":"U_ALICE","name":"alice","real_name":"Alice Silva"},
    {"id":"U_CARLOS","name":"carlos","real_name":"Carlos Rocha"}
  ]
}
EOF
  exit 0
fi
echo '{}'
exit 0
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake slackcli: %v", err)
	}
	return scriptPath
}

func TestMultiWorkspaceSlackRealtimeAndIncomingThreadsFeed(t *testing.T) {
	tmpDir := t.TempDir()

	capimSlack := newMockSlackWorkspaceServer(t, "T_CAPIM", "U_GUS")
	promSlack := newMockSlackWorkspaceServer(t, "T_PROM", "U_GUS_PROM")
	otherSlack := newMockSlackWorkspaceServer(t, "T_OTHER", "U_GUS_OTHER")

	workspacesJSON := filepath.Join(tmpDir, "workspaces.json")
	wsPayload := map[string]any{
		"default_workspace": "T_CAPIM",
		"workspaces": map[string]any{
			"T_CAPIM": map[string]any{
				"workspace_id":   "T_CAPIM",
				"workspace_name": "Capim",
				"workspace_url":  capimSlack.srv.URL,
				"auth_type":      "browser",
				"user_id":        "U_GUS",
				"xoxc_token":     "xoxc-test-capim",
				"xoxd_token":     "xoxd-test-capim",
			},
			"T_PROM": map[string]any{
				"workspace_id":   "T_PROM",
				"workspace_name": "Prometeu",
				"workspace_url":  promSlack.srv.URL,
				"auth_type":      "browser",
				"user_id":        "U_GUS_PROM",
				"xoxc_token":     "xoxc-test-prom",
				"xoxd_token":     "xoxd-test-prom",
			},
			"T_OTHER": map[string]any{
				"workspace_id":   "T_OTHER",
				"workspace_name": "SideGroup",
				"workspace_url":  otherSlack.srv.URL,
				"auth_type":      "browser",
				"user_id":        "U_GUS_OTHER",
				"xoxc_token":     "xoxc-test-other",
				"xoxd_token":     "xoxd-test-other",
			},
		},
	}
	wsBytes, _ := json.Marshal(wsPayload)
	if err := os.WriteFile(workspacesJSON, wsBytes, 0o600); err != nil {
		t.Fatalf("write workspaces.json: %v", err)
	}

	fakeBin := writeFakeSlackCLI(t, tmpDir)
	cli := brainslack.NewClient()
	cli.BinaryPath = fakeBin
	cli.WorkspacesPath = workspacesJSON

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

	if _, err := brainserver.Attach(h, brainserver.Config{SlackClient: cli}); err != nil {
		t.Fatalf("attach brain server: %v", err)
	}

	apiSrv := httptest.NewServer(h.Handler())
	defer apiSrv.Close()

	doJSON := func(method, path string, reqBody any, dst any) {
		t.Helper()
		var bodyReader *bytes.Reader
		if reqBody != nil {
			b, _ := json.Marshal(reqBody)
			bodyReader = bytes.NewReader(b)
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, apiSrv.URL+path, bodyReader)
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, path, err)
		}
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			var raw bytes.Buffer
			_, _ = raw.ReadFrom(resp.Body)
			t.Fatalf("%s %s returned HTTP %d: %s", method, path, resp.StatusCode, raw.String())
		}
		if dst != nil {
			if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
				t.Fatalf("decode %s %s: %v", method, path, err)
			}
		}
	}

	// 1. Status endpoint discovers all 3 workspaces from slackcli without exposing tokens.
	var initialStatus brainserver.SlackStatusResponse
	doJSON(http.MethodGet, "/api/v1/brain/slack/status", nil, &initialStatus)
	if !initialStatus.CLI.Installed || len(initialStatus.Workspaces) != 3 {
		t.Fatalf("expected cli installed + 3 workspaces, got %+v", initialStatus)
	}

	// 2. Follow Capim AND Prometeu simultaneously (leaving T_OTHER disabled), with fast 300ms debounce.
	doJSON(http.MethodPatch, "/api/v1/brain/slack/workspaces/T_CAPIM", map[string]any{
		"enabled":     true,
		"debounce_ms": 300,
		"max_wait_ms": 1000,
	}, nil)
	doJSON(http.MethodPatch, "/api/v1/brain/slack/workspaces/T_PROM", map[string]any{
		"enabled":     true,
		"debounce_ms": 300,
		"max_wait_ms": 1000,
	}, nil)

	// Follow #eng-backend on Capim.
	doJSON(http.MethodPatch, "/api/v1/brain/slack/workspaces/T_CAPIM/channels/C_ENG", map[string]any{
		"followed":     true,
		"name":         "eng-backend",
		"display_name": "eng-backend",
		"kind":         "public_channel",
	}, nil)

	// Wait for both Capim & Prometeu WebSocket listeners to reach "connected".
	deadline := time.Now().Add(5 * time.Second)
	for {
		var stResp brainserver.SlackStatusResponse
		doJSON(http.MethodGet, "/api/v1/brain/slack/status", nil, &stResp)
		connectedCount := 0
		for _, ws := range stResp.Workspaces {
			if (ws.Profile == "T_CAPIM" || ws.Profile == "T_PROM") && ws.Runtime.State == brainslack.WSStateConnected {
				connectedCount++
			}
			if ws.Profile == "T_OTHER" && ws.Runtime.State != brainslack.WSStateDisabled {
				t.Fatalf("expected unfollowed T_OTHER to stay disabled, got %s", ws.Runtime.State)
			}
		}
		if connectedCount == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for Capim & Prometeu WS listeners to connect: %+v", stResp.Workspaces)
		}
		time.Sleep(40 * time.Millisecond)
	}

	// 3. Verify cross-origin WebSocket upgrades to /ws/v1/brain/events are rejected (403),
	// while same-origin browser connections succeed.
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer wsCancel()
	brainWSURL := "ws" + strings.TrimPrefix(apiSrv.URL, "http") + "/ws/v1/brain/events"

	evilWS, evilResp, evilErr := websocket.Dial(wsCtx, brainWSURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example.com"}},
	})
	if evilErr == nil {
		_ = evilWS.Close(websocket.StatusNormalClosure, "")
		t.Fatalf("expected cross-origin WebSocket upgrade to be rejected")
	}
	if evilResp != nil && evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 on cross-origin WebSocket upgrade, got %d", evilResp.StatusCode)
	}

	uiWS, _, err := websocket.Dial(wsCtx, brainWSURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{apiSrv.URL}},
	})
	if err != nil {
		t.Fatalf("dial same-origin /ws/v1/brain/events: %v", err)
	}
	defer uiWS.Close(websocket.StatusNormalClosure, "")

	// 4. Broadcast live Slack events across workspaces:
	// (a) Followed channel reply on Capim (should be captured AND hydrated with parent message).
	capimSlack.BroadcastEvent(map[string]any{
		"type":      "message",
		"channel":   "C_ENG",
		"user":      "U_ALICE",
		"ts":        "1734300020.000200",
		"thread_ts": "1734300000.000100",
		"text":      "Hey <@U_GUS> check staging deploy",
	})
	// (b) Unfollowed channel without mention on Capim (should be ignored).
	capimSlack.BroadcastEvent(map[string]any{
		"type":    "message",
		"channel": "C_UNFOLLOWED",
		"user":    "U_ALICE",
		"ts":      "1734300025.000100",
		"text":    "Lunch menu today",
	})
	// (c) @mention in unfollowed channel on Prometeu (should be captured tagged with Prometeu!).
	promSlack.BroadcastEvent(map[string]any{
		"type":    "message",
		"channel": "C_GENERAL",
		"user":    "U_CARLOS",
		"ts":      "1734300030.000100",
		"text":    "Ping <@U_GUS_PROM> can we review the Litchi architecture?",
	})
	// (d) Automated bot DM on Prometeu (should be ignored by ignore_bot_dms=true).
	promSlack.BroadcastEvent(map[string]any{
		"type":         "message",
		"channel":      "D_BOT123",
		"channel_type": "im",
		"bot_id":       "B_WORKFLOW",
		"subtype":      "bot_message",
		"ts":           "1734300035.000100",
		"text":         "Automated CI alert",
	})

	// Wait until both threads are captured and Capim's thread is hydrated (message_count == 2).
	var threadsResp struct {
		Threads     []map[string]any `json:"threads"`
		UnreadTotal int              `json:"unread_total"`
	}
	waitHydrate := time.Now().Add(5 * time.Second)
	for {
		doJSON(http.MethodGet, "/api/v1/brain/threads", nil, &threadsResp)
		if len(threadsResp.Threads) == 2 {
			capimHydrated := false
			for _, th := range threadsResp.Threads {
				if th["profile"] == "T_CAPIM" && th["hydrated_at"] != nil && fmt.Sprintf("%v", th["message_count"]) == "2" {
					capimHydrated = true
				}
			}
			if capimHydrated {
				break
			}
		}
		if time.Now().After(waitHydrate) {
			t.Fatalf("timed out waiting for 2 captured & hydrated threads, got: %+v", threadsResp)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Verify UI WebSocket received initial "subscribed" handshake and live thread_upsert envelopes.
	sawSubscribed := false
	sawThreadUpsert := false
	for i := 0; i < 14; i++ {
		rCtx, rCancel := context.WithTimeout(wsCtx, 500*time.Millisecond)
		_, data, rErr := uiWS.Read(rCtx)
		rCancel()
		if rErr != nil {
			break
		}
		var env brainserver.BrainStreamEnvelope
		if json.Unmarshal(data, &env) == nil {
			if env.Kind == "subscribed" {
				sawSubscribed = true
			}
			if env.Kind == "thread_upsert" && env.Thread != nil {
				sawThreadUpsert = true
			}
			if sawSubscribed && sawThreadUpsert {
				break
			}
		}
	}
	if !sawSubscribed || !sawThreadUpsert {
		t.Fatalf("expected UI WebSocket /ws/v1/brain/events to receive subscribed (%v) and thread_upsert (%v)", sawSubscribed, sawThreadUpsert)
	}

	// Verify per-workspace filtering on GET /api/v1/brain/threads?profile=T_PROM.
	var promOnly struct {
		Threads []struct {
			ID            string `json:"id"`
			WorkspaceName string `json:"workspace_name"`
			CaptureReason string `json:"capture_reason"`
			MentionsSelf  bool   `json:"mentions_self"`
		} `json:"threads"`
	}
	doJSON(http.MethodGet, "/api/v1/brain/threads?profile=T_PROM", nil, &promOnly)
	if len(promOnly.Threads) != 1 || promOnly.Threads[0].WorkspaceName != "Prometeu" || promOnly.Threads[0].CaptureReason != "mention" || !promOnly.Threads[0].MentionsSelf {
		t.Fatalf("unexpected Prometeu thread filter result: %+v", promOnly.Threads)
	}

	// 5. Verify unthreaded DM hydration keeps out threaded replies & separate later conversations,
	// and never flips is_actual_thread=true on a DM conversation block.
	capimSlack.BroadcastEvent(map[string]any{
		"type":         "message",
		"channel":      "D_ALICE",
		"channel_type": "im",
		"user":         "U_ALICE",
		"ts":           "1734300100.000200",
		"text":         "Live DM message",
	})

	var dmThreads struct {
		Threads []struct {
			ID             string  `json:"id"`
			ChannelID      string  `json:"channel_id"`
			IsActualThread bool    `json:"is_actual_thread"`
			MessageCount   int     `json:"message_count"`
			HydratedAt     *string `json:"hydrated_at"`
		} `json:"threads"`
	}
	waitDM := time.Now().Add(5 * time.Second)
	for {
		doJSON(http.MethodGet, "/api/v1/brain/threads?profile=T_CAPIM&kind=dms", nil, &dmThreads)
		if len(dmThreads.Threads) == 1 && dmThreads.Threads[0].HydratedAt != nil {
			break
		}
		if time.Now().After(waitDM) {
			t.Fatalf("timed out waiting for D_ALICE DM hydration, got: %+v", dmThreads)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if dmThreads.Threads[0].IsActualThread || dmThreads.Threads[0].MessageCount != 2 {
		t.Fatalf("expected hydrated DM to stay is_actual_thread=false with 2 contiguous messages, got %+v", dmThreads.Threads[0])
	}

	// 6. Verify scoped POST /api/v1/brain/threads/read-all preserves other workspaces' unread counts
	// and includes profile scope in the response and WebSocket broadcast.
	var markReadResp struct {
		OK          bool   `json:"ok"`
		Profile     string `json:"profile"`
		UnreadTotal int    `json:"unread_total"`
	}
	doJSON(http.MethodPost, "/api/v1/brain/threads/read-all", map[string]any{"profile": "T_CAPIM"}, &markReadResp)
	if !markReadResp.OK || markReadResp.Profile != "T_CAPIM" || markReadResp.UnreadTotal != 1 {
		t.Fatalf("expected scoped mark-all-read to leave Prometeu's 1 unread thread intact, got %+v", markReadResp)
	}
}
