package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometeucorp/open-litchi/internal/controlplane"
	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox/mock"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// Valid 1x1 transparent PNG bytes.
var samplePNGBytes = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestMain(m *testing.M) {
	switch os.Getenv("LITCHI_E2E_HELPER") {
	case "synthetic_claude":
		os.Exit(runSyntheticClaude())
	case "sleep_claude":
		os.Exit(runSleepClaude())
	case "m2_snapshot_hibernate":
		os.Exit(runM2SnapshotHibernateClaude())
	case "m3_llm_proxy":
		os.Exit(runM3LLMProxyClaude())
	case "m3_git_guard":
		os.Exit(runM3GitGuardClaude())
	default:
		os.Exit(m.Run())
	}
}

// runSyntheticClaude executes as a standalone synthetic Claude Code CLI process
// inside the mock sandbox. It reads stream-json NDJSON on stdin, starts a local
// HTTP preview server, calls the VM Agent internal loopback HTTP endpoints
// (/internal/progress, /internal/artifact, /internal/preview, /internal/human-request),
// writes a file into the workspace, emits stream-json assistant/tool/result events,
// and stays alive until stdin closes or SIGTERM arrives.
func runSyntheticClaude() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	internalURL := strings.TrimRight(os.Getenv("LITCHI_INTERNAL_URL"), "/")
	internalToken := os.Getenv("LITCHI_INTERNAL_TOKEN")
	if internalURL == "" || internalToken == "" {
		fmt.Fprintln(os.Stderr, "missing LITCHI_INTERNAL_URL or LITCHI_INTERNAL_TOKEN")
		return 2
	}

	// Start a real local HTTP server inside the mock session for /preview/{id}/{port}/ testing.
	previewLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen preview server: %v\n", err)
		return 3
	}
	defer previewLn.Close()
	previewPort := previewLn.Addr().(*net.TCPAddr).Port

	previewMux := http.NewServeMux()
	previewMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"service": "e2e-preview",
			"path":    r.URL.Path,
			"query":   r.URL.RawQuery,
		})
	})
	previewSrv := &http.Server{Handler: previewMux}
	go func() { _ = previewSrv.Serve(previewLn) }()
	defer previewSrv.Close()

	emit := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}

	httpClient := &http.Client{Timeout: 0}
	postInternal := func(path string, body any) ([]byte, int, error) {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, internalURL+path, bytes.NewReader(raw))
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+internalToken)
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return b, resp.StatusCode, nil
	}

	// Read initial user prompt NDJSON line from ClaudeAdapter.
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		return 0
	}

	// 1. Emit system init + assistant plan/text/tool_use + tool_result events.
	emit(map[string]any{
		"type":    "system",
		"subtype": "init",
		"model":   "synthetic-claude-e2e",
	})
	emit(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "Preparing preview server and screenshot evidence."},
				map[string]any{"type": "text", "text": "Starting synthetic e2e workflow."},
				map[string]any{
					"type":  "tool_use",
					"id":    "tu-preview-1",
					"name":  "litchi_register_preview",
					"input": map[string]any{"name": "app", "port": previewPort},
				},
			},
		},
	})
	emit(map[string]any{
		"type": "user",
		"message": map[string]any{
			"content": []any{
				map[string]any{
					"type":        "tool_result",
					"tool_use_id": "tu-preview-1",
					"content":     fmt.Sprintf("registered port %d", previewPort),
					"is_error":    false,
				},
			},
		},
	})

	// 2. Report progress.
	if _, status, err := postInternal("/internal/progress", map[string]any{
		"phase":   "verifying",
		"summary": "Preview server booted and artifact captured",
	}); err != nil || status != http.StatusOK {
		fmt.Fprintf(os.Stderr, "progress call failed: status=%d err=%v\n", status, err)
		return 4
	}

	// 3. Upload PNG artifact.
	if _, status, err := postInternal("/internal/artifact", map[string]any{
		"name":      "e2e-proof.png",
		"kind":      "screenshot",
		"mime_type": "image/png",
		"data_b64":  base64.StdEncoding.EncodeToString(samplePNGBytes),
	}); err != nil || status != http.StatusOK {
		fmt.Fprintf(os.Stderr, "artifact call failed: status=%d err=%v\n", status, err)
		return 5
	}

	// 4. Register HTTP preview port.
	if _, status, err := postInternal("/internal/preview", map[string]any{
		"name": "smoke-web",
		"port": previewPort,
	}); err != nil || status != http.StatusOK {
		fmt.Fprintf(os.Stderr, "preview call failed: status=%d err=%v\n", status, err)
		return 6
	}

	// 5. Request human input (blocks until operator replies via POST /messages).
	hrBody, status, err := postInternal("/internal/human-request", map[string]any{
		"question":               "Please approve finalizing the task",
		"reason":                 "Verification checkpoint",
		"needs_browser_takeover": true,
	})
	if err != nil || status != http.StatusOK {
		fmt.Fprintf(os.Stderr, "human-request call failed: status=%d err=%v body=%s\n", status, err, string(hrBody))
		return 7
	}

	var hrResp struct {
		RequestID string `json:"request_id"`
		Reply     string `json:"reply"`
	}
	_ = json.Unmarshal(hrBody, &hrResp)

	// Verify runtime API key injection without ever printing the secret itself.
	hasAPIKey := os.Getenv("ANTHROPIC_API_KEY") == "sk-ant-e2e-test-secret"

	// Write a change into the workspace so GET /api/v1/sessions/{id}/diff has real diff data.
	_ = os.WriteFile("README.md", []byte(fmt.Sprintf("# Open Litchi E2E\nreply=%s\napi_key_injected=%v\n", hrResp.Reply, hasAPIKey)), 0o644)

	// 6. Emit final assistant message + result envelope -> triggers ready_for_review.
	emit(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{
				map[string]any{
					"type": "text",
					"text": fmt.Sprintf("Received human reply %q (api_key_ok=%v); finishing up.", hrResp.Reply, hasAPIKey),
				},
			},
		},
	})
	emit(map[string]any{
		"type":     "result",
		"subtype":  "success",
		"is_error": false,
		"result":   fmt.Sprintf("Completed with reply=%s", hrResp.Reply),
	})

	// Keep the process and local preview server alive until stdin closes or SIGTERM arrives.
	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		for scanner.Scan() {
		}
	}()

	select {
	case <-ctx.Done():
	case <-stdinDone:
	}
	return 0
}

