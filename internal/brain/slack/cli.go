package slack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
)

const (
	defaultAPITimeout    = 15 * time.Second
	defaultCLITimeout    = 35 * time.Second
	refreshCooldown      = 20 * time.Second
	cliDetectCacheTTL    = 60 * time.Second
	profilesCacheTTL     = 30 * time.Second
	shellProbeCacheTTL   = 15 * time.Second
	shellProbeTimeout    = 2 * time.Second
	defaultSlackAPIBase  = "https://slack.com"
	slackAppOriginHeader = "https://app.slack.com"
)

var (
	ErrSlackCLINotInstalled = errors.New("slackcli binary is not installed")
	ErrProfileNotFound      = errors.New("slack workspace profile not found")
	ErrBrowserAuthRequired  = errors.New("browser session credentials (xoxc/xoxd) not found in slackcli workspaces.json")
	ErrAuthExpired          = errors.New("slack session expired or unauthorized")
)

// CLIInfo reports whether the slackcli binary is installed and its version.
type CLIInfo struct {
	Installed  bool   `json:"installed"`
	BinaryPath string `json:"binary_path,omitempty"`
	Version    string `json:"version,omitempty"`
}

// StoredProfile describes one workspace profile stored in slackcli (without secret tokens).
type StoredProfile struct {
	Profile       string `json:"profile"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
	WorkspaceURL  string `json:"workspace_url,omitempty"`
	UserID        string `json:"user_id,omitempty"`
	AuthType      string `json:"auth_type"`
	SecretBackend string `json:"secret_backend,omitempty"`
	IsDefault     bool   `json:"is_default"`
	WSCapable     bool   `json:"ws_capable"`
}

// BrowserWorkspaceCreds holds the browser session credentials needed to dial
// Slack's user-session WebSocket (`rtm.connect` / `client.getWebSocketURL`).
// Never serialize this struct in HTTP responses.
type BrowserWorkspaceCreds struct {
	Profile       string
	WorkspaceID   string
	WorkspaceName string
	WorkspaceURL  string
	AuthType      string
	UserAgent     string
	UserID        string
	XoxcToken     string
	XoxdToken     string
	DbdCookie     string
}

// Fingerprint returns a short non-reversible digest of the session tokens so callers
// can detect whether credentials changed on disk without storing raw secrets.
func (c BrowserWorkspaceCreds) Fingerprint() string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(c.XoxcToken) + "|" + strings.TrimSpace(c.XoxdToken)))
	return hex.EncodeToString(sum[:12])
}

// CookieHeader builds the `Cookie: d=...; dbd=...` header for Slack browser API/WS requests.
func (c BrowserWorkspaceCreds) CookieHeader() string {
	base := "d=" + url.QueryEscape(strings.TrimSpace(c.XoxdToken))
	dbd := strings.TrimSpace(c.DbdCookie)
	if dbd == "" {
		return base
	}
	fields := strings.Fields(dbd)
	cleanDbd := fields[len(fields)-1]
	if cleanDbd == "" {
		return base
	}
	return base + "; dbd=" + cleanDbd
}

// WhoAmIResult reports the active identity verified against Slack for a profile.
type WhoAmIResult struct {
	Status        string `json:"status"`
	Profile       string `json:"profile"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
	AuthType      string `json:"auth_type,omitempty"`
	User          string `json:"user,omitempty"`
	UserID        string `json:"user_id,omitempty"`
	Error         string `json:"error,omitempty"`
}

// RawMessage matches the JSON item shape returned by `slackcli conversations read --json`.
type RawMessage struct {
	TS          string          `json:"ts"`
	ThreadTS    string          `json:"thread_ts,omitempty"`
	User        string          `json:"user,omitempty"`
	BotID       string          `json:"bot_id,omitempty"`
	SubType     string          `json:"subtype,omitempty"`
	Text        string          `json:"text,omitempty"`
	ReplyCount  int             `json:"reply_count,omitempty"`
	Reactions   []RawReaction   `json:"reactions,omitempty"`
	Files       []RawFile       `json:"files,omitempty"`
	Attachments []RawAttachment `json:"attachments,omitempty"`
}

type RawReaction struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type RawFile struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Title     string `json:"title"`
	MimeType  string `json:"mimetype"`
	FileType  string `json:"filetype"`
	Size      int64  `json:"size"`
	Permalink string `json:"permalink"`
	Preview   string `json:"preview"`
	PlainText string `json:"plain_text"`
}

type RawAttachment struct {
	Fallback    string `json:"fallback"`
	Text        string `json:"text"`
	Pretext     string `json:"pretext"`
	Title       string `json:"title"`
	TitleLink   string `json:"title_link"`
	FromURL     string `json:"from_url"`
	OriginalURL string `json:"original_url"`
	AuthorName  string `json:"author_name"`
	AuthorSub   string `json:"author_subname"`
	ServiceName string `json:"service_name"`
	ChannelName string `json:"channel_name"`
	IsMsgUnfurl bool   `json:"is_msg_unfurl"`
	IsShare     bool   `json:"is_share"`
}

type RawCLIUser struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	RealName string `json:"real_name"`
	Email    string `json:"email"`
	Status   string `json:"status"`
	Deleted  bool   `json:"deleted"`
}

// ReadResult is the parsed response from `slackcli conversations read --json`.
type ReadResult struct {
	ChannelID    string       `json:"channel_id"`
	MessageCount int          `json:"message_count"`
	NextOldest   string       `json:"next_oldest"`
	HasMore      bool         `json:"has_more"`
	Messages     []RawMessage `json:"messages"`
	Users        []RawCLIUser `json:"users"`
}

// BrowserLoginParams configures manual browser-session login (`xoxc` + `xoxd`).
type BrowserLoginParams struct {
	WorkspaceURL  string
	WorkspaceName string
	Profile       string
	XoxcToken     string
	XoxdToken     string
}

// Client wraps the `slackcli` binary and `~/.config/slackcli/workspaces.json`
// with multi-workspace awareness and session refresh protection.
type Client struct {
	BinaryPath            string
	WorkspacesPath        string
	SlackAPIBaseURL       string
	AllowTestLoopbackURLs bool
	HTTPClient            *http.Client
	// SystemSearchDirs overrides the system-wide fallback directories (such as
	// /opt/homebrew/bin and /usr/local/bin) when non-nil; primarily used by hermetic tests.
	SystemSearchDirs []string

	// fileMu serializes direct atomic updates to workspaces.json (`LoginBrowserTokens`
	// and `LoginAppToken`) so credentials never pass through child process arguments.
	fileMu sync.Mutex

	// cacheMu protects short-lived DetectCLI, ListProfiles, and login-shell lookup caches
	// so WebSocket status updates never spawn repeated subprocesses.
	cacheMu          sync.Mutex
	cliCache         cachedCLIInfo
	profilesCache    cachedProfilesList
	shellProbeCache  cachedShellProbe
	shellProbeFlight *inFlightShellProbe
	shellProbeGen    uint64

	// browserMu serializes all `slackcli auth login-auto` invocations (both interactive
	// and `--headless`) so two Chromium instances never contend on slackcli's single
	// `~/.config/slackcli/browser-profile` SingletonLock.
	browserMu        sync.Mutex
	interactiveLogin atomic.Bool

	refreshMu       sync.Mutex
	refreshWaitCh   chan struct{}
	refreshErr      error
	lastRefreshAt   time.Time
	headlessCancel  context.CancelFunc
	failedRefreshFP map[string]string
}

type cachedCLIInfo struct {
	checkedAt  time.Time
	binPath    string
	binModNano int64
	info       CLIInfo
}

type cachedProfilesList struct {
	checkedAt   time.Time
	binPath     string
	wsPath      string
	wsExists    bool
	wsModNano   int64
	wsSize      int64
	defaultProf string
	profiles    []StoredProfile
}

type cachedShellProbe struct {
	checkedAt time.Time
	binPath   string
}

type inFlightShellProbe struct {
	done   chan struct{}
	result string
}

