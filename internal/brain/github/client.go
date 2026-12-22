package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
)

var (
	ErrNoGitHubCredentials = errors.New("no GitHub credentials found (configure GITHUB_TOKEN in Credentials or run `gh auth login`)")
	ghTokenPattern         = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{12,})`)
)

// RedactSecrets masks GitHub Personal Access Tokens and OAuth tokens in error strings.
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	return ghTokenPattern.ReplaceAllString(s, "[REDACTED_GITHUB_TOKEN]")
}

// CLIInfo reports local `gh` CLI availability and authentication state.
type CLIInfo struct {
	Installed  bool   `json:"installed"`
	BinaryPath string `json:"binary_path,omitempty"`
	Version    string `json:"version,omitempty"`
	LoggedIn   bool   `json:"logged_in"`
}

// GitHubUser represents the authenticated GitHub account or event actor.
type GitHubUser struct {
	ID      int64  `json:"id"`
	Login   string `json:"login"`
	Name    string `json:"name,omitempty"`
	HTMLURL string `json:"html_url,omitempty"`
	Type    string `json:"type,omitempty"` // "User" | "Bot"
}

// Notification represents one item from GET /notifications.
type Notification struct {
	ID         string    `json:"id"`
	Unread     bool      `json:"unread"`
	Reason     string    `json:"reason"`
	UpdatedAt  time.Time `json:"updated_at"`
	Repository struct {
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
	} `json:"repository"`
	Subject struct {
		Title            string `json:"title"`
		URL              string `json:"url"`
		LatestCommentURL string `json:"latest_comment_url"`
		Type             string `json:"type"` // "PullRequest" | "Issue" | "CheckSuite" | "Release" | "Commit"
	} `json:"subject"`
}

// SearchIssueItem represents one PR or Issue from GET /search/issues.
type SearchIssueItem struct {
	Number        int        `json:"number"`
	Title         string     `json:"title"`
	State         string     `json:"state"`
	Draft         bool       `json:"draft"`
	Body          string     `json:"body"`
	HTMLURL       string     `json:"html_url"`
	RepositoryURL string     `json:"repository_url"`
	User          GitHubUser `json:"user"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	PullRequest   *struct {
		HTMLURL string `json:"html_url"`
	} `json:"pull_request,omitempty"`
}

// PullRequestRepoRef identifies the repository owning a PR head or base ref.
// On GitHub, Head.Repo is nil when the contributor's fork repository was deleted,
// while refs/pull/<number>/head on the base repository still retains the PR commits.
type PullRequestRepoRef struct {
	FullName string `json:"full_name"`
	CloneURL string `json:"clone_url"`
	HTMLURL  string `json:"html_url"`
}

// PullRequestTeam represents a requested review team on a Pull Request.
type PullRequestTeam struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// PullRequest represents GET /repos/{owner}/{repo}/pulls/{number}.
type PullRequest struct {
	Number             int               `json:"number"`
	Title              string            `json:"title"`
	Body               string            `json:"body"`
	State              string            `json:"state"` // "open" | "closed"
	Draft              bool              `json:"draft"`
	Merged             bool              `json:"merged"`
	MergedAt           *time.Time        `json:"merged_at,omitempty"`
	HTMLURL            string            `json:"html_url"`
	User               GitHubUser        `json:"user"`
	RequestedReviewers []GitHubUser      `json:"requested_reviewers,omitempty"`
	RequestedTeams     []PullRequestTeam `json:"requested_teams,omitempty"`
	CreatedAt          time.Time         `json:"created_at"`
	UpdatedAt          time.Time         `json:"updated_at"`
	Head               struct {
		Ref  string              `json:"ref"`
		SHA  string              `json:"sha"`
		Repo *PullRequestRepoRef `json:"repo,omitempty"`
	} `json:"head"`
	Base struct {
		Ref  string              `json:"ref"`
		SHA  string              `json:"sha"`
		Repo *PullRequestRepoRef `json:"repo,omitempty"`
	} `json:"base"`
}

// Issue represents GET /repos/{owner}/{repo}/issues/{number}.
type Issue struct {
	Number      int        `json:"number"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	State       string     `json:"state"`
	HTMLURL     string     `json:"html_url"`
	User        GitHubUser `json:"user"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	PullRequest *struct {
		HTMLURL string `json:"html_url"`
	} `json:"pull_request,omitempty"`
}