// runSleepClaude starts a minimal synthetic Claude process that simply stays
// running until cancelled (used for timeout watchdog and reconciliation tests).
func runSleepClaude() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	emit := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	emit(map[string]any{"type": "system", "subtype": "init", "model": "sleep-claude"})
	emit(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "Waiting indefinitely."}},
		},
	})

	<-ctx.Done()
	return 0
}

func buildVMAgentBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "litchi-vm-agent")
	cmd := exec.Command("go", "build", "-o", binPath, "github.com/prometeucorp/open-litchi/cmd/litchi-vm-agent")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build litchi-vm-agent failed: %v\n%s", err, string(out))
	}
	return binPath
}

func writeHelperWrapperScript(t *testing.T, helperMode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "fake-claude-"+helperMode+".sh")
	script := fmt.Sprintf("#!/bin/sh\nexec env LITCHI_E2E_HELPER=%s %q \"$@\"\n", helperMode, exe)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write helper wrapper script: %v", err)
	}
	return scriptPath
}

func createLocalGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Litchi Test",
			"GIT_AUTHOR_EMAIL=test@openlitchi.local",
			"GIT_COMMITTER_NAME=Litchi Test",
			"GIT_COMMITTER_EMAIL=test@openlitchi.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Initial Repo\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
	return repoDir
}

