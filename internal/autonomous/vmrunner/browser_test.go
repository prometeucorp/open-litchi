package vmrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

type recordedCDPCommand struct {
	ID     int               `json:"id"`
	Method string            `json:"method"`
	Params map[string]string `json:"params"`
}

func makeFakeX11Socket(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "X99")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatalf("create fake X11 marker: %v", err)
	}
	return p
}

func TestEnsurePersistentBrowserNavigatesBlankTab(t *testing.T) {
	var (
		mu       sync.Mutex
		commands []recordedCDPCommand
		wsConns  atomic.Int32
	)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		targets := []cdpTarget{
			{
				ID:                   "dt1",
				Type:                 "page",
				Title:                "DevTools",
				URL:                  "devtools://devtools/bundled/inspector.html",
				WebSocketDebuggerURL: wsBase + "/devtools/page/dt1",
			},
			{
				ID:                   "sw1",
				Type:                 "service_worker",
				URL:                  "http://127.0.0.1:3000/sw.js",
				WebSocketDebuggerURL: wsBase + "/devtools/page/sw1",
			},
			{
				ID:                   "blank1",
				Type:                 "page",
				Title:                "about:blank",
				URL:                  "about:blank",
				WebSocketDebuggerURL: wsBase + "/devtools/page/blank1",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/page/blank1", func(w http.ResponseWriter, r *http.Request) {
		wsConns.Add(1)
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		defer ws.CloseNow()

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Errorf("read ws: %v", err)
			return
		}
		var cmd recordedCDPCommand
		if err := json.Unmarshal(data, &cmd); err != nil {
			t.Errorf("unmarshal cdp command: %v", err)
			return
		}
		mu.Lock()
		commands = append(commands, cmd)
		mu.Unlock()

		ack, _ := json.Marshal(map[string]any{
			"id":     cmd.ID,
			"result": map[string]string{"frameId": "main-frame"},
		})
		_ = ws.Write(ctx, websocket.MessageText, ack)
		_ = ws.Close(websocket.StatusNormalClosure, "")
	})
	mux.HandleFunc("/devtools/page/dt1", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("must not navigate devtools:// target")
		http.Error(w, "unexpected", http.StatusBadRequest)
	})

	srv = httptest.NewServer(mux)
	defer srv.Close()

	cfg := persistentBrowserConfig{
		x11SocketPath: makeFakeX11Socket(t),
		cdpBaseURL:    srv.URL,
		httpClient:    srv.Client(),
	}

	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:3000", cfg)

	if got := wsConns.Load(); got != 1 {
		t.Fatalf("expected 1 CDP websocket connection, got %d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(commands) != 1 || commands[0].ID != 1 || commands[0].Method != "Page.navigate" || commands[0].Params["url"] != "http://127.0.0.1:3000" {
		t.Fatalf("unexpected CDP commands: %+v", commands)
	}
}

func TestEnsurePersistentBrowserNavigatesNewTabPage(t *testing.T) {
	var (
		mu       sync.Mutex
		commands []recordedCDPCommand
	)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		targets := []cdpTarget{
			{
				ID:                   "ntp1",
				Type:                 "page",
				Title:                "New Tab",
				URL:                  "chrome://newtab/",
				WebSocketDebuggerURL: wsBase + "/devtools/page/ntp1",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/page/ntp1", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		defer ws.CloseNow()

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Errorf("read ws: %v", err)
			return
		}
		var cmd recordedCDPCommand
		_ = json.Unmarshal(data, &cmd)
		mu.Lock()
		commands = append(commands, cmd)
		mu.Unlock()

		ack, _ := json.Marshal(map[string]any{"id": cmd.ID, "result": map[string]any{}})
		_ = ws.Write(ctx, websocket.MessageText, ack)
		_ = ws.Close(websocket.StatusNormalClosure, "")
	})

	srv = httptest.NewServer(mux)
	defer srv.Close()

	cfg := persistentBrowserConfig{
		x11SocketPath: makeFakeX11Socket(t),
		cdpBaseURL:    srv.URL,
		httpClient:    srv.Client(),
	}
	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:4173", cfg)

	mu.Lock()
	defer mu.Unlock()
	if len(commands) != 1 || commands[0].Method != "Page.navigate" || commands[0].Params["url"] != "http://127.0.0.1:4173" {
		t.Fatalf("expected chrome://newtab/ to navigate to http://127.0.0.1:4173, got %+v", commands)
	}
}