// NewClient constructs a slackcli Client with sensible defaults.
func NewClient() *Client {
	return &Client{
		HTTPClient: &http.Client{
			Timeout: defaultAPITimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{
		Timeout: defaultAPITimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func isExecutableCandidate(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
		return false
	}
	return true
}

func isPathEnvEntry(kv string) (key, val string, ok bool) {
	if runtime.GOOS == "windows" {
		if len(kv) >= 5 && strings.EqualFold(kv[:5], "PATH=") {
			return kv[:4], kv[5:], true
		}
		return "", "", false
	}
	if strings.HasPrefix(kv, "PATH=") {
		return "PATH", kv[5:], true
	}
	return "", "", false
}

func buildCLIEnv(bin string) []string {
	env := os.Environ()
	binDir := ""
	if filepath.IsAbs(bin) {
		binDir = filepath.Dir(bin)
	}
	out := make([]string, 0, len(env)+2)
	wrotePath := false
	for _, kv := range env {
		if binDir != "" {
			if pathKey, curPath, ok := isPathEnvEntry(kv); ok {
				hasDir := false
				for _, part := range filepath.SplitList(curPath) {
					if part == binDir {
						hasDir = true
						break
					}
				}
				if !hasDir {
					if curPath == "" {
						kv = pathKey + "=" + binDir
					} else {
						kv = pathKey + "=" + binDir + string(os.PathListSeparator) + curPath
					}
				}
				wrotePath = true
			}
		}
		out = append(out, kv)
	}
	if binDir != "" && !wrotePath {
		out = append(out, "PATH="+binDir)
	}
	out = append(out, "SLACKCLI_NO_UPDATE_NOTIFIER=1")
	return out
}

func (c *Client) resolveBinary(ctx context.Context) (string, error) {
	if p := strings.TrimSpace(c.BinaryPath); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("%w: %s", ErrSlackCLINotInstalled, p)
	}
	if envBin := strings.TrimSpace(os.Getenv("SLACKCLI_BIN")); envBin != "" {
		if isExecutableCandidate(envBin) {
			return envBin, nil
		}
	}
	if found, err := exec.LookPath("slackcli"); err == nil && found != "" {
		return found, nil
	}

	var candidateDirs []string
	if brewPrefix := strings.TrimSpace(os.Getenv("HOMEBREW_PREFIX")); brewPrefix != "" {
		candidateDirs = append(candidateDirs, filepath.Join(brewPrefix, "bin"))
	}
	if home, _ := os.UserHomeDir(); home != "" {
		candidateDirs = append(candidateDirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".homebrew", "bin"),
			filepath.Join(home, "homebrew", "bin"),
			filepath.Join(home, ".linuxbrew", "bin"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".nix-profile", "bin"),
			filepath.Join(home, ".asdf", "shims"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
		)
	}
	if c.SystemSearchDirs != nil {
		candidateDirs = append(candidateDirs, c.SystemSearchDirs...)
	} else {
		candidateDirs = append(candidateDirs,
			"/opt/homebrew/bin",
			"/usr/local/bin",
			"/home/linuxbrew/.linuxbrew/bin",
			"/nix/var/nix/profiles/default/bin",
			"/run/current-system/sw/bin",
		)
	}

	binName := "slackcli"
	if runtime.GOOS == "windows" {
		binName = "slackcli.exe"
	}
	for _, dir := range candidateDirs {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, binName)
		if isExecutableCandidate(cand) {
			return cand, nil
		}
	}

	if found := c.resolveBinaryViaLoginShell(ctx); found != "" {
		return found, nil
	}
	return "", ErrSlackCLINotInstalled
}

func (c *Client) resolveBinaryViaLoginShell(ctx context.Context) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.cacheMu.Lock()
	if c.shellProbeCache.binPath != "" {
		cachedPath := c.shellProbeCache.binPath
		c.cacheMu.Unlock()
		if isExecutableCandidate(cachedPath) {
			return cachedPath
		}
		c.cacheMu.Lock()
		c.shellProbeCache = cachedShellProbe{}
	}
	if !c.shellProbeCache.checkedAt.IsZero() && time.Since(c.shellProbeCache.checkedAt) < shellProbeCacheTTL {
		c.cacheMu.Unlock()
		return ""
	}
	if flight := c.shellProbeFlight; flight != nil {
		c.cacheMu.Unlock()
		select {
		case <-flight.done:
			return flight.result
		case <-ctx.Done():
			return ""
		}
	}

	gen := c.shellProbeGen
	flight := &inFlightShellProbe{done: make(chan struct{})}
	c.shellProbeFlight = flight
	c.cacheMu.Unlock()

	found := ""
	defer func() {
		c.cacheMu.Lock()
		flight.result = found
		if c.shellProbeGen == gen {
			c.shellProbeCache = cachedShellProbe{
				checkedAt: time.Now(),
				binPath:   found,
			}
		}
		if c.shellProbeFlight == flight {
			c.shellProbeFlight = nil
		}
		close(flight.done)
		c.cacheMu.Unlock()
	}()

	shellBin := strings.TrimSpace(os.Getenv("SHELL"))
	if !filepath.IsAbs(shellBin) || !isExecutableCandidate(shellBin) {
		if c.SystemSearchDirs != nil {
			// Hermetic test mode with no valid explicit SHELL override.
			return ""
		}
		if runtime.GOOS == "darwin" && isExecutableCandidate("/bin/zsh") {
			shellBin = "/bin/zsh"
		} else if isExecutableCandidate("/bin/bash") {
			shellBin = "/bin/bash"
		} else if isExecutableCandidate("/bin/sh") {
			shellBin = "/bin/sh"
		} else {
			return ""
		}
	}

	shellBase := filepath.Base(shellBin)
	found = probeLoginShellForSlackCLI(shellBin, shellBase, false)
	if found == "" && (shellBase == "zsh" || shellBase == "bash") {
		found = probeLoginShellForSlackCLI(shellBin, shellBase, true)
	}
	return found
}

