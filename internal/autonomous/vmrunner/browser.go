package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

const (
	DefaultDisplayStartBin       = "/usr/local/bin/litchi-display-start"
	defaultX11SocketPath         = "/tmp/.X11-unix/X99"
	defaultBrowserCDPURL         = "http://127.0.0.1:9222"
	defaultPlaywrightBrowsersDir = "/opt/litchi/ms-playwright"
	defaultBrowserProfileName    = ".litchi-chrome-profile"

	browserOperationTimeout = 10 * time.Second
	browserCDPWaitTimeout   = 5 * time.Second
	browserCDPPollInterval  = 200 * time.Millisecond
	browserX11WaitTimeout   = 3 * time.Second
	browserX11PollInterval  = 50 * time.Millisecond
	browserHTTPTimeout      = 2 * time.Second
	browserWSNavTimeout     = 3 * time.Second
)

type cdpTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type persistentBrowserConfig struct {
	x11SocketPath         string
	displayStartBin       string
	startDisplay          func(ctx context.Context, bin string) error
	x11WaitTimeout        time.Duration
	cdpBaseURL            string
	playwrightBrowsersDir string
	profileDir            string
	display               string
	cdpWaitTimeout        time.Duration
	cdpPollInterval       time.Duration
	httpClient            *http.Client
	launchChromium        func(bin string, args []string, env []string) error
}

func defaultPersistentBrowserConfig(envOverride map[string]string, displayStartBin string) persistentBrowserConfig {
	cdpRaw := strings.TrimSpace(envOverride["LITCHI_BROWSER_CDP_URL"])
	if cdpRaw == "" {
		cdpRaw = strings.TrimSpace(os.Getenv("LITCHI_BROWSER_CDP_URL"))
	}
	cdpURL := resolveBrowserCDPBaseURL(cdpRaw)

	browsersDir := strings.TrimSpace(envOverride["PLAYWRIGHT_BROWSERS_PATH"])
	if browsersDir == "" {
		browsersDir = strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH"))
	}
	if browsersDir == "" {
		browsersDir = defaultPlaywrightBrowsersDir
	}

	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			home = h
		} else {
			home = "/home/litchi"
		}
	}

	display := strings.TrimSpace(envOverride["DISPLAY"])
	if display == "" {
		display = strings.TrimSpace(os.Getenv("DISPLAY"))
	}
	if display == "" {
		display = ":99"
	}

	if strings.TrimSpace(displayStartBin) == "" {
		displayStartBin = DefaultDisplayStartBin
	}

	return persistentBrowserConfig{
		x11SocketPath:         defaultX11SocketPath,
		displayStartBin:       displayStartBin,
		x11WaitTimeout:        browserX11WaitTimeout,
		cdpBaseURL:            cdpURL,
		playwrightBrowsersDir: browsersDir,
		profileDir:            filepath.Join(home, defaultBrowserProfileName),
		display:               display,
		cdpWaitTimeout:        browserCDPWaitTimeout,
		cdpPollInterval:       browserCDPPollInterval,
		httpClient:            &http.Client{Timeout: browserHTTPTimeout},
		launchChromium:        launchDetachedChromium,
	}
}

func resolveBrowserCDPBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultBrowserCDPURL
	}
	switch strings.ToLower(trimmed) {
	case "off", "false", "none":
		return ""
	default:
		return strings.TrimRight(trimmed, "/")
	}
}

// ensurePersistentBrowserAndOpenURL lazily starts the VM X11/Openbox/VNC display
// stack (via /usr/local/bin/litchi-display-start) and persistent Chromium browser
// on CDP :9222 ONLY when an autonomous browser run starts. If targetURL is non-empty
// and no existing tab is already showing an http(s) page, it navigates a blank tab
// to targetURL.
//
// Strictly best-effort and non-fatal: it silently no-ops whenever X11, the display
// helper, Chromium, or CDP are unavailable (such as on macOS or mock unit tests).
func (r *Runner) ensurePersistentBrowserAndOpenURL(ctx context.Context, targetURL string) {
	r.mu.Lock()
	cfgOverride := r.browserCfg
	displayBin := r.cfg.DisplayStartBin
	r.mu.Unlock()

	var cfg persistentBrowserConfig
	if cfgOverride != nil {
		cfg = *cfgOverride
	} else {
		cfg = defaultPersistentBrowserConfig(r.daemon.EnvSnapshot(), displayBin)
	}
	ensurePersistentBrowserAndOpenURLWithConfig(ctx, targetURL, cfg)
}