func TestEnsurePersistentBrowserDoesNotOverwriteActiveHTTPPage(t *testing.T) {
	var wsHits atomic.Int32
	var listHits atomic.Int32

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		listHits.Add(1)
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		targets := []cdpTarget{
			{
				ID:                   "active1",
				Type:                 "page",
				Title:                "Backoffice",
				URL:                  "http://127.0.0.1:3000/backoffice",
				WebSocketDebuggerURL: wsBase + "/devtools/page/active1",
			},
			{
				ID:                   "blank1",
				Type:                 "page",
				Title:                "about:blank",
				URL:                  "about:blank",
				WebSocketDebuggerURL: wsBase + "/devtools/page/blank1",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/page/", func(w http.ResponseWriter, r *http.Request) {
		wsHits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	})

	srv = httptest.NewServer(mux)
	defer srv.Close()

	cfg := persistentBrowserConfig{
		x11SocketPath: makeFakeX11Socket(t),
		cdpBaseURL:    srv.URL,
		httpClient:    srv.Client(),
	}

	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:3000", cfg)

	if listHits.Load() != 1 {
		t.Fatalf("expected /json/list to be queried once, got %d", listHits.Load())
	}
	if wsHits.Load() != 0 {
		t.Fatalf("must NOT overwrite active http:// page; got %d ws hits", wsHits.Load())
	}
}

func TestEnsurePersistentBrowserNoOpsWhenX11AndHelperUnavailable(t *testing.T) {
	var cdpHits atomic.Int32
	var launchHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:3000", persistentBrowserConfig{
		x11SocketPath:         filepath.Join(t.TempDir(), "missing-X99"),
		displayStartBin:       filepath.Join(t.TempDir(), "missing-display-start"),
		cdpBaseURL:            srv.URL,
		playwrightBrowsersDir: t.TempDir(),
		httpClient:            srv.Client(),
		launchChromium: func(bin string, args []string, env []string) error {
			launchHits.Add(1)
			return nil
		},
	})
	if cdpHits.Load() != 0 || launchHits.Load() != 0 {
		t.Fatalf("expected complete no-op without X11 socket/helper; cdpHits=%d launchHits=%d", cdpHits.Load(), launchHits.Load())
	}

	for _, disabled := range []string{"off", "false", "none", "OFF"} {
		if got := resolveBrowserCDPBaseURL(disabled); got != "" {
			t.Fatalf("resolveBrowserCDPBaseURL(%q) = %q, want empty", disabled, got)
		}
	}
}