func TestNodeAuthModes(t *testing.T) {
	// none mode
	b, err := node.LoadClaudeAuth(node.AuthConfig{Mode: "none"})
	if err != nil {
		t.Fatalf("LoadClaudeAuth(none): %v", err)
	}
	if b.Mode != node.AuthModeNone || b.APIKey != "" || b.CredentialsJSON != "" {
		t.Fatalf("unexpected none bundle: %+v", b)
	}

	// api_key from file
	keyFile := filepath.Join(t.TempDir(), "anthropic.key")
	if err := os.WriteFile(keyFile, []byte("  sk-ant-file-secret\n"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	b, err = node.LoadClaudeAuth(node.AuthConfig{Mode: "api_key", AnthropicKeyFile: keyFile})
	if err != nil {
		t.Fatalf("LoadClaudeAuth(api_key file): %v", err)
	}
	if b.Mode != node.AuthModeAPIKey || b.APIKey != "sk-ant-file-secret" {
		t.Fatalf("unexpected api_key file bundle mode=%q", b.Mode)
	}

	// api_key from env
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-secret")
	b, err = node.LoadClaudeAuth(node.AuthConfig{Mode: "api_key"})
	if err != nil {
		t.Fatalf("LoadClaudeAuth(api_key env): %v", err)
	}
	if b.APIKey != "sk-ant-env-secret" {
		t.Fatalf("expected api_key from env")
	}

	// api_key missing
	t.Setenv("ANTHROPIC_API_KEY", "")
	if _, err := node.LoadClaudeAuth(node.AuthConfig{Mode: "api_key"}); err == nil {
		t.Fatalf("expected error when api_key is missing")
	}

	// oauth_copy with both files present
	homeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o700); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".claude", ".credentials.json"), []byte(`{"token":"oauth-tok"}`), 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".claude.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatalf("write .claude.json: %v", err)
	}
	b, err = node.LoadClaudeAuth(node.AuthConfig{Mode: "oauth_copy", ClaudeHome: homeDir})
	if err != nil {
		t.Fatalf("LoadClaudeAuth(oauth_copy): %v", err)
	}
	if b.Mode != node.AuthModeOAuthCopy || !strings.Contains(b.CredentialsJSON, "oauth-tok") || !strings.Contains(b.ClaudeJSON, "dark") {
		t.Fatalf("unexpected oauth_copy bundle")
	}

	// oauth_copy with files absent (optional)
	emptyHome := t.TempDir()
	b, err = node.LoadClaudeAuth(node.AuthConfig{Mode: "oauth_copy", ClaudeHome: emptyHome})
	if err != nil {
		t.Fatalf("LoadClaudeAuth(oauth_copy missing files): %v", err)
	}
	if b.Mode != node.AuthModeOAuthCopy || b.CredentialsJSON != "" || b.ClaudeJSON != "" {
		t.Fatalf("expected empty optional oauth_copy files")
	}

	// invalid mode
	if err := node.ValidateAuthMode("bogus"); err == nil {
		t.Fatalf("expected error for invalid auth mode")
	}
}

func TestNodeHostCapabilities(t *testing.T) {
	drv := mock.New(mock.Config{BaseDir: t.TempDir()})
	caps := node.CollectHostCapabilities(context.Background(), drv, 2, []string{"litchi-a", "litchi-b"})
	if caps.Driver != "mock" {
		t.Fatalf("expected driver=mock, got %q", caps.Driver)
	}
	if caps.OS != runtime.GOOS || caps.Arch != runtime.GOARCH {
		t.Fatalf("unexpected os/arch: %s/%s", caps.OS, caps.Arch)
	}
	if caps.CPUCores <= 0 {
		t.Fatalf("expected CPUCores > 0, got %d", caps.CPUCores)
	}
	if caps.MemoryTotalMB <= 0 {
		t.Fatalf("expected MemoryTotalMB > 0, got %d", caps.MemoryTotalMB)
	}
	if caps.ActiveSessions != 2 || len(caps.ManagedInstance) != 2 {
		t.Fatalf("unexpected active/managed: %d / %v", caps.ActiveSessions, caps.ManagedInstance)
	}
}

