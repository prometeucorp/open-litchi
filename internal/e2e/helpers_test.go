package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	"github.com/prometeucorp/open-litchi/internal/autonomous/nodeplugin"
	"github.com/prometeucorp/open-litchi/internal/cli"
	"github.com/prometeucorp/open-litchi/internal/hub"
	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/sandbox/mock"
	"github.com/prometeucorp/open-litchi/internal/store"
	"golang.org/x/crypto/ssh"
)

var (
	vmAgentBuildOnce sync.Once
	vmAgentBuildDir  string
	vmAgentBinPath   string
	vmAgentBuildErr  error
)

func TestMain(m *testing.M) {
	switch os.Getenv("LITCHI_E2E_HELPER") {
	case "synthetic_claude":
		runSyntheticClaudeHelper()
		os.Exit(0)
	case "synthetic_codex":
		runSyntheticCodexHelper()
		os.Exit(0)
	case "preview_http_server":
		runPreviewHTTPServerHelper()
		os.Exit(0)
	}

	code := m.Run()
	if vmAgentBuildDir != "" {
		_ = os.RemoveAll(vmAgentBuildDir)
	}
	os.Exit(code)
}

func runSyntheticClaudeHelper() {
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}

	emit(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": "claude-e2e-sess-1",
	})

	anthropicBase := os.Getenv("ANTHROPIC_BASE_URL")
	anthropicKey := os.Getenv("ANTHROPIC_API_KEY")
	openaiBase := os.Getenv("OPENAI_BASE_URL")
	openaiKey := os.Getenv("OPENAI_API_KEY")
	geminiBase := os.Getenv("GOOGLE_GEMINI_BASE_URL")

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var turn struct {
			Type    string `json:"type"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &turn); err != nil {
			continue
		}
		prompt := turn.Message.Content

		var llmResults []string
		if strings.Contains(prompt, "CALL_LLM") && anthropicBase != "" {
			calls := 1
			if strings.Contains(prompt, "EXCEED_BUDGET") {
				calls = 2
			}
			client := &http.Client{Timeout: 10 * time.Second}
			for i := 0; i < calls; i++ {
				reqBody := `{"model":"claude-sonnet-4-20250514","max_tokens":128,"messages":[{"role":"user","content":"ping"}]}`
				req, _ := http.NewRequest(http.MethodPost, strings.TrimRight(anthropicBase, "/")+"/v1/messages", strings.NewReader(reqBody))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("x-api-key", anthropicKey)
				resp, err := client.Do(req)
				if err != nil {
					llmResults = append(llmResults, fmt.Sprintf("call%d=err:%v", i+1, err))
					continue
				}
				bodyBytes, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				llmResults = append(llmResults, fmt.Sprintf("call%d=%d:%s", i+1, resp.StatusCode, strings.TrimSpace(string(bodyBytes))))
			}
		}

		summary := fmt.Sprintf(
			"CLAUDE_OK prompt=%q anthropic_proxied=%t openai_proxied=%t gemini_proxied=%t openai_key_set=%t llm=%s",
			prompt,
			strings.Contains(anthropicBase, "/llm-proxy/anthropic"),
			strings.Contains(openaiBase, "/llm-proxy/openai"),
			strings.Contains(geminiBase, "/llm-proxy/gemini"),
			openaiKey != "",
			strings.Join(llmResults, ";"),
		)

		emit(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "text", "text": summary},
				},
			},
		})

		if strings.Contains(prompt, "HOLD_OPEN") {
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
			select {
			case <-sigCh:
				return
			case <-time.After(15 * time.Second):
				return
			}
		}

		emit(map[string]any{
			"type":    "result",
			"subtype": "success",
			"result":  summary,
		})
	}
}

func runSyntheticCodexHelper() {
	prompt := ""
	if len(os.Args) > 1 {
		prompt = os.Args[len(os.Args)-1]
	}

	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}

	emit(map[string]any{
		"type":      "thread.started",
		"thread_id": "codex-e2e-thread-1",
	})
	emit(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":   "item-1",
			"type": "agent_message",
			"text": fmt.Sprintf("CODEX_OK prompt=%q", prompt),
		},
	})
	emit(map[string]any{
		"type": "turn.completed",
		"usage": map[string]any{
			"input_tokens":  12,
			"output_tokens": 8,
		},
	})
}

func runPreviewHTTPServerHelper() {
	port := strings.TrimSpace(os.Getenv("LITCHI_E2E_HTTP_PORT"))
	if port == "" {
		fmt.Fprintln(os.Stderr, "LITCHI_E2E_HTTP_PORT is required")
		os.Exit(2)
	}
	marker := os.Getenv("LITCHI_E2E_HTTP_MARKER")
	if marker == "" {
		marker = "preview-ok"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cookieNames := make([]string, 0, len(r.Cookies()))
		cookieMap := make(map[string]string, len(r.Cookies()))
		for _, c := range r.Cookies() {
			cookieNames = append(cookieNames, c.Name)
			cookieMap[c.Name] = c.Value
		}
		sort.Strings(cookieNames)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"marker":        marker,
			"pid":           os.Getpid(),
			"path":          r.URL.Path,
			"host":          r.Host,
			"cookie_header": r.Header.Get("Cookie"),
			"cookie_names":  cookieNames,
			"cookies":       cookieMap,
			"authorization": r.Header.Get("Authorization"),
		})
	})

	srv := &http.Server{
		Addr:              "127.0.0.1:" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "preview server failed: %v\n", err)
		os.Exit(1)
	}
}

func getVMAgentBin(t *testing.T) string {
	t.Helper()
	vmAgentBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "litchi-e2e-vmagent-*")
		if err != nil {
			vmAgentBuildErr = err
			return
		}
		vmAgentBuildDir = dir
		binPath := filepath.Join(dir, "litchi-vm-agent")
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			vmAgentBuildErr = err
			return
		}
		cmd := exec.Command("go", "build", "-o", binPath, "./cmd/litchi-vm-agent")
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			vmAgentBuildErr = fmt.Errorf("build litchi-vm-agent: %w\n%s", err, string(out))
			return
		}
		vmAgentBinPath = binPath
	})
	if vmAgentBuildErr != nil {
		t.Fatalf("getVMAgentBin: %v", vmAgentBuildErr)
	}
	return vmAgentBinPath
}

func writeHelperScript(t *testing.T, dir, name, helperMode string, extraEnv map[string]string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(fmt.Sprintf("export LITCHI_E2E_HELPER=%q\n", helperMode))
	keys := make([]string, 0, len(extraEnv))
	for k := range extraEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(fmt.Sprintf("export %s=%q\n", k, extraEnv[k]))
	}
	b.WriteString(fmt.Sprintf("exec %q \"$@\"\n", exe))

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatalf("write helper script %s: %v", path, err)
	}
	return path
}

func initLocalGitRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo %s: %v", dir, err)
	}
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "e2e@litchi.test")
	runGit("config", "user.name", "Litchi E2E")

	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
	return runGit("rev-parse", "HEAD")
}

func generateEd25519HostPubKeyFile(t *testing.T, dir string) (string, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	pubPath := filepath.Join(dir, "ssh_host_ed25519_key.pub")
	if err := os.WriteFile(pubPath, []byte(pubLine+"\n"), 0o644); err != nil {
		t.Fatalf("write host pubkey: %v", err)
	}
	return pubPath, pubLine
}

func startTCPEchoServer(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.String(), addr.Port
}

func findFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("findFreePort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

type stackOptions struct {
	AutonomousEnabled bool
	PreviewDomain     string
	PreviewScheme     string
	AnthropicUpstream string
	OpenAIUpstream    string
	GeminiUpstream    string
	EnableLLMProxy    bool
	ClaudeBin         string
	CodexBin          string
	NodeID            string
	NodeName          string
}

type e2eStack struct {
	TempDir    string
	Store      *store.Store
	Hub        *hub.Hub
	AutoMod    *autoserver.Module
	Server     *httptest.Server
	Driver     *mock.Driver
	NodeDaemon *node.Daemon
	NodePlugin *nodeplugin.Plugin
	AuthToken  string
	NodeToken  string
	NodeID     string
	HTTPClient *http.Client
}

func startE2EStack(t *testing.T, opts stackOptions) *e2eStack {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "litchi.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	authToken := "e2e-operator-token-secret"
	nodeToken := "e2e-node-token-secret"
	masterKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	nodeID := opts.NodeID
	if nodeID == "" {
		nodeID = "node-e2e-1"
	}
	nodeName := opts.NodeName
	if nodeName == "" {
		nodeName = "E2E Mock Node"
	}

	h := hub.New(hub.Config{
		Store:             st,
		DataDir:           tmpDir,
		NodeToken:         nodeToken,
		AuthToken:         authToken,
		MasterKey:         masterKey,
		PreviewDomain:     opts.PreviewDomain,
		PreviewScheme:     opts.PreviewScheme,
		AutonomousEnabled: opts.AutonomousEnabled,
		IdleSweepInterval: -1,
	})

	var autoMod *autoserver.Module
	if opts.AutonomousEnabled {
		autoMod, err = autoserver.Attach(h, autoserver.Config{
			ArtifactDir:       filepath.Join(tmpDir, "artifacts"),
			AnthropicUpstream: opts.AnthropicUpstream,
			OpenAIUpstream:    opts.OpenAIUpstream,
			GeminiUpstream:    opts.GeminiUpstream,
			EnableLLMProxy:    opts.EnableLLMProxy,
			CronInterval:      -1,
		})
		if err != nil {
			h.Close()
			_ = st.Close()
			t.Fatalf("autoserver.Attach: %v", err)
		}
	}

	ts := httptest.NewServer(h.Handler())

	drv := mock.New(mock.Config{
		VMAgentBin:        getVMAgentBin(t),
		BaseDir:           filepath.Join(tmpDir, "mock-sandboxes"),
		DisableAutonomous: !opts.AutonomousEnabled,
		ClaudeBin:         opts.ClaudeBin,
		CodexBin:          opts.CodexBin,
	})

	nd := node.New(node.Config{
		ServerURL:         strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws/node",
		NodeID:            nodeID,
		NodeName:          nodeName,
		NodeToken:         nodeToken,
		Tags:              []string{"e2e", "mock"},
		Driver:            drv,
		HeartbeatInterval: 2 * time.Second,
	})

	var np *nodeplugin.Plugin
	if opts.AutonomousEnabled {
		np, err = nodeplugin.Attach(nd, nodeplugin.Config{
			ClaudeAuthMode: "api_key",
		})
		if err != nil {
			ts.Close()
			h.Close()
			_ = st.Close()
			t.Fatalf("nodeplugin.Attach: %v", err)
		}
	}

	nodeCtx, nodeCancel := context.WithCancel(context.Background())
	nodeDone := make(chan struct{})
	go func() {
		defer close(nodeDone)
		_ = nd.Run(nodeCtx)
	}()

	t.Cleanup(func() {
		nodeCancel()
		select {
		case <-nodeDone:
		case <-time.After(10 * time.Second):
		}
		if np != nil {
			np.Close()
		}
		ts.Close()
		h.Close()
		_ = st.Close()
	})

	s := &e2eStack{
		TempDir:    tmpDir,
		Store:      st,
		Hub:        h,
		AutoMod:    autoMod,
		Server:     ts,
		Driver:     drv,
		NodeDaemon: nd,
		NodePlugin: np,
		AuthToken:  authToken,
		NodeToken:  nodeToken,
		NodeID:     nodeID,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	}

	// Wait for the node daemon to connect and register online.
	waitUntil(t, 15*time.Second, "node online", func() (bool, error) {
		var nodes []store.Node
		resp, body := apiDo(t, s.HTTPClient, http.MethodGet, ts.URL+"/api/v1/nodes", authToken, nil)
		if resp.StatusCode != http.StatusOK {
			return false, nil
		}
		if err := json.Unmarshal(body, &nodes); err != nil {
			return false, err
		}
		for _, n := range nodes {
			if n.ID == nodeID && n.Status == "online" {
				return true, nil
			}
		}
		return false, nil
	})

	return s
}

func apiDo(t *testing.T, client *http.Client, method, rawURL, bearerToken string, payload any) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, rawURL, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, rawURL, err)
	}
	return resp, data
}

func apiJSON[T any](t *testing.T, client *http.Client, method, rawURL, bearerToken string, payload any, wantStatus int) T {
	t.Helper()
	resp, data := apiDo(t, client, method, rawURL, bearerToken, payload)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: status = %d, want %d; body = %s", method, rawURL, resp.StatusCode, wantStatus, string(data))
	}
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s %s: decode JSON: %v; body = %s", method, rawURL, err, string(data))
	}
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, err := fn()
		if err != nil {
			t.Fatalf("waitUntil(%s): %v", desc, err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runCLICommand(
	ctx context.Context,
	homeDir, configDir string,
	env map[string]string,
	stdin string,
	args ...string,
) (exitCode int, stdout string, stderr string) {
	var outBuf, errBuf bytes.Buffer
	rt := cli.Runtime{
		Stdin:     strings.NewReader(stdin),
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		ConfigDir: configDir,
		HomeDir:   func() (string, error) { return homeDir, nil },
		Getenv: func(k string) string {
			if v, ok := env[k]; ok {
				return v
			}
			return ""
		},
		ExecutablePath: func() (string, error) {
			return "/usr/local/bin/litchi", nil
		},
	}
	code := cli.Run(ctx, args, rt)
	return code, outBuf.String(), errBuf.String()
}