// IssueComment represents GET /repos/{owner}/{repo}/issues/{number}/comments
// (or the created comment returned by PostComment, including inline PR review comment replies).
type IssueComment struct {
	ID              int64      `json:"id"`
	Body            string     `json:"body"`
	HTMLURL         string     `json:"html_url"`
	User            GitHubUser `json:"user"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	IsReviewComment bool       `json:"is_review_comment,omitempty"`
	InReplyToID     int64      `json:"in_reply_to_id,omitempty"`
	Path            string     `json:"path,omitempty"`
	Line            int        `json:"line,omitempty"`
	DiffHunk        string     `json:"diff_hunk,omitempty"`
}

// PullReview represents GET /repos/{owner}/{repo}/pulls/{number}/reviews.
type PullReview struct {
	ID          int64      `json:"id"`
	Body        string     `json:"body"`
	State       string     `json:"state"` // "APPROVED" | "CHANGES_REQUESTED" | "COMMENTED" | "DISMISSED"
	HTMLURL     string     `json:"html_url"`
	User        GitHubUser `json:"user"`
	SubmittedAt time.Time  `json:"submitted_at"`
}

// PullReviewComment represents GET /repos/{owner}/{repo}/pulls/{number}/comments.
type PullReviewComment struct {
	ID           int64      `json:"id"`
	InReplyToID  int64      `json:"in_reply_to_id,omitempty"`
	Path         string     `json:"path"`
	Line         int        `json:"line,omitempty"`
	OriginalLine int        `json:"original_line,omitempty"`
	DiffHunk     string     `json:"diff_hunk,omitempty"`
	Body         string     `json:"body"`
	HTMLURL      string     `json:"html_url"`
	User         GitHubUser `json:"user"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// CheckFailureDetail summarizes a failed CI check run or commit status context.
type CheckFailureDetail struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url,omitempty"`
	Title      string `json:"title,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

// CombinedCIResult aggregates Check Runs and Commit Statuses for a commit SHA.
type CombinedCIResult struct {
	SHA               string                     `json:"sha"`
	State             string                     `json:"state"` // "success" | "failure" | "pending" | ""
	TotalCount        int                        `json:"total_count"`
	PassedCount       int                        `json:"passed_count"`
	PendingCount      int                        `json:"pending_count"`
	FailedChecks      []CheckFailureDetail       `json:"failed_checks"`
	Checks            []brainstore.GitHubCICheck `json:"checks,omitempty"`
	LatestCompletedAt time.Time                  `json:"latest_completed_at"`
}

// UserEvent represents an item from GET /users/{login}/events.
type UserEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"` // "PushEvent" | "CreateEvent" | ...
	CreatedAt time.Time `json:"created_at"`
	Repo      struct {
		Name string `json:"name"` // "owner/repo"
	} `json:"repo"`
	Payload json.RawMessage `json:"payload"`
}

// BranchCommitInfo summarizes the latest commit on an active branch.
type BranchCommitInfo struct {
	Name          string
	SHA           string
	Message       string
	AuthorLogin   string
	AuthorName    string
	CommittedAt   time.Time
	HTMLURL       string
	DefaultBranch string
}

// ClientOptions configures a Brain GitHub API & `gh` CLI Client.
type ClientOptions struct {
	HTTPClient     *http.Client
	LookupSecret   func(ctx context.Context, key string) (string, bool)
	GHBinary       string
	DefaultAPIBase string
}

// Client talks to GitHub's REST API using Vault `GITHUB_TOKEN` or local `gh auth token`.
type Client struct {
	httpClient     *http.Client
	lookupSecret   func(ctx context.Context, key string) (string, bool)
	ghBinary       string
	defaultAPIBase string

	mu            sync.Mutex
	cachedGHToken string
	cachedGHAt    time.Time
	cachedCLI     *CLIInfo
	cachedCLIAt   time.Time
}

// NewClient constructs a GitHub Client.
func NewClient(opts ClientOptions) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.DefaultAPIBase), "/")
	if apiBase == "" {
		apiBase = brainstore.DefaultGitHubAPIBase
	}
	return &Client{
		httpClient:     hc,
		lookupSecret:   opts.LookupSecret,
		ghBinary:       strings.TrimSpace(opts.GHBinary),
		defaultAPIBase: apiBase,
	}
}

// InvalidateCaches clears cached `gh` CLI detection and token state.
func (c *Client) InvalidateCaches() {
	c.mu.Lock()
	c.cachedGHToken = ""
	c.cachedGHAt = time.Time{}
	c.cachedCLI = nil
	c.cachedCLIAt = time.Time{}
	c.mu.Unlock()
}

func (c *Client) resolveGHBinary() (string, bool) {
	if c.ghBinary != "" {
		if p, err := exec.LookPath(c.ghBinary); err == nil {
			return p, true
		}
		return "", false
	}
	for _, candidate := range []string{"gh", "/opt/homebrew/bin/gh", "/usr/local/bin/gh", "/usr/bin/gh"} {
		if p, err := exec.LookPath(candidate); err == nil {
			return p, true
		}
	}
	return "", false
}

// DetectCLI checks whether `gh` CLI is installed and authenticated.
func (c *Client) DetectCLI(ctx context.Context) CLIInfo {
	c.mu.Lock()
	if c.cachedCLI != nil && time.Since(c.cachedCLIAt) < 30*time.Second {
		cp := *c.cachedCLI
		c.mu.Unlock()
		return cp
	}
	c.mu.Unlock()

	bin, ok := c.resolveGHBinary()
	if !ok {
		info := CLIInfo{Installed: false}
		c.mu.Lock()
		c.cachedCLI = &info
		c.cachedCLIAt = time.Now()
		c.mu.Unlock()
		return info
	}

	info := CLIInfo{
		Installed:  true,
		BinaryPath: bin,
	}

	vCtx, vCancel := context.WithTimeout(ctx, 4*time.Second)
	if out, err := exec.CommandContext(vCtx, bin, "--version").Output(); err == nil {
		firstLine := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
		info.Version = firstLine
	}
	vCancel()

	if tok, err := c.readGHToken(ctx); err == nil && tok != "" {
		info.LoggedIn = true
	}

	c.mu.Lock()
	c.cachedCLI = &info
	c.cachedCLIAt = time.Now()
	c.mu.Unlock()
	return info
}