func TestEndToEndVerticalSlice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	claudeWrapper := writeHelperWrapperScript(t, "synthetic_claude")
	repoDir := createLocalGitRepo(t)

	// Configure runtime-only API key file (never logged or baked).
	keyFile := filepath.Join(t.TempDir(), "anthropic.key")
	if err := os.WriteFile(keyFile, []byte("sk-ant-e2e-test-secret\n"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}

	// Boot SQLite store + Control Plane on httptest.NewServer.
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const (
		nodeToken = "e2e-node-token"
		authToken = "e2e-auth-token"
	)
	cp := controlplane.New(controlplane.Config{
		Store:     st,
		NodeToken: nodeToken,
		AuthToken: authToken,
	})
	defer cp.Close()

	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	wsBase := strings.Replace(ts.URL, "http://", "ws://", 1)

	// Boot Node Daemon with Mock Driver.
	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  claudeWrapper,
	})
	nodeDaemon := node.New(node.Config{
		ServerURL:         wsBase + "/ws/node",
		NodeID:            "node-e2e-1",
		NodeName:          "e2e-mac-local",
		NodeToken:         nodeToken,
		Tags:              []string{"e2e", "local"},
		Driver:            mockDriver,
		ClaudeAuthMode:    node.AuthModeAPIKey,
		AnthropicKeyFile:  keyFile,
		HeartbeatInterval: 2 * time.Second,
	})

	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeErrCh := make(chan error, 1)
	go func() {
		nodeErrCh <- nodeDaemon.Run(nodeCtx)
	}()
	defer func() {
		nodeCancel()
		<-nodeErrCh
	}()

	apiClient := &http.Client{Timeout: 15 * time.Second}
	doAPI := func(method, path string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := apiClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read response %s %s: %v", method, path, err)
		}
		return resp, raw
	}

	// 1. Wait for node to register online.
	waitUntil(t, 10*time.Second, "node online", func() bool {
		resp, raw := doAPI(http.MethodGet, "/api/v1/nodes", nil)
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var nodes []store.Node
		if err := json.Unmarshal(raw, &nodes); err != nil {
			return false
		}
		for _, n := range nodes {
			if n.ID == "node-e2e-1" && n.Status == "online" && n.Capabilities.Driver == "mock" {
				return true
			}
		}
		return false
	})

	// 2. Create session via POST /api/v1/sessions.
	resp, raw := doAPI(http.MethodPost, "/api/v1/sessions", map[string]any{
		"node_id":      "node-e2e-1",
		"title":        "E2E Vertical Slice",
		"prompt":       "Run the synthetic verification flow and request approval.",
		"repo_url":     repoDir,
		"runtime_type": "vm",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions status=%d body=%s", resp.StatusCode, string(raw))
	}
	var created store.Session
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("unmarshal created session: %v", err)
	}
	sessionID := created.ID

	// 3. Watch /ws/sessions/{id}/events for live envelopes.
	wsHeaders := http.Header{"Authorization": []string{"Bearer " + authToken}}
	evWS, _, err := websocket.Dial(ctx, wsBase+"/ws/sessions/"+sessionID+"/events", &websocket.DialOptions{
		HTTPHeader: wsHeaders,
	})
	if err != nil {
		t.Fatalf("dial events ws: %v", err)
	}
	defer evWS.Close(websocket.StatusNormalClosure, "")

	var (
		obsMu             sync.Mutex
		sawRunning        bool
		sawNeedsHuman     bool
		sawReadyForReview bool
		sawAssistant      bool
		sawToolCall       bool
		sawToolResult     bool
		sawProgress       bool
		sawTakeoverTrue   bool
		sawHumanReply     bool
		artifactID        string
		previewPort       int
		humanReqID        string
	)

	wsErrCh := make(chan error, 1)
	go func() {
		for {
			_, data, rErr := evWS.Read(ctx)
			if rErr != nil {
				wsErrCh <- rErr
				return
			}
			var env controlplane.StreamEnvelope
			if err := json.Unmarshal(data, &env); err != nil {
				continue
			}
			obsMu.Lock()
			switch env.Kind {
			case "session":
				if env.Session != nil {
					switch env.Session.State {
					case protocol.StateRunning:
						sawRunning = true
					case protocol.StateNeedsHuman:
						sawNeedsHuman = true
						if env.Session.PendingHumanRequestID != "" {
							humanReqID = env.Session.PendingHumanRequestID
						}
					case protocol.StateReadyForReview:
						sawReadyForReview = true
					}
					if env.Session.TakeoverActive {
						sawTakeoverTrue = true
					}
				}
			case "artifact":
				if env.Artifact != nil && env.Artifact.Name == "e2e-proof.png" {
					artifactID = env.Artifact.ID
				}
			case "preview":
				if env.Preview != nil && env.Preview.Name == "smoke-web" {
					previewPort = env.Preview.VMPort
				}
			case "event":
				if env.Event != nil {
					switch env.Event.Type {
					case protocol.EventStateChange:
						var sc struct {
							State                 protocol.SessionState `json:"state"`
							PendingHumanRequestID string                `json:"pending_human_request_id"`
						}
						if json.Unmarshal(env.Event.Payload, &sc) == nil {
							if sc.State == protocol.StateRunning {
								sawRunning = true
							}
							if sc.State == protocol.StateNeedsHuman {
								sawNeedsHuman = true
								if sc.PendingHumanRequestID != "" {
									humanReqID = sc.PendingHumanRequestID
								}
							}
							if sc.State == protocol.StateReadyForReview {
								sawReadyForReview = true
							}
						}
					case protocol.EventAssistantMessage:
						sawAssistant = true
					case protocol.EventToolCall:
						sawToolCall = true
					case protocol.EventToolResult:
						sawToolResult = true
					case protocol.EventProgress:
						sawProgress = true
					case protocol.EventHumanReply:
						sawHumanReply = true
					}
				}
			}
			obsMu.Unlock()
		}
	}()

	// 4. Wait for running -> needs_human + artifact + preview to arrive.
	waitUntil(t, 25*time.Second, "running -> needs_human with artifact and preview", func() bool {
		obsMu.Lock()
		defer obsMu.Unlock()
		return sawRunning && sawNeedsHuman && artifactID != "" && previewPort > 0 && humanReqID != ""
	})

	obsMu.Lock()
	gotArtifactID := artifactID
	gotPreviewPort := previewPort
	gotAssistant := sawAssistant
	gotToolCall := sawToolCall
	gotToolResult := sawToolResult
	gotProgress := sawProgress
	obsMu.Unlock()

	if !gotAssistant || !gotToolCall || !gotToolResult || !gotProgress {
		t.Fatalf("missing expected timeline events: assistant=%v tool_call=%v tool_result=%v progress=%v",
			gotAssistant, gotToolCall, gotToolResult, gotProgress)
	}

	// 5. Verify PNG artifact downloadable at /api/v1/artifacts/{id}.
	artResp, artBytes := doAPI(http.MethodGet, "/api/v1/artifacts/"+gotArtifactID, nil)
	if artResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/artifacts/%s status=%d", gotArtifactID, artResp.StatusCode)
	}
	if ct := artResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("expected Content-Type image/png, got %q", ct)
	}
	if nosniff := artResp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options=nosniff, got %q", nosniff)
	}
	if !bytes.Equal(artBytes, samplePNGBytes) {
		t.Fatalf("downloaded artifact bytes mismatch: got %d bytes, want %d bytes", len(artBytes), len(samplePNGBytes))
	}

	// 6. Test POST /api/v1/sessions/{id}/takeover (activate + release).
	tkResp, tkRaw := doAPI(http.MethodPost, "/api/v1/sessions/"+sessionID+"/takeover", map[string]any{"active": true})
	if tkResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /takeover true status=%d body=%s", tkResp.StatusCode, string(tkRaw))
	}
	var tkSess store.Session
	if err := json.Unmarshal(tkRaw, &tkSess); err != nil || !tkSess.TakeoverActive {
		t.Fatalf("expected takeover_active=true, got %s (err=%v)", string(tkRaw), err)
	}
	waitUntil(t, 5*time.Second, "takeover_active ws update", func() bool {
		obsMu.Lock()
		defer obsMu.Unlock()
		return sawTakeoverTrue
	})

	tkOffResp, tkOffRaw := doAPI(http.MethodPost, "/api/v1/sessions/"+sessionID+"/takeover", map[string]any{"active": false})
	if tkOffResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /takeover false status=%d body=%s", tkOffResp.StatusCode, string(tkOffRaw))
	}

	// 7. Reply to human request via POST /api/v1/sessions/{id}/messages.
	msgResp, msgRaw := doAPI(http.MethodPost, "/api/v1/sessions/"+sessionID+"/messages", map[string]any{
		"message": "approved-go-ahead",
	})
	if msgResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /messages status=%d body=%s", msgResp.StatusCode, string(msgRaw))
	}

	// 8. Verify session reaches ready_for_review.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		obsMu.Lock()
		done := sawHumanReply && sawReadyForReview
		obsMu.Unlock()
		if done {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	obsMu.Lock()
	gotHumanReply := sawHumanReply
	gotReady := sawReadyForReview
	obsMu.Unlock()
	if !gotHumanReply || !gotReady {
		_, detRaw := doAPI(http.MethodGet, "/api/v1/sessions/"+sessionID, nil)
		_, evRaw := doAPI(http.MethodGet, "/api/v1/sessions/"+sessionID+"/events?after_seq=0", nil)
		t.Fatalf("timed out waiting for ready_for_review (sawHumanReply=%v sawReadyForReview=%v)\nsession=%s\nevents=%s",
			gotHumanReply, gotReady, string(detRaw), string(evRaw))
	}

	// 9. Verify GET /api/v1/sessions/{id}/diff reflects workspace changes & API key injection.
	diffResp, diffRaw := doAPI(http.MethodGet, "/api/v1/sessions/"+sessionID+"/diff", nil)
	if diffResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diff status=%d body=%s", diffResp.StatusCode, string(diffRaw))
	}
	var diffRes protocol.SessionDiffResult
	if err := json.Unmarshal(diffRaw, &diffRes); err != nil {
		t.Fatalf("unmarshal diff: %v", err)
	}
	if !strings.HasPrefix(diffRes.Branch, "litchi/") {
		t.Fatalf("expected litchi/* branch, got %q", diffRes.Branch)
	}
	if !strings.Contains(diffRes.Diff, "reply=approved-go-ahead") || !strings.Contains(diffRes.Diff, "api_key_injected=true") {
		t.Fatalf("expected diff to confirm human reply and API key injection, got:\n%s", diffRes.Diff)
	}

	// 10. Test /ws/sessions/{id}/terminal PTY echo + resize control message.
	ptyCtx, ptyCancel := context.WithTimeout(ctx, 15*time.Second)
	ptyWS, _, err := websocket.Dial(ptyCtx, wsBase+"/ws/sessions/"+sessionID+"/terminal?cols=100&rows=30", &websocket.DialOptions{
		HTTPHeader: wsHeaders,
	})
	if err != nil {
		ptyCancel()
		t.Fatalf("dial terminal ws: %v", err)
	}

	// Send resize control text frame.
	resizeMsg, _ := json.Marshal(protocol.PTYControlMessage{Type: "resize", Cols: 120, Rows: 40})
	if err := ptyWS.Write(ptyCtx, websocket.MessageText, resizeMsg); err != nil {
		t.Fatalf("write pty resize: %v", err)
	}
	// Execute a command whose output differs from the literal input so we prove
	// the shell inside the PTY actually evaluated it.
	if err := ptyWS.Write(ptyCtx, websocket.MessageBinary, []byte("printf 'LITCHI_PTY_%s\\n' 'VERIFIED'\n")); err != nil {
		t.Fatalf("write pty input: %v", err)
	}

	var ptyBuf bytes.Buffer
	foundPTYEcho := false
	for !foundPTYEcho {
		_, chunk, rErr := ptyWS.Read(ptyCtx)
		if rErr != nil {
			t.Fatalf("read pty ws before observing LITCHI_PTY_VERIFIED (captured=%q): %v", ptyBuf.String(), rErr)
		}
		ptyBuf.Write(chunk)
		if strings.Contains(ptyBuf.String(), "LITCHI_PTY_VERIFIED") {
			foundPTYEcho = true
		}
	}
	_ = ptyWS.Close(websocket.StatusNormalClosure, "")
	ptyCancel()

	// 11. Test /preview/{id}/{port}/ HTTP reverse proxy against the local HTTP server inside the mock session.
	prevPath := fmt.Sprintf("/preview/%s/%d/hello?from=e2e", sessionID, gotPreviewPort)
	prevResp, prevRaw := doAPI(http.MethodGet, prevPath, nil)
	if prevResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", prevPath, prevResp.StatusCode, string(prevRaw))
	}
	var prevBody map[string]any
	if err := json.Unmarshal(prevRaw, &prevBody); err != nil {
		t.Fatalf("unmarshal preview response: %v (raw=%s)", err, string(prevRaw))
	}
	if prevBody["service"] != "e2e-preview" || prevBody["path"] != "/hello" || prevBody["query"] != "from=e2e" {
		t.Fatalf("unexpected preview response: %+v", prevBody)
	}

	// 12. Test DELETE /api/v1/sessions/{id} cleanup.
	delResp, delRaw := doAPI(http.MethodDelete, "/api/v1/sessions/"+sessionID, nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /sessions/%s status=%d body=%s", sessionID, delResp.StatusCode, string(delRaw))
	}

	getAfterDel, _ := doAPI(http.MethodGet, "/api/v1/sessions/"+sessionID, nil)
	if getAfterDel.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfterDel.StatusCode)
	}

	managed, err := mockDriver.ListManaged(ctx)
	if err != nil {
		t.Fatalf("ListManaged after delete: %v", err)
	}
	if len(managed) != 0 {
		t.Fatalf("expected 0 managed instances after delete, got %v", managed)
	}
}

