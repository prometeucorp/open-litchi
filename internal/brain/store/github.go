package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

const (
	ThreadSourceSlack  = "slack"
	ThreadSourceGitHub = "github"

	ChannelKindGitHubPR     = "github_pr"
	ChannelKindGitHubIssue  = "github_issue"
	ChannelKindGitHubBranch = "github_branch"

	DefaultGitHubAPIBase     = "https://api.github.com"
	DefaultGitHubProfile     = "github"
	DefaultGitHubPollSec     = 30
	MinGitHubPollIntervalSec = 10
	MaxGitHubPollIntervalSec = 3600
)

// GitHubCICheck represents a single deduplicated GitHub Check Run or Commit Status item on a PR or Branch SHA.
type GitHubCICheck struct {
	Name        string     `json:"name"`
	Status      string     `json:"status,omitempty"`      // "completed" | "in_progress" | "queued"
	Conclusion  string     `json:"conclusion,omitempty"`  // "success" | "failure" | "pending" | "skipped" | "neutral" | "cancelled" | "timed_out" | "action_required" | "error"
	DetailsURL  string     `json:"details_url,omitempty"`
	Title       string     `json:"title,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	DurationSec int64      `json:"duration_sec,omitempty"`
}

// GitHubThreadMeta stores structured PR, Issue, Branch, and CI metadata on a GitHub IncomingThread.
type GitHubThreadMeta struct {
	RepoFullName   string          `json:"repo_full_name,omitempty"`  // e.g. "owner/repo"
	SubjectType    string          `json:"subject_type,omitempty"`    // "PullRequest" | "Issue" | "Branch"
	Number         int             `json:"number,omitempty"`          // PR or Issue number (0 for Branch)
	Title          string          `json:"title,omitempty"`           // PR/Issue title or branch name
	HTMLURL        string          `json:"html_url,omitempty"`
	State          string          `json:"state,omitempty"`           // "open" | "closed" | "merged" | "active"
	Draft          bool            `json:"draft,omitempty"`
	MergedAt       *time.Time      `json:"merged_at,omitempty"`
	AuthorLogin      string          `json:"author_login,omitempty"`
	IsAuthoredByMe   bool            `json:"is_authored_by_me,omitempty"`
	HeadBranch       string          `json:"head_branch,omitempty"`
	BaseBranch       string          `json:"base_branch,omitempty"`
	HeadSHA          string          `json:"head_sha,omitempty"`
	HeadRepoFullName string          `json:"head_repo_full_name,omitempty"`
	HeadRepoCloneURL string          `json:"head_repo_clone_url,omitempty"`
	IsFork           bool            `json:"is_fork,omitempty"`
	CIStatus         string          `json:"ci_status,omitempty"` // "success" | "failure" | "pending" | ""
	CITotalCount   int             `json:"ci_total_count,omitempty"`
	CIPassedCount  int             `json:"ci_passed_count,omitempty"`
	CIFailedCount  int             `json:"ci_failed_count,omitempty"`
	CIPendingCount int             `json:"ci_pending_count,omitempty"`
	CIChecks       []GitHubCICheck `json:"ci_checks,omitempty"`
	ReviewDecision string          `json:"review_decision,omitempty"` // "APPROVED" | "CHANGES_REQUESTED" | "COMMENTED" | "REVIEW_REQUIRED" | ""
	Reason         string          `json:"reason,omitempty"`          // "author" | "review_requested" | "mention" | "ci_activity" | "comment" | "branch_activity" | ...
	NotificationID string          `json:"notification_id,omitempty"`
	UpdatedAt      *time.Time      `json:"updated_at,omitempty"`
}

// FormatGitHubEventTS builds a deterministic "<unix_sec>.<9_digit_hash>" timestamp string
// from an event time and stable event key so GitHub events sort chronologically and deduplicate
// cleanly via the exact same timestamp helpers used for Slack messages.
func FormatGitHubEventTS(t time.Time, eventKey string) string {
	if t.IsZero() {
		t = time.Now().UTC()
	} else {
		t = t.UTC()
	}
	sec := t.Unix()
	if sec <= 0 {
		sec = 1
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.TrimSpace(eventKey)))
	nsec := int64(h.Sum32()%999_999_999) + 1
	return fmt.Sprintf("%d.%09d", sec, nsec)
}

// GitHubAccountConfig stores polling and capture preferences for a GitHub account in Brain Core.
type GitHubAccountConfig struct {
	Profile               string    `json:"profile"`
	Login                 string    `json:"login"`
	Name                  string    `json:"name"`
	APIBase               string    `json:"api_base"`
	AuthSource            string    `json:"auth_source"` // "auto" | "gh_cli" | "vault"
	Enabled               bool      `json:"enabled"`
	PollIntervalSec       int       `json:"poll_interval_sec"`
	CaptureNotifications  bool      `json:"capture_notifications"`
	CaptureAuthoredPRs    bool      `json:"capture_authored_prs"`
	CaptureReviewRequests bool      `json:"capture_review_requests"`
	CaptureCIEvents       bool      `json:"capture_ci_events"`
	CaptureBranches       bool      `json:"capture_branches"`
	WatchedRepos          []string  `json:"watched_repos"`
	IgnoredRepos          []string  `json:"ignored_repos"`
	MarkReadOnGitHub      bool      `json:"mark_read_on_github"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// DefaultGitHubAccountConfig returns default GitHub capture settings for profile.
func DefaultGitHubAccountConfig(profile, login, name string) GitHubAccountConfig {
	p := strings.TrimSpace(profile)
	if p == "" {
		if l := strings.TrimSpace(login); l != "" {
			p = "github:" + strings.ToLower(l)
		} else {
			p = DefaultGitHubProfile
		}
	}
	now := time.Now().UTC()
	return GitHubAccountConfig{
		Profile:               p,
		Login:                 strings.TrimSpace(login),
		Name:                  strings.TrimSpace(name),
		APIBase:               DefaultGitHubAPIBase,
		AuthSource:            "auto",
		Enabled:               false,
		PollIntervalSec:       DefaultGitHubPollSec,
		CaptureNotifications:  true,
		CaptureAuthoredPRs:    true,
		CaptureReviewRequests: true,
		CaptureCIEvents:       true,
		CaptureBranches:       true,
		WatchedRepos:          []string{},
		IgnoredRepos:          []string{},
		MarkReadOnGitHub:      false,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
}

func normalizeGitHubAccountConfig(cfg *GitHubAccountConfig) {
	cfg.Profile = strings.TrimSpace(cfg.Profile)
	cfg.Login = strings.TrimSpace(cfg.Login)
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Profile == "" {
		if cfg.Login != "" {
			cfg.Profile = "github:" + strings.ToLower(cfg.Login)
		} else {
			cfg.Profile = DefaultGitHubProfile
		}
	}
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultGitHubAPIBase
	}
	switch strings.ToLower(strings.TrimSpace(cfg.AuthSource)) {
	case "gh_cli", "vault", "auto":
		cfg.AuthSource = strings.ToLower(strings.TrimSpace(cfg.AuthSource))
	default:
		cfg.AuthSource = "auto"
	}
	if cfg.PollIntervalSec < MinGitHubPollIntervalSec {
		if cfg.PollIntervalSec <= 0 {
			cfg.PollIntervalSec = DefaultGitHubPollSec
		} else {
			cfg.PollIntervalSec = MinGitHubPollIntervalSec
		}
	} else if cfg.PollIntervalSec > MaxGitHubPollIntervalSec {
		cfg.PollIntervalSec = MaxGitHubPollIntervalSec
	}
	cfg.WatchedRepos = normalizeRepoList(cfg.WatchedRepos)
	cfg.IgnoredRepos = normalizeRepoList(cfg.IgnoredRepos)
}

func normalizeRepoList(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, r := range in {
		clean := strings.Trim(strings.TrimSpace(r), "/")
		clean = strings.TrimSuffix(clean, ".git")
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	return out
}

const githubAccountSelectCols = `
	profile, login, name, api_base, auth_source,
	enabled, poll_interval_sec, capture_notifications, capture_authored_prs,
	capture_review_requests, capture_ci_events, capture_branches,
	watched_repos_json, ignored_repos_json, mark_read_on_github,
	created_at, updated_at
`

func scanGitHubAccountConfig(scanner interface{ Scan(dest ...any) error }) (*GitHubAccountConfig, error) {
	var c GitHubAccountConfig
	var (
		enabled, capNotif, capAuthPRs, capReviews, capCI, capBranches, markRead int
		watchedJSON, ignoredJSON                                                string
		createdRaw, updatedRaw                                                  any
	)
	if err := scanner.Scan(
		&c.Profile,
		&c.Login,
		&c.Name,
		&c.APIBase,
		&c.AuthSource,
		&enabled,
		&c.PollIntervalSec,
		&capNotif,
		&capAuthPRs,
		&capReviews,
		&capCI,
		&capBranches,
		&watchedJSON,
		&ignoredJSON,
		&markRead,
		&createdRaw,
		&updatedRaw,
	); err != nil {
		return nil, err
	}
	c.Enabled = enabled != 0
	c.CaptureNotifications = capNotif != 0
	c.CaptureAuthoredPRs = capAuthPRs != 0
	c.CaptureReviewRequests = capReviews != 0
	c.CaptureCIEvents = capCI != 0
	c.CaptureBranches = capBranches != 0
	c.MarkReadOnGitHub = markRead != 0
	_ = json.Unmarshal([]byte(watchedJSON), &c.WatchedRepos)
	if c.WatchedRepos == nil {
		c.WatchedRepos = []string{}
	}
	_ = json.Unmarshal([]byte(ignoredJSON), &c.IgnoredRepos)
	if c.IgnoredRepos == nil {
		c.IgnoredRepos = []string{}
	}
	now := time.Now().UTC()
	c.CreatedAt = l1store.ParseSQLiteTime(createdRaw, now)
	c.UpdatedAt = l1store.ParseSQLiteTime(updatedRaw, c.CreatedAt)
	return &c, nil
}

func (s *Store) GetGitHubAccountConfig(ctx context.Context, profile string) (*GitHubAccountConfig, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return nil, l1store.ErrNotFound
	}
	row := s.base.DB().QueryRowContext(
		ctx,
		`SELECT `+githubAccountSelectCols+` FROM brain_github_accounts WHERE profile = ?`,
		profile,
	)
	cfg, err := scanGitHubAccountConfig(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, l1store.ErrNotFound
	}
	return cfg, err
}

func (s *Store) ListGitHubAccountConfigs(ctx context.Context) ([]GitHubAccountConfig, error) {
	rows, err := s.base.DB().QueryContext(
		ctx,
		`SELECT `+githubAccountSelectCols+` FROM brain_github_accounts ORDER BY enabled DESC, login COLLATE NOCASE ASC, profile ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]GitHubAccountConfig, 0)
	for rows.Next() {
		cfg, err := scanGitHubAccountConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *cfg)
	}
	return out, rows.Err()
}

func (s *Store) UpsertGitHubAccountConfig(ctx context.Context, cfg GitHubAccountConfig) (*GitHubAccountConfig, error) {
	normalizeGitHubAccountConfig(&cfg)
	if cfg.Profile == "" {
		return nil, errors.New("profile is required")
	}
	watchedB, _ := json.Marshal(nonNilSlice(cfg.WatchedRepos))
	ignoredB, _ := json.Marshal(nonNilSlice(cfg.IgnoredRepos))
	now := time.Now().UTC()

	err := s.base.WithWriteLock(func() error {
		_, execErr := s.base.DB().ExecContext(ctx, `
			INSERT INTO brain_github_accounts (
				profile, login, name, api_base, auth_source,
				enabled, poll_interval_sec, capture_notifications, capture_authored_prs,
				capture_review_requests, capture_ci_events, capture_branches,
				watched_repos_json, ignored_repos_json, mark_read_on_github,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(profile) DO UPDATE SET
				login = CASE WHEN excluded.login != '' THEN excluded.login ELSE brain_github_accounts.login END,
				name = CASE WHEN excluded.name != '' THEN excluded.name ELSE brain_github_accounts.name END,
				api_base = CASE WHEN excluded.api_base != '' THEN excluded.api_base ELSE brain_github_accounts.api_base END,
				auth_source = excluded.auth_source,
				enabled = excluded.enabled,
				poll_interval_sec = excluded.poll_interval_sec,
				capture_notifications = excluded.capture_notifications,
				capture_authored_prs = excluded.capture_authored_prs,
				capture_review_requests = excluded.capture_review_requests,
				capture_ci_events = excluded.capture_ci_events,
				capture_branches = excluded.capture_branches,
				watched_repos_json = excluded.watched_repos_json,
				ignored_repos_json = excluded.ignored_repos_json,
				mark_read_on_github = excluded.mark_read_on_github,
				updated_at = excluded.updated_at
		`,
			cfg.Profile,
			cfg.Login,
			cfg.Name,
			cfg.APIBase,
			cfg.AuthSource,
			boolToInt(cfg.Enabled),
			cfg.PollIntervalSec,
			boolToInt(cfg.CaptureNotifications),
			boolToInt(cfg.CaptureAuthoredPRs),
			boolToInt(cfg.CaptureReviewRequests),
			boolToInt(cfg.CaptureCIEvents),
			boolToInt(cfg.CaptureBranches),
			string(watchedB),
			string(ignoredB),
			boolToInt(cfg.MarkReadOnGitHub),
			now,
			now,
		)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return s.GetGitHubAccountConfig(ctx, cfg.Profile)
}

func (s *Store) DeleteGitHubAccountConfig(ctx context.Context, profile string) error {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return l1store.ErrNotFound
	}
	return s.base.WithWriteLock(func() error {
		_, err := s.base.DB().ExecContext(ctx, `DELETE FROM brain_github_accounts WHERE profile = ?`, profile)
		return err
	})
}