func (c *Client) readGHToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.cachedGHToken != "" && time.Since(c.cachedGHAt) < 2*time.Minute {
		tok := c.cachedGHToken
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	bin, ok := c.resolveGHBinary()
	if !ok {
		return "", errors.New("gh CLI is not installed")
	}
	tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tCtx, bin, "auth", "token").Output()
	if err != nil {
		return "", fmt.Errorf("gh auth token: %w", err)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", errors.New("gh auth token returned empty output")
	}

	c.mu.Lock()
	c.cachedGHToken = tok
	c.cachedGHAt = time.Now()
	c.mu.Unlock()
	return tok, nil
}

// HasVaultToken reports whether GITHUB_TOKEN is configured in Open Litchi's Vault.
func (c *Client) HasVaultToken(ctx context.Context) bool {
	if c.lookupSecret == nil {
		return false
	}
	v, ok := c.lookupSecret(ctx, "GITHUB_TOKEN")
	return ok && strings.TrimSpace(v) != ""
}

// ResolveToken resolves an active GitHub token and reports which source supplied it
// ("vault", "gh_cli", or "env").
func (c *Client) ResolveToken(ctx context.Context, authSource string) (token string, resolvedSource string, err error) {
	mode := strings.ToLower(strings.TrimSpace(authSource))
	tryVault := func() (string, bool) {
		if c.lookupSecret == nil {
			return "", false
		}
		v, ok := c.lookupSecret(ctx, "GITHUB_TOKEN")
		v = strings.TrimSpace(v)
		return v, ok && v != ""
	}
	tryGH := func() (string, bool) {
		tok, gErr := c.readGHToken(ctx)
		return tok, gErr == nil && tok != ""
	}
	tryEnv := func() (string, bool) {
		for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				return v, true
			}
		}
		return "", false
	}

	switch mode {
	case "vault":
		if v, ok := tryVault(); ok {
			return v, "vault", nil
		}
		if v, ok := tryEnv(); ok {
			return v, "env", nil
		}
		return "", "", errors.New("GITHUB_TOKEN is not configured in Vault")
	case "gh_cli":
		if v, ok := tryGH(); ok {
			return v, "gh_cli", nil
		}
		return "", "", errors.New("gh CLI is not authenticated (run `gh auth login`)")
	default: // "auto"
		if v, ok := tryVault(); ok {
			return v, "vault", nil
		}
		if v, ok := tryGH(); ok {
			return v, "gh_cli", nil
		}
		if v, ok := tryEnv(); ok {
			return v, "env", nil
		}
		return "", "", ErrNoGitHubCredentials
	}
}

func (c *Client) effectiveAPIBase(apiBase string) string {
	b := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if b == "" {
		return c.defaultAPIBase
	}
	return b
}

func (c *Client) doJSON(
	ctx context.Context,
	apiBase string,
	authSource string,
	method string,
	pathOrURL string,
	reqBody any,
	dest any,
) (resolvedSource string, statusCode int, err error) {
	src, code, _, err := c.doJSONWithHeaders(ctx, apiBase, authSource, method, pathOrURL, reqBody, dest)
	return src, code, err
}

func (c *Client) doJSONWithHeaders(
	ctx context.Context,
	apiBase string,
	authSource string,
	method string,
	pathOrURL string,
	reqBody any,
	dest any,
) (resolvedSource string, statusCode int, headers http.Header, err error) {
	tok, src, err := c.ResolveToken(ctx, authSource)
	if err != nil {
		return "", 0, nil, err
	}

	fullURL := pathOrURL
	if !strings.HasPrefix(pathOrURL, "http://") && !strings.HasPrefix(pathOrURL, "https://") {
		base := c.effectiveAPIBase(apiBase)
		if !strings.HasPrefix(pathOrURL, "/") {
			pathOrURL = "/" + pathOrURL
		}
		fullURL = base + pathOrURL
	}

	var bodyReader io.Reader
	if reqBody != nil {
		b, mErr := json.Marshal(reqBody)
		if mErr != nil {
			return src, 0, nil, mErr
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return src, 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "open-litchi-brain")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return src, 0, nil, fmt.Errorf("%s", RedactSecrets(err.Error()))
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		var ghErr struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &ghErr) == nil && ghErr.Message != "" {
			msg = ghErr.Message
		}
		if len(msg) > 280 {
			msg = msg[:280] + "…"
		}
		return src, resp.StatusCode, resp.Header, fmt.Errorf("github API %s %s returned HTTP %d: %s", method, pathOrURL, resp.StatusCode, RedactSecrets(msg))
	}

	if dest != nil && len(bytes.TrimSpace(raw)) > 0 {
		if uErr := json.Unmarshal(raw, dest); uErr != nil {
			return src, resp.StatusCode, resp.Header, fmt.Errorf("decode github response: %w", uErr)
		}
	}
	return src, resp.StatusCode, resp.Header, nil
}

const (
	defaultGitHubPageSize    = 100
	defaultGitHubMaxPages    = 10
	maxReviewPages           = 50
	defaultCheckRunsMaxPages = 5
)