func TestNodeTimeoutWatchdog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	sleepWrapper := writeHelperWrapperScript(t, "sleep_claude")

	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cp := controlplane.New(controlplane.Config{Store: st, NodeToken: "tok"})
	defer cp.Close()
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  sleepWrapper,
	})
	daemon := node.New(node.Config{
		ServerURL:         strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node",
		NodeID:            "node-wd",
		NodeName:          "watchdog-node",
		NodeToken:         "tok",
		Driver:            mockDriver,
		HeartbeatInterval: time.Second,
	})
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(nodeCtx) }()
	defer func() {
		nodeCancel()
		<-done
	}()

	waitUntil(t, 10*time.Second, "watchdog node online", func() bool {
		return cp.Hub().IsNodeOnline("node-wd")
	})

	// Create session with a short 2s blueprint timeout so the node watchdog fires.
	body, _ := json.Marshal(map[string]any{
		"node_id":        "node-wd",
		"prompt":         "sleep forever",
		"blueprint_yaml": "version: 1\nruntime:\n  type: vm\n  timeout: 2s\n",
	})
	resp, err := http.Post(ts.URL+"/api/v1/sessions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /sessions: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sess store.Session
	_ = json.Unmarshal(raw, &sess)

	waitUntil(t, 15*time.Second, "session marked failed by watchdog", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		return err == nil && cur.State == protocol.StateFailed
	})

	// Clean up instance via DELETE.
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sess.ID, nil)
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE session: %v", err)
	}
	delResp.Body.Close()
}

