package vmagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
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

	"github.com/prometeucorp/open-litchi/internal/protocol"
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
	if len(commands) != 1 {
		t.Fatalf("expected 1 Page.navigate command, got %+v", commands)
	}
	if commands[0].ID != 1 || commands[0].Method != "Page.navigate" || commands[0].Params["url"] != "http://127.0.0.1:3000" {
		t.Fatalf("unexpected CDP command: %+v", commands[0])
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
		t.Fatalf("must NOT overwrite or navigate when an http:// page is already open; got %d ws hits", wsHits.Load())
	}
}

func TestEnsurePersistentBrowserNoOpsWhenX11OrCDPUnavailable(t *testing.T) {
	// 1. Missing X11 socket -> must never touch CDP or launch Chromium.
	var cdpHits atomic.Int32
	var launchHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:3000", persistentBrowserConfig{
		x11SocketPath:         filepath.Join(t.TempDir(), "missing-X99"),
		cdpBaseURL:            srv.URL,
		playwrightBrowsersDir: t.TempDir(),
		httpClient:            srv.Client(),
		launchChromium: func(bin string, args []string, env []string) error {
			launchHits.Add(1)
			return nil
		},
	})
	if cdpHits.Load() != 0 || launchHits.Load() != 0 {
		t.Fatalf("expected complete no-op without X11 socket; cdpHits=%d launchHits=%d", cdpHits.Load(), launchHits.Load())
	}

	// 2. X11 exists, CDP unreachable, no Chromium binary installed -> safe no-op.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := closedSrv.URL
	closedSrv.Close()

	ensurePersistentBrowserAndOpenURLWithConfig(context.Background(), "http://127.0.0.1:3000", persistentBrowserConfig{
		x11SocketPath:         makeFakeX11Socket(t),
		cdpBaseURL:            deadURL,
		playwrightBrowsersDir: t.TempDir(), // empty, no chromium binary
		cdpWaitTimeout:        100 * time.Millisecond,
		cdpPollInterval:       20 * time.Millisecond,
		launchChromium: func(bin string, args []string, env []string) error {
			launchHits.Add(1)
			return nil
		},
	})
	if launchHits.Load() != 0 {
		t.Fatalf("must not launch Chromium when binary is absent; launchHits=%d", launchHits.Load())
	}

	// 3. Disabled CDP env values ("off", "false", "none") resolve to empty URL.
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
	// Plant stale Chromium lock files (dangling symlink + socket/cookie files).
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
			// Verify stale locks were already removed before launching Chromium.
			for _, lock := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
				if _, err := os.Lstat(filepath.Join(profileDir, lock)); !os.IsNotExist(err) {
					t.Errorf("expected stale lock %s to be removed before launch", lock)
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
		"--no-first-run",
		"--no-default-browser-check",
		"--password-store=basic",
		"--use-mock-keychain",
		"--disable-session-crashed-bubble",
		"--disable-infobars",
		"--disable-features=Translate,MediaRouter",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profileDir,
		"--window-position=0,0",
		"--window-size=1280,800",
		"--start-maximized",
		"about:blank",
	} {
		if !slices.Contains(launchedArgs, flag) {
			t.Errorf("expected Chromium launch args to include %q; got %v", flag, launchedArgs)
		}
	}
	for _, forbidden := range []string{"--kiosk", "--app"} {
		for _, a := range launchedArgs {
			if a == forbidden || strings.HasPrefix(a, forbidden+"=") {
				t.Errorf("Chromium launch args must NOT include %q; got %v", forbidden, launchedArgs)
			}
		}
	}
	if len(commands) != 1 || commands[0].Method != "Page.navigate" || commands[0].Params["url"] != "http://127.0.0.1:8080" {
		t.Fatalf("expected fallback Chromium blank tab to navigate to http://127.0.0.1:8080; got %+v", commands)
	}
}

func TestDaemonFirstReadyServiceURLPreference(t *testing.T) {
	d := New(Config{Workspace: t.TempDir()})
	d.mu.Lock()
	d.serviceStates = []serviceStatus{
		{Name: "api", Port: 8080, Preview: false, URL: "http://127.0.0.1:8080", Ready: true},
		{Name: "web", Port: 3000, Preview: true, URL: "http://127.0.0.1:3000", Ready: true},
	}
	d.mu.Unlock()

	if got := d.firstReadyServiceURL(); got != "http://127.0.0.1:3000" {
		t.Fatalf("firstReadyServiceURL() = %q, want http://127.0.0.1:3000 (preview preferred)", got)
	}

	d.mu.Lock()
	d.serviceStates = []serviceStatus{
		{Name: "api", Port: 8080, Preview: false, URL: "http://127.0.0.1:8080", Ready: true},
	}
	d.mu.Unlock()

	if got := d.firstReadyServiceURL(); got != "http://127.0.0.1:8080" {
		t.Fatalf("firstReadyServiceURL() fallback = %q, want http://127.0.0.1:8080", got)
	}
}

func TestDaemonRPCSetupAndResumeOpenPreviewURLOverCDP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	var (
		mu         sync.Mutex
		currentURL = "about:blank"
		navigated  []string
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

	d := New(Config{Workspace: t.TempDir()})
	d.browserCfg = &persistentBrowserConfig{
		x11SocketPath: makeFakeX11Socket(t),
		cdpBaseURL:    srv.URL,
		httpClient:    srv.Client(),
	}
	defer d.stopServices()

	svcName := fmt.Sprintf("cdpweb-%d", port)
	t.Cleanup(func() {
		_ = os.Remove(fmt.Sprintf("/tmp/litchi-service-%s.log", svcName))
	})

	bpYAML := fmt.Sprintf(`version: 1
name: cdp-preview-app
services:
  - name: %s
    command: %q
    port: %d
    preview: false
    ready_url: "http://127.0.0.1:%d/health"
    ready_timeout: "15s"
`, svcName, helperServiceCommand(t, "http", port), port, port)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	setupRaw, _ := json.Marshal(protocol.VMSetupParams{
		SessionID:     "sess-cdp-setup",
		BlueprintYAML: bpYAML,
	})
	if _, err := d.rpcSetup(ctx, setupRaw); err != nil {
		t.Fatalf("rpcSetup: %v", err)
	}

	wantURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	mu.Lock()
	gotNav := append([]string(nil), navigated...)
	// Simulate user navigating to /backoffice before hibernation/resume.
	currentURL = wantURL + "/backoffice"
	mu.Unlock()

	if len(gotNav) != 1 || gotNav[0] != wantURL {
		t.Fatalf("expected rpcSetup to navigate blank tab to %q, got %v", wantURL, gotNav)
	}

	// Now rpcResume must NOT overwrite the existing /backoffice tab.
	resumeRaw, _ := json.Marshal(protocol.SessionResumeParams{
		SessionID:     "sess-cdp-setup",
		BlueprintYAML: bpYAML,
	})
	if _, err := d.rpcResume(ctx, resumeRaw); err != nil {
		t.Fatalf("rpcResume: %v", err)
	}

	mu.Lock()
	gotNavAfterResume := append([]string(nil), navigated...)
	mu.Unlock()
	if len(gotNavAfterResume) != 1 {
		t.Fatalf("expected rpcResume to preserve existing http tab without navigating, got navigations %v", gotNavAfterResume)
	}
}