func TestEnsurePersistentBrowserFallbackLaunchCleansStaleLocksAndNavigates(t *testing.T) {
	tmp := t.TempDir()
	browsersDir := filepath.Join(tmp, "ms-playwright")
	chromeDir := filepath.Join(browsersDir, "chromium-1200", "chrome-linux64")
	if err := os.MkdirAll(chromeDir, 0o755); err != nil {
		t.Fatalf("mkdir chromeDir: %v", err)
	}
	fakeChrome := filepath.Join(chromeDir, "chrome")
	if err := os.WriteFile(fakeChrome, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake chrome: %v", err)
	}

	profileDir := filepath.Join(tmp, ".litchi-chrome-profile")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("mkdir profileDir: %v", err)
	}
	if err := os.Symlink("old-host-999999", filepath.Join(profileDir, "SingletonLock")); err != nil {
		t.Fatalf("symlink SingletonLock: %v", err)
	}
	for _, lock := range []string{"SingletonSocket", "SingletonCookie"} {
		if err := os.WriteFile(filepath.Join(profileDir, lock), []byte("stale"), 0o600); err != nil {
			t.Fatalf("write %s: %v", lock, err)
		}
	}

	var (
		cdpReady     atomic.Bool
		mu           sync.Mutex
		launchedBin  string
		launchedArgs []string
		commands     []recordedCDPCommand
	)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		if !cdpReady.Load() {
			http.Error(w, "not started yet", http.StatusServiceUnavailable)
			return
		}
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		targets := []cdpTarget{
			{
				ID:                   "tab1",
				Type:                 "page",
				URL:                  "about:blank",
				WebSocketDebuggerURL: wsBase + "/devtools/page/tab1",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/page/tab1", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		defer ws.CloseNow()

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Errorf("read ws: %v", err)
			return
		}
		var cmd recordedCDPCommand
		_ = json.Unmarshal(data, &cmd)
		mu.Lock()
		commands = append(commands, cmd)
		mu.Unlock()

		ack, _ := json.Marshal(map[string]any{"id": cmd.ID, "result": map[string]any{}})
		_ = ws.Write(ctx, websocket.MessageText, ack)
		_ = ws.Close(websocket.StatusNormalClosure, "")
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	cfg := persistentBrowserConfig{
		x11SocketPath:         makeFakeX11Socket(t),
		cdpBaseURL:            srv.URL,
		playwrightBrowsersDir: browsersDir,
		profileDir:            profileDir,
		display:               ":99",
		cdpWaitTimeout:        2 * time.Second,
		cdpPollInterval:       25 * time.Millisecond,
		httpClient:            srv.Client(),
		launchChromium: func(bin string, args []string, env []string) error {
			for _, lock := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
				if _, err := os.Lstat(filepath.Join(profileDir, lock)); !os.IsNotExist(err) {
					t.Errorf("expected stale lock %s removed before launch", lock)
				}
			}
			mu.Lock()
			launchedBin = bin
			launchedArgs = append([]string(nil), args...)
			mu.Unlock()
			cdpReady.Store(true)
			return nil
		},
	}

	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:8080", cfg)

	mu.Lock()
	defer mu.Unlock()
	if launchedBin != fakeChrome {
		t.Fatalf("launchedBin = %q, want %q", launchedBin, fakeChrome)
	}
	for _, flag := range []string{
		"--no-sandbox",
		"--disable-dev-shm-usage",
		"--disable-gpu",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profileDir,
		"about:blank",
	} {
		if !slices.Contains(launchedArgs, flag) {
			t.Errorf("expected Chromium launch args to include %q; got %v", flag, launchedArgs)
		}
	}
	if len(commands) != 1 || commands[0].Method != "Page.navigate" || commands[0].Params["url"] != "http://127.0.0.1:8080" {
		t.Fatalf("expected fallback Chromium blank tab to navigate; got %+v", commands)
	}
}