// parseGitHubLinkHeader parses RFC 5988 Link headers returned by GitHub's REST API,
// extracting rel="next" and rel="last" URLs and the 1-indexed last page number when present.
func parseGitHubLinkHeader(headers http.Header) (nextURL string, lastURL string, lastPage int) {
	if len(headers) == 0 {
		return "", "", 0
	}
	raw := strings.Join(headers.Values("Link"), ", ")
	for len(raw) > 0 {
		openIdx := strings.IndexByte(raw, '<')
		if openIdx < 0 {
			break
		}
		raw = raw[openIdx+1:]
		closeIdx := strings.IndexByte(raw, '>')
		if closeIdx < 0 {
			break
		}
		targetURL := strings.TrimSpace(raw[:closeIdx])
		raw = raw[closeIdx+1:]

		nextOpen := strings.IndexByte(raw, '<')
		paramChunk := raw
		if nextOpen >= 0 {
			paramChunk = raw[:nextOpen]
			raw = raw[nextOpen:]
		} else {
			raw = ""
		}

		for _, part := range strings.Split(paramChunk, ";") {
			part = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(part), ","))
			k, v, ok := strings.Cut(part, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
				continue
			}
			relVal := strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
			for _, relToken := range strings.Fields(relVal) {
				switch relToken {
				case "next":
					if nextURL == "" {
						nextURL = targetURL
					}
				case "last":
					if lastURL == "" {
						lastURL = targetURL
						if parsed, pErr := url.Parse(targetURL); pErr == nil {
							if pStr := strings.TrimSpace(parsed.Query().Get("page")); pStr != "" {
								var n int
								if _, sErr := fmt.Sscanf(pStr, "%d", &n); sErr == nil && n > 0 {
									lastPage = n
								}
							}
						}
					}
				}
			}
		}
	}
	return nextURL, lastURL, lastPage
}

// safeSameOriginRelativePath validates that a Link header URL belongs to the configured
// apiBase origin (or is already a relative path) and returns its relative RequestURI so
// bearer tokens are never sent to cross-origin URLs.
func (c *Client) safeSameOriginRelativePath(apiBase, targetURL string) (string, bool) {
	targetURL = strings.TrimSpace(targetURL)
	if targetURL == "" {
		return "", false
	}
	if strings.HasPrefix(targetURL, "/") && !strings.HasPrefix(targetURL, "//") {
		return targetURL, true
	}
	parsedTarget, err := url.Parse(targetURL)
	if err != nil || parsedTarget.Host == "" {
		return "", false
	}
	parsedBase, err := url.Parse(c.effectiveAPIBase(apiBase))
	if err != nil || parsedBase.Host == "" {
		return "", false
	}
	if !strings.EqualFold(parsedTarget.Scheme, parsedBase.Scheme) || !strings.EqualFold(parsedTarget.Host, parsedBase.Host) {
		return "", false
	}
	basePath := strings.TrimRight(parsedBase.Path, "/")
	relPath := parsedTarget.Path
	if basePath != "" && strings.HasPrefix(relPath, basePath) {
		relPath = strings.TrimPrefix(relPath, basePath)
	}
	if !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	if parsedTarget.RawQuery != "" {
		relPath += "?" + parsedTarget.RawQuery
	}
	return relPath, true
}

// fetchPaginatedNewestWindow fetches chronologically oldest-first GitHub collections
// (issue comments, PR reviews, PR inline review comments) using per_page=100 up to maxPages.
// If total pages exceed maxPages, it keeps page 1 (initial context) and jumps directly to
// the trailing (maxPages-1) pages so the newest activity is always captured within a bounded
// request budget. When limit > 0 and more than limit items were collected, the newest limit
// items are returned.
func fetchPaginatedNewestWindow[T any](
	ctx context.Context,
	c *Client,
	apiBase string,
	authSource string,
	basePath string,
	limit int,
	maxPages int,
) ([]T, error) {
	if maxPages <= 0 {
		maxPages = defaultGitHubMaxPages
	}
	pageURL := func(page int) string {
		sep := "?"
		if strings.Contains(basePath, "?") {
			sep = "&"
		}
		return fmt.Sprintf("%s%sper_page=%d&page=%d", basePath, sep, defaultGitHubPageSize, page)
	}

	var firstPage []T
	_, _, headers, err := c.doJSONWithHeaders(ctx, apiBase, authSource, http.MethodGet, pageURL(1), nil, &firstPage)
	if err != nil {
		return nil, err
	}

	nextRaw, _, lastPage := parseGitHubLinkHeader(headers)
	all := make([]T, 0, len(firstPage))
	all = append(all, firstPage...)

	if nextRaw == "" && lastPage <= 1 {
		if limit > 0 && len(all) > limit {
			all = all[len(all)-limit:]
		}
		return all, nil
	}

	if lastPage > maxPages {
		startPage := lastPage - (maxPages - 2)
		if startPage < 2 {
			startPage = 2
		}
		for p := startPage; p <= lastPage; p++ {
			var pageItems []T
			if _, _, _, pErr := c.doJSONWithHeaders(ctx, apiBase, authSource, http.MethodGet, pageURL(p), nil, &pageItems); pErr != nil {
				return nil, pErr
			}
			all = append(all, pageItems...)
			if len(pageItems) == 0 {
				break
			}
		}
	} else {
		curNext := nextRaw
		pagesFetched := 1
		seenPaths := map[string]struct{}{pageURL(1): {}}
		for pagesFetched < maxPages && curNext != "" {
			relNext, ok := c.safeSameOriginRelativePath(apiBase, curNext)
			if !ok {
				break
			}
			if _, dup := seenPaths[relNext]; dup {
				break
			}
			seenPaths[relNext] = struct{}{}
			var pageItems []T
			_, _, nextHeaders, pErr := c.doJSONWithHeaders(ctx, apiBase, authSource, http.MethodGet, relNext, nil, &pageItems)
			if pErr != nil {
				return nil, pErr
			}
			pagesFetched++
			all = append(all, pageItems...)
			if len(pageItems) == 0 {
				break
			}
			curNext, _, _ = parseGitHubLinkHeader(nextHeaders)
		}
	}

	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all, nil
}