func ensurePersistentBrowserAndOpenURLWithConfig(ctx context.Context, targetURL string, cfg persistentBrowserConfig) {
	if cfg.x11SocketPath == "" || cfg.cdpBaseURL == "" {
		return
	}

	opCtx, cancel := context.WithTimeout(ctx, browserOperationTimeout)
	defer cancel()

	// Lazy-start Xvfb/Openbox/x11vnc when X11 socket is not yet up.
	if _, err := os.Stat(cfg.x11SocketPath); err != nil {
		started := false
		if cfg.startDisplay != nil {
			if sErr := cfg.startDisplay(opCtx, cfg.displayStartBin); sErr == nil {
				started = true
			}
		} else if bin := strings.TrimSpace(cfg.displayStartBin); bin != "" {
			if info, sErr := os.Stat(bin); sErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				if runDisplayStartHelper(opCtx, bin) == nil {
					started = true
				}
			}
		}
		if !started {
			return
		}
		if !waitForFileExists(opCtx, cfg.x11SocketPath, cfg.x11WaitTimeout) {
			return
		}
	}

	if cfg.httpClient == nil {
		cfg.httpClient = &http.Client{Timeout: browserHTTPTimeout}
	}
	if cfg.cdpWaitTimeout <= 0 {
		cfg.cdpWaitTimeout = browserCDPWaitTimeout
	}
	if cfg.cdpPollInterval <= 0 {
		cfg.cdpPollInterval = browserCDPPollInterval
	}
	if cfg.launchChromium == nil {
		cfg.launchChromium = launchDetachedChromium
	}
	if cfg.display == "" {
		cfg.display = ":99"
	}

	targetURL = strings.TrimSpace(targetURL)
	targets, err := listCDPTargets(opCtx, cfg.httpClient, cfg.cdpBaseURL)
	if err != nil {
		if !isLiveSingletonLock(cfg.profileDir) {
			chromeBin := findPlaywrightChromium(cfg.playwrightBrowsersDir)
			if chromeBin == "" {
				return
			}
			if cfg.profileDir != "" {
				if mkErr := os.MkdirAll(cfg.profileDir, 0o755); mkErr != nil {
					return
				}
				removeStaleChromiumLocks(cfg.profileDir)
			}
			cdpPort := extractCDPPort(cfg.cdpBaseURL)
			args := persistentChromiumArgs(cfg.profileDir, cdpPort)
			env := buildDetachedChromiumEnv(cfg.display, cfg.playwrightBrowsersDir)
			if launchErr := cfg.launchChromium(chromeBin, args, env); launchErr != nil {
				return
			}
		}

		targets, err = waitForCDPTargets(opCtx, cfg, targetURL != "")
		if err != nil {
			return
		}
	} else if targetURL != "" && !hasUsablePageTarget(targets) {
		if waited, wErr := waitForCDPTargets(opCtx, cfg, true); wErr == nil {
			targets = waited
		}
	}

	if targetURL == "" {
		return
	}

	// Never clobber an active user or agent page already browsing an http(s) URL.
	if hasActiveHTTPPageTarget(targets) {
		return
	}

	chosen := selectBlankPageTarget(targets)
	if chosen == nil {
		return
	}

	_ = navigateCDPPage(opCtx, chosen.WebSocketDebuggerURL, targetURL)
}

func runDisplayStartHelper(ctx context.Context, bin string) error {
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

func waitForFileExists(ctx context.Context, path string, timeout time.Duration) bool {
	if _, err := os.Stat(path); err == nil {
		return true
	}
	if timeout <= 0 {
		timeout = browserX11WaitTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(browserX11PollInterval)
	defer ticker.Stop()

	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		select {
		case <-waitCtx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func waitForCDPTargets(ctx context.Context, cfg persistentBrowserConfig, requirePage bool) ([]cdpTarget, error) {
	waitCtx, cancel := context.WithTimeout(ctx, cfg.cdpWaitTimeout)
	defer cancel()

	ticker := time.NewTicker(cfg.cdpPollInterval)
	defer ticker.Stop()

	var lastTargets []cdpTarget
	var lastErr error
	for {
		targets, err := listCDPTargets(waitCtx, cfg.httpClient, cfg.cdpBaseURL)
		if err == nil {
			lastTargets = targets
			lastErr = nil
			if !requirePage || hasUsablePageTarget(targets) {
				return targets, nil
			}
		} else {
			lastErr = err
		}

		select {
		case <-waitCtx.Done():
			if lastErr == nil {
				return lastTargets, nil
			}
			return nil, lastErr
		case <-ticker.C:
		}
	}
}

func listCDPTargets(ctx context.Context, client *http.Client, cdpBaseURL string) ([]cdpTarget, error) {
	reqCtx, cancel := context.WithTimeout(ctx, browserHTTPTimeout)
	defer cancel()

	endpoint := strings.TrimRight(cdpBaseURL, "/") + "/json/list"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("cdp /json/list returned HTTP %d", resp.StatusCode)
	}

	var targets []cdpTarget
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&targets); err != nil {
		return nil, err
	}
	return targets, nil
}

func hasActiveHTTPPageTarget(targets []cdpTarget) bool {
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		u := strings.ToLower(strings.TrimSpace(t.URL))
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			return true
		}
	}
	return false
}