func TestNodeReconcilesExistingInstanceAfterRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	vmAgentBin := buildVMAgentBinary(t)
	sleepWrapper := writeHelperWrapperScript(t, "sleep_claude")

	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "litchi.db"), filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cp := controlplane.New(controlplane.Config{Store: st, NodeToken: "tok"})
	defer cp.Close()
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node"

	// Shared driver simulates persistent host instances surviving a litchi-node restart.
	mockDriver := mock.New(mock.Config{
		VMAgentBin: vmAgentBin,
		BaseDir:    t.TempDir(),
		ClaudeBin:  sleepWrapper,
	})

	// First daemon starts a session, then exits (simulating daemon restart).
	d1 := node.New(node.Config{
		ServerURL:         wsURL,
		NodeID:            "node-rec",
		NodeName:          "reconcile-node",
		NodeToken:         "tok",
		Driver:            mockDriver,
		HeartbeatInterval: time.Second,
	})
	d1Ctx, d1Cancel := context.WithCancel(ctx)
	d1Done := make(chan error, 1)
	go func() { d1Done <- d1.Run(d1Ctx) }()

	waitUntil(t, 10*time.Second, "d1 online", func() bool {
		return cp.Hub().IsNodeOnline("node-rec")
	})

	body, _ := json.Marshal(map[string]any{
		"node_id": "node-rec",
		"prompt":  "stay alive across node restart",
	})
	resp, err := http.Post(ts.URL+"/api/v1/sessions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /sessions: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var sess store.Session
	_ = json.Unmarshal(raw, &sess)

	waitUntil(t, 15*time.Second, "session running before restart", func() bool {
		cur, err := st.GetSession(ctx, sess.ID)
		return err == nil && cur.State == protocol.StateRunning
	})

	// Stop d1 cleanly; mock instance stays running on the host.
	d1Cancel()
	<-d1Done
	waitUntil(t, 5*time.Second, "d1 offline on control plane", func() bool {
		return !cp.Hub().IsNodeOnline("node-rec")
	})

	// Start fresh daemon d2 against the same driver; it must reconcile the running VM.
	d2 := node.New(node.Config{
		ServerURL:         wsURL,
		NodeID:            "node-rec",
		NodeName:          "reconcile-node",
		NodeToken:         "tok",
		Driver:            mockDriver,
		HeartbeatInterval: time.Second,
	})
	d2Ctx, d2Cancel := context.WithCancel(ctx)
	d2Done := make(chan error, 1)
	go func() { d2Done <- d2.Run(d2Ctx) }()
	defer func() {
		d2Cancel()
		<-d2Done
	}()

	waitUntil(t, 10*time.Second, "d2 online", func() bool {
		return cp.Hub().IsNodeOnline("node-rec")
	})

	// Verify d2 reconciled the bridge by calling GET /diff through d2 -> VM agent!
	diffResp, err := http.Get(ts.URL + "/api/v1/sessions/" + sess.ID + "/diff")
	if err != nil {
		t.Fatalf("GET /diff after reconcile: %v", err)
	}
	diffRaw, _ := io.ReadAll(diffResp.Body)
	diffResp.Body.Close()
	if diffResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from GET /diff after reconcile, got %d (%s)", diffResp.StatusCode, string(diffRaw))
	}

	// Clean up reconciled instance via DELETE.
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, ts.URL+"/api/v1/sessions/"+sess.ID, nil)
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE after reconcile: %v", err)
	}
	delResp.Body.Close()

	managed, _ := mockDriver.ListManaged(ctx)
	if len(managed) != 0 {
		t.Fatalf("expected 0 managed instances after delete, got %v", managed)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}