// fetchAllPaginatedPages walks page=1 and follows same-origin rel="next" links sequentially up to
// maxPages without skipping middle pages or truncating older items. Used for PR review history so
// older effective CHANGES_REQUESTED / APPROVED / DISMISSED reviews are never lost behind comment noise.
func fetchAllPaginatedPages[T any](
	ctx context.Context,
	c *Client,
	apiBase string,
	authSource string,
	basePath string,
	maxPages int,
) ([]T, error) {
	if maxPages <= 0 {
		maxPages = maxReviewPages
	}
	sep := "?"
	if strings.Contains(basePath, "?") {
		sep = "&"
	}
	firstURL := fmt.Sprintf("%s%sper_page=%d&page=1", basePath, sep, defaultGitHubPageSize)

	var firstPage []T
	_, _, headers, err := c.doJSONWithHeaders(ctx, apiBase, authSource, http.MethodGet, firstURL, nil, &firstPage)
	if err != nil {
		return nil, err
	}

	curNext, _, _ := parseGitHubLinkHeader(headers)
	all := make([]T, 0, len(firstPage))
	all = append(all, firstPage...)

	pagesFetched := 1
	seenPaths := map[string]struct{}{firstURL: {}}
	for pagesFetched < maxPages && curNext != "" {
		relNext, ok := c.safeSameOriginRelativePath(apiBase, curNext)
		if !ok {
			break
		}
		if _, dup := seenPaths[relNext]; dup {
			break
		}
		seenPaths[relNext] = struct{}{}
		var pageItems []T
		_, _, nextHeaders, pErr := c.doJSONWithHeaders(ctx, apiBase, authSource, http.MethodGet, relNext, nil, &pageItems)
		if pErr != nil {
			return nil, pErr
		}
		pagesFetched++
		all = append(all, pageItems...)
		if len(pageItems) == 0 {
			break
		}
		curNext, _, _ = parseGitHubLinkHeader(nextHeaders)
	}
	return all, nil
}

// GetAuthenticatedUser calls GET /user to verify credentials and identify the account login.
func (c *Client) GetAuthenticatedUser(ctx context.Context, apiBase, authSource string) (*GitHubUser, string, error) {
	var u GitHubUser
	src, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, "/user", nil, &u)
	if err != nil {
		return nil, src, err
	}
	if strings.TrimSpace(u.Login) == "" {
		return nil, src, errors.New("github /user response did not include login")
	}
	return &u, src, nil
}

// ListNotifications fetches GitHub inbox notifications (`GET /notifications`).
func (c *Client) ListNotifications(ctx context.Context, apiBase, authSource string, includeRead bool, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	allParam := "false"
	if includeRead {
		allParam = "true"
	}
	path := fmt.Sprintf("/notifications?all=%s&per_page=%d", allParam, limit)
	var list []Notification
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, path, nil, &list)
	return list, err
}

// SearchIssuesAndPRs runs GET /search/issues?q=... sorted by updated desc.
func (c *Client) SearchIssuesAndPRs(ctx context.Context, apiBase, authSource, query string, limit int) ([]SearchIssueItem, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	path := fmt.Sprintf("/search/issues?q=%s&sort=updated&order=desc&per_page=%d", url.QueryEscape(query), limit)
	var res struct {
		Items []SearchIssueItem `json:"items"`
	}
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, path, nil, &res)
	return res.Items, err
}

// GetPullRequest fetches PR metadata (`GET /repos/{owner}/{repo}/pulls/{number}`).
func (c *Client) GetPullRequest(ctx context.Context, apiBase, authSource, owner, repo string, number int) (*PullRequest, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var pr PullRequest
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, path, nil, &pr)
	if err != nil {
		return nil, err
	}
	return &pr, nil
}

// GetIssue fetches Issue metadata (`GET /repos/{owner}/{repo}/issues/{number}`).
func (c *Client) GetIssue(ctx context.Context, apiBase, authSource, owner, repo string, number int) (*Issue, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var iss Issue
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, path, nil, &iss)
	if err != nil {
		return nil, err
	}
	return &iss, nil
}

// ListIssueComments fetches conversation comments on a PR or Issue, following pagination
// so recent replies on threads with >50 comments are never missed.
func (c *Client) ListIssueComments(ctx context.Context, apiBase, authSource, owner, repo string, number, limit int) ([]IssueComment, error) {
	basePath := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number)
	return fetchPaginatedNewestWindow[IssueComment](ctx, c, apiBase, authSource, basePath, limit, defaultGitHubMaxPages)
}

// ListPullReviews fetches top-level PR reviews (`APPROVED`, `CHANGES_REQUESTED`, `COMMENTED`, `DISMISSED`),
// following sequential pagination so older effective reviews and the latest reviews are never truncated.
// When limit <= 0, the complete chronological review history (up to maxReviewPages) is returned.
func (c *Client) ListPullReviews(ctx context.Context, apiBase, authSource, owner, repo string, number, limit int) ([]PullReview, error) {
	basePath := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), number)
	if limit <= 0 {
		return fetchAllPaginatedPages[PullReview](ctx, c, apiBase, authSource, basePath, maxReviewPages)
	}
	return fetchPaginatedNewestWindow[PullReview](ctx, c, apiBase, authSource, basePath, limit, maxReviewPages)
}

