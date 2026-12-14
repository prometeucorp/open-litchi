package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// TestFullLayer1PlusLayer2AutonomousE2E validates the complete Open Litchi v2
// Layer 1 + Layer 2 Autonomous stack end-to-end:
//   - /api/v1/server/info reports autonomous_enabled: true & llm_proxy_enabled: true
//   - Lazy-start display helper is NOT called during pure Layer 1 vm.setup and IS called
//     ONLY when a browser-enabled autonomous run starts
//   - Attach-to-shared-env escalation: 409 environment_leased -> force_acquire_lease: true ->
//     ready_for_review restores shared lease -> follow-up message re-acquires -> stop restores
//     shared lease AND keeps Layer 1 blueprint services running (exact same PID)
//   - Selective per-provider LLMProxy + Vault secret injection + spent_usd accounting + budget_usd cap (429)
//   - GET /ws/v1/runs/{id}/vnc binary WebSocket stream reusing Hub.OpenEnvTCP(5900)
//   - Hibernated run auto-resume on follow-up message preserving cli_adapter (codex)
func TestFullLayer1PlusLayer2AutonomousE2E(t *testing.T) {
	// 1. Setup lazy-start display marker script (exits 1 immediately after writing marker
	//    so ensurePersistentBrowserAndOpenURL never sleeps waiting on /tmp/.X11-unix/X99).
	helperDir := t.TempDir()
	displayMarkerPath := filepath.Join(helperDir, "display-start-called.log")
	displayStartScript := filepath.Join(helperDir, "fake-display-start.sh")
	scriptBody := fmt.Sprintf("#!/bin/sh\necho called >> %q\nexit 1\n", displayMarkerPath)
	if err := os.WriteFile(displayStartScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake display start script: %v", err)
	}
	t.Setenv("LITCHI_DISPLAY_START_BIN", displayStartScript)

	// 2. Setup synthetic coding CLI helpers (Claude Code & Codex) and mock Anthropic upstream.
	claudeBin := writeHelperScript(t, helperDir, "fake-claude.sh", "synthetic_claude", nil)
	codexBin := writeHelperScript(t, helperDir, "fake-codex.sh", "synthetic_codex", nil)

	const realAnthropicKey = "sk-ant-real-vault-key-e2e-999"
	var upstreamHits atomic.Int64
	var upstreamKeyMismatch atomic.Bool

	anthropicUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		gotKey := r.Header.Get("x-api-key")
		if gotKey != realAnthropicKey {
			upstreamKeyMismatch.Store(true)
			http.Error(w, fmt.Sprintf("unexpected upstream key %q", gotKey), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// 10k input ($0.03) + 5k output ($0.075) on claude-sonnet = $0.105 USD per request.
		_, _ = w.Write([]byte(`{
			"id":"msg_e2e_1",
			"type":"message",
			"role":"assistant",
			"model":"claude-sonnet-4-20250514",
			"content":[{"type":"text","text":"upstream-ok"}],
			"usage":{"input_tokens":10000,"output_tokens":5000}
		}`))
	}))
	t.Cleanup(anthropicUpstream.Close)

	stack := startE2EStack(t, stackOptions{
		AutonomousEnabled: true,
		AnthropicUpstream: anthropicUpstream.URL,
		EnableLLMProxy:    false, // selective per-provider: only Anthropic configured
		ClaudeBin:         claudeBin,
		CodexBin:          codexBin,
	})

	// Verify /api/v1/server/info advertises Layer 2 capabilities.
	info := apiJSON[map[string]any](t, stack.HTTPClient, http.MethodGet,
		stack.Server.URL+"/api/v1/server/info", stack.AuthToken, nil, http.StatusOK)
	if ok, _ := info["autonomous_enabled"].(bool); !ok {
		t.Fatalf("expected autonomous_enabled=true, got %+v", info)
	}
	caps, _ := info["capabilities"].(map[string]any)
	if ok, _ := caps["llm_proxy_enabled"].(bool); !ok {
		t.Fatalf("expected capabilities.llm_proxy_enabled=true, got %+v", caps)
	}

	// Store real Anthropic API key in global Vault (OpenAI & Gemini intentionally absent).
	apiJSON[map[string]any](t, stack.HTTPClient, http.MethodPost,
		stack.Server.URL+"/api/v1/secrets", stack.AuthToken, map[string]any{
			"scope": "global",
			"key":   "ANTHROPIC_API_KEY",
			"value": realAnthropicKey,
		}, http.StatusCreated)

	// Prepare local repo & blueprint with an L1 preview service + browser-enabled agent.
	repoDir := filepath.Join(t.TempDir(), "app")
	initLocalGitRepo(t, repoDir, map[string]string{
		"README.md": "# L2 Autonomous E2E App\n",
	})

	svcPort := findFreePort(t)
	svcScript := writeHelperScript(t, helperDir, "l1-svc.sh", "preview_http_server", map[string]string{
		"LITCHI_E2E_HTTP_PORT":   strconv.Itoa(svcPort),
		"LITCHI_E2E_HTTP_MARKER": "l1-service-alive",
	})

	blueprintWithSvc := fmt.Sprintf(`version: 2
name: l2-e2e-app
runtime:
  type: vm
  vcpu: 2
  memory: 2GiB
  disk: 10GiB
repos:
  - name: app
    url: %s
    branch: main
    path: app
    primary: true
services:
  - name: web
    workdir: app
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/healthz"
agent:
  default_cli: claude-code
  browser: true
`, repoDir, svcScript, svcPort, svcPort)

	proj := apiJSON[hub.ProjectResponse](t, stack.HTTPClient, http.MethodPost,
		stack.Server.URL+"/api/v1/projects", stack.AuthToken, map[string]any{
			"name":           "L2 E2E Project",
			"slug":           "l2-e2e",
			"blueprint_yaml": blueprintWithSvc,
		}, http.StatusCreated)

	// Helper to fetch the live L1 service PID through the Hub preview proxy.
	fetchServicePID := func(t *testing.T, envID string) int {
		t.Helper()
		resp, body := apiDo(t, stack.HTTPClient, http.MethodGet,
			fmt.Sprintf("%s/preview/%s/%d/pid", stack.Server.URL, envID, svcPort),
			stack.AuthToken, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET preview service status = %d, want 200; body=%s", resp.StatusCode, string(body))
		}
		var out struct {
			Marker string `json:"marker"`
			PID    int    `json:"pid"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode preview service response: %v; body=%s", err, string(body))
		}
		if out.Marker != "l1-service-alive" || out.PID <= 0 {
			t.Fatalf("unexpected preview service payload: %+v", out)
		}
		return out.PID
	}

	// -------------------------------------------------------------------------
	// Subtest A: Lazy-start display + Attach-to-shared-env escalation + Lease restore
	//            + Stop preserves L1 blueprint services + VNC WebSocket (:5900)
	// -------------------------------------------------------------------------
	t.Run("attach_to_shared_lease_lazy_display_stop_and_vnc", func(t *testing.T) {
		// Create a pure Layer 1 shared client-leased environment.
		sharedEnv := apiJSON[hub.EnvironmentResponse](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/environments", stack.AuthToken, map[string]any{
				"name":             "client-shared-env",
				"project_id":       proj.ID,
				"node_id":          stack.NodeID,
				"wait_ready":       true,
				"lease_mode":       "shared",
				"lease_owner_type": "client",
				"lease_owner_id":   "client-dev-1",
				"lease_ttl_sec":    3600,
			}, http.StatusCreated)
		if sharedEnv.State != protocol.EnvStateRunning {
			t.Fatalf("expected running shared env, got %+v", sharedEnv)
		}

		// INVARIANT 1: Lazy display helper MUST NOT have been invoked on pure Layer 1 vm.setup.
		if _, err := os.Stat(displayMarkerPath); !os.IsNotExist(err) {
			t.Fatalf("SECURITY/PERF: LITCHI_DISPLAY_START_BIN was invoked during pure Layer 1 vm.setup!")
		}

		// Record the running Layer 1 blueprint service PID before any autonomous run attaches.
		pidBefore := fetchServicePID(t, sharedEnv.ID)

		// Attach without force_acquire_lease -> MUST return 409 environment_leased with shared lease metadata.
		conflictResp, conflictBody := apiDo(t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs", stack.AuthToken, map[string]any{
				"environment_id": sharedEnv.ID,
				"prompt":         "try attach without force",
			})
		if conflictResp.StatusCode != http.StatusConflict {
			t.Fatalf("attach without force status = %d, want 409; body=%s", conflictResp.StatusCode, string(conflictBody))
		}
		var conflictErr hub.APIErrorBody
		if err := json.Unmarshal(conflictBody, &conflictErr); err != nil || conflictErr.Code != "environment_leased" ||
			conflictErr.Lease == nil || conflictErr.Lease.OwnerType != "client" || conflictErr.Lease.OwnerID != "client-dev-1" {
			t.Fatalf("unexpected 409 lease conflict payload: %s", string(conflictBody))
		}

		// Attach WITH force_acquire_lease: true -> acquires exclusive autonomous lease & runs agent.
		attachedRun := apiJSON[autostore.AgentRun](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs", stack.AuthToken, map[string]any{
				"environment_id":      sharedEnv.ID,
				"force_acquire_lease": true,
				"prompt":              "escalated browser run",
				"cli_adapter":         "claude-code",
			}, http.StatusCreated)

		// Wait until run reaches ready_for_review.
		waitUntil(t, 20*time.Second, "attached run ready_for_review", func() (bool, error) {
			detail := apiJSON[autoserver.RunDetailResponse](t, stack.HTTPClient, http.MethodGet,
				stack.Server.URL+"/api/v1/runs/"+attachedRun.ID, stack.AuthToken, nil, http.StatusOK)
			if detail.Run.State == autoproto.RunStateFailed {
				return false, fmt.Errorf("attached run failed")
			}
			return detail.Run.State == autoproto.RunStateReadyForReview, nil
		})

		// INVARIANT 2: Lazy display helper IS invoked when browser-enabled autonomous run starts
		// (when /tmp/.X11-unix/X99 is absent on the host).
		if _, x11Err := os.Stat("/tmp/.X11-unix/X99"); os.IsNotExist(x11Err) {
			markerBytes, err := os.ReadFile(displayMarkerPath)
			if err != nil || !strings.Contains(string(markerBytes), "called") {
				t.Fatalf("expected LITCHI_DISPLAY_START_BIN to be called on browser-enabled autonomous run; err=%v content=%q", err, string(markerBytes))
			}
		}

		// INVARIANT 3: Once ready_for_review, shared client lease is restored automatically!
		envDetail := apiJSON[hub.EnvironmentDetailResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/environments/"+sharedEnv.ID, stack.AuthToken, nil, http.StatusOK)
		if envDetail.Environment.Lease.Mode != store.LeaseModeShared ||
			envDetail.Environment.Lease.OwnerType != "client" ||
			envDetail.Environment.Lease.OwnerID != "client-dev-1" {
			t.Fatalf("expected client shared lease restored on ready_for_review, got %+v", envDetail.Environment.Lease)
		}

		// Follow-up message HOLD_OPEN re-acquires exclusive autonomous lease over remembered client lease.
		apiJSON[map[string]any](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs/"+attachedRun.ID+"/messages", stack.AuthToken, map[string]any{
				"message": "HOLD_OPEN stay alive until stopped",
			}, http.StatusOK)

		waitUntil(t, 15*time.Second, "HOLD_OPEN assistant event", func() (bool, error) {
			events := apiJSON[[]autostore.RunEvent](t, stack.HTTPClient, http.MethodGet,
				stack.Server.URL+"/api/v1/runs/"+attachedRun.ID+"/events", stack.AuthToken, nil, http.StatusOK)
			for _, ev := range events {
				if strings.Contains(string(ev.Payload), "HOLD_OPEN") && ev.Type == autoproto.EventAssistantMessage {
					return true, nil
				}
			}
			return false, nil
		})

		// Confirm exclusive autonomous lease is held while running.
		envWhileRunning := apiJSON[hub.EnvironmentDetailResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/environments/"+sharedEnv.ID, stack.AuthToken, nil, http.StatusOK)
		if envWhileRunning.Environment.Lease.Mode != store.LeaseModeExclusive ||
			envWhileRunning.Environment.Lease.OwnerType != store.LeaseOwnerAutonomous ||
			envWhileRunning.Environment.Lease.OwnerID != attachedRun.ID {
			t.Fatalf("expected exclusive autonomous lease while follow-up running, got %+v", envWhileRunning.Environment.Lease)
		}

		// Verify GET /ws/v1/runs/{id}/vnc proxies binary frames over Hub.OpenEnvTCP(5900).
		t.Run("vnc_ws_via_open_env_tcp_5900", func(t *testing.T) {
			vncLn, err := net.Listen("tcp", "127.0.0.1:5900")
			if err != nil {
				t.Skipf("port 127.0.0.1:5900 already in use on host (%v); skipping live loopback VNC socket bind", err)
			}
			defer vncLn.Close()

			go func() {
				conn, aErr := vncLn.Accept()
				if aErr != nil {
					return
				}
				defer conn.Close()
				_, _ = conn.Write([]byte("RFB 003.008\n"))
				_, _ = io.Copy(conn, conn)
			}()

			vncURL := strings.Replace(stack.Server.URL, "http://", "ws://", 1) + "/ws/v1/runs/" + attachedRun.ID + "/vnc"
			wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer wsCancel()
			wsConn, _, err := websocket.Dial(wsCtx, vncURL, &websocket.DialOptions{
				Subprotocols: []string{"binary"},
				HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + stack.AuthToken}},
			})
			if err != nil {
				t.Fatalf("dial VNC websocket: %v", err)
			}
			defer wsConn.Close(websocket.StatusNormalClosure, "")

			msgType, banner, err := wsConn.Read(wsCtx)
			if err != nil {
				t.Fatalf("read VNC banner: %v", err)
			}
			if msgType != websocket.MessageBinary || string(banner) != "RFB 003.008\n" {
				t.Fatalf("unexpected VNC banner: type=%v data=%q", msgType, string(banner))
			}

			clientReply := []byte("RFB 003.008\n")
			if err := wsConn.Write(wsCtx, websocket.MessageBinary, clientReply); err != nil {
				t.Fatalf("write VNC reply: %v", err)
			}
			_, echoed, err := wsConn.Read(wsCtx)
			if err != nil || string(echoed) != string(clientReply) {
				t.Fatalf("VNC echo mismatch: err=%v echoed=%q", err, string(echoed))
			}
		})

		// POST /api/v1/runs/{id}/stop -> stops ONLY the agent, restores shared lease,
		// and MUST keep L1 blueprint services running with the exact same PID!
		stopped := apiJSON[autostore.AgentRun](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs/"+attachedRun.ID+"/stop", stack.AuthToken,
			map[string]any{"force": false}, http.StatusOK)
		if stopped.State != autoproto.RunStateCancelled {
			t.Fatalf("expected run state cancelled after stop, got %q", stopped.State)
		}

		envAfterStop := apiJSON[hub.EnvironmentDetailResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/environments/"+sharedEnv.ID, stack.AuthToken, nil, http.StatusOK)
		if envAfterStop.Environment.Lease.Mode != store.LeaseModeShared ||
			envAfterStop.Environment.Lease.OwnerType != "client" ||
			envAfterStop.Environment.Lease.OwnerID != "client-dev-1" {
			t.Fatalf("expected client lease restored after run stop, got %+v", envAfterStop.Environment.Lease)
		}

		pidAfterStop := fetchServicePID(t, sharedEnv.ID)
		if pidAfterStop != pidBefore {
			t.Fatalf("Layer 2 run stop disrupted Layer 1 blueprint service! pidBefore=%d pidAfter=%d", pidBefore, pidAfterStop)
		}

		// Clean up shared env so its port is freed for any subsequent subtests.
		apiJSON[map[string]any](t, stack.HTTPClient, http.MethodDelete,
			stack.Server.URL+"/api/v1/environments/"+sharedEnv.ID+"?force=true", stack.AuthToken, nil, http.StatusOK)
	})

	// -------------------------------------------------------------------------
	// Subtest B: Inline autonomous run + selective per-provider LLMProxy + budget cap
	// -------------------------------------------------------------------------
	t.Run("inline_run_selective_llm_proxy_and_budget_enforcement", func(t *testing.T) {
		noSvcBlueprint := fmt.Sprintf(`version: 2
name: l2-llm-budget
runtime:
  type: vm
repos:
  - name: app
    url: %s
    branch: main
    path: app
    primary: true
agent:
  default_cli: claude-code
  browser: false
`, repoDir)

		run := apiJSON[autostore.AgentRun](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs", stack.AuthToken, map[string]any{
				"title":          "LLM Budget Run",
				"prompt":         "CALL_LLM EXCEED_BUDGET verify selective proxy",
				"cli_adapter":    "claude-code",
				"blueprint_yaml": noSvcBlueprint,
				"node_id":        stack.NodeID,
				"budget_usd":     0.05,
			}, http.StatusCreated)

		// Wait until synthetic_claude finishes emitting its assistant summary event (after both LLM calls).
		var assistantPayload string
		var sawBudgetErrorEvent bool
		var sawBudgetNeedsHuman bool
		waitUntil(t, 25*time.Second, "LLM budget run events", func() (bool, error) {
			events := apiJSON[[]autostore.RunEvent](t, stack.HTTPClient, http.MethodGet,
				stack.Server.URL+"/api/v1/runs/"+run.ID+"/events", stack.AuthToken, nil, http.StatusOK)
			for _, ev := range events {
				s := string(ev.Payload)
				if ev.Type == autoproto.EventError && strings.Contains(s, "budget_exceeded") {
					sawBudgetErrorEvent = true
				}
				if ev.Type == autoproto.EventStateChange && strings.Contains(s, "budget_exceeded") && strings.Contains(s, "needs_human") {
					sawBudgetNeedsHuman = true
				}
				if ev.Type == autoproto.EventAssistantMessage && strings.Contains(s, "CLAUDE_OK") {
					assistantPayload = s
				}
			}
			return assistantPayload != "" && sawBudgetErrorEvent, nil
		})

		if upstreamKeyMismatch.Load() {
			t.Fatalf("upstream Anthropic mock saw wrong/non-Vault API key")
		}
		if hits := upstreamHits.Load(); hits != 1 {
			t.Fatalf("expected exactly 1 upstream Anthropic call (2nd blocked by budget cap 429), got %d", hits)
		}
		if !strings.Contains(assistantPayload, "anthropic_proxied=true") ||
			!strings.Contains(assistantPayload, "openai_proxied=false") ||
			!strings.Contains(assistantPayload, "gemini_proxied=false") {
			t.Fatalf("selective per-provider LLMProxy failed; assistant payload=%s", assistantPayload)
		}
		if !strings.Contains(assistantPayload, "call1=200:") || !strings.Contains(assistantPayload, "call2=429:") ||
			!strings.Contains(assistantPayload, "budget_exceeded") {
			t.Fatalf("expected call1=200 and call2=429 budget_exceeded; payload=%s", assistantPayload)
		}
		if !sawBudgetNeedsHuman {
			t.Fatalf("expected state_change event transitioning run to needs_human on budget_exceeded")
		}

		detail := apiJSON[autoserver.RunDetailResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/runs/"+run.ID, stack.AuthToken, nil, http.StatusOK)
		if detail.Run.SpentUSD < 0.05 {
			t.Fatalf("expected spent_usd >= 0.05, got %f", detail.Run.SpentUSD)
		}
	})

	// -------------------------------------------------------------------------
	// Subtest C: Hibernated run auto-resume on follow-up message preserving cli_adapter (codex)
	// -------------------------------------------------------------------------
	t.Run("hibernated_codex_run_auto_resume_preserves_adapter", func(t *testing.T) {
		codexBlueprint := fmt.Sprintf(`version: 2
name: l2-codex-hibernate
runtime:
  type: vm
repos:
  - name: app
    url: %s
    branch: main
    path: app
    primary: true
agent:
  default_cli: claude-code
  browser: false
`, repoDir)

		// Launch run explicitly with cli_adapter: "codex" (overriding blueprint default claude-code!).
		codexRun := apiJSON[autostore.AgentRun](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs", stack.AuthToken, map[string]any{
				"title":          "Codex Hibernate Resume",
				"prompt":         "codex turn 1",
				"cli_adapter":    "codex",
				"blueprint_yaml": codexBlueprint,
				"node_id":        stack.NodeID,
			}, http.StatusCreated)

		waitUntil(t, 25*time.Second, "codex turn 1 ready_for_review", func() (bool, error) {
			detail := apiJSON[autoserver.RunDetailResponse](t, stack.HTTPClient, http.MethodGet,
				stack.Server.URL+"/api/v1/runs/"+codexRun.ID, stack.AuthToken, nil, http.StatusOK)
			if detail.Run.State == autoproto.RunStateFailed {
				return false, fmt.Errorf("codex run failed")
			}
			return detail.Run.State == autoproto.RunStateReadyForReview, nil
		})

		// Verify turn 1 ran Codex.
		ev1 := apiJSON[[]autostore.RunEvent](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/runs/"+codexRun.ID+"/events", stack.AuthToken, nil, http.StatusOK)
		sawTurn1 := false
		for _, ev := range ev1 {
			if strings.Contains(string(ev.Payload), "CODEX_OK") && strings.Contains(string(ev.Payload), "codex turn 1") {
				sawTurn1 = true
				break
			}
		}
		if !sawTurn1 {
			t.Fatalf("expected CODEX_OK for turn 1 in events: %+v", ev1)
		}

		// Hibernate the underlying Layer 1 environment.
		apiJSON[hub.EnvironmentResponse](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/environments/"+codexRun.EnvironmentID+"/hibernate", stack.AuthToken,
			map[string]any{}, http.StatusOK)

		envHib := apiJSON[hub.EnvironmentDetailResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/environments/"+codexRun.EnvironmentID, stack.AuthToken, nil, http.StatusOK)
		if envHib.Environment.State != protocol.EnvStateHibernated {
			t.Fatalf("expected hibernated environment, got %q", envHib.Environment.State)
		}

		// Send follow-up message -> must transparently resume hibernated environment AND preserve cli_adapter="codex"!
		apiJSON[map[string]any](t, stack.HTTPClient, http.MethodPost,
			stack.Server.URL+"/api/v1/runs/"+codexRun.ID+"/messages", stack.AuthToken, map[string]any{
				"message": "codex turn 2 after hibernate",
			}, http.StatusOK)

		waitUntil(t, 25*time.Second, "codex turn 2 after hibernate ready_for_review", func() (bool, error) {
			events := apiJSON[[]autostore.RunEvent](t, stack.HTTPClient, http.MethodGet,
				stack.Server.URL+"/api/v1/runs/"+codexRun.ID+"/events", stack.AuthToken, nil, http.StatusOK)
			sawTurn2 := false
			for _, ev := range events {
				if strings.Contains(string(ev.Payload), "CODEX_OK") && strings.Contains(string(ev.Payload), "codex turn 2 after hibernate") {
					sawTurn2 = true
					break
				}
			}
			if !sawTurn2 {
				return false, nil
			}
			detail := apiJSON[autoserver.RunDetailResponse](t, stack.HTTPClient, http.MethodGet,
				stack.Server.URL+"/api/v1/runs/"+codexRun.ID, stack.AuthToken, nil, http.StatusOK)
			return detail.Run.State == autoproto.RunStateReadyForReview, nil
		})

		finalDetail := apiJSON[autoserver.RunDetailResponse](t, stack.HTTPClient, http.MethodGet,
			stack.Server.URL+"/api/v1/runs/"+codexRun.ID, stack.AuthToken, nil, http.StatusOK)
		if finalDetail.Run.CLIAdapter != "codex" {
			t.Fatalf("expected cli_adapter=codex preserved across hibernate/resume, got %q", finalDetail.Run.CLIAdapter)
		}
		if finalDetail.Environment == nil || finalDetail.Environment.State != protocol.EnvStateRunning {
			t.Fatalf("expected auto-resumed environment running, got %+v", finalDetail.Environment)
		}
	})
}