func hasUsablePageTarget(targets []cdpTarget) bool {
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		u := strings.ToLower(strings.TrimSpace(t.URL))
		if strings.HasPrefix(u, "devtools://") || strings.HasPrefix(u, "chrome-extension://") {
			continue
		}
		return true
	}
	return false
}

func selectBlankPageTarget(targets []cdpTarget) *cdpTarget {
	var fallback *cdpTarget
	for i := range targets {
		t := &targets[i]
		if t.Type != "page" || strings.TrimSpace(t.WebSocketDebuggerURL) == "" {
			continue
		}
		u := strings.ToLower(strings.TrimSpace(t.URL))
		if strings.HasPrefix(u, "devtools://") || strings.HasPrefix(u, "chrome-extension://") {
			continue
		}
		if u == "" || u == "about:blank" || strings.HasPrefix(u, "chrome://newtab") {
			return t
		}
		if fallback == nil {
			fallback = t
		}
	}
	return fallback
}

func navigateCDPPage(ctx context.Context, wsURL, targetURL string) error {
	navCtx, cancel := context.WithTimeout(ctx, browserWSNavTimeout)
	defer cancel()

	ws, _, err := websocket.Dial(navCtx, wsURL, nil)
	if err != nil {
		return err
	}
	defer ws.CloseNow()

	payload, err := json.Marshal(map[string]any{
		"id":     1,
		"method": "Page.navigate",
		"params": map[string]string{
			"url": targetURL,
		},
	})
	if err != nil {
		return err
	}
	if err := ws.Write(navCtx, websocket.MessageText, payload); err != nil {
		return err
	}

	for {
		_, data, readErr := ws.Read(navCtx)
		if readErr != nil {
			return nil
		}
		var ack struct {
			ID int `json:"id"`
		}
		if json.Unmarshal(data, &ack) == nil && ack.ID == 1 {
			break
		}
	}

	_ = ws.Close(websocket.StatusNormalClosure, "")
	return nil
}

func findPlaywrightChromium(browsersDir string) string {
	browsersDir = strings.TrimSpace(browsersDir)
	if browsersDir == "" {
		return ""
	}
	patterns := []string{
		filepath.Join(browsersDir, "chromium-*", "chrome-linux64", "chrome"),
		filepath.Join(browsersDir, "chromium-*", "chrome-linux", "chrome"),
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, candidate := range matches {
			info, statErr := os.Stat(candidate)
			if statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return candidate
			}
		}
	}
	return ""
}

func removeStaleChromiumLocks(profileDir string) {
	for _, name := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		_ = os.Remove(filepath.Join(profileDir, name))
	}
}

func isLiveSingletonLock(profileDir string) bool {
	if strings.TrimSpace(profileDir) == "" {
		return false
	}
	lockPath := filepath.Join(profileDir, "SingletonLock")
	target, err := os.Readlink(lockPath)
	if err != nil {
		return false
	}
	idx := strings.LastIndex(target, "-")
	if idx < 0 || idx+1 >= len(target) {
		return false
	}
	pid, err := strconv.Atoi(target[idx+1:])
	if err != nil || pid <= 0 {
		return false
	}
	if cmdline, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); readErr == nil {
		return strings.Contains(strings.ToLower(string(cmdline)), "chrom")
	}
	killErr := syscall.Kill(pid, 0)
	return killErr == nil || errors.Is(killErr, syscall.EPERM)
}

func extractCDPPort(cdpBaseURL string) string {
	u, err := url.Parse(cdpBaseURL)
	if err == nil && u.Port() != "" {
		return u.Port()
	}
	return "9222"
}

func persistentChromiumArgs(profileDir, cdpPort string) []string {
	if cdpPort == "" {
		cdpPort = "9222"
	}
	return []string{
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
		"--remote-debugging-port=" + cdpPort,
		"--user-data-dir=" + profileDir,
		"--window-position=0,0",
		"--window-size=1280,800",
		"--start-maximized",
		"about:blank",
	}
}

func buildDetachedChromiumEnv(display, browsersDir string) []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if display != "" {
		envMap["DISPLAY"] = display
	}
	if browsersDir != "" {
		envMap["PLAYWRIGHT_BROWSERS_PATH"] = browsersDir
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

func launchDetachedChromium(bin string, args []string, env []string) error {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