// ListPullReviewComments fetches inline code diff comments on a PR, following pagination
// so recent review threads are always included.
func (c *Client) ListPullReviewComments(ctx context.Context, apiBase, authSource, owner, repo string, number, limit int) ([]PullReviewComment, error) {
	basePath := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number)
	return fetchPaginatedNewestWindow[PullReviewComment](ctx, c, apiBase, authSource, basePath, limit, defaultGitHubMaxPages)
}

// GetCombinedCIStatus aggregates GitHub Actions Check Runs and legacy Commit Statuses for ref.
func (c *Client) GetCombinedCIStatus(ctx context.Context, apiBase, authSource, owner, repo, ref string) (*CombinedCIResult, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return &CombinedCIResult{}, nil
	}

	out := &CombinedCIResult{
		SHA:          ref,
		FailedChecks: []CheckFailureDetail{},
		Checks:       []brainstore.GitHubCICheck{},
	}
	seenCheckNames := make(map[string]struct{})
	var allChecks []brainstore.GitHubCICheck

	// 1. Check Runs API (GitHub Actions & modern GitHub Apps) — paginate up to defaultCheckRunsMaxPages
	// when TotalCount exceeds the first 100 check runs so failing jobs on page 2+ are never missed.
	type rawCheckRun struct {
		ID          int64      `json:"id"`
		Name        string     `json:"name"`
		Status      string     `json:"status"`     // "queued" | "in_progress" | "completed"
		Conclusion  string     `json:"conclusion"` // "success" | "failure" | "neutral" | "cancelled" | "skipped" | "timed_out" | "action_required"
		HTMLURL     string     `json:"html_url"`
		DetailsURL  string     `json:"details_url"`
		StartedAt   *time.Time `json:"started_at"`
		CompletedAt *time.Time `json:"completed_at"`
		Output      struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	}
	type checkRunsPage struct {
		TotalCount int           `json:"total_count"`
		CheckRuns  []rawCheckRun `json:"check_runs"`
	}
	checksBasePath := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref))
	var firstChecksPage checkRunsPage
	_, checkStatus, checkHeaders, checkErr := c.doJSONWithHeaders(
		ctx,
		apiBase,
		authSource,
		http.MethodGet,
		fmt.Sprintf("%s?per_page=%d&page=1", checksBasePath, defaultGitHubPageSize),
		nil,
		&firstChecksPage,
	)
	var allRawCheckRuns []rawCheckRun
	if checkErr == nil {
		allRawCheckRuns = append(allRawCheckRuns, firstChecksPage.CheckRuns...)
		nextRaw, _, _ := parseGitHubLinkHeader(checkHeaders)
		for page := 2; page <= defaultCheckRunsMaxPages && len(firstChecksPage.CheckRuns) > 0 && (len(allRawCheckRuns) < firstChecksPage.TotalCount || nextRaw != ""); page++ {
			nextPath := fmt.Sprintf("%s?per_page=%d&page=%d", checksBasePath, defaultGitHubPageSize, page)
			if nextRaw != "" {
				if rel, ok := c.safeSameOriginRelativePath(apiBase, nextRaw); ok {
					nextPath = rel
				} else {
					break
				}
			}
			var pageResp checkRunsPage
			_, _, pageHeaders, pErr := c.doJSONWithHeaders(ctx, apiBase, authSource, http.MethodGet, nextPath, nil, &pageResp)
			if pErr != nil || len(pageResp.CheckRuns) == 0 {
				break
			}
			allRawCheckRuns = append(allRawCheckRuns, pageResp.CheckRuns...)
			if pageResp.TotalCount > firstChecksPage.TotalCount {
				firstChecksPage.TotalCount = pageResp.TotalCount
			}
			nextRaw, _, _ = parseGitHubLinkHeader(pageHeaders)
		}
	}

	// Deduplicate re-runs of the same check name on the same SHA by keeping the latest run per name.
	type normCheck struct {
		name        string
		status      string
		conclusion  string
		url         string
		title       string
		summary     string
		startedAt   *time.Time
		completedAt *time.Time
		sortTime    time.Time
	}
	latestByName := make(map[string]normCheck)
	var orderedNames []string
	if checkErr == nil {
		for _, cr := range allRawCheckRuns {
			name := strings.TrimSpace(cr.Name)
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			var startedPtr, completedPtr *time.Time
			var sortTime time.Time
			if cr.StartedAt != nil && !cr.StartedAt.IsZero() {
				st := cr.StartedAt.UTC()
				startedPtr = &st
				sortTime = st
			}
			if cr.CompletedAt != nil && !cr.CompletedAt.IsZero() {
				ct := cr.CompletedAt.UTC()
				completedPtr = &ct
				sortTime = ct
			}
			prev, exists := latestByName[key]
			if !exists {
				orderedNames = append(orderedNames, key)
			}
			if !exists || !sortTime.Before(prev.sortTime) {
				latestByName[key] = normCheck{
					name:        name,
					status:      strings.ToLower(strings.TrimSpace(cr.Status)),
					conclusion:  strings.ToLower(strings.TrimSpace(cr.Conclusion)),
					url:         firstNonEmpty(cr.HTMLURL, cr.DetailsURL),
					title:       strings.TrimSpace(cr.Output.Title),
					summary:     strings.TrimSpace(cr.Output.Summary),
					startedAt:   startedPtr,
					completedAt: completedPtr,
					sortTime:    sortTime,
				}
			}
		}
	}

	for _, key := range orderedNames {
		cr := latestByName[key]
		seenCheckNames[key] = struct{}{}
		out.TotalCount++
		if cr.sortTime.After(out.LatestCompletedAt) {
			out.LatestCompletedAt = cr.sortTime
		}

		var durSec int64
		if cr.startedAt != nil && cr.completedAt != nil && cr.completedAt.After(*cr.startedAt) {
			durSec = int64(cr.completedAt.Sub(*cr.startedAt).Round(time.Second) / time.Second)
		}
		conc := cr.conclusion
		if cr.status != "completed" && conc == "" {
			conc = "pending"
		}
		allChecks = append(allChecks, brainstore.GitHubCICheck{
			Name:        cr.name,
			Status:      cr.status,
			Conclusion:  conc,
			DetailsURL:  cr.url,
			Title:       cr.title,
			StartedAt:   cr.startedAt,
			CompletedAt: cr.completedAt,
			DurationSec: durSec,
		})

		if cr.status != "completed" {
			out.PendingCount++
			continue
		}
		switch cr.conclusion {
		case "failure", "timed_out", "action_required", "startup_failure":
			out.FailedChecks = append(out.FailedChecks, CheckFailureDetail{
				Name:       cr.name,
				Conclusion: cr.conclusion,
				DetailsURL: cr.url,
				Title:      cr.title,
				Summary:    truncateText(cr.summary, 300),
			})
		case "cancelled":
			out.FailedChecks = append(out.FailedChecks, CheckFailureDetail{
				Name:       cr.name,
				Conclusion: cr.conclusion,
				DetailsURL: cr.url,
				Title:      cr.title,
			})
		default:
			out.PassedCount++
		}
	}

	// 2. Commit Status API (Buildkite, CircleCI, Vercel, external statuses)
	statusPath := fmt.Sprintf("/repos/%s/%s/commits/%s/status",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref))
	var statusResp struct {
		State    string `json:"state"`
		Statuses []struct {
			Context     string    `json:"context"`
			State       string    `json:"state"` // "error" | "failure" | "pending" | "success"
			Description string    `json:"description"`
			TargetURL   string    `json:"target_url"`
			UpdatedAt   time.Time `json:"updated_at"`
		} `json:"statuses"`
	}
	_, _, statusErr := c.doJSON(ctx, apiBase, authSource, http.MethodGet, statusPath, nil, &statusResp)
	if statusErr == nil {
		for _, st := range statusResp.Statuses {
			ctxName := strings.TrimSpace(st.Context)
			if ctxName == "" {
				continue
			}
			key := strings.ToLower(ctxName)
			if _, dup := seenCheckNames[key]; dup {
				continue
			}
			seenCheckNames[key] = struct{}{}
			out.TotalCount++
			var completedPtr *time.Time
			if !st.UpdatedAt.IsZero() {
				ut := st.UpdatedAt.UTC()
				completedPtr = &ut
				if ut.After(out.LatestCompletedAt) {
					out.LatestCompletedAt = ut
				}
			}
			stState := strings.ToLower(strings.TrimSpace(st.State))
			checkStatusStr := "completed"
			if stState == "pending" {
				checkStatusStr = "in_progress"
			}
			allChecks = append(allChecks, brainstore.GitHubCICheck{
				Name:        ctxName,
				Status:      checkStatusStr,
				Conclusion:  stState,
				DetailsURL:  strings.TrimSpace(st.TargetURL),
				Title:       strings.TrimSpace(st.Description),
				CompletedAt: completedPtr,
			})
			switch stState {
			case "failure", "error":
				out.FailedChecks = append(out.FailedChecks, CheckFailureDetail{
					Name:       ctxName,
					Conclusion: stState,
					DetailsURL: strings.TrimSpace(st.TargetURL),
					Title:      strings.TrimSpace(st.Description),
				})
			case "pending":
				out.PendingCount++
			case "success":
				out.PassedCount++
			}
		}
	}

	if checkErr != nil && statusErr != nil && checkStatus != http.StatusForbidden && checkStatus != http.StatusNotFound {
		return nil, checkErr
	}

	sort.SliceStable(allChecks, func(i, j int) bool {
		return ciCheckSortBucket(allChecks[i]) < ciCheckSortBucket(allChecks[j])
	})
	if len(allChecks) > 60 {
		allChecks = allChecks[:60]
	}
	out.Checks = allChecks

	switch {
	case out.TotalCount == 0:
		out.State = ""
	case len(out.FailedChecks) > 0 && out.PendingCount == 0:
		out.State = "failure"
	case len(out.FailedChecks) > 0 && out.PendingCount > 0:
		// Surface failure immediately even while straggler checks are still running!
		out.State = "failure"
	case out.PendingCount > 0:
		out.State = "pending"
	default:
		out.State = "success"
	}
	return out, nil
}