func TestRunnerLazyDisplayStartOnlyOnBrowserEnabledAgentRun(t *testing.T) {
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "ws")
	runDir := filepath.Join(tmp, "run")
	x11Path := filepath.Join(tmp, "X99-lazy")

	fakeClaude := filepath.Join(tmp, "fake-claude-browser.sh")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nIFS= read -r _ || true\nprintf '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"ok\"}\\n'\n"), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	var (
		mu            sync.Mutex
		currentURL    = "about:blank"
		navigated     []string
		displayStarts atomic.Int32
	)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		u := currentURL
		mu.Unlock()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		targets := []cdpTarget{
			{
				ID:                   "main1",
				Type:                 "page",
				URL:                  u,
				WebSocketDebuggerURL: wsBase + "/devtools/page/main1",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/page/main1", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept ws: %v", err)
			return
		}
		defer ws.CloseNow()

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Errorf("read ws: %v", err)
			return
		}
		var cmd recordedCDPCommand
		_ = json.Unmarshal(data, &cmd)
		mu.Lock()
		if cmd.Method == "Page.navigate" {
			navigated = append(navigated, cmd.Params["url"])
			currentURL = cmd.Params["url"]
		}
		mu.Unlock()
		ack, _ := json.Marshal(map[string]any{"id": cmd.ID, "result": map[string]any{}})
		_ = ws.Write(ctx, websocket.MessageText, ack)
		_ = ws.Close(websocket.StatusNormalClosure, "")
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	sockPath := shortTestSock(t)
	_, r, cancel, runDone := startTestDaemonWithRunner(t,
		vmagent.Config{
			SockPath:  sockPath,
			Workspace: workspace,
			RunDir:    runDir,
		},
		Config{
			InternalAddr: "127.0.0.1:0",
			LLMProxyAddr: "127.0.0.1:0",
			ClaudeBin:    fakeClaude,
		},
	)
	defer stopTestDaemon(t, cancel, runDone)

	r.mu.Lock()
	r.browserCfg = &persistentBrowserConfig{
		x11SocketPath:  x11Path,
		x11WaitTimeout: 2 * time.Second,
		cdpBaseURL:     srv.URL,
		httpClient:     srv.Client(),
		startDisplay: func(_ context.Context, _ string) error {
			displayStarts.Add(1)
			return os.WriteFile(x11Path, nil, 0o600)
		},
	}
	r.mu.Unlock()

	up := newUpstreamMock()
	sess, rpc := dialDaemonYamux(t, sockPath, up)
	defer sess.Close()
	defer rpc.Close()

	ctx := context.Background()
	port := freeLocalPort(t)
	svcName := fmt.Sprintf("lazyweb-%d", port)
	t.Cleanup(func() { _ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", svcName)) })

	// 1. Setup with agent.browser: false -> MUST NOT start display on vm.setup, vm.resume, OR vm.agent.start!
	bpNoBrowser := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
agent:
  browser: false
`, svcName, helperServiceCommand(t, "http", port), port, port)

	if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-lazy",
		BlueprintYAML: bpNoBrowser,
	}, nil); err != nil {
		t.Fatalf("vm.setup: %v", err)
	}
	if displayStarts.Load() != 0 {
		t.Fatalf("vm.setup must NEVER eagerly start display stack; got %d starts", displayStarts.Load())
	}

	if err := rpc.Call(ctx, protocol.RPCVMResume, protocol.VMResumeParams{
		EnvID:         "env-lazy",
		BlueprintYAML: bpNoBrowser,
	}, nil); err != nil {
		t.Fatalf("vm.resume: %v", err)
	}
	if displayStarts.Load() != 0 {
		t.Fatalf("vm.resume must NEVER eagerly start display stack; got %d starts", displayStarts.Load())
	}

	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-nobrowser",
		EnvID:      "env-lazy",
		CLIAdapter: "claude-code",
		Prompt:     "headless run",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start (browser=false): %v", err)
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)
	if displayStarts.Load() != 0 {
		t.Fatalf("agent.browser=false must NOT start display stack; got %d starts", displayStarts.Load())
	}

	// 2. Setup with default agent.browser (true) -> STILL no display start during vm.setup!
	bpWithBrowser := fmt.Sprintf(`version: 1
services:
  - name: %s
    command: %q
    port: %d
    preview: true
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
`, svcName, helperServiceCommand(t, "http", port), port, port)

	if err := rpc.Call(ctx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:         "env-lazy",
		BlueprintYAML: bpWithBrowser,
	}, nil); err != nil {
		t.Fatalf("vm.setup (browser=true): %v", err)
	}
	if displayStarts.Load() != 0 {
		t.Fatalf("vm.setup must remain lazy even when agent.browser defaults to true; got %d starts", displayStarts.Load())
	}

	// 3. Starting an autonomous run with browser enabled lazily starts display + navigates blank tab!
	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-withbrowser",
		EnvID:      "env-lazy",
		CLIAdapter: "claude-code",
		Prompt:     "visual check",
	}, nil); err != nil {
		t.Fatalf("vm.agent.start (browser=true): %v", err)
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)

	if displayStarts.Load() != 1 {
		t.Fatalf("expected lazy display helper invoked once on browser-enabled run, got %d", displayStarts.Load())
	}
	wantURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	mu.Lock()
	gotNav := append([]string(nil), navigated...)
	currentURL = wantURL + "/backoffice"
	mu.Unlock()
	if len(gotNav) != 1 || gotNav[0] != wantURL {
		t.Fatalf("expected blank tab navigated to %q, got %v", wantURL, gotNav)
	}

	// 4. Subsequent run sees existing X11 socket and preserves /backoffice tab without clobbering.
	if err := rpc.Call(ctx, aprotocol.RPCVMAgentStart, aprotocol.VMAgentStartParams{
		RunID:      "run-withbrowser-2",
		EnvID:      "env-lazy",
		CLIAdapter: "claude-code",
		Prompt:     "follow up visual check",
	}, nil); err != nil {
		t.Fatalf("second vm.agent.start: %v", err)
	}
	up.waitState(t, aprotocol.RunStateReadyForReview, 5*time.Second)
	if displayStarts.Load() != 1 {
		t.Fatalf("expected display helper not re-run once X11 socket exists, got %d", displayStarts.Load())
	}
	mu.Lock()
	gotNav2 := append([]string(nil), navigated...)
	mu.Unlock()
	if len(gotNav2) != 1 {
		t.Fatalf("expected active /backoffice tab preserved, got navigations %v", gotNav2)
	}
}