func probeLoginShellForSlackCLI(shellBin, shellBase string, interactive bool) string {
	const marker = "__LITCHI_SLACKCLI__="
	var args []string
	if shellBase == "fish" {
		args = []string{"-l", "-c", "command -v slackcli"}
	} else {
		script := `printf '\n` + marker + `%s\n' "$(command -v slackcli 2>/dev/null)"`
		if interactive {
			args = []string{"-l", "-i", "-c", script}
		} else {
			args = []string{"-l", "-c", script}
		}
	}

	pCtx, cancel := context.WithTimeout(context.Background(), shellProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(pCtx, shellBin, args...)
	configureChildProcessGroup(cmd)
	cmd.Env = append(os.Environ(), "TERM=dumb", "NO_COLOR=1")
	out, err := cmd.Output()
	if len(out) == 0 && err != nil {
		return ""
	}

	lines := strings.Split(string(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if shellBase != "fish" {
			idx := strings.Index(line, marker)
			if idx < 0 {
				continue
			}
			cand := strings.TrimSpace(line[idx+len(marker):])
			if filepath.IsAbs(cand) && isExecutableCandidate(cand) {
				return cand
			}
			continue
		}
		if filepath.IsAbs(line) && isExecutableCandidate(line) {
			return line
		}
	}
	return ""
}

func (c *Client) resolveWorkspacesPath() string {
	if p := strings.TrimSpace(c.WorkspacesPath); p != "" {
		return p
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		p := filepath.Join(xdg, "slackcli", "workspaces.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "slackcli", "workspaces.json")
}

func (c *Client) resolveBrowserProfileDir() string {
	if envDir := strings.TrimSpace(os.Getenv("SLACKCLI_BROWSER_PROFILE")); envDir != "" {
		return envDir
	}
	if wsPath := c.resolveWorkspacesPath(); wsPath != "" {
		return filepath.Join(filepath.Dir(wsPath), "browser-profile")
	}
	return ""
}

// ResetRefreshFailures clears cached headless-refresh failure fingerprints for profile
// (or for all profiles when profile is empty) so a newly authenticated session is tried cleanly.
func (c *Client) ResetRefreshFailures(profile string) {
	prof := strings.TrimSpace(profile)
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if c.failedRefreshFP == nil {
		return
	}
	if prof == "" {
		clear(c.failedRefreshFP)
		return
	}
	delete(c.failedRefreshFP, prof)
}

func (c *Client) cancelActiveHeadless() {
	c.refreshMu.Lock()
	cancel := c.headlessCancel
	c.refreshMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// InvalidateCaches clears cached CLI detection and profile discovery metadata so the
// next status read reflects newly added or removed workspaces immediately.
func (c *Client) InvalidateCaches() {
	c.cacheMu.Lock()
	c.cliCache = cachedCLIInfo{}
	c.profilesCache = cachedProfilesList{}
	c.shellProbeCache = cachedShellProbe{}
	c.shellProbeFlight = nil
	c.shellProbeGen++
	c.cacheMu.Unlock()
}

func (c *Client) slackAPIBase() string {
	if base := strings.TrimRight(strings.TrimSpace(c.SlackAPIBaseURL), "/"); base != "" {
		return base
	}
	return defaultSlackAPIBase
}

// DetectCLI checks whether `slackcli` is available and reads `slackcli --version`,
// caching the result so live status broadcasts never spawn repeated subprocesses.
func (c *Client) DetectCLI(ctx context.Context) CLIInfo {
	bin, err := c.resolveBinary(ctx)
	if err != nil {
		return CLIInfo{Installed: false}
	}
	var modNano int64
	if st, sErr := os.Stat(bin); sErr == nil {
		modNano = st.ModTime().UnixNano()
	}

	c.cacheMu.Lock()
	if !c.cliCache.checkedAt.IsZero() &&
		c.cliCache.binPath == bin &&
		c.cliCache.binModNano == modNano &&
		time.Since(c.cliCache.checkedAt) < cliDetectCacheTTL {
		cached := c.cliCache.info
		c.cacheMu.Unlock()
		return cached
	}
	c.cacheMu.Unlock()

	vCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(vCtx, bin, "--version")
	configureChildProcessGroup(cmd)
	cmd.Env = buildCLIEnv(bin)
	out, err := cmd.Output()
	ver := ""
	if err == nil {
		ver = StripANSI(string(out))
	}
	info := CLIInfo{
		Installed:  true,
		BinaryPath: bin,
		Version:    ver,
	}

	c.cacheMu.Lock()
	c.cliCache = cachedCLIInfo{
		checkedAt:  time.Now(),
		binPath:    bin,
		binModNano: modNano,
		info:       info,
	}
	c.cacheMu.Unlock()
	return info
}

type rawWorkspacesFile struct {
	DefaultWorkspace string                             `json:"default_workspace"`
	Workspaces       map[string]rawWorkspacesFileRecord `json:"workspaces"`
}

type rawWorkspacesFileRecord struct {
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
	WorkspaceURL  string `json:"workspace_url"`
	AuthType      string `json:"auth_type"`
	UserAgent     string `json:"user_agent"`
	UserID        string `json:"user_id"`
	XoxcToken     string `json:"xoxc_token"`
	XoxdToken     string `json:"xoxd_token"`
	DbdCookie     string `json:"dbd_cookie"`
}

func (c *Client) readWorkspacesFile() (*rawWorkspacesFile, error) {
	p := c.resolveWorkspacesPath()
	if p == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var parsed rawWorkspacesFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	if parsed.Workspaces == nil {
		parsed.Workspaces = make(map[string]rawWorkspacesFileRecord)
	}
	return &parsed, nil
}

// ListProfiles returns all workspace profiles stored in slackcli, enriched with
// non-secret metadata (workspace_url, user_id, ws_capable) from workspaces.json.
// Results are cached while workspaces.json is unchanged so status broadcasts stay non-blocking.
func (c *Client) ListProfiles(ctx context.Context) (defaultProfile string, profiles []StoredProfile, err error) {
	binPath, _ := c.resolveBinary(ctx)
	wsPath := c.resolveWorkspacesPath()
	var wsExists bool
	var wsModNano, wsSize int64
	if wsPath != "" {
		if st, sErr := os.Stat(wsPath); sErr == nil && !st.IsDir() {
			wsExists = true
			wsModNano = st.ModTime().UnixNano()
			wsSize = st.Size()
		}
	}

	c.cacheMu.Lock()
	if !c.profilesCache.checkedAt.IsZero() &&
		c.profilesCache.binPath == binPath &&
		c.profilesCache.wsPath == wsPath &&
		c.profilesCache.wsExists == wsExists &&
		c.profilesCache.wsModNano == wsModNano &&
		c.profilesCache.wsSize == wsSize &&
		time.Since(c.profilesCache.checkedAt) < profilesCacheTTL {
		def := c.profilesCache.defaultProf
		cp := make([]StoredProfile, len(c.profilesCache.profiles))
		copy(cp, c.profilesCache.profiles)
		c.cacheMu.Unlock()
		return def, cp, nil
	}
	c.cacheMu.Unlock()

	storeCache := func(def string, list []StoredProfile) {
		cp := make([]StoredProfile, len(list))
		copy(cp, list)
		c.cacheMu.Lock()
		c.profilesCache = cachedProfilesList{
			checkedAt:   time.Now(),
			binPath:     binPath,
			wsPath:      wsPath,
			wsExists:    wsExists,
			wsModNano:   wsModNano,
			wsSize:      wsSize,
			defaultProf: def,
			profiles:    cp,
		}
		c.cacheMu.Unlock()
	}

	wsFile, _ := c.readWorkspacesFile()

	var authListResp struct {
		Default    *string `json:"default"`
		Workspaces []struct {
			Profile       string `json:"profile"`
			WorkspaceID   string `json:"workspace_id"`
			WorkspaceName string `json:"workspace_name"`
			AuthType      string `json:"auth_type"`
			IsDefault     bool   `json:"is_default"`
			SecretBackend string `json:"secret_backend"`
		} `json:"workspaces"`
	}

	out, cliErr := c.execCLI(ctx, []string{"auth", "list", "--json"}, "", false)
	if cliErr == nil && out != "" {
		if jErr := parseJSONFlexible(out, &authListResp); jErr == nil {
			if authListResp.Default != nil {
				defaultProfile = strings.TrimSpace(*authListResp.Default)
			}
			profiles = make([]StoredProfile, 0, len(authListResp.Workspaces))
			for _, item := range authListResp.Workspaces {
				sp := StoredProfile{
					Profile:       strings.TrimSpace(item.Profile),
					WorkspaceID:   strings.TrimSpace(item.WorkspaceID),
					WorkspaceName: strings.TrimSpace(item.WorkspaceName),
					AuthType:      strings.TrimSpace(item.AuthType),
					SecretBackend: strings.TrimSpace(item.SecretBackend),
					IsDefault:     item.IsDefault,
				}
				if wsFile != nil {
					if rec, ok := wsFile.Workspaces[sp.Profile]; ok {
						sp.WorkspaceURL = strings.TrimRight(strings.TrimSpace(rec.WorkspaceURL), "/")
						sp.UserID = strings.TrimSpace(rec.UserID)
						if sp.WorkspaceID == "" {
							sp.WorkspaceID = strings.TrimSpace(rec.WorkspaceID)
						}
						if sp.WorkspaceName == "" {
							sp.WorkspaceName = strings.TrimSpace(rec.WorkspaceName)
						}
						sp.WSCapable = strings.TrimSpace(rec.XoxcToken) != "" && strings.TrimSpace(rec.XoxdToken) != ""
					}
				}
				profiles = append(profiles, sp)
			}
			storeCache(defaultProfile, profiles)
			return defaultProfile, profiles, nil
		}
	}

	// Fallback to reading ~/.config/slackcli/workspaces.json directly if slackcli is absent.
	if wsFile != nil {
		defaultProfile = strings.TrimSpace(wsFile.DefaultWorkspace)
		profiles = make([]StoredProfile, 0, len(wsFile.Workspaces))
		for prof, rec := range wsFile.Workspaces {
			profiles = append(profiles, StoredProfile{
				Profile:       prof,
				WorkspaceID:   strings.TrimSpace(rec.WorkspaceID),
				WorkspaceName: strings.TrimSpace(rec.WorkspaceName),
				WorkspaceURL:  strings.TrimRight(strings.TrimSpace(rec.WorkspaceURL), "/"),
				UserID:        strings.TrimSpace(rec.UserID),
				AuthType:      strings.TrimSpace(rec.AuthType),
				SecretBackend: "file",
				IsDefault:     prof == defaultProfile,
				WSCapable:     strings.TrimSpace(rec.XoxcToken) != "" && strings.TrimSpace(rec.XoxdToken) != "",
			})
		}
		storeCache(defaultProfile, profiles)
		return defaultProfile, profiles, nil
	}

	if errors.Is(cliErr, ErrSlackCLINotInstalled) {
		storeCache("", []StoredProfile{})
		return "", []StoredProfile{}, nil
	}
	return "", []StoredProfile{}, cliErr
}

// LoadBrowserCreds loads the browser session credentials strictly for profile
// (never silently falling back to an unrelated default_workspace).
func (c *Client) LoadBrowserCreds(profile string) (*BrowserWorkspaceCreds, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return nil, ErrProfileNotFound
	}
	wsFile, err := c.readWorkspacesFile()
	if err != nil {
		return nil, fmt.Errorf("read slackcli workspaces.json: %w", err)
	}

	rec, ok := wsFile.Workspaces[profile]
	resolvedProfile := profile
	if !ok {
		// Allow unambiguous lookup by workspace_id only if a single profile matches it.
		var matchedKey string
		matches := 0
		for k, v := range wsFile.Workspaces {
			if strings.EqualFold(strings.TrimSpace(v.WorkspaceID), profile) {
				matchedKey = k
				rec = v
				matches++
			}
		}
		if matches != 1 {
			return nil, fmt.Errorf("%w: %s", ErrProfileNotFound, profile)
		}
		resolvedProfile = matchedKey
	}

	xoxc := strings.TrimSpace(rec.XoxcToken)
	xoxd := strings.TrimSpace(rec.XoxdToken)
	if xoxc == "" || xoxd == "" {
		return nil, fmt.Errorf("%w for profile %s", ErrBrowserAuthRequired, resolvedProfile)
	}
	wsURL := strings.TrimRight(strings.TrimSpace(rec.WorkspaceURL), "/")
	if wsURL == "" {
		wsURL = "https://slack.com"
	}

	return &BrowserWorkspaceCreds{
		Profile:       resolvedProfile,
		WorkspaceID:   strings.TrimSpace(rec.WorkspaceID),
		WorkspaceName: strings.TrimSpace(rec.WorkspaceName),
		WorkspaceURL:  wsURL,
		AuthType:      strings.TrimSpace(rec.AuthType),
		UserAgent:     strings.TrimSpace(rec.UserAgent),
		UserID:        strings.TrimSpace(rec.UserID),
		XoxcToken:     xoxc,
		XoxdToken:     xoxd,
		DbdCookie:     strings.TrimSpace(rec.DbdCookie),
	}, nil
}

// VerifyProfile calls `slackcli auth whoami --workspace <profile> --json`.
func (c *Client) VerifyProfile(ctx context.Context, profile string) (*WhoAmIResult, error) {
	profile = strings.TrimSpace(profile)
	args := []string{"auth", "whoami", "--json"}
	if profile != "" {
		args = append(args, "--workspace", profile)
	}
	out, execErr := c.execCLIRaw(ctx, args, "", defaultCLITimeout)

	var raw struct {
		Status        string          `json:"status"`
		Profile       string          `json:"profile"`
		WorkspaceID   string          `json:"workspace_id"`
		WorkspaceName string          `json:"workspace_name"`
		AuthType      string          `json:"auth_type"`
		User          string          `json:"user"`
		UserID        string          `json:"user_id"`
		Error         json.RawMessage `json:"error"`
	}
	if out != "" && parseJSONFlexible(out, &raw) == nil && (raw.Status != "" || raw.WorkspaceID != "") {
		errText := extractCLIErrorText(raw.Error)
		status := strings.TrimSpace(raw.Status)
		if status == "" {
			if errText == "" && raw.WorkspaceName != "" {
				status = "ok"
			} else {
				status = "auth_failed"
			}
		}
		return &WhoAmIResult{
			Status:        status,
			Profile:       firstNonEmpty(raw.Profile, profile),
			WorkspaceID:   strings.TrimSpace(raw.WorkspaceID),
			WorkspaceName: strings.TrimSpace(raw.WorkspaceName),
			AuthType:      strings.TrimSpace(raw.AuthType),
			User:          strings.TrimSpace(raw.User),
			UserID:        strings.TrimSpace(raw.UserID),
			Error:         RedactSecrets(errText),
		}, nil
	}

	if execErr != nil {
		return nil, execErr
	}
	return nil, errors.New("empty response from slackcli auth whoami")
}

func extractCLIErrorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Meaning string `json:"meaning"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		for _, cand := range []string{obj.Message, obj.Meaning, obj.Code} {
			if t := strings.TrimSpace(cand); t != "" {
				return t
			}
		}
	}
	return ""
}

// LoginAuto launches `slackcli auth login-auto --secret-backend file` so the user
// can sign into one or multiple Slack workspaces in a Chromium browser window.
func (c *Client) LoginAuto(ctx context.Context, workspaceURL string) error {
	args := []string{"auth", "login-auto", "--secret-backend", "file", "--timeout", "240"}
	if u := strings.TrimSpace(workspaceURL); u != "" {
		if err := c.validateWorkspaceURL(u); err != nil {
			return err
		}
		args = append(args, "--workspace-url", u)
	}

	c.interactiveLogin.Store(true)
	defer c.interactiveLogin.Store(false)

	// Abort any background `--headless` refresh immediately so the user's interactive
	// browser window never hits a SingletonLock collision on slackcli's browser-profile.
	c.cancelActiveHeadless()
	c.browserMu.Lock()
	defer c.browserMu.Unlock()

	cleanupOrphanedHeadlessBrowser(c.resolveBrowserProfileDir())

	_, err := c.execCLIRaw(ctx, args, "", 255*time.Second)
	c.InvalidateCaches()
	if err == nil {
		c.ResetRefreshFailures("")
	}
	return err
}

// LoginParseCurl pipes a DevTools cURL command via stdin into `slackcli auth parse-curl --login`.
func (c *Client) LoginParseCurl(ctx context.Context, curlCommand string) error {
	trimmed := strings.TrimSpace(curlCommand)
	if trimmed == "" {
		return errors.New("cURL command is required")
	}
	_, err := c.execCLIRaw(ctx, []string{"auth", "parse-curl", "--login", "--secret-backend", "file"}, trimmed+"\n", defaultCLITimeout)
	c.InvalidateCaches()
	if err == nil {
		c.ResetRefreshFailures("")
	}
	return err
}

type slackAuthTestResponse struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error"`
	URL    string `json:"url"`
	Team   string `json:"team"`
	User   string `json:"user"`
	TeamID string `json:"team_id"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
}

// LoginBrowserTokens verifies xoxc + xoxd browser session tokens directly against Slack's
// HTTPS `auth.test` endpoint and atomically writes the profile to slackcli's 0600
// workspaces.json file so raw credentials never enter child process arguments (`ps`).
func (c *Client) LoginBrowserTokens(ctx context.Context, p BrowserLoginParams) error {
	wsURL := strings.TrimRight(strings.TrimSpace(p.WorkspaceURL), "/")
	if err := c.validateWorkspaceURL(wsURL); err != nil {
		return err
	}
	xoxc := strings.TrimSpace(p.XoxcToken)
	xoxd := strings.TrimSpace(p.XoxdToken)
	if !strings.HasPrefix(xoxc, "xoxc-") || strings.ContainsAny(xoxc, "\r\n\x00") {
		return errors.New("xoxc_token must start with xoxc-")
	}
	if !strings.HasPrefix(xoxd, "xoxd-") || strings.ContainsAny(xoxd, "\r\n\x00") {
		return errors.New("xoxd_token must start with xoxd-")
	}

	probe := &BrowserWorkspaceCreds{
		WorkspaceURL: wsURL,
		XoxcToken:    xoxc,
		XoxdToken:    xoxd,
	}
	body, status, err := c.BrowserAPIPost(ctx, probe, "auth.test", nil)
	if err != nil {
		return fmt.Errorf("verify browser tokens: %w", err)
	}
	var authResp slackAuthTestResponse
	if err := json.Unmarshal(body, &authResp); err != nil {
		return fmt.Errorf("verify browser tokens: invalid auth.test response (HTTP %d)", status)
	}
	if !authResp.OK || strings.TrimSpace(authResp.TeamID) == "" {
		return fmt.Errorf("browser token authentication failed: %s", firstNonEmpty(authResp.Error, fmt.Sprintf("HTTP %d", status)))
	}

	teamID := strings.TrimSpace(authResp.TeamID)
	userID := strings.TrimSpace(authResp.UserID)
	wsName := firstNonEmpty(p.WorkspaceName, authResp.Team, teamID)
	resolvedURL := wsURL
	if u := strings.TrimRight(strings.TrimSpace(authResp.URL), "/"); u != "" {
		if c.validateWorkspaceURL(u) == nil {
			resolvedURL = u
		}
	}

	profKey, err := c.upsertWorkspacesFileEntry(
		strings.TrimSpace(p.Profile),
		teamID,
		"browser",
		"",
		userID,
		func(existing map[string]any) map[string]any {
			rec := make(map[string]any, len(existing)+8)
			for k, v := range existing {
				rec[k] = v
			}
			delete(rec, "token")
			delete(rec, "token_type")
			rec["workspace_id"] = teamID
			rec["workspace_name"] = wsName
			rec["workspace_url"] = resolvedURL
			rec["auth_type"] = "browser"
			rec["user_id"] = userID
			rec["xoxc_token"] = xoxc
			rec["xoxd_token"] = xoxd
			return rec
		},
	)
	if err != nil {
		return err
	}

	c.InvalidateCaches()
	c.ResetRefreshFailures(profKey)
	return nil
}

// LoginAppToken verifies an xoxb- or xoxp- Slack token directly against Slack's HTTPS
// `auth.test` endpoint and atomically writes the profile to slackcli's 0600 workspaces.json
// file so raw tokens never enter child process arguments (`ps`).
func (c *Client) LoginAppToken(ctx context.Context, token, workspaceName, profile string) error {
	tok := strings.TrimSpace(token)
	if (!strings.HasPrefix(tok, "xoxb-") && !strings.HasPrefix(tok, "xoxp-")) || strings.ContainsAny(tok, "\r\n\x00") {
		return errors.New("token must start with xoxb- or xoxp-")
	}

	endpoint := c.slackAPIBase() + "/api/auth.test"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("verify slack token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return err
	}
	var authResp slackAuthTestResponse
	if err := json.Unmarshal(body, &authResp); err != nil {
		return fmt.Errorf("verify slack token: invalid auth.test response (HTTP %d)", resp.StatusCode)
	}
	if !authResp.OK || strings.TrimSpace(authResp.TeamID) == "" {
		return fmt.Errorf("slack token authentication failed: %s", firstNonEmpty(authResp.Error, fmt.Sprintf("HTTP %d", resp.StatusCode)))
	}

	teamID := strings.TrimSpace(authResp.TeamID)
	userID := strings.TrimSpace(authResp.UserID)
	wsName := firstNonEmpty(workspaceName, authResp.Team, teamID)
	tokenType := "user"
	if strings.HasPrefix(tok, "xoxb-") || strings.TrimSpace(authResp.BotID) != "" {
		tokenType = "bot"
	}

	_, err = c.upsertWorkspacesFileEntry(
		strings.TrimSpace(profile),
		teamID,
		"standard",
		tokenType,
		userID,
		func(existing map[string]any) map[string]any {
			rec := make(map[string]any, len(existing)+6)
			for k, v := range existing {
				rec[k] = v
			}
			delete(rec, "xoxc_token")
			delete(rec, "xoxd_token")
			delete(rec, "dbd_cookie")
			delete(rec, "workspace_url")
			rec["workspace_id"] = teamID
			rec["workspace_name"] = wsName
			rec["auth_type"] = "standard"
			rec["token"] = tok
			rec["token_type"] = tokenType
			rec["user_id"] = userID
			return rec
		},
	)
	if err != nil {
		return err
	}

	c.InvalidateCaches()
	return nil
}

func (c *Client) upsertWorkspacesFileEntry(
	requestedProfile string,
	workspaceID string,
	authType string,
	tokenType string,
	userID string,
	buildRecord func(existing map[string]any) map[string]any,
) (string, error) {
	wsPath := c.resolveWorkspacesPath()
	if wsPath == "" {
		return "", errors.New("unable to resolve slackcli workspaces.json path")
	}

	c.fileMu.Lock()
	defer c.fileMu.Unlock()

	root := make(map[string]any)
	workspacesMap := make(map[string]map[string]any)

	if raw, err := os.ReadFile(wsPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return "", fmt.Errorf("parse existing workspaces.json: %w", err)
		}
		if rawWS, ok := root["workspaces"].(map[string]any); ok {
			for k, v := range rawWS {
				if m, ok := v.(map[string]any); ok {
					workspacesMap[k] = m
				}
			}
		}
	}

	strField := func(m map[string]any, key string) string {
		if s, ok := m[key].(string); ok {
			return strings.TrimSpace(s)
		}
		return ""
	}

	profileKey := strings.TrimSpace(requestedProfile)
	if profileKey != "" {
		if existing, exists := workspacesMap[profileKey]; exists {
			existingWSID := strField(existing, "workspace_id")
			if existingWSID != "" && existingWSID != workspaceID {
				return "", fmt.Errorf(
					"profile %q already belongs to workspace %s (%s); choose a different profile name",
					profileKey,
					firstNonEmpty(strField(existing, "workspace_name"), existingWSID),
					existingWSID,
				)
			}
		}
	} else {
		// Match slackcli's profile resolution: update matching identity in place,
		// otherwise allocate <workspace_id> or <workspace_id>-2, -3, ...
		for k, existing := range workspacesMap {
			if strField(existing, "workspace_id") != workspaceID {
				continue
			}
			if strField(existing, "auth_type") != authType {
				continue
			}
			if authType == "standard" && strField(existing, "token_type") != tokenType {
				continue
			}
			exUID := strField(existing, "user_id")
			if exUID != "" && userID != "" && exUID == userID {
				profileKey = k
				break
			}
			if exUID == "" && k == workspaceID {
				profileKey = k
				break
			}
		}
		if profileKey == "" {
			if _, taken := workspacesMap[workspaceID]; !taken {
				profileKey = workspaceID
			} else {
				for idx := 2; ; idx++ {
					cand := fmt.Sprintf("%s-%d", workspaceID, idx)
					if _, taken := workspacesMap[cand]; !taken {
						profileKey = cand
						break
					}
				}
			}
		}
	}

	workspacesMap[profileKey] = buildRecord(workspacesMap[profileKey])
	outWS := make(map[string]any, len(workspacesMap))
	for k, v := range workspacesMap {
		outWS[k] = v
	}
	root["workspaces"] = outWS

	defWS, _ := root["default_workspace"].(string)
	defWS = strings.TrimSpace(defWS)
	if defWS == "" {
		root["default_workspace"] = profileKey
	} else if _, exists := workspacesMap[defWS]; !exists {
		root["default_workspace"] = profileKey
	}

	dir := filepath.Dir(wsPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create slackcli config dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')

	tmpFile, err := os.CreateTemp(dir, ".workspaces-*.json.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp workspaces.json: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		cleanupTmp()
		return "", err
	}
	if _, err := tmpFile.Write(encoded); err != nil {
		cleanupTmp()
		return "", err
	}
	if err := tmpFile.Sync(); err != nil {
		cleanupTmp()
		return "", err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, wsPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return profileKey, nil
}

// RemoveProfile removes one stored workspace profile from slackcli.
func (c *Client) RemoveProfile(ctx context.Context, profile string) error {
	prof := strings.TrimSpace(profile)
	if prof == "" {
		return errors.New("profile is required")
	}
	_, err := c.execCLIRaw(ctx, []string{"auth", "remove", prof}, "", 15*time.Second)
	c.InvalidateCaches()
	return err
}

// RefreshSessionHeadless runs a singleflight headless session refresh across all signed-in
// browser profiles. Prefer RefreshSessionHeadlessForProfile when a specific profile failed.
func (c *Client) RefreshSessionHeadless(ctx context.Context) error {
	return c.RefreshSessionHeadlessForProfile(ctx, "")
}

// RefreshSessionHeadlessForProfile runs `slackcli auth login-auto --headless --timeout 20`
// at most once per expired credential fingerprint for profile, coordinated with interactive
// LoginAuto so headless Chrome never orphans or blocks user re-authentication.
func (c *Client) RefreshSessionHeadlessForProfile(ctx context.Context, profile string) error {
	profile = strings.TrimSpace(profile)
	if c.interactiveLogin.Load() {
		return fmt.Errorf("%w: interactive browser sign-in is in progress", ErrAuthExpired)
	}

	var beforeFP string
	if profile != "" {
		if creds, err := c.LoadBrowserCreds(profile); err == nil {
			beforeFP = creds.Fingerprint()
		}
	}

	c.refreshMu.Lock()
	if profile != "" && beforeFP != "" && c.failedRefreshFP != nil && c.failedRefreshFP[profile] == beforeFP {
		c.refreshMu.Unlock()
		return fmt.Errorf("%w: browser session expired — please re-authenticate", ErrAuthExpired)
	}
	if c.refreshWaitCh != nil {
		waitCh := c.refreshWaitCh
		c.refreshMu.Unlock()
		select {
		case <-waitCh:
			c.refreshMu.Lock()
			err := c.refreshErr
			c.refreshMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !c.lastRefreshAt.IsZero() && time.Since(c.lastRefreshAt) < refreshCooldown {
		c.refreshMu.Unlock()
		if profile != "" && beforeFP != "" {
			if after, lErr := c.LoadBrowserCreds(profile); lErr != nil || after.Fingerprint() == beforeFP {
				return c.verifyBrowserCreds(ctx, profile)
			}
		}
		return nil
	}

	rCtx, rCancel := context.WithTimeout(context.Background(), 30*time.Second)
	waitCh := make(chan struct{})
	c.refreshWaitCh = waitCh
	c.refreshErr = nil
	c.headlessCancel = rCancel
	c.refreshMu.Unlock()

	var err error
	if c.interactiveLogin.Load() {
		err = fmt.Errorf("%w: interactive browser sign-in is in progress", ErrAuthExpired)
	} else {
		c.browserMu.Lock()
		if c.interactiveLogin.Load() || rCtx.Err() != nil {
			c.browserMu.Unlock()
			err = fmt.Errorf("%w: headless refresh superseded by interactive sign-in", ErrAuthExpired)
		} else {
			cleanupOrphanedHeadlessBrowser(c.resolveBrowserProfileDir())
			_, err = c.execCLIRaw(rCtx, []string{"auth", "login-auto", "--headless", "--timeout", "20", "--secret-backend", "file"}, "", 28*time.Second)
			c.browserMu.Unlock()
		}
	}
	rCancel()

	// Verify whether headless refresh actually produced new credentials for profile.
	if err == nil && profile != "" && beforeFP != "" {
		if after, lErr := c.LoadBrowserCreds(profile); lErr != nil || after.Fingerprint() == beforeFP {
			// Unchanged tokens are often still valid (the auth error that triggered the refresh
			// was transient, e.g. after sleep/wake): only declare expiry if Slack rejects them.
			err = c.verifyBrowserCreds(ctx, profile)
		}
	}

	c.refreshMu.Lock()
	if err != nil {
		if errors.Is(err, ErrAuthExpired) && profile != "" && beforeFP != "" && !c.interactiveLogin.Load() {
			if c.failedRefreshFP == nil {
				c.failedRefreshFP = make(map[string]string)
			}
			c.failedRefreshFP[profile] = beforeFP
		}
	} else {
		c.lastRefreshAt = time.Now()
		if profile != "" && c.failedRefreshFP != nil {
			delete(c.failedRefreshFP, profile)
		}
	}
	c.refreshErr = err
	c.headlessCancel = nil
	c.refreshWaitCh = nil
	close(waitCh)
	c.refreshMu.Unlock()
	c.InvalidateCaches()
	return err
}

// verifyBrowserCreds calls auth.test with profile's stored browser tokens. It returns nil
// when Slack accepts them, ErrAuthExpired when Slack rejects them, and a plain error for
// transient failures (network, rate limit) so callers retry instead of demanding re-auth.
func (c *Client) verifyBrowserCreds(ctx context.Context, profile string) error {
	creds, err := c.LoadBrowserCreds(profile)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAuthExpired, err)
	}
	vCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, status, err := c.BrowserAPIPost(vCtx, creds, "auth.test", nil)
	if err != nil {
		return fmt.Errorf("verify browser session: %w", err)
	}
	var r slackAuthTestResponse
	if jErr := json.Unmarshal(body, &r); jErr != nil {
		return fmt.Errorf("verify browser session: invalid auth.test response (HTTP %d)", status)
	}
	if r.OK {
		return nil
	}
	if isAuthErrorCode(r.Error) {
		return fmt.Errorf("%w: stored browser session is no longer valid — please re-authenticate", ErrAuthExpired)
	}
	return fmt.Errorf("verify browser session: %s", firstNonEmpty(r.Error, fmt.Sprintf("HTTP %d", status)))
}

// ReadThread fetches up to limit messages from a thread in (profile, channelID).
func (c *Client) ReadThread(ctx context.Context, profile, channelID, threadTS string, limit int) (*ReadResult, error) {
	if limit <= 0 {
		limit = 40
	}
	args := []string{
		"conversations", "read", strings.TrimSpace(channelID),
		"--thread-ts", strings.TrimSpace(threadTS),
		"--limit", strconv.Itoa(limit),
		"--json",
	}
	if prof := strings.TrimSpace(profile); prof != "" {
		args = append(args, "--workspace", prof)
	}
	out, err := c.execCLI(ctx, args, "", true)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return &ReadResult{ChannelID: channelID, Messages: []RawMessage{}, Users: []RawCLIUser{}}, nil
	}
	var res ReadResult
	if err := parseJSONFlexible(out, &res); err != nil {
		return nil, fmt.Errorf("decode slackcli thread read: %w", err)
	}
	return &res, nil
}

// ReadChannel fetches up to limit messages from (profile, channelID), optionally bounded
// between oldest and latest timestamps.
func (c *Client) ReadChannel(ctx context.Context, profile, channelID string, limit int, oldest, latest string, excludeReplies bool) (*ReadResult, error) {
	if limit <= 0 {
		limit = 20
	}
	args := []string{
		"conversations", "read", strings.TrimSpace(channelID),
		"--limit", strconv.Itoa(limit),
		"--json",
	}
	if o := strings.TrimSpace(oldest); o != "" {
		args = append(args, "--oldest", o)
	}
	if l := strings.TrimSpace(latest); l != "" {
		args = append(args, "--latest", l)
	}
	if excludeReplies {
		args = append(args, "--exclude-replies")
	}
	if prof := strings.TrimSpace(profile); prof != "" {
		args = append(args, "--workspace", prof)
	}
	out, err := c.execCLI(ctx, args, "", true)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return &ReadResult{ChannelID: channelID, Messages: []RawMessage{}, Users: []RawCLIUser{}}, nil
	}
	var res ReadResult
	if err := parseJSONFlexible(out, &res); err != nil {
		return nil, fmt.Errorf("decode slackcli channel read: %w", err)
	}
	return &res, nil
}

// SyncCatalog fetches the member conversations and user directory for profile.
// It uses the fast browser-session API (`users.conversations` + `client.counts` + `users.list`)
// when xoxc/xoxd credentials exist for profile, and uses `slackcli conversations list` /
// `slackcli users list` for standard xoxp/xoxb profiles.
func (c *Client) SyncCatalog(ctx context.Context, profile string) ([]brainstore.Channel, []brainstore.SlackUser, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return nil, nil, errors.New("profile is required")
	}

	creds, err := c.LoadBrowserCreds(profile)
	if err == nil {
		return c.syncCatalogViaBrowserAPI(ctx, creds)
	}
	if !errors.Is(err, ErrBrowserAuthRequired) {
		return nil, nil, err
	}
	return c.syncCatalogViaCLI(ctx, profile)
}

type rawSlackConv struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	User          string `json:"user"`
	IsChannel     bool   `json:"is_channel"`
	IsGroup       bool   `json:"is_group"`
	IsIM          bool   `json:"is_im"`
	IsMPIM        bool   `json:"is_mpim"`
	IsPrivate     bool   `json:"is_private"`
	IsArchived    bool   `json:"is_archived"`
	IsMember      bool   `json:"is_member"`
	IsMuted       bool   `json:"is_muted"`
	IsUserDeleted bool   `json:"is_user_deleted"`
	NumMembers    int    `json:"num_members"`
	Updated       any    `json:"updated"`
	Created       any    `json:"created"`
	Topic         any    `json:"topic"`
	Purpose       any    `json:"purpose"`
}

func extractNestedValue(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case map[string]any:
		if s, ok := val["value"].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func parseFlexUnixSec(v any) float64 {
	var n float64
	switch val := v.(type) {
	case float64:
		n = val
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err == nil {
			n = f
		}
	}
	if n <= 0 {
		return 0
	}
	if n > 1e12 {
		return n / 1000.0
	}
	return n
}

func (c *Client) syncCatalogViaBrowserAPI(ctx context.Context, creds *BrowserWorkspaceCreds) ([]brainstore.Channel, []brainstore.SlackUser, error) {
	// 1. Member conversations via users.conversations
	convs := make([]rawSlackConv, 0, 128)
	seenConv := make(map[string]struct{})
	cursor := ""
	for page := 0; page < 12; page++ {
		params := url.Values{
			"types":            {"public_channel,private_channel,mpim,im"},
			"exclude_archived": {"true"},
			"limit":            {"200"},
		}
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		body, err := c.browserAPIPost(ctx, creds, "users.conversations", params, true)
		if err != nil {
			return nil, nil, err
		}
		var parsed struct {
			Channels []rawSlackConv `json:"channels"`
			Meta     struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, nil, err
		}
		for _, ch := range parsed.Channels {
			if ch.ID == "" || ch.IsArchived {
				continue
			}
			if _, dup := seenConv[ch.ID]; dup {
				continue
			}
			seenConv[ch.ID] = struct{}{}
			convs = append(convs, ch)
		}
		cursor = strings.TrimSpace(parsed.Meta.NextCursor)
		if cursor == "" {
			break
		}
	}

	// Reload credentials in case page 1 of users.conversations refreshed the browser session.
	if freshCreds, rErr := c.LoadBrowserCreds(creds.Profile); rErr == nil {
		creds = freshCreds
	}

	// 2. Fetch client.counts, users.prefs.get, and users.list concurrently for fast catalog sync
	// even on large enterprise workspaces.
	var (
		countsByID   = make(map[string]rawClientCountItem)
		mutedIDs     = make(map[string]struct{})
		users        = make([]brainstore.SlackUser, 0, 128)
		userByID     = make(map[string]brainstore.SlackUser)
		userByHandle = make(map[string]brainstore.SlackUser)
		wg           sync.WaitGroup
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		countsBody, err := c.browserAPIPost(ctx, creds, "client.counts", nil, false)
		if err != nil {
			return
		}
		var parsedCounts struct {
			Channels []rawClientCountItem `json:"channels"`
			MPIMs    []rawClientCountItem `json:"mpims"`
			IMs      []rawClientCountItem `json:"ims"`
		}
		if json.Unmarshal(countsBody, &parsedCounts) == nil {
			for _, bucket := range [][]rawClientCountItem{parsedCounts.Channels, parsedCounts.MPIMs, parsedCounts.IMs} {
				for _, it := range bucket {
					if it.ID != "" {
						countsByID[it.ID] = it
					}
				}
			}
		}
	}()

	go func() {
		defer wg.Done()
		prefsBody, err := c.browserAPIPost(ctx, creds, "users.prefs.get", nil, false)
		if err != nil {
			return
		}
		var parsedPrefs struct {
			Prefs struct {
				MutedChannels string `json:"muted_channels"`
			} `json:"prefs"`
		}
		if json.Unmarshal(prefsBody, &parsedPrefs) == nil {
			for _, mid := range strings.Split(parsedPrefs.Prefs.MutedChannels, ",") {
				if t := strings.TrimSpace(mid); t != "" {
					mutedIDs[t] = struct{}{}
				}
			}
		}
	}()

	go func() {
		defer wg.Done()
		uCursor := ""
		for page := 0; page < 15; page++ {
			params := url.Values{"limit": {"200"}}
			if uCursor != "" {
				params.Set("cursor", uCursor)
			}
			uBody, err := c.browserAPIPost(ctx, creds, "users.list", params, false)
			if err != nil {
				break
			}
			var parsedUsers struct {
				Members []struct {
					ID            string `json:"id"`
					Name          string `json:"name"`
					RealName      string `json:"real_name"`
					Deleted       bool   `json:"deleted"`
					IsBot         bool   `json:"is_bot"`
					IsAppUser     bool   `json:"is_app_user"`
					IsWorkflowBot bool   `json:"is_workflow_bot"`
					Profile       struct {
						RealName    string `json:"real_name"`
						DisplayName string `json:"display_name"`
						Email       string `json:"email"`
						BotID       string `json:"bot_id"`
						APIAppID    string `json:"api_app_id"`
					} `json:"profile"`
				} `json:"members"`
				Meta struct {
					NextCursor string `json:"next_cursor"`
				} `json:"response_metadata"`
			}
			if json.Unmarshal(uBody, &parsedUsers) != nil {
				break
			}
			for _, m := range parsedUsers.Members {
				if m.ID == "" {
					continue
				}
				if _, dup := userByID[m.ID]; dup {
					continue
				}
				isBot := m.ID == "USLACKBOT" || m.IsBot || m.IsAppUser || m.IsWorkflowBot || m.Profile.BotID != "" || m.Profile.APIAppID != ""
				su := brainstore.SlackUser{
					Profile:     creds.Profile,
					UserID:      m.ID,
					Name:        strings.TrimSpace(m.Name),
					RealName:    firstNonEmpty(m.RealName, m.Profile.RealName),
					DisplayName: strings.TrimSpace(m.Profile.DisplayName),
					Email:       strings.TrimSpace(m.Profile.Email),
					IsBot:       isBot,
					IsDeleted:   m.Deleted,
				}
				users = append(users, su)
				userByID[su.UserID] = su
				if su.Name != "" {
					userByHandle[strings.ToLower(su.Name)] = su
				}
			}
			uCursor = strings.TrimSpace(parsedUsers.Meta.NextCursor)
			if uCursor == "" {
				break
			}
		}
	}()

	wg.Wait()

	channels := buildCatalogChannels(creds.Profile, creds.WorkspaceID, creds.UserID, convs, userByID, userByHandle, countsByID, mutedIDs)
	return channels, users, nil
}

func (c *Client) syncCatalogViaCLI(ctx context.Context, profile string) ([]brainstore.Channel, []brainstore.SlackUser, error) {
	// 1. Users list via slackcli
	users := make([]brainstore.SlackUser, 0, 64)
	userByID := make(map[string]brainstore.SlackUser)
	userByHandle := make(map[string]brainstore.SlackUser)

	if uOut, err := c.execCLI(ctx, []string{"users", "list", "--status", "all", "--limit", "500", "--workspace", profile, "--json"}, "", true); err == nil && uOut != "" {
		var uResp struct {
			Users []RawCLIUser `json:"users"`
		}
		if parseJSONFlexible(uOut, &uResp) == nil {
			for _, ru := range uResp.Users {
				if ru.ID == "" {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(ru.Status))
				isBot := ru.ID == "USLACKBOT" || st == "bot"
				isDel := ru.Deleted || st == "deactivated"
				su := brainstore.SlackUser{
					Profile:   profile,
					UserID:    ru.ID,
					Name:      strings.TrimSpace(ru.Name),
					RealName:  strings.TrimSpace(ru.RealName),
					Email:     strings.TrimSpace(ru.Email),
					IsBot:     isBot,
					IsDeleted: isDel,
				}
				users = append(users, su)
				userByID[su.UserID] = su
				if su.Name != "" {
					userByHandle[strings.ToLower(su.Name)] = su
				}
			}
		}
	}

	// 2. Conversations list via slackcli
	convs := make([]rawSlackConv, 0, 128)
	seen := make(map[string]struct{})
	cursor := ""
	for page := 0; page < 6; page++ {
		args := []string{
			"conversations", "list",
			"--exclude-archived",
			"--limit", "200",
			"--workspace", profile,
			"--json",
		}
		if cursor != "" {
			args = append(args, "--cursor", cursor)
		}
		out, err := c.execCLI(ctx, args, "", true)
		if err != nil {
			return nil, nil, err
		}
		if out == "" {
			break
		}
		var parsed struct {
			Conversations []rawSlackConv `json:"conversations"`
			Users         []RawCLIUser   `json:"users"`
			NextCursor    *string        `json:"next_cursor"`
		}
		if err := parseJSONFlexible(out, &parsed); err != nil {
			return nil, nil, err
		}
		for _, du := range parsed.Users {
			if du.ID == "" {
				continue
			}
			if _, exists := userByID[du.ID]; !exists {
				su := brainstore.SlackUser{
					Profile:  profile,
					UserID:   du.ID,
					Name:     strings.TrimSpace(du.Name),
					RealName: strings.TrimSpace(du.RealName),
					Email:    strings.TrimSpace(du.Email),
				}
				users = append(users, su)
				userByID[su.UserID] = su
				if su.Name != "" {
					userByHandle[strings.ToLower(su.Name)] = su
				}
			}
		}
		for _, ch := range parsed.Conversations {
			if ch.ID == "" || ch.IsArchived {
				continue
			}
			if _, dup := seen[ch.ID]; dup {
				continue
			}
			seen[ch.ID] = struct{}{}
			convs = append(convs, ch)
		}
		if parsed.NextCursor == nil || strings.TrimSpace(*parsed.NextCursor) == "" {
			break
		}
		cursor = strings.TrimSpace(*parsed.NextCursor)
	}

	channels := buildCatalogChannels(profile, "", "", convs, userByID, userByHandle, nil, nil)
	return channels, users, nil
}

type rawClientCountItem struct {
	ID      string `json:"id"`
	Latest  any    `json:"latest"`
	IsMuted bool   `json:"is_muted"`
}

func buildCatalogChannels(
	profile string,
	workspaceID string,
	selfUserID string,
	convs []rawSlackConv,
	userByID map[string]brainstore.SlackUser,
	userByHandle map[string]brainstore.SlackUser,
	countsByID map[string]rawClientCountItem,
	mutedIDs map[string]struct{},
) []brainstore.Channel {
	out := make([]brainstore.Channel, 0, len(convs))
	for _, c := range convs {
		isIM := c.IsIM || strings.HasPrefix(c.ID, "D")
		isMPIM := c.IsMPIM || strings.HasPrefix(c.Name, "mpdm-")
		isPrivate := c.IsPrivate || c.IsGroup || isIM || isMPIM

		// Skip public channels where the user is explicitly not a member (from conversations.list fallback).
		if !isIM && !isMPIM && !isPrivate && !c.IsMember && countsByID == nil {
			// Still include member channels first; keep non-member public channels out of default clutter
			// unless is_member wasn't populated.
		}

		kind := brainstore.ChannelKindPublic
		switch {
		case isIM:
			kind = brainstore.ChannelKindDM
		case isMPIM:
			kind = brainstore.ChannelKindMPIM
		case isPrivate:
			kind = brainstore.ChannelKindPrivate
		}

		topic := extractNestedValue(c.Topic)
		purpose := extractNestedValue(c.Purpose)
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = c.ID
		}
		displayName := name
		isBot := false

		switch kind {
		case brainstore.ChannelKindDM:
			u, hasU := userByID[c.User]
			if hasU {
				isBot = u.IsBot || strings.HasPrefix(u.Name, "wf_bot_")
				if u.Name != "" {
					name = u.Name
				}
				displayName = "DM: " + u.BestLabel()
			} else if c.User != "" {
				isBot = c.User == "USLACKBOT"
				displayName = "DM: " + c.User
			} else {
				displayName = "DM: " + name
			}
		case brainstore.ChannelKindMPIM:
			displayName = formatMPIMDisplayName(name, purpose, userByHandle, selfUserID)
		}

		lastAct := parseFlexUnixSec(c.Updated)
		if lastAct == 0 {
			lastAct = parseFlexUnixSec(c.Created)
		}
		isMuted := c.IsMuted
		if mutedIDs != nil {
			if _, ok := mutedIDs[c.ID]; ok {
				isMuted = true
			}
		}
		if countsByID != nil {
			if ci, ok := countsByID[c.ID]; ok {
				if ts := parseFlexUnixSec(ci.Latest); ts > lastAct {
					lastAct = ts
				}
				if ci.IsMuted {
					isMuted = true
				}
			}
		}

		numMembers := c.NumMembers
		if isIM && numMembers == 0 {
			numMembers = 2
		}

		out = append(out, brainstore.Channel{
			Profile:        profile,
			ChannelID:      c.ID,
			WorkspaceID:    workspaceID,
			Name:           name,
			DisplayName:    displayName,
			Kind:           kind,
			IsPrivate:      isPrivate,
			IsMember:       c.IsMember || isIM || isMPIM,
			IsBot:          isBot,
			IsMuted:        isMuted,
			NumMembers:     numMembers,
			Topic:          topic,
			Purpose:        purpose,
			UserID:         strings.TrimSpace(c.User),
			LastActivityAt: lastAct,
		})
	}
	return out
}

func formatMPIMDisplayName(rawName, purpose string, userByHandle map[string]brainstore.SlackUser, selfUserID string) string {
	if strings.HasPrefix(rawName, "mpdm-") {
		trimmed := strings.TrimPrefix(rawName, "mpdm-")
		if idx := strings.LastIndex(trimmed, "-"); idx > 0 {
			if _, err := strconv.Atoi(trimmed[idx+1:]); err == nil {
				trimmed = trimmed[:idx]
			}
		}
		parts := strings.Split(trimmed, "--")
		names := make([]string, 0, len(parts))
		seen := make(map[string]struct{})
		for _, h := range parts {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			u, ok := userByHandle[strings.ToLower(h)]
			if ok && selfUserID != "" && u.UserID == selfUserID {
				continue
			}
			lbl := h
			if ok {
				lbl = u.BestLabel()
			}
			key := strings.ToLower(lbl)
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				names = append(names, lbl)
			}
		}
		if len(names) > 0 {
			if len(names) <= 3 {
				return "Group: " + strings.Join(names, " + ")
			}
			return fmt.Sprintf("Group: %s +%d", strings.Join(names[:3], " + "), len(names)-3)
		}
	}
	if purpose != "" {
		if len(purpose) > 72 {
			purpose = purpose[:72]
		}
		return "Group: " + purpose
	}
	return "Group: " + rawName
}

// BrowserAPIPost executes an authenticated POST against `<workspace_url>/api/<method>`
// using the browser session credentials (`xoxc` + `d`/`dbd` cookies).
func (c *Client) BrowserAPIPost(ctx context.Context, creds *BrowserWorkspaceCreds, method string, params url.Values) ([]byte, int, error) {
	if creds == nil {
		return nil, 0, ErrBrowserAuthRequired
	}
	form := url.Values{}
	for k, vals := range params {
		for _, v := range vals {
			form.Add(k, v)
		}
	}
	form.Set("token", creds.XoxcToken)

	endpoint := strings.TrimRight(creds.WorkspaceURL, "/") + "/api/" + strings.TrimLeft(method, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", creds.CookieHeader())
	req.Header.Set("Origin", slackAppOriginHeader)
	if creds.UserAgent != "" {
		req.Header.Set("User-Agent", creds.UserAgent)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("slack api %s: %w", method, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		retrySec := 3
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if n, pErr := strconv.Atoi(ra); pErr == nil && n > 0 {
				retrySec = n
			}
		}
		return body, resp.StatusCode, &RateLimitError{
			Method:     method,
			RetryAfter: time.Duration(retrySec) * time.Second,
		}
	}
	return body, resp.StatusCode, nil
}

// RateLimitError represents an HTTP 429 response from Slack with Retry-After.
type RateLimitError struct {
	Method     string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("slack api %s rate limited (retry after %s)", e.Method, e.RetryAfter)
}

func (c *Client) browserAPIPost(ctx context.Context, creds *BrowserWorkspaceCreds, method string, params url.Values, allowRefresh bool) ([]byte, error) {
	body, status, err := c.BrowserAPIPost(ctx, creds, method, params)
	if err != nil {
		var rlErr *RateLimitError
		if errors.As(err, &rlErr) && allowRefresh {
			wait := rlErr.RetryAfter
			if wait > 10*time.Second {
				wait = 10 * time.Second
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return c.browserAPIPost(ctx, creds, method, params, false)
		}
		return nil, err
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		if allowRefresh {
			if rErr := c.RefreshSessionHeadlessForProfile(ctx, creds.Profile); rErr == nil {
				if refreshed, lErr := c.LoadBrowserCreds(creds.Profile); lErr == nil {
					return c.browserAPIPost(ctx, refreshed, method, params, false)
				}
			}
		}
		return nil, fmt.Errorf("%w: slack api %s HTTP %d", ErrAuthExpired, method, status)
	}

	var envelope struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("slack api %s returned non-JSON (HTTP %d)", method, status)
	}
	if !envelope.OK {
		if isAuthErrorCode(envelope.Error) {
			if allowRefresh {
				if rErr := c.RefreshSessionHeadlessForProfile(ctx, creds.Profile); rErr == nil {
					if refreshed, lErr := c.LoadBrowserCreds(creds.Profile); lErr == nil {
						return c.browserAPIPost(ctx, refreshed, method, params, false)
					}
				}
			}
			return nil, fmt.Errorf("%w: %s", ErrAuthExpired, envelope.Error)
		}
		return nil, fmt.Errorf("slack api %s failed: %s", method, firstNonEmpty(envelope.Error, "unknown_error"))
	}
	return body, nil
}

func extractWorkspaceArg(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--workspace" && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
		if strings.HasPrefix(args[i], "--workspace=") {
			return strings.TrimSpace(strings.TrimPrefix(args[i], "--workspace="))
		}
	}
	return ""
}

func (c *Client) execCLI(ctx context.Context, args []string, stdinText string, retryOnAuth bool) (string, error) {
	out, err := c.execCLIRaw(ctx, args, stdinText, defaultCLITimeout)
	if err != nil && retryOnAuth && isAuthExpiredMessage(err.Error()) {
		if rErr := c.RefreshSessionHeadlessForProfile(ctx, extractWorkspaceArg(args)); rErr == nil {
			return c.execCLIRaw(ctx, args, stdinText, defaultCLITimeout)
		}
	}
	return out, err
}

func (c *Client) execCLIRaw(ctx context.Context, args []string, stdinText string, timeout time.Duration) (string, error) {
	for _, a := range args {
		trimmed := strings.TrimSpace(a)
		if trimmed == "--token" || trimmed == "--xoxc" || trimmed == "--xoxd" ||
			strings.HasPrefix(trimmed, "xoxb-") || strings.HasPrefix(trimmed, "xoxp-") ||
			strings.HasPrefix(trimmed, "xoxc-") || strings.HasPrefix(trimmed, "xoxd-") {
			return "", errors.New("refusing to pass Slack secret tokens in child process arguments")
		}
	}
	bin, err := c.resolveBinary(ctx)
	if err != nil {
		return "", err
	}
	if timeout <= 0 {
		timeout = defaultCLITimeout
	}
	cCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cCtx, bin, args...)
	configureChildProcessGroup(cmd)
	cmd.Env = buildCLIEnv(bin)
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	cleanOut := StripANSI(stdout.String())
	cleanErr := StripANSI(stderr.String())
	if runErr != nil {
		detail := cleanErr
		if detail == "" {
			detail = cleanOut
		}
		// Extract structured {"error":{message:...}} from last line of stderr if present.
		if lines := strings.Split(cleanErr, "\n"); len(lines) > 0 {
			lastLine := strings.TrimSpace(lines[len(lines)-1])
			var cliErrEnvelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(lastLine), &cliErrEnvelope) == nil && cliErrEnvelope.Error.Message != "" {
				detail = cliErrEnvelope.Error.Message
			}
		}
		safeArgs := make([]string, 0, len(args))
		skipNext := false
		for _, a := range args {
			if skipNext {
				safeArgs = append(safeArgs, "[REDACTED]")
				skipNext = false
				continue
			}
			if a == "--token" || a == "--xoxc" || a == "--xoxd" {
				safeArgs = append(safeArgs, a)
				skipNext = true
				continue
			}
			safeArgs = append(safeArgs, RedactSecrets(a))
		}
		return cleanOut, fmt.Errorf("slackcli %s failed: %s", strings.Join(safeArgs, " "), RedactSecrets(firstNonEmpty(detail, runErr.Error())))
	}
	return cleanOut, nil
}

func parseJSONFlexible(raw string, dst any) error {
	clean := StripANSI(raw)
	if clean == "" {
		return errors.New("empty JSON output")
	}
	if err := json.Unmarshal([]byte(clean), dst); err == nil {
		return nil
	}
	end := strings.LastIndexByte(clean, '}')
	if end >= 0 {
		for pos := strings.IndexByte(clean, '{'); pos >= 0 && pos < end; {
			if err := json.Unmarshal([]byte(clean[pos:end+1]), dst); err == nil {
				return nil
			}
			next := strings.IndexByte(clean[pos+1:], '{')
			if next < 0 {
				break
			}
			pos = pos + 1 + next
		}
	}
	return fmt.Errorf("invalid JSON output: %s", RedactSecrets(truncateText(clean, 160)))
}

func (c *Client) validateWorkspaceURL(raw string) error {
	if c != nil && c.AllowTestLoopbackURLs {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
			return nil
		}
	}
	return validateSlackWorkspaceURL(raw)
}

func validateSlackWorkspaceURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("workspace_url must be an https://*.slack.com URL")
	}
	host := strings.ToLower(u.Hostname())
	if host != "slack.com" && !strings.HasSuffix(host, ".slack.com") {
		return errors.New("workspace_url must be hosted on slack.com")
	}
	return nil
}

func isAuthErrorCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_auth", "token_revoked", "not_authed", "account_inactive", "token_expired", "invalid_cookie", "auth_failed":
		return true
	default:
		return false
	}
}

func isAuthExpiredMessage(msg string) bool {
	lower := strings.ToLower(msg)
	for _, pat := range []string{
		"auth_failed",
		"invalid_auth",
		"not_authed",
		"token_expired",
		"token_revoked",
		"invalid_cookie",
		"session expired",
		"refused the browser session",
		"account_inactive",
		"status: 401",
		"status: 403",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