// ListUserEvents fetches recent activity events for login (`GET /users/{login}/events`).
func (c *Client) ListUserEvents(ctx context.Context, apiBase, authSource, login string, limit int) ([]UserEvent, error) {
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	path := fmt.Sprintf("/users/%s/events?per_page=%d", url.PathEscape(strings.TrimSpace(login)), limit)
	var list []UserEvent
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, path, nil, &list)
	return list, err
}

// FindOpenPRForBranch checks whether an open Pull Request already exists for (owner, repo, headBranch).
func (c *Client) FindOpenPRForBranch(ctx context.Context, apiBase, authSource, owner, repo, headBranch string) (*PullRequest, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls?head=%s&state=open&per_page=5",
		url.PathEscape(owner), url.PathEscape(repo), url.QueryEscape(owner+":"+headBranch))
	var list []PullRequest
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, path, nil, &list)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

// GetBranchCommit inspects a branch and its tip commit (`GET /repos/{owner}/{repo}/branches/{branch}`
// plus repository default_branch metadata).
func (c *Client) GetBranchCommit(ctx context.Context, apiBase, authSource, owner, repo, branch string) (*BranchCommitInfo, error) {
	var repoMeta struct {
		DefaultBranch string `json:"default_branch"`
		HTMLURL       string `json:"html_url"`
	}
	repoPath := fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo))
	_, _, _ = c.doJSON(ctx, apiBase, authSource, http.MethodGet, repoPath, nil, &repoMeta)

	// Branch names can contain slashes (e.g. "gbrancaglione/feat-x"); escape each segment cleanly.
	segments := strings.Split(strings.Trim(branch, "/"), "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	branchPath := fmt.Sprintf("/repos/%s/%s/branches/%s",
		url.PathEscape(owner), url.PathEscape(repo), strings.Join(segments, "/"))

	var bResp struct {
		Name   string `json:"name"`
		Commit struct {
			SHA     string `json:"sha"`
			HTMLURL string `json:"html_url"`
			Author  struct {
				Login string `json:"login"`
			} `json:"author"`
			Commit struct {
				Message string `json:"message"`
				Author  struct {
					Name string    `json:"name"`
					Date time.Time `json:"date"`
				} `json:"author"`
			} `json:"commit"`
		} `json:"commit"`
	}
	if _, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodGet, branchPath, nil, &bResp); err != nil {
		return nil, err
	}

	htmlURL := bResp.Commit.HTMLURL
	if strings.TrimSpace(repoMeta.HTMLURL) != "" {
		htmlURL = strings.TrimRight(repoMeta.HTMLURL, "/") + "/tree/" + branch
	}
	return &BranchCommitInfo{
		Name:          firstNonEmpty(bResp.Name, branch),
		SHA:           strings.TrimSpace(bResp.Commit.SHA),
		Message:       strings.TrimSpace(bResp.Commit.Commit.Message),
		AuthorLogin:   strings.TrimSpace(bResp.Commit.Author.Login),
		AuthorName:    strings.TrimSpace(bResp.Commit.Commit.Author.Name),
		CommittedAt:   bResp.Commit.Commit.Author.Date.UTC(),
		HTMLURL:       htmlURL,
		DefaultBranch: firstNonEmpty(repoMeta.DefaultBranch, "main"),
	}, nil
}

// PostComment posts a comment on a Pull Request or Issue (or replies to an inline Pull Request
// review comment when inReplyToCommentID > 0).
func (c *Client) PostComment(
	ctx context.Context,
	apiBase string,
	authSource string,
	owner string,
	repo string,
	number int,
	body string,
	inReplyToCommentID int64,
) (*IssueComment, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, errors.New("github comment body cannot be empty")
	}
	if owner == "" || repo == "" || number <= 0 {
		return nil, errors.New("owner, repo, and PR/Issue number are required to post a GitHub comment")
	}

	if inReplyToCommentID > 0 {
		replyPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments/%d/replies",
			url.PathEscape(owner), url.PathEscape(repo), number, inReplyToCommentID)
		var rc PullReviewComment
		if _, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodPost, replyPath, map[string]any{"body": body}, &rc); err == nil {
			line := rc.Line
			if line <= 0 {
				line = rc.OriginalLine
			}
			replyTo := rc.InReplyToID
			if replyTo <= 0 {
				replyTo = inReplyToCommentID
			}
			return &IssueComment{
				ID:              rc.ID,
				Body:            rc.Body,
				HTMLURL:         rc.HTMLURL,
				User:            rc.User,
				CreatedAt:       rc.CreatedAt,
				UpdatedAt:       rc.UpdatedAt,
				IsReviewComment: true,
				InReplyToID:     replyTo,
				Path:            rc.Path,
				Line:            line,
				DiffHunk:        rc.DiffHunk,
			}, nil
		}
		// Fall back to standard PR issue comment if inline reply endpoint is rejected.
	}

	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number)
	var created IssueComment
	if _, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodPost, path, map[string]any{"body": body}, &created); err != nil {
		return nil, err
	}
	return &created, nil
}

// MarkNotificationThreadRead marks a GitHub notification thread read (`PATCH /notifications/threads/{id}`).
func (c *Client) MarkNotificationThreadRead(ctx context.Context, apiBase, authSource, notificationID string) error {
	notificationID = strings.TrimSpace(notificationID)
	if notificationID == "" {
		return nil
	}
	path := fmt.Sprintf("/notifications/threads/%s", url.PathEscape(notificationID))
	_, _, err := c.doJSON(ctx, apiBase, authSource, http.MethodPatch, path, nil, nil)
	return err
}

func ciCheckSortBucket(c brainstore.GitHubCICheck) int {
	if c.Status == "completed" {
		switch c.Conclusion {
		case "failure", "timed_out", "action_required", "startup_failure", "cancelled", "error":
			return 0
		}
	}
	if c.Status != "completed" || c.Conclusion == "pending" {
		return 1
	}
	return 2
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}
