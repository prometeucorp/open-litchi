package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// AccountState describes the runtime polling lifecycle of a GitHub account in Brain Core.
type AccountState string

const (
	StateDisabled    AccountState = "disabled"
	StatePolling     AccountState = "polling"
	StateConnected   AccountState = "connected"
	StateAuthMissing AccountState = "auth_missing"
	StateError       AccountState = "error"

	// DefaultCIFailureRecheckTTL is the periodic CI recheck interval for open PRs and active
	// branches whose current HeadSHA previously finished with "failure" (catching workflow
	// reruns on the same SHA that do not bump pr.UpdatedAt).
	DefaultCIFailureRecheckTTL = 60 * time.Second
	// DefaultCICompletedRecheckTTL is the periodic CI recheck interval for open PRs and active
	// branches whose current HeadSHA previously finished with "success" or had no checks yet.
	DefaultCICompletedRecheckTTL = 180 * time.Second

	hydrationActivityLimit = 250
	maxStaleCIRechecks     = 15
)

var deterministicEpochFallback = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

// AccountRuntimeStatus reports live polling telemetry for one GitHub account profile.
type AccountRuntimeStatus struct {
	State            AccountState `json:"state"`
	ResolvedAuth     string       `json:"resolved_auth,omitempty"`
	Login            string       `json:"login,omitempty"`
	PollsCompleted   int64        `json:"polls_completed"`
	ThreadsSynced    int64        `json:"threads_synced"`
	ActivePRsTracked int          `json:"active_prs_tracked"`
	LastPollAt       *time.Time   `json:"last_poll_at,omitempty"`
	LastError        string       `json:"last_error,omitempty"`
}

// ManagerOptions configures the multi-account GitHub polling and hydration Manager.
type ManagerOptions struct {
	Store                 *brainstore.Store
	Client                *Client
	ListProjectRepos      func(ctx context.Context) ([]string, error)
	OnStatusChange        func()
	OnThreadUpsert        func(thread *brainstore.IncomingThread, messages []brainstore.ThreadMessage, removedThreadIDs []string, stage string)
	CIFailureRecheckTTL   time.Duration
	CICompletedRecheckTTL time.Duration
	Now                   func() time.Time
}

type itemWatermark struct {
	discoveryUpdatedAt time.Time
	itemUpdatedAt      time.Time
	latestMsgTime      time.Time
	headSHA            string
	ciState            string
	ciFingerprint      string
	ciCheckedAt        time.Time
	isOpen             bool
	suppressed         bool
	channelName        string
	permalink          string
	mentionsSelf       bool
	captureReason      string
	meta               brainstore.GitHubThreadMeta
}

// Manager supervises background polling goroutines across all enabled GitHub accounts
// and hydrates PRs, Issues, active Branches, Reviews, and CI Check Runs into unified Brain threads.
type Manager struct {
	store                 *brainstore.Store
	client                *Client
	listProjectRepos      func(ctx context.Context) ([]string, error)
	onStatusChange        func()
	onThreadUpsert        func(thread *brainstore.IncomingThread, messages []brainstore.ThreadMessage, removedThreadIDs []string, stage string)
	ciFailureRecheckTTL   time.Duration
	ciCompletedRecheckTTL time.Duration
	nowFn                 func() time.Time

	ctx    context.Context
	cancel context.CancelFunc

	mu           sync.RWMutex
	workers      map[string]*accountWorker
	statuses     map[string]AccountRuntimeStatus
	baselineDone map[string]bool
	pollLocks    map[string]*sync.Mutex
	closed       bool

	cacheMu    sync.Mutex
	watermarks map[string]itemWatermark
}

// NewManager constructs a GitHub polling & hydration Manager tied to parentCtx.
func NewManager(parentCtx context.Context, opts ManagerOptions) (*Manager, error) {
	if opts.Store == nil {
		return nil, errors.New("github manager: store is required")
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cli := opts.Client
	if cli == nil {
		cli = NewClient(ClientOptions{})
	}
	failTTL := opts.CIFailureRecheckTTL
	if failTTL <= 0 {
		failTTL = DefaultCIFailureRecheckTTL
	}
	compTTL := opts.CICompletedRecheckTTL
	if compTTL <= 0 {
		compTTL = DefaultCICompletedRecheckTTL
	}
	ctx, cancel := context.WithCancel(parentCtx)
	return &Manager{
		store:                 opts.Store,
		client:                cli,
		listProjectRepos:      opts.ListProjectRepos,
		onStatusChange:        opts.OnStatusChange,
		onThreadUpsert:        opts.OnThreadUpsert,
		ciFailureRecheckTTL:   failTTL,
		ciCompletedRecheckTTL: compTTL,
		nowFn:                 opts.Now,
		ctx:                   ctx,
		cancel:                cancel,
		workers:               make(map[string]*accountWorker),
		statuses:              make(map[string]AccountRuntimeStatus),
		baselineDone:          make(map[string]bool),
		pollLocks:             make(map[string]*sync.Mutex),
		watermarks:            make(map[string]itemWatermark),
	}, nil
}

// SetCIRecheckTTLs updates the completed-CI recheck TTLs (useful for deterministic fast unit tests).
func (m *Manager) SetCIRecheckTTLs(failureTTL, completedTTL time.Duration) {
	if m == nil {
		return
	}
	m.cacheMu.Lock()
	if failureTTL > 0 {
		m.ciFailureRecheckTTL = failureTTL
	}
	if completedTTL > 0 {
		m.ciCompletedRecheckTTL = completedTTL
	}
	m.cacheMu.Unlock()
}

func (m *Manager) now() time.Time {
	if m != nil && m.nowFn != nil {
		return m.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) ciRecheckTTL(ciState string) time.Duration {
	m.cacheMu.Lock()
	failTTL := m.ciFailureRecheckTTL
	compTTL := m.ciCompletedRecheckTTL
	m.cacheMu.Unlock()
	if failTTL <= 0 {
		failTTL = DefaultCIFailureRecheckTTL
	}
	if compTTL <= 0 {
		compTTL = DefaultCICompletedRecheckTTL
	}
	switch strings.ToLower(strings.TrimSpace(ciState)) {
	case "pending":
		return 0
	case "failure":
		return failTTL
	default: // "success" or ""
		return compTTL
	}
}

func (m *Manager) shouldRecheckCI(wm itemWatermark) bool {
	if strings.TrimSpace(wm.headSHA) == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(wm.ciState), "pending") {
		return true
	}
	if wm.ciCheckedAt.IsZero() {
		return true
	}
	ttl := m.ciRecheckTTL(wm.ciState)
	if ttl <= 0 {
		return true
	}
	return !m.now().Before(wm.ciCheckedAt.Add(ttl))
}

func computeCIFingerprint(ci *CombinedCIResult) string {
	if ci == nil {
		return ""
	}
	failedParts := make([]string, 0, len(ci.FailedChecks))
	for _, fc := range ci.FailedChecks {
		failedParts = append(failedParts, strings.ToLower(strings.TrimSpace(fc.Name))+":"+strings.ToLower(strings.TrimSpace(fc.Conclusion)))
	}
	sort.Strings(failedParts)

	checkParts := make([]string, 0, len(ci.Checks))
	for _, ck := range ci.Checks {
		checkParts = append(checkParts, strings.ToLower(strings.TrimSpace(ck.Name))+":"+strings.ToLower(strings.TrimSpace(ck.Status))+":"+strings.ToLower(strings.TrimSpace(ck.Conclusion)))
	}
	sort.Strings(checkParts)

	return fmt.Sprintf("%s|%d|%d|%d|%d|%s|%s",
		strings.ToLower(strings.TrimSpace(ci.State)),
		ci.TotalCount,
		ci.PassedCount,
		ci.PendingCount,
		len(ci.FailedChecks),
		strings.Join(failedParts, ","),
		strings.Join(checkParts, ","),
	)
}

// Client returns the underlying GitHub API & CLI Client.
func (m *Manager) Client() *Client {
	return m.client
}

// Close stops all active account polling workers cleanly.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.cancel()
	toStop := make([]*accountWorker, 0, len(m.workers))
	for prof, w := range m.workers {
		toStop = append(toStop, w)
		delete(m.workers, prof)
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
}

// Reconcile starts, updates, or stops background polling goroutines to match
// enabled `brain_github_accounts` configurations in SQLite.
func (m *Manager) Reconcile(ctx context.Context) error {
	configs, err := m.store.ListGitHubAccountConfigs(ctx)
	if err != nil {
		return err
	}

	desired := make(map[string]brainstore.GitHubAccountConfig)
	for _, cfg := range configs {
		if cfg.Enabled {
			desired[cfg.Profile] = cfg
		}
	}

	var toStop []*accountWorker
	var toStart []*accountWorker
	statusChanged := false

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}

	for prof, worker := range m.workers {
		cfg, keep := desired[prof]
		if !keep {
			toStop = append(toStop, worker)
			delete(m.workers, prof)
			delete(m.statuses, prof)
			statusChanged = true
		} else {
			worker.updateConfig(cfg)
		}
	}

	// Ensure disabled accounts have no stale non-disabled runtime entry.
	for _, cfg := range configs {
		if !cfg.Enabled {
			if _, had := m.statuses[cfg.Profile]; had {
				delete(m.statuses, cfg.Profile)
				statusChanged = true
			}
		}
	}

	for prof, cfg := range desired {
		if _, exists := m.workers[prof]; !exists {
			w := newAccountWorker(m.ctx, m, cfg)
			m.workers[prof] = w
			if _, hasSt := m.statuses[prof]; !hasSt {
				m.statuses[prof] = AccountRuntimeStatus{
					State: StatePolling,
					Login: strings.TrimSpace(cfg.Login),
				}
			}
			toStart = append(toStart, w)
			statusChanged = true
		}
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
	for _, w := range toStart {
		w.start()
	}
	if statusChanged {
		m.notifyStatusChange()
	}
	return nil
}

// RuntimeStatus returns the live polling telemetry for profile.
func (m *Manager) RuntimeStatus(profile string) AccountRuntimeStatus {
	prof := strings.TrimSpace(profile)
	m.mu.RLock()
	st, ok := m.statuses[prof]
	_, hasWorker := m.workers[prof]
	m.mu.RUnlock()
	if !ok {
		if hasWorker {
			return AccountRuntimeStatus{State: StatePolling}
		}
		return AccountRuntimeStatus{State: StateDisabled}
	}
	if st.LastPollAt != nil {
		cp := *st.LastPollAt
		st.LastPollAt = &cp
	}
	return st
}

// ForceSync executes an immediate poll cycle for profile (or all enabled profiles when empty/"all").
func (m *Manager) ForceSync(ctx context.Context, profile string) (int, error) {
	accounts, explicit, err := m.resolveTargetAccounts(ctx, profile)
	if err != nil {
		return 0, err
	}
	if len(accounts) == 0 {
		return 0, nil
	}

	totalSynced := 0
	var firstErr error
	for _, cfg := range accounts {
		n, pErr := m.executeAccountPoll(ctx, cfg, pollOptions{
			includeReadNotifs: false,
			limit:             25,
			forceStageSync:    false,
			recordRuntime:     cfg.Enabled || explicit,
		})
		totalSynced += n
		if pErr != nil && firstErr == nil {
			firstErr = pErr
		}
	}
	return totalSynced, firstErr
}

// SyncRecent backfills recent GitHub notifications (including read items), authored PRs,
// review requests, and active branches using `stage = "sync"` so Live Brain circuits do not
// mass-fire on historical activity.
func (m *Manager) SyncRecent(ctx context.Context, profile string, limit int) (int, error) {
	if limit <= 0 {
		limit = 20
	} else if limit > 60 {
		limit = 60
	}

	accounts, explicit, err := m.resolveTargetAccounts(ctx, profile)
	if err != nil {
		return 0, err
	}
	if len(accounts) == 0 {
		return 0, nil
	}

	totalSynced := 0
	var firstErr error
	for _, cfg := range accounts {
		n, pErr := m.executeAccountPoll(ctx, cfg, pollOptions{
			includeReadNotifs: true,
			limit:             limit,
			forceStageSync:    true,
			recordRuntime:     cfg.Enabled || explicit,
		})
		totalSynced += n
		if pErr != nil && firstErr == nil {
			firstErr = pErr
		}
	}
	return totalSynced, firstErr
}

// HydrateThread refreshes a single GitHub thread directly from GitHub's REST API,
// bypassing watermark caches.
func (m *Manager) HydrateThread(ctx context.Context, threadID string) (*brainstore.IncomingThread, []brainstore.ThreadMessage, error) {
	res, err := m.HydrateThreadEx(ctx, threadID)
	if err != nil {
		return nil, nil, err
	}
	if res == nil || res.Thread == nil {
		return nil, nil, l1store.ErrNotFound
	}
	return res.Thread, res.Messages, nil
}

// HydrateThreadEx refreshes threadID directly from GitHub (always bypassing watermark caches)
// and reports any merged branch thread IDs in RemovedThreadIDs.
func (m *Manager) HydrateThreadEx(ctx context.Context, threadID string) (*brainstore.UpsertThreadResult, error) {
	th, _, err := m.store.GetThreadDetail(ctx, threadID)
	if err != nil {
		return nil, err
	}

	cfg, cfgErr := m.store.GetGitHubAccountConfig(ctx, th.Profile)
	if cfgErr != nil || cfg == nil {
		d := brainstore.DefaultGitHubAccountConfig(th.Profile, "", "")
		cfg = &d
	}

	selfLogin := strings.TrimSpace(cfg.Login)
	if selfLogin == "" {
		m.mu.RLock()
		if st, ok := m.statuses[th.Profile]; ok && st.Login != "" {
			selfLogin = st.Login
		}
		m.mu.RUnlock()
	}
	if u, _, uErr := m.client.GetAuthenticatedUser(ctx, cfg.APIBase, cfg.AuthSource); uErr == nil && u != nil {
		selfLogin = u.Login
	} else if selfLogin == "" && uErr != nil {
		return nil, errors.New(RedactSecrets(uErr.Error()))
	}

	repoFull := strings.TrimSpace(th.ChannelID)
	if repoFull == "" && th.GitHub != nil {
		repoFull = strings.TrimSpace(th.GitHub.RepoFullName)
	}
	owner, repo, ok := splitOwnerRepo(repoFull)
	if !ok {
		return nil, fmt.Errorf("github hydrate: invalid repository %q on thread %s", repoFull, th.ID)
	}

	var existingReason, existingNotifID string
	if th.GitHub != nil {
		existingReason = strings.TrimSpace(th.GitHub.Reason)
		existingNotifID = strings.TrimSpace(th.GitHub.NotificationID)
	}
	if existingReason == "" {
		existingReason = strings.TrimSpace(th.CaptureReason)
	}

	threadTS := strings.TrimSpace(th.ThreadTS)
	switch {
	case strings.HasPrefix(threadTS, "pr:") || th.ChannelKind == brainstore.ChannelKindGitHubPR || (th.GitHub != nil && strings.EqualFold(th.GitHub.SubjectType, "PullRequest")):
		num := parseThreadNumber(threadTS, "pr:")
		if num <= 0 && th.GitHub != nil {
			num = th.GitHub.Number
		}
		if num <= 0 {
			return nil, fmt.Errorf("github hydrate: missing PR number on thread %s (%s)", th.ID, threadTS)
		}
		uRes, hErr := m.hydratePullRequestFull(ctx, *cfg, selfLogin, owner, repo, num, candidateMeta{
			reason:         existingReason,
			notificationID: existingNotifID,
			mentionsSelf:   th.MentionsSelf,
		}, false)
		if hErr != nil {
			return nil, errors.New(RedactSecrets(hErr.Error()))
		}
		if uRes == nil || uRes.Thread == nil {
			return uRes, nil
		}
		m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "hydrated")
		return uRes, nil

	case strings.HasPrefix(threadTS, "issue:") || th.ChannelKind == brainstore.ChannelKindGitHubIssue || (th.GitHub != nil && strings.EqualFold(th.GitHub.SubjectType, "Issue")):
		num := parseThreadNumber(threadTS, "issue:")
		if num <= 0 && th.GitHub != nil {
			num = th.GitHub.Number
		}
		if num <= 0 {
			return nil, fmt.Errorf("github hydrate: missing Issue number on thread %s (%s)", th.ID, threadTS)
		}
		uRes, hErr := m.hydrateIssueFull(ctx, *cfg, selfLogin, owner, repo, num, candidateMeta{
			reason:         existingReason,
			notificationID: existingNotifID,
			mentionsSelf:   th.MentionsSelf,
		}, false)
		if hErr != nil {
			return nil, errors.New(RedactSecrets(hErr.Error()))
		}
		if uRes == nil || uRes.Thread == nil {
			return uRes, nil
		}
		m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "hydrated")
		return uRes, nil

	case strings.HasPrefix(threadTS, "branch:") || th.ChannelKind == brainstore.ChannelKindGitHubBranch || (th.GitHub != nil && strings.EqualFold(th.GitHub.SubjectType, "Branch")):
		branch := strings.TrimSpace(strings.TrimPrefix(threadTS, "branch:"))
		if branch == "" && th.GitHub != nil {
			branch = strings.TrimSpace(th.GitHub.HeadBranch)
		}
		if branch == "" {
			return nil, fmt.Errorf("github hydrate: missing branch name on thread %s", th.ID)
		}
		// If an open PR now exists for this branch, promote & merge into the PR thread.
		if openPR, prErr := m.client.FindOpenPRForBranch(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, branch); prErr == nil && openPR != nil && openPR.Number > 0 {
			uRes, hErr := m.hydratePullRequestWithLoadedPR(ctx, *cfg, selfLogin, owner, repo, openPR, candidateMeta{
				reason:       firstNonEmpty(existingReason, "author"),
				mentionsSelf: th.MentionsSelf,
			}, false)
			if hErr != nil {
				return nil, errors.New(RedactSecrets(hErr.Error()))
			}
			if uRes == nil || uRes.Thread == nil {
				return uRes, nil
			}
			m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "hydrated")
			return uRes, nil
		}
		uRes, hErr := m.hydrateBranchFull(ctx, *cfg, selfLogin, owner, repo, branch, time.Time{}, false)
		if hErr != nil {
			return nil, errors.New(RedactSecrets(hErr.Error()))
		}
		if uRes == nil || uRes.Thread == nil {
			return uRes, nil
		}
		m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, "hydrated")
		return uRes, nil

	default:
		return nil, fmt.Errorf("github hydrate: unsupported thread kind %q (%s)", th.ChannelKind, threadTS)
	}
}

func (m *Manager) resolveTargetAccounts(ctx context.Context, profile string) ([]brainstore.GitHubAccountConfig, bool, error) {
	prof := strings.TrimSpace(profile)
	if prof != "" && prof != "all" {
		cfg, err := m.store.GetGitHubAccountConfig(ctx, prof)
		if errors.Is(err, l1store.ErrNotFound) {
			d := brainstore.DefaultGitHubAccountConfig(prof, "", "")
			d.Enabled = true
			return []brainstore.GitHubAccountConfig{d}, true, nil
		}
		if err != nil {
			return nil, true, err
		}
		return []brainstore.GitHubAccountConfig{*cfg}, true, nil
	}

	all, err := m.store.ListGitHubAccountConfigs(ctx)
	if err != nil {
		return nil, false, err
	}
	var enabled []brainstore.GitHubAccountConfig
	for _, c := range all {
		if c.Enabled {
			enabled = append(enabled, c)
		}
	}
	return enabled, false, nil
}

func (m *Manager) getPollLock(profile string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lk, ok := m.pollLocks[profile]
	if !ok {
		lk = &sync.Mutex{}
		m.pollLocks[profile] = lk
	}
	return lk
}

func (m *Manager) notifyStatusChange() {
	if m.onStatusChange != nil {
		m.onStatusChange()
	}
}

func (m *Manager) notifyThreadUpsert(th *brainstore.IncomingThread, msgs []brainstore.ThreadMessage, removedIDs []string, stage string) {
	if m.onThreadUpsert != nil && th != nil {
		m.onThreadUpsert(th, msgs, removedIDs, stage)
	}
}

type accountWorker struct {
	manager *Manager
	profile string

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	wakeCh chan struct{}

	cfgMu sync.RWMutex
	cfg   brainstore.GitHubAccountConfig
}

func newAccountWorker(parentCtx context.Context, mgr *Manager, cfg brainstore.GitHubAccountConfig) *accountWorker {
	ctx, cancel := context.WithCancel(parentCtx)
	return &accountWorker{
		manager: mgr,
		profile: cfg.Profile,
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		wakeCh:  make(chan struct{}, 1),
		cfg:     cfg,
	}
}

func (w *accountWorker) start() {
	go w.run()
}

func (w *accountWorker) stop() {
	w.cancel()
	<-w.done
}

func (w *accountWorker) snapshotConfig() brainstore.GitHubAccountConfig {
	w.cfgMu.RLock()
	defer w.cfgMu.RUnlock()
	return w.cfg
}

func (w *accountWorker) updateConfig(next brainstore.GitHubAccountConfig) {
	w.cfgMu.Lock()
	prevInterval := w.cfg.PollIntervalSec
	prevAuth := w.cfg.AuthSource
	prevBase := w.cfg.APIBase
	w.cfg = next
	w.cfgMu.Unlock()

	if next.PollIntervalSec != prevInterval || next.AuthSource != prevAuth || next.APIBase != prevBase {
		select {
		case w.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (w *accountWorker) pollInterval() time.Duration {
	sec := w.snapshotConfig().PollIntervalSec
	if sec < brainstore.MinGitHubPollIntervalSec {
		sec = brainstore.MinGitHubPollIntervalSec
	} else if sec > brainstore.MaxGitHubPollIntervalSec {
		sec = brainstore.MaxGitHubPollIntervalSec
	}
	return time.Duration(sec) * time.Second
}

func (w *accountWorker) run() {
	defer close(w.done)

	w.runTick()

	for {
		timer := time.NewTimer(w.pollInterval())
		select {
		case <-w.ctx.Done():
			timer.Stop()
			return
		case <-w.wakeCh:
			timer.Stop()
			if w.ctx.Err() != nil {
				return
			}
		case <-timer.C:
			w.runTick()
		}
	}
}

func (w *accountWorker) runTick() {
	if w.ctx.Err() != nil {
		return
	}
	cfg := w.snapshotConfig()
	pollCtx, cancel := context.WithTimeout(w.ctx, 90*time.Second)
	defer cancel()

	_, _ = w.manager.executeAccountPoll(pollCtx, cfg, pollOptions{
		includeReadNotifs: false,
		limit:             25,
		forceStageSync:    false,
		recordRuntime:     true,
	})
}

type pollOptions struct {
	includeReadNotifs bool
	limit             int
	forceStageSync    bool
	recordRuntime     bool
}

type candidateMeta struct {
	owner              string
	repo               string
	number             int
	isPR               bool
	reason             string
	notificationID     string
	notifUnread        bool
	mentionsSelf       bool
	discoveryUpdatedAt time.Time
}

type branchCandidate struct {
	owner              string
	repo               string
	branch             string
	headSHA            string
	discoveryUpdatedAt time.Time
}

func (m *Manager) executeAccountPoll(ctx context.Context, cfg brainstore.GitHubAccountConfig, opts pollOptions) (int, error) {
	pollLock := m.getPollLock(cfg.Profile)
	pollLock.Lock()
	defer pollLock.Unlock()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if opts.recordRuntime && cfg.Enabled {
		m.mu.Lock()
		if !m.closed {
			prev := m.statuses[cfg.Profile]
			prev.State = StatePolling
			if prev.Login == "" && cfg.Login != "" {
				prev.Login = cfg.Login
			}
			m.statuses[cfg.Profile] = prev
		}
		m.mu.Unlock()
	}

	user, resolvedSrc, authErr := m.client.GetAuthenticatedUser(ctx, cfg.APIBase, cfg.AuthSource)
	if authErr != nil {
		cleanErr := RedactSecrets(authErr.Error())
		if opts.recordRuntime {
			st := classifyAuthErrorState(authErr)
			now := time.Now().UTC()
			m.mu.Lock()
			if !m.closed && (cfg.Enabled || m.workers[cfg.Profile] != nil) {
				prev := m.statuses[cfg.Profile]
				prev.State = st
				if resolvedSrc != "" {
					prev.ResolvedAuth = resolvedSrc
				}
				if prev.Login == "" && cfg.Login != "" {
					prev.Login = cfg.Login
				}
				prev.LastPollAt = &now
				prev.LastError = cleanErr
				m.statuses[cfg.Profile] = prev
			}
			m.mu.Unlock()
			m.notifyStatusChange()
		}
		return 0, errors.New(cleanErr)
	}

	selfLogin := strings.TrimSpace(user.Login)
	if strings.TrimSpace(cfg.Login) == "" || (strings.TrimSpace(cfg.Name) == "" && strings.TrimSpace(user.Name) != "") {
		if strings.TrimSpace(cfg.Login) == "" {
			cfg.Login = selfLogin
		}
		if strings.TrimSpace(cfg.Name) == "" && strings.TrimSpace(user.Name) != "" {
			cfg.Name = strings.TrimSpace(user.Name)
		}
		if saved, uErr := m.store.UpsertGitHubAccountConfig(ctx, cfg); uErr == nil && saved != nil {
			cfg = *saved
			m.mu.RLock()
			w := m.workers[cfg.Profile]
			m.mu.RUnlock()
			if w != nil {
				w.updateConfig(cfg)
			}
		}
	}

	m.mu.RLock()
	alreadyBaseline := m.baselineDone[cfg.Profile]
	m.mu.RUnlock()
	isInitialSync := opts.forceStageSync || !alreadyBaseline

	projectRepos := m.loadProjectRepoSet(ctx)

	limit := opts.limit
	if limit <= 0 {
		limit = 25
	}

	// Collect PR & Issue candidates across Notifications, Authored PRs, and Review Requests.
	candidatesByKey := make(map[string]*candidateMeta)
	var candidateOrder []string
	upsertCandidate := func(c candidateMeta) {
		if c.owner == "" || c.repo == "" || c.number <= 0 {
			return
		}
		full := c.owner + "/" + c.repo
		if !repoAllowed(full, cfg) {
			return
		}
		key := strings.ToLower(full) + "#" + strconv.Itoa(c.number)
		existing, ok := candidatesByKey[key]
		if !ok {
			cp := c
			candidatesByKey[key] = &cp
			candidateOrder = append(candidateOrder, key)
			return
		}
		if c.isPR {
			existing.isPR = true
		}
		if c.notifUnread {
			existing.notifUnread = true
		}
		if c.mentionsSelf {
			existing.mentionsSelf = true
		}
		if c.notificationID != "" && existing.notificationID == "" {
			existing.notificationID = c.notificationID
		}
		existing.reason = mergeCandidateReason(existing.reason, c.reason)
		if c.discoveryUpdatedAt.After(existing.discoveryUpdatedAt) {
			existing.discoveryUpdatedAt = c.discoveryUpdatedAt
		}
	}

	var firstPollErr error
	recordSubErr := func(err error) {
		if err != nil && firstPollErr == nil {
			firstPollErr = err
		}
	}

	// 1. Notifications
	if cfg.CaptureNotifications {
		notifLimit := limit * 2
		if notifLimit < 40 {
			notifLimit = 40
		}
		if notifLimit > 100 {
			notifLimit = 100
		}
		notifs, nErr := m.client.ListNotifications(ctx, cfg.APIBase, cfg.AuthSource, opts.includeReadNotifs, notifLimit)
		if nErr != nil {
			recordSubErr(nErr)
		} else {
			for _, n := range notifs {
				owner, repo, num, isPR, ok := parseNotificationSubject(n)
				if !ok {
					continue
				}
				reason := strings.ToLower(strings.TrimSpace(n.Reason))
				mentions := reason == "mention" || reason == "team_mention"
				upsertCandidate(candidateMeta{
					owner:              owner,
					repo:               repo,
					number:             num,
					isPR:               isPR,
					reason:             reason,
					notificationID:     strings.TrimSpace(n.ID),
					notifUnread:        n.Unread,
					mentionsSelf:       mentions,
					discoveryUpdatedAt: n.UpdatedAt.UTC(),
				})
			}
		}
	}

	// 2. Authored PRs
	if cfg.CaptureAuthoredPRs && selfLogin != "" {
		items, sErr := m.client.SearchIssuesAndPRs(ctx, cfg.APIBase, cfg.AuthSource, "is:pr author:"+selfLogin, limit)
		if sErr != nil {
			recordSubErr(sErr)
		} else {
			for _, item := range items {
				owner, repo, ok := parseSearchItemRepo(item)
				if !ok || item.Number <= 0 {
					continue
				}
				upsertCandidate(candidateMeta{
					owner:              owner,
					repo:               repo,
					number:             item.Number,
					isPR:               true,
					reason:             "author",
					discoveryUpdatedAt: item.UpdatedAt.UTC(),
				})
			}
		}
	}

	// 3. Review Requests
	if cfg.CaptureReviewRequests && selfLogin != "" {
		items, sErr := m.client.SearchIssuesAndPRs(ctx, cfg.APIBase, cfg.AuthSource, "is:pr is:open review-requested:"+selfLogin, limit)
		if sErr != nil {
			recordSubErr(sErr)
		} else {
			for _, item := range items {
				owner, repo, ok := parseSearchItemRepo(item)
				if !ok || item.Number <= 0 {
					continue
				}
				upsertCandidate(candidateMeta{
					owner:              owner,
					repo:               repo,
					number:             item.Number,
					isPR:               true,
					reason:             "review_requested",
					discoveryUpdatedAt: item.UpdatedAt.UTC(),
				})
			}
		}
	}

	// Prioritize registered Open Litchi project repositories first, then most recently updated.
	sort.SliceStable(candidateOrder, func(i, j int) bool {
		ci := candidatesByKey[candidateOrder[i]]
		cj := candidatesByKey[candidateOrder[j]]
		_, iProj := projectRepos[strings.ToLower(ci.owner+"/"+ci.repo)]
		_, jProj := projectRepos[strings.ToLower(cj.owner+"/"+cj.repo)]
		if iProj != jProj {
			return iProj
		}
		return ci.discoveryUpdatedAt.After(cj.discoveryUpdatedAt)
	})

	syncedCount := 0
	openPRBranches := make(map[string]struct{})
	visitedWatermarks := make(map[string]struct{})

	for _, key := range candidateOrder {
		if ctx.Err() != nil {
			break
		}
		cand := *candidatesByKey[key]
		incUnread := cand.notifUnread
		if !isInitialSync {
			incUnread = true
		}

		full := cand.owner + "/" + cand.repo
		if cand.isPR {
			visitedWatermarks[m.watermarkMapKey(cfg.Profile, full, fmt.Sprintf("pr:%d", cand.number))] = struct{}{}
		} else {
			visitedWatermarks[m.watermarkMapKey(cfg.Profile, full, fmt.Sprintf("issue:%d", cand.number))] = struct{}{}
		}

		synced, openHeadBranch, hErr := m.syncPRorIssueCandidate(ctx, cfg, selfLogin, cand, isInitialSync, incUnread)
		if hErr != nil {
			recordSubErr(hErr)
			continue
		}
		if openHeadBranch != "" {
			bKey := strings.ToLower(cand.owner+"/"+cand.repo) + "#" + strings.ToLower(openHeadBranch)
			openPRBranches[bKey] = struct{}{}
		}
		if synced {
			syncedCount++
		}
	}

	// 4. Active Branches without an open PR
	if cfg.CaptureBranches && selfLogin != "" && ctx.Err() == nil {
		events, eErr := m.client.ListUserEvents(ctx, cfg.APIBase, cfg.AuthSource, selfLogin, 40)
		if eErr != nil {
			recordSubErr(eErr)
		} else {
			branches := extractBranchCandidates(events, cfg, projectRepos)
			for _, bc := range branches {
				if ctx.Err() != nil {
					break
				}
				bKey := strings.ToLower(bc.owner+"/"+bc.repo) + "#" + strings.ToLower(bc.branch)
				if _, hasOpenPR := openPRBranches[bKey]; hasOpenPR {
					continue
				}

				visitedWatermarks[m.watermarkMapKey(cfg.Profile, bc.owner+"/"+bc.repo, "branch:"+bc.branch)] = struct{}{}

				synced, bErr := m.syncBranchCandidate(ctx, cfg, selfLogin, bc, isInitialSync)
				if bErr != nil {
					recordSubErr(bErr)
					continue
				}
				if synced {
					syncedCount++
				}
			}
		}
	}

	// 5. Periodic CI recheck for tracked open PRs and active branches that were not returned in
	// candidate discovery on this tick (e.g. read notification-only PRs or branches whose push
	// event aged out of /users/{login}/events), catching workflow reruns on the same HeadSHA.
	if cfg.CaptureCIEvents && !isInitialSync && ctx.Err() == nil {
		extraSynced, extraErr := m.recheckStaleTrackedCI(ctx, cfg, selfLogin, visitedWatermarks, openPRBranches)
		if extraErr != nil {
			recordSubErr(extraErr)
		}
		syncedCount += extraSynced
	}

	// Mark initial baseline completed once at least one poll runs without fatal context cancellation.
	if ctx.Err() == nil {
		m.mu.Lock()
		m.baselineDone[cfg.Profile] = true
		m.mu.Unlock()
	}

	activePRs := m.countOpenTrackedPRs(ctx, cfg.Profile)
	now := time.Now().UTC()

	if opts.recordRuntime {
		m.mu.Lock()
		if !m.closed && (cfg.Enabled || m.workers[cfg.Profile] != nil) {
			prev := m.statuses[cfg.Profile]
			prev.State = StateConnected
			prev.ResolvedAuth = resolvedSrc
			prev.Login = selfLogin
			prev.PollsCompleted++
			prev.ThreadsSynced += int64(syncedCount)
			prev.ActivePRsTracked = activePRs
			prev.LastPollAt = &now
			if firstPollErr != nil && syncedCount == 0 {
				prev.LastError = RedactSecrets(firstPollErr.Error())
			} else {
				prev.LastError = ""
			}
			m.statuses[cfg.Profile] = prev
		}
		m.mu.Unlock()
		m.notifyStatusChange()
	}

	return syncedCount, nil
}

func (m *Manager) syncPRorIssueCandidate(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	cand candidateMeta,
	isInitialSync bool,
	incUnread bool,
) (synced bool, openHeadBranch string, err error) {
	full := cand.owner + "/" + cand.repo
	kindKey := "issue:" + strconv.Itoa(cand.number)
	if cand.isPR {
		kindKey = "pr:" + strconv.Itoa(cand.number)
	}

	if m.isCandidateSuppressedByTombstone(ctx, cfg.Profile, full, kindKey, cand.discoveryUpdatedAt, "", cand.reason, cand.mentionsSelf, cand.isPR, cfg.CaptureCIEvents) {
		return false, "", nil
	}

	if wm, ok := m.getWatermark(cfg.Profile, full, kindKey); ok {
		if wm.isOpen && wm.meta.HeadBranch != "" {
			openHeadBranch = wm.meta.HeadBranch
		}
		notifNeedsAttach := !wm.suppressed && cand.notificationID != "" && wm.meta.NotificationID == ""
		reasonEscalated := candidateEscalatedOverWatermark(cand, wm)
		discoveryUnchanged := !cand.discoveryUpdatedAt.IsZero() &&
			!wm.discoveryUpdatedAt.IsZero() &&
			!cand.discoveryUpdatedAt.After(wm.discoveryUpdatedAt) &&
			(wm.itemUpdatedAt.IsZero() || !cand.discoveryUpdatedAt.After(wm.itemUpdatedAt))

		if discoveryUnchanged && !notifNeedsAttach && !reasonEscalated {
			if cand.isPR && wm.isOpen && cfg.CaptureCIEvents && m.shouldRecheckCI(wm) {
				changed, ciErr := m.recheckCI(ctx, cfg, selfLogin, cand.owner, cand.repo, fmt.Sprintf("pr:%d", cand.number), brainstore.ChannelKindGitHubPR, kindKey, wm, isInitialSync, incUnread)
				return changed, openHeadBranch, ciErr
			}
			return false, openHeadBranch, nil
		}
	}

	if cand.isPR {
		pr, prErr := m.client.GetPullRequest(ctx, cfg.APIBase, cfg.AuthSource, cand.owner, cand.repo, cand.number)
		if prErr != nil {
			return false, "", prErr
		}
		isOpen := strings.EqualFold(pr.State, "open") && !pr.Merged && pr.MergedAt == nil
		if isOpen && pr.Head.Ref != "" {
			openHeadBranch = pr.Head.Ref
		}
		isAuthoredByMe := selfLogin != "" && strings.EqualFold(pr.User.Login, selfLogin)
		bodyMentions := !isAuthoredByMe && mentionsGitHubLogin(pr.Body, selfLogin)
		prRequestsMyReview := !isAuthoredByMe && prRequestsReviewer(pr, selfLogin)

		// Second-level watermark check against authoritative pr.UpdatedAt + pr.Head.SHA.
		if wm, ok := m.getWatermark(cfg.Profile, full, kindKey); ok {
			notifNeedsAttach := !wm.suppressed && cand.notificationID != "" && wm.meta.NotificationID == ""
			reasonEscalated := candidateEscalatedOverWatermark(cand, wm) ||
				(bodyMentions && !wm.mentionsSelf) ||
				(prRequestsMyReview && !strings.EqualFold(wm.meta.Reason, "review_requested")) ||
				(isOpen && !wm.isOpen)
			if !notifNeedsAttach && !reasonEscalated && !wm.itemUpdatedAt.IsZero() && pr.UpdatedAt.UTC().Equal(wm.itemUpdatedAt) && strings.TrimSpace(pr.Head.SHA) == wm.headSHA {
				if cand.discoveryUpdatedAt.After(wm.discoveryUpdatedAt) {
					wm.discoveryUpdatedAt = cand.discoveryUpdatedAt
					m.setWatermark(cfg.Profile, full, kindKey, wm)
				}
				if isOpen && cfg.CaptureCIEvents && m.shouldRecheckCI(wm) {
					changed, ciErr := m.recheckCI(ctx, cfg, selfLogin, cand.owner, cand.repo, fmt.Sprintf("pr:%d", cand.number), brainstore.ChannelKindGitHubPR, kindKey, wm, isInitialSync, incUnread)
					return changed, openHeadBranch, ciErr
				}
				return false, openHeadBranch, nil
			}
		}

		// If dismissed while CI was pending, check whether SHA changed, actionable state/mention/review
		// woke the thread, or CI reached a terminal state before issuing comment/review detail REST calls.
		if d, dErr := m.store.GetDismissedThread(ctx, cfg.Profile, full, kindKey); dErr == nil && d != nil {
			discTime := maxTime(cand.discoveryUpdatedAt, pr.UpdatedAt.UTC())
			sameDisc := discTime.IsZero() || discTime.UnixNano() <= d.DismissedEventNs
			sameSHA := strings.TrimSpace(pr.Head.SHA) == "" || strings.EqualFold(strings.TrimSpace(pr.Head.SHA), strings.TrimSpace(d.GHHeadSHA))
			reopened := isOpen && (strings.EqualFold(d.GHState, "closed") || strings.EqualFold(d.GHState, "merged"))
			reviewReqAdded := (strings.EqualFold(cand.reason, "review_requested") || prRequestsMyReview) &&
				!strings.EqualFold(d.GHReason, "review_requested")
			mentionAdded := ((cand.mentionsSelf || bodyMentions) && !d.MentionsSelf) ||
				(isMentionReason(cand.reason) && !isMentionReason(d.GHReason))
			if sameDisc && sameSHA && !reopened && !reviewReqAdded && !mentionAdded {
				dCI := strings.ToLower(strings.TrimSpace(d.GHCIStatus))
				if !cfg.CaptureCIEvents || dCI == "success" || dCI == "failure" || strings.TrimSpace(pr.Head.SHA) == "" {
					return false, openHeadBranch, nil
				}
				ciRes, ciErr := m.client.GetCombinedCIStatus(ctx, cfg.APIBase, cfg.AuthSource, cand.owner, cand.repo, pr.Head.SHA)
				if ciErr != nil {
					return false, openHeadBranch, ciErr
				}
				if ciRes == nil || ciRes.State == "" || ciRes.State == "pending" || strings.EqualFold(ciRes.State, dCI) {
					return false, openHeadBranch, nil
				}
			}
		}

		prevWM, hadPrev := m.getWatermark(cfg.Profile, full, kindKey)
		uRes, hErr := m.hydratePullRequestWithLoadedPR(ctx, cfg, selfLogin, cand.owner, cand.repo, pr, cand, incUnread)
		if hErr != nil {
			return false, openHeadBranch, hErr
		}
		if uRes == nil || uRes.Thread == nil {
			return false, openHeadBranch, nil
		}
		newWM, _ := m.getWatermark(cfg.Profile, full, kindKey)
		ciChanged := hadPrev && prevWM.ciState != newWM.ciState && (newWM.ciState == "failure" || newWM.ciState == "success")
		stage := pickPollStage(isInitialSync, uRes.AddedCount, ciChanged)
		m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
		return true, openHeadBranch, nil
	}

	uRes, hErr := m.hydrateIssueFull(ctx, cfg, selfLogin, cand.owner, cand.repo, cand.number, cand, incUnread)
	if hErr != nil {
		return false, "", hErr
	}
	if uRes == nil || uRes.Thread == nil {
		return false, "", nil
	}
	if uRes.Thread.GitHub != nil && strings.EqualFold(uRes.Thread.GitHub.State, "open") && uRes.Thread.GitHub.HeadBranch != "" {
		openHeadBranch = uRes.Thread.GitHub.HeadBranch
	}
	stage := pickPollStage(isInitialSync, uRes.AddedCount, false)
	m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
	return true, openHeadBranch, nil
}

func (m *Manager) syncBranchCandidate(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	bc branchCandidate,
	isInitialSync bool,
) (bool, error) {
	full := bc.owner + "/" + bc.repo
	kindKey := "branch:" + bc.branch

	// Always check whether an open PR now exists for this branch so `branch:<name>` upgrades to `pr:<num>`.
	if openPR, prErr := m.client.FindOpenPRForBranch(ctx, cfg.APIBase, cfg.AuthSource, bc.owner, bc.repo, bc.branch); prErr == nil && openPR != nil && openPR.Number > 0 {
		prKindKey := fmt.Sprintf("pr:%d", openPR.Number)
		prDisc := maxTime(openPR.UpdatedAt.UTC(), bc.discoveryUpdatedAt)
		if m.isCandidateSuppressedByTombstone(ctx, cfg.Profile, full, prKindKey, prDisc, openPR.Head.SHA, "author", false, true, cfg.CaptureCIEvents) {
			m.deleteWatermark(cfg.Profile, full, kindKey)
			return false, nil
		}
		prevWM, hadPrev := m.getWatermark(cfg.Profile, full, prKindKey)
		uRes, hErr := m.hydratePullRequestWithLoadedPR(ctx, cfg, selfLogin, bc.owner, bc.repo, openPR, candidateMeta{
			owner:              bc.owner,
			repo:               bc.repo,
			number:             openPR.Number,
			isPR:               true,
			reason:             "author",
			discoveryUpdatedAt: prDisc,
		}, !isInitialSync)
		if hErr != nil {
			return false, hErr
		}
		m.deleteWatermark(cfg.Profile, full, kindKey)
		if uRes == nil || uRes.Thread == nil {
			return false, nil
		}
		newWM, _ := m.getWatermark(cfg.Profile, full, prKindKey)
		ciChanged := hadPrev && prevWM.ciState != newWM.ciState && (newWM.ciState == "failure" || newWM.ciState == "success")
		stage := pickPollStage(isInitialSync, uRes.AddedCount, ciChanged)
		m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
		return true, nil
	}

	if m.isCandidateSuppressedByTombstone(ctx, cfg.Profile, full, kindKey, bc.discoveryUpdatedAt, bc.headSHA, "branch_activity", false, true, cfg.CaptureCIEvents) {
		return false, nil
	}

	if wm, ok := m.getWatermark(cfg.Profile, full, kindKey); ok {
		sameTip := false
		if bc.headSHA != "" && wm.headSHA != "" {
			sameTip = strings.EqualFold(bc.headSHA, wm.headSHA)
		} else if !bc.discoveryUpdatedAt.IsZero() && !wm.discoveryUpdatedAt.IsZero() {
			sameTip = !bc.discoveryUpdatedAt.After(wm.discoveryUpdatedAt)
		}
		if sameTip {
			if cfg.CaptureCIEvents && wm.isOpen && m.shouldRecheckCI(wm) {
				return m.recheckCI(ctx, cfg, selfLogin, bc.owner, bc.repo, "branch:"+bc.branch, brainstore.ChannelKindGitHubBranch, kindKey, wm, isInitialSync, !isInitialSync)
			}
			return false, nil
		}
	}

	prevWM, hadPrev := m.getWatermark(cfg.Profile, full, kindKey)
	uRes, hErr := m.hydrateBranchFull(ctx, cfg, selfLogin, bc.owner, bc.repo, bc.branch, bc.discoveryUpdatedAt, !isInitialSync)
	if hErr != nil {
		// Deleted branches return HTTP 404; skip cleanly without failing the account poll.
		if strings.Contains(hErr.Error(), "HTTP 404") || strings.Contains(hErr.Error(), "default branch") {
			return false, nil
		}
		return false, hErr
	}
	if uRes == nil || uRes.Thread == nil {
		return false, nil
	}
	newWM, _ := m.getWatermark(cfg.Profile, full, kindKey)
	ciChanged := hadPrev && prevWM.ciState != newWM.ciState && (newWM.ciState == "failure" || newWM.ciState == "success")
	stage := pickPollStage(isInitialSync, uRes.AddedCount, ciChanged)
	m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
	return true, nil
}

func (m *Manager) recheckStaleTrackedCI(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	visitedWatermarks map[string]struct{},
	openPRBranches map[string]struct{},
) (int, error) {
	type staleTarget struct {
		repoFull    string
		kindKey     string
		channelKind string
		wm          itemWatermark
	}

	profLower := strings.ToLower(strings.TrimSpace(cfg.Profile))
	prefix := profLower + "|"

	m.cacheMu.Lock()
	var targets []staleTarget
	for mapKey, wm := range m.watermarks {
		if !strings.HasPrefix(mapKey, prefix) {
			continue
		}
		if _, visited := visitedWatermarks[mapKey]; visited {
			continue
		}
		if !wm.isOpen || wm.suppressed || strings.TrimSpace(wm.headSHA) == "" {
			continue
		}
		rest := mapKey[len(prefix):]
		repoPart, kindKey, ok := strings.Cut(rest, "|")
		if !ok || repoPart == "" || kindKey == "" {
			continue
		}
		var chKind string
		switch {
		case strings.HasPrefix(kindKey, "pr:"):
			chKind = brainstore.ChannelKindGitHubPR
		case strings.HasPrefix(kindKey, "branch:"):
			if !cfg.CaptureBranches {
				continue
			}
			branchName := strings.TrimPrefix(kindKey, "branch:")
			if _, hasOpenPR := openPRBranches[repoPart+"#"+strings.ToLower(branchName)]; hasOpenPR {
				continue
			}
			chKind = brainstore.ChannelKindGitHubBranch
		default:
			continue
		}
		// Preserve authoritative RepoFullName casing when available on meta.
		full := firstNonEmpty(wm.meta.RepoFullName, repoPart)
		targets = append(targets, staleTarget{
			repoFull:    full,
			kindKey:     kindKey,
			channelKind: chKind,
			wm:          wm,
		})
	}
	m.cacheMu.Unlock()

	due := make([]staleTarget, 0, len(targets))
	for _, t := range targets {
		if !repoAllowed(t.repoFull, cfg) {
			continue
		}
		if !m.shouldRecheckCI(t.wm) {
			continue
		}
		due = append(due, t)
	}
	if len(due) == 0 {
		return 0, nil
	}

	sort.SliceStable(due, func(i, j int) bool {
		return due[i].wm.ciCheckedAt.Before(due[j].wm.ciCheckedAt)
	})
	if len(due) > maxStaleCIRechecks {
		due = due[:maxStaleCIRechecks]
	}

	synced := 0
	var firstErr error
	for _, t := range due {
		if ctx.Err() != nil {
			break
		}
		owner, repo, ok := splitOwnerRepo(t.repoFull)
		if !ok {
			continue
		}
		full := owner + "/" + repo
		tracked, tErr := m.store.HasTrackedThread(ctx, cfg.Profile, full, t.kindKey)
		if tErr != nil || !tracked {
			m.deleteWatermark(cfg.Profile, full, t.kindKey)
			continue
		}
		changed, rErr := m.recheckCI(ctx, cfg, selfLogin, owner, repo, t.kindKey, t.channelKind, t.kindKey, t.wm, false, true)
		if rErr != nil {
			if firstErr == nil {
				firstErr = rErr
			}
			continue
		}
		if changed {
			synced++
		}
	}
	return synced, firstErr
}

func (m *Manager) recheckCI(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	owner string,
	repo string,
	threadTS string,
	channelKind string,
	kindKey string,
	wm itemWatermark,
	isInitialSync bool,
	incUnread bool,
) (bool, error) {
	ci, err := m.client.GetCombinedCIStatus(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, wm.headSHA)
	if err != nil {
		return false, err
	}
	full := owner + "/" + repo
	checkedAt := m.now()
	nextFP := computeCIFingerprint(ci)
	if ci == nil || (ci.State == wm.ciState && nextFP == wm.ciFingerprint) {
		wm.ciCheckedAt = checkedAt
		if wm.ciFingerprint == "" {
			wm.ciFingerprint = nextFP
		}
		m.setWatermark(cfg.Profile, full, kindKey, wm)
		return false, nil
	}

	if wm.suppressed {
		// When a dismissed thread wakes due to a CI state transition, run full hydration so
		// the resurrected SQLite thread includes its complete PR/Branch conversation history.
		if strings.HasPrefix(threadTS, "pr:") {
			num := parseThreadNumber(threadTS, "pr:")
			if num > 0 {
				uRes, hErr := m.hydratePullRequestFull(ctx, cfg, selfLogin, owner, repo, num, candidateMeta{
					owner:              owner,
					repo:               repo,
					number:             num,
					isPR:               true,
					reason:             wm.meta.Reason,
					notificationID:     wm.meta.NotificationID,
					mentionsSelf:       wm.mentionsSelf,
					discoveryUpdatedAt: wm.discoveryUpdatedAt,
				}, incUnread)
				if hErr != nil {
					return false, hErr
				}
				if uRes == nil || uRes.Thread == nil {
					return false, nil
				}
				ciTransitioned := ci.State == "failure" || ci.State == "success"
				stage := pickPollStage(isInitialSync, uRes.AddedCount, ciTransitioned)
				m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
				return true, nil
			}
		} else if strings.HasPrefix(threadTS, "branch:") {
			branch := strings.TrimPrefix(threadTS, "branch:")
			uRes, hErr := m.hydrateBranchFull(ctx, cfg, selfLogin, owner, repo, branch, wm.discoveryUpdatedAt, incUnread)
			if hErr != nil {
				return false, hErr
			}
			if uRes == nil || uRes.Thread == nil {
				return false, nil
			}
			ciTransitioned := ci.State == "failure" || ci.State == "success"
			stage := pickPollStage(isInitialSync, uRes.AddedCount, ciTransitioned)
			m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
			return true, nil
		}
	}

	prevState := wm.ciState
	wm.ciState = ci.State
	wm.ciFingerprint = nextFP
	wm.ciCheckedAt = checkedAt
	applyCIResultToMeta(&wm.meta, ci)

	anchor := wm.itemUpdatedAt
	if prevState != "" && wm.latestMsgTime.After(anchor) {
		// On a CI rerun / transition after an earlier CI state on the same SHA, ensure the
		// synthetic CI message timestamp advances strictly past previous thread messages so
		// LastMessageTS, PreviewText, and Live Brain deduplication reflect the new result.
		anchor = wm.latestMsgTime
	}

	var msgs []brainstore.ThreadMessage
	if ciMsg, ok := buildCIMessage(cfg.Profile, full, threadTS, wm.headSHA, ci, wm.latestMsgTime, anchor); ok {
		msgs = append(msgs, ciMsg)
		if ciMsg.MessageTime.After(wm.latestMsgTime) {
			wm.latestMsgTime = ciMsg.MessageTime
		}
	}

	stageHint := "hydrated"
	if isInitialSync {
		stageHint = "sync"
	}
	metaCopy := wm.meta
	uRes, uErr := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         cfg.Profile,
		WorkspaceID:     firstNonEmpty(selfLogin, cfg.Profile),
		WorkspaceName:   workspaceDisplayName(selfLogin, cfg.Profile),
		ChannelID:       full,
		ChannelName:     wm.channelName,
		ChannelKind:     channelKind,
		ThreadTS:        threadTS,
		IsActualThread:  true,
		CaptureReason:   wm.captureReason,
		MentionsSelf:    wm.mentionsSelf,
		Permalink:       wm.permalink,
		GitHub:          &metaCopy,
		MarkHydrated:    true,
		IncrementUnread: incUnread,
		Stage:           stageHint,
		Messages:        msgs,
	})
	if uErr != nil {
		return false, uErr
	}
	if uRes == nil || uRes.Thread == nil {
		m.deleteWatermark(cfg.Profile, full, kindKey)
		return false, nil
	}
	m.setWatermark(cfg.Profile, full, kindKey, wm)

	ciTransitioned := ci.State == "failure" || ci.State == "success"
	stage := pickPollStage(isInitialSync, uRes.AddedCount, ciTransitioned)
	m.notifyThreadUpsert(uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs, stage)
	return true, nil
}

func (m *Manager) hydratePullRequestFull(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	owner string,
	repo string,
	number int,
	cand candidateMeta,
	incUnread bool,
) (*brainstore.UpsertThreadResult, error) {
	pr, err := m.client.GetPullRequest(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, number)
	if err != nil {
		return nil, err
	}
	return m.hydratePullRequestWithLoadedPR(ctx, cfg, selfLogin, owner, repo, pr, cand, incUnread)
}

func (m *Manager) hydratePullRequestWithLoadedPR(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	owner string,
	repo string,
	pr *PullRequest,
	cand candidateMeta,
	incUnread bool,
) (*brainstore.UpsertThreadResult, error) {
	full := owner + "/" + repo
	threadTS := fmt.Sprintf("pr:%d", pr.Number)

	comments, _ := m.client.ListIssueComments(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, pr.Number, hydrationActivityLimit)
	allReviews, reviewsErr := m.client.ListPullReviews(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, pr.Number, 0)
	reviewComments, _ := m.client.ListPullReviewComments(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, pr.Number, hydrationActivityLimit)

	var ciRes *CombinedCIResult
	var ciCheckedAt time.Time
	if cfg.CaptureCIEvents && strings.TrimSpace(pr.Head.SHA) != "" {
		ciRes, _ = m.client.GetCombinedCIStatus(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, pr.Head.SHA)
		ciCheckedAt = m.now()
	}

	mentionsSelf := cand.mentionsSelf || cand.reason == "mention" || cand.reason == "team_mention"
	isAuthoredByMe := selfLogin != "" && strings.EqualFold(pr.User.Login, selfLogin)

	var msgs []brainstore.ThreadMessage
	prCreated := firstNonZeroTime(pr.CreatedAt, pr.UpdatedAt, deterministicEpochFallback)
	latestMsgTime := prCreated

	// 1. Root PR message
	rootHeader := fmt.Sprintf("[PR #%d · %s → %s] %s", pr.Number, pr.Head.Ref, pr.Base.Ref, strings.TrimSpace(pr.Title))
	rootText := rootHeader
	if body := strings.TrimSpace(pr.Body); body != "" {
		rootText = rootHeader + "\n\n" + body
	}
	if !isAuthoredByMe && mentionsGitHubLogin(pr.Body, selfLogin) {
		mentionsSelf = true
	}
	rootKey := fmt.Sprintf("gh:pr:%s#%d:opened", full, pr.Number)
	msgs = append(msgs, brainstore.ThreadMessage{
		Profile:      cfg.Profile,
		ChannelID:    full,
		MessageTS:    brainstore.FormatGitHubEventTS(prCreated, rootKey),
		ThreadTS:     threadTS,
		AuthorID:     firstNonEmpty(pr.User.Login, "github"),
		AuthorName:   firstNonEmpty(pr.User.Name, pr.User.Login, "github"),
		IsSelf:       isAuthoredByMe,
		IsBot:        isGitHubBot(pr.User),
		RawText:      rootText,
		RenderedText: rootText,
		Source:       "gh_pr_opened",
		MessageTime:  prCreated,
	})

	// 2. General PR / Issue comments
	for _, c := range comments {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		isSelf := selfLogin != "" && strings.EqualFold(c.User.Login, selfLogin)
		if !isSelf && mentionsGitHubLogin(body, selfLogin) {
			mentionsSelf = true
		}
		cTime := firstNonZeroTime(c.CreatedAt, c.UpdatedAt, prCreated)
		if cTime.After(latestMsgTime) {
			latestMsgTime = cTime
		}
		key := fmt.Sprintf("gh:issue_comment:%d", c.ID)
		msgs = append(msgs, brainstore.ThreadMessage{
			Profile:      cfg.Profile,
			ChannelID:    full,
			MessageTS:    brainstore.FormatGitHubEventTS(cTime, key),
			ThreadTS:     threadTS,
			AuthorID:     firstNonEmpty(c.User.Login, "github"),
			AuthorName:   firstNonEmpty(c.User.Name, c.User.Login, "github"),
			IsSelf:       isSelf,
			IsBot:        isGitHubBot(c.User),
			RawText:      body,
			RenderedText: body,
			Source:       "gh_issue_comment",
			MessageTime:  cTime,
		})
	}

	// 3. Top-level PR Reviews (combine each reviewer's latest effective review across complete history)
	sortedReviews := sortPullReviewsChronologically(allReviews)
	reviewDecision, activeEffectiveIdx := evaluatePullReviews(pr, sortedReviews)
	if reviewsErr != nil {
		if prevDecision := m.lookupStoredReviewDecision(ctx, cfg.Profile, full, threadTS); prevDecision != "" {
			reviewDecision = prevDecision
		}
	}
	for _, r := range sortedReviews {
		stateUpper := strings.ToUpper(strings.TrimSpace(r.State))
		if stateUpper == "" || stateUpper == "PENDING" {
			continue
		}
		isSelf := selfLogin != "" && strings.EqualFold(r.User.Login, selfLogin)
		if !isSelf && mentionsGitHubLogin(r.Body, selfLogin) {
			mentionsSelf = true
		}
	}
	reviewsForMessages := selectReviewsForMessages(sortedReviews, activeEffectiveIdx, hydrationActivityLimit)
	for _, r := range reviewsForMessages {
		stateUpper := strings.ToUpper(strings.TrimSpace(r.State))
		if stateUpper == "" || stateUpper == "PENDING" {
			continue
		}
		stateLower := strings.ToLower(stateUpper)
		body := strings.TrimSpace(r.Body)
		if stateUpper == "COMMENTED" && body == "" {
			continue
		}
		isSelf := selfLogin != "" && strings.EqualFold(r.User.Login, selfLogin)
		if !isSelf && mentionsGitHubLogin(body, selfLogin) {
			mentionsSelf = true
		}

		header := "💬 Reviewed PR"
		switch stateUpper {
		case "APPROVED":
			header = "✅ Approved PR"
		case "CHANGES_REQUESTED":
			header = "⚠️ Changes requested"
		case "DISMISSED":
			header = "💬 Review dismissed"
		}
		text := header
		if body != "" {
			text = header + "\n\n" + body
		}
		rTime := firstNonZeroTime(r.SubmittedAt, pr.UpdatedAt, prCreated)
		if rTime.After(latestMsgTime) {
			latestMsgTime = rTime
		}
		key := fmt.Sprintf("gh:review:%d:%s", r.ID, stateLower)
		msgs = append(msgs, brainstore.ThreadMessage{
			Profile:      cfg.Profile,
			ChannelID:    full,
			MessageTS:    brainstore.FormatGitHubEventTS(rTime, key),
			ThreadTS:     threadTS,
			AuthorID:     firstNonEmpty(r.User.Login, "github"),
			AuthorName:   firstNonEmpty(r.User.Name, r.User.Login, "github"),
			IsSelf:       isSelf,
			IsBot:        isGitHubBot(r.User),
			RawText:      text,
			RenderedText: text,
			Source:       "gh_review_" + stateLower,
			MessageTime:  rTime,
		})
	}

	// 4. Inline PR diff review comments
	for _, rc := range reviewComments {
		body := strings.TrimSpace(rc.Body)
		if body == "" {
			continue
		}
		isSelf := selfLogin != "" && strings.EqualFold(rc.User.Login, selfLogin)
		if !isSelf && mentionsGitHubLogin(body, selfLogin) {
			mentionsSelf = true
		}
		rcTime := firstNonZeroTime(rc.CreatedAt, rc.UpdatedAt, pr.UpdatedAt, prCreated)
		if rcTime.After(latestMsgTime) {
			latestMsgTime = rcTime
		}

		text := formatInlineReviewCommentText(rc)
		key := fmt.Sprintf("gh:review_comment:%d", rc.ID)
		msgs = append(msgs, brainstore.ThreadMessage{
			Profile:      cfg.Profile,
			ChannelID:    full,
			MessageTS:    brainstore.FormatGitHubEventTS(rcTime, key),
			ThreadTS:     threadTS,
			AuthorID:     firstNonEmpty(rc.User.Login, "github"),
			AuthorName:   firstNonEmpty(rc.User.Name, rc.User.Login, "github"),
			IsSelf:       isSelf,
			IsBot:        isGitHubBot(rc.User),
			RawText:      text,
			RenderedText: text,
			Attachments: []brainstore.SlackAttachmentMeta{
				{
					Title:   fmt.Sprintf("review_comment:%d", rc.ID),
					FromURL: strings.TrimSpace(rc.HTMLURL),
				},
			},
			Source:      "gh_review_comment",
			MessageTime: rcTime,
		})
	}

	// 5. CI Check Runs & Statuses
	ciState := ""
	if ciRes != nil {
		ciState = ciRes.State
		if ciMsg, ok := buildCIMessage(cfg.Profile, full, threadTS, pr.Head.SHA, ciRes, latestMsgTime, firstNonZeroTime(pr.UpdatedAt, prCreated)); ok {
			msgs = append(msgs, ciMsg)
			if ciMsg.MessageTime.After(latestMsgTime) {
				latestMsgTime = ciMsg.MessageTime
			}
		}
	}

	prState := strings.ToLower(strings.TrimSpace(pr.State))
	if pr.Merged || pr.MergedAt != nil {
		prState = "merged"
	} else if prState == "" {
		prState = "open"
	}

	reason := strings.TrimSpace(cand.reason)
	if !isAuthoredByMe && prRequestsReviewer(pr, selfLogin) {
		reason = mergeCandidateReason(reason, "review_requested")
	}
	if reason == "" {
		if isAuthoredByMe {
			reason = "author"
		} else {
			reason = "pull_request"
		}
	}
	captureReason := reason
	if mentionsSelf {
		captureReason = "mention"
	}

	channelName := fmt.Sprintf("%s#%d · %s", repo, pr.Number, strings.TrimSpace(pr.Title))
	permalink := firstNonEmpty(pr.HTMLURL, fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, pr.Number))
	discTime := maxTime(cand.discoveryUpdatedAt, pr.UpdatedAt.UTC())
	var metaUpdatedAt *time.Time
	if !discTime.IsZero() {
		u := discTime.UTC()
		metaUpdatedAt = &u
	}
	var mergedAtPtr *time.Time
	if pr.MergedAt != nil && !pr.MergedAt.IsZero() {
		mt := pr.MergedAt.UTC()
		mergedAtPtr = &mt
	}
	var headRepoFullName, headRepoCloneURL string
	var isFork bool
	baseRepoFullName := full
	if pr.Base.Repo != nil && strings.TrimSpace(pr.Base.Repo.FullName) != "" {
		baseRepoFullName = strings.TrimSpace(pr.Base.Repo.FullName)
	}
	if pr.Head.Repo != nil {
		headRepoFullName = strings.TrimSpace(pr.Head.Repo.FullName)
		headRepoCloneURL = strings.TrimSpace(pr.Head.Repo.CloneURL)
		if headRepoCloneURL == "" && headRepoFullName != "" {
			headRepoCloneURL = "https://github.com/" + headRepoFullName + ".git"
		}
		isFork = headRepoFullName != "" && !strings.EqualFold(headRepoFullName, baseRepoFullName)
	} else {
		isFork = true
	}

	meta := brainstore.GitHubThreadMeta{
		RepoFullName:     full,
		SubjectType:      "PullRequest",
		Number:           pr.Number,
		Title:            strings.TrimSpace(pr.Title),
		HTMLURL:          permalink,
		State:            prState,
		Draft:            pr.Draft,
		MergedAt:         mergedAtPtr,
		AuthorLogin:      strings.TrimSpace(pr.User.Login),
		IsAuthoredByMe:   isAuthoredByMe,
		HeadBranch:       strings.TrimSpace(pr.Head.Ref),
		BaseBranch:       strings.TrimSpace(pr.Base.Ref),
		HeadSHA:          strings.TrimSpace(pr.Head.SHA),
		HeadRepoFullName: headRepoFullName,
		HeadRepoCloneURL: headRepoCloneURL,
		IsFork:           isFork,
		CIStatus:         ciState,
		ReviewDecision:   reviewDecision,
		Reason:           reason,
		NotificationID:   strings.TrimSpace(cand.notificationID),
		UpdatedAt:        metaUpdatedAt,
	}
	applyCIResultToMeta(&meta, ciRes)

	stageHint := "sync"
	if incUnread {
		stageHint = "hydrated"
	}
	uRes, err := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         cfg.Profile,
		WorkspaceID:     firstNonEmpty(selfLogin, cfg.Profile),
		WorkspaceName:   workspaceDisplayName(selfLogin, cfg.Profile),
		ChannelID:       full,
		ChannelName:     channelName,
		ChannelKind:     brainstore.ChannelKindGitHubPR,
		ThreadTS:        threadTS,
		IsActualThread:  true,
		CaptureReason:   captureReason,
		MentionsSelf:    mentionsSelf,
		Permalink:       permalink,
		GitHub:          &meta,
		MarkHydrated:    true,
		IncrementUnread: incUnread,
		Stage:           stageHint,
		Messages:        msgs,
	})
	if err != nil {
		return nil, err
	}

	// Preserve existing NotificationID if SQLite thread already had one and this poll came via Search.
	if meta.NotificationID == "" && uRes != nil && uRes.Thread != nil && uRes.Thread.GitHub != nil && uRes.Thread.GitHub.NotificationID != "" {
		meta.NotificationID = uRes.Thread.GitHub.NotificationID
	}

	wmDiscTime := discTime
	wmItemUpdated := pr.UpdatedAt.UTC()
	if reviewsErr != nil {
		// Leave update watermarks unset so the next poll retries fetching reviews
		// while preserving the stored ReviewDecision in SQLite and in wm.meta.
		wmDiscTime = time.Time{}
		wmItemUpdated = time.Time{}
	}
	wm := itemWatermark{
		discoveryUpdatedAt: wmDiscTime,
		itemUpdatedAt:      wmItemUpdated,
		latestMsgTime:      latestMsgTime,
		headSHA:            strings.TrimSpace(pr.Head.SHA),
		ciState:            ciState,
		ciFingerprint:      computeCIFingerprint(ciRes),
		ciCheckedAt:        ciCheckedAt,
		isOpen:             prState == "open",
		suppressed:         uRes != nil && uRes.Suppressed,
		channelName:        channelName,
		permalink:          permalink,
		mentionsSelf:       mentionsSelf,
		captureReason:      captureReason,
		meta:               meta,
	}
	if uRes == nil || uRes.Thread == nil {
		if uRes != nil && uRes.Suppressed {
			m.setWatermark(cfg.Profile, full, fmt.Sprintf("pr:%d", pr.Number), wm)
		} else {
			m.deleteWatermark(cfg.Profile, full, fmt.Sprintf("pr:%d", pr.Number))
		}
		return uRes, nil
	}

	m.setWatermark(cfg.Profile, full, fmt.Sprintf("pr:%d", pr.Number), wm)
	if meta.HeadBranch != "" {
		m.deleteWatermark(cfg.Profile, full, "branch:"+meta.HeadBranch)
	}
	return uRes, nil
}

func (m *Manager) hydrateIssueFull(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	owner string,
	repo string,
	number int,
	cand candidateMeta,
	incUnread bool,
) (*brainstore.UpsertThreadResult, error) {
	iss, err := m.client.GetIssue(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, number)
	if err != nil {
		return nil, err
	}
	// GitHub's /issues/{num} endpoint also returns PRs with a non-nil `pull_request` field.
	if iss.PullRequest != nil {
		cand.isPR = true
		return m.hydratePullRequestFull(ctx, cfg, selfLogin, owner, repo, number, cand, incUnread)
	}

	full := owner + "/" + repo
	threadTS := fmt.Sprintf("issue:%d", iss.Number)
	comments, _ := m.client.ListIssueComments(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, iss.Number, hydrationActivityLimit)

	isAuthoredByMe := selfLogin != "" && strings.EqualFold(iss.User.Login, selfLogin)
	mentionsSelf := cand.mentionsSelf || cand.reason == "mention" || cand.reason == "team_mention"

	issCreated := firstNonZeroTime(iss.CreatedAt, iss.UpdatedAt, deterministicEpochFallback)
	latestMsgTime := issCreated

	rootHeader := fmt.Sprintf("[Issue #%d] %s", iss.Number, strings.TrimSpace(iss.Title))
	rootText := rootHeader
	if body := strings.TrimSpace(iss.Body); body != "" {
		rootText = rootHeader + "\n\n" + body
	}
	if !isAuthoredByMe && mentionsGitHubLogin(iss.Body, selfLogin) {
		mentionsSelf = true
	}

	var msgs []brainstore.ThreadMessage
	rootKey := fmt.Sprintf("gh:issue:%s#%d:opened", full, iss.Number)
	msgs = append(msgs, brainstore.ThreadMessage{
		Profile:      cfg.Profile,
		ChannelID:    full,
		MessageTS:    brainstore.FormatGitHubEventTS(issCreated, rootKey),
		ThreadTS:     threadTS,
		AuthorID:     firstNonEmpty(iss.User.Login, "github"),
		AuthorName:   firstNonEmpty(iss.User.Name, iss.User.Login, "github"),
		IsSelf:       isAuthoredByMe,
		IsBot:        isGitHubBot(iss.User),
		RawText:      rootText,
		RenderedText: rootText,
		Source:       "gh_issue_opened",
		MessageTime:  issCreated,
	})

	for _, c := range comments {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		isSelf := selfLogin != "" && strings.EqualFold(c.User.Login, selfLogin)
		if !isSelf && mentionsGitHubLogin(body, selfLogin) {
			mentionsSelf = true
		}
		cTime := firstNonZeroTime(c.CreatedAt, c.UpdatedAt, issCreated)
		if cTime.After(latestMsgTime) {
			latestMsgTime = cTime
		}
		key := fmt.Sprintf("gh:issue_comment:%d", c.ID)
		msgs = append(msgs, brainstore.ThreadMessage{
			Profile:      cfg.Profile,
			ChannelID:    full,
			MessageTS:    brainstore.FormatGitHubEventTS(cTime, key),
			ThreadTS:     threadTS,
			AuthorID:     firstNonEmpty(c.User.Login, "github"),
			AuthorName:   firstNonEmpty(c.User.Name, c.User.Login, "github"),
			IsSelf:       isSelf,
			IsBot:        isGitHubBot(c.User),
			RawText:      body,
			RenderedText: body,
			Source:       "gh_issue_comment",
			MessageTime:  cTime,
		})
	}

	issState := strings.ToLower(firstNonEmpty(iss.State, "open"))
	reason := firstNonEmpty(cand.reason, "issue")
	captureReason := reason
	if mentionsSelf {
		captureReason = "mention"
	}

	channelName := fmt.Sprintf("%s#%d · %s", repo, iss.Number, strings.TrimSpace(iss.Title))
	permalink := firstNonEmpty(iss.HTMLURL, fmt.Sprintf("https://github.com/%s/%s/issues/%d", owner, repo, iss.Number))
	discTime := maxTime(cand.discoveryUpdatedAt, iss.UpdatedAt.UTC())
	var metaUpdatedAt *time.Time
	if !discTime.IsZero() {
		u := discTime.UTC()
		metaUpdatedAt = &u
	}
	meta := brainstore.GitHubThreadMeta{
		RepoFullName:   full,
		SubjectType:    "Issue",
		Number:         iss.Number,
		Title:          strings.TrimSpace(iss.Title),
		HTMLURL:        permalink,
		State:          issState,
		AuthorLogin:    strings.TrimSpace(iss.User.Login),
		IsAuthoredByMe: isAuthoredByMe,
		Reason:         reason,
		NotificationID: strings.TrimSpace(cand.notificationID),
		UpdatedAt:      metaUpdatedAt,
	}

	stageHint := "sync"
	if incUnread {
		stageHint = "hydrated"
	}
	uRes, err := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         cfg.Profile,
		WorkspaceID:     firstNonEmpty(selfLogin, cfg.Profile),
		WorkspaceName:   workspaceDisplayName(selfLogin, cfg.Profile),
		ChannelID:       full,
		ChannelName:     channelName,
		ChannelKind:     brainstore.ChannelKindGitHubIssue,
		ThreadTS:        threadTS,
		IsActualThread:  true,
		CaptureReason:   captureReason,
		MentionsSelf:    mentionsSelf,
		Permalink:       permalink,
		GitHub:          &meta,
		MarkHydrated:    true,
		IncrementUnread: incUnread,
		Stage:           stageHint,
		Messages:        msgs,
	})
	if err != nil {
		return nil, err
	}
	if meta.NotificationID == "" && uRes != nil && uRes.Thread != nil && uRes.Thread.GitHub != nil && uRes.Thread.GitHub.NotificationID != "" {
		meta.NotificationID = uRes.Thread.GitHub.NotificationID
	}
	wm := itemWatermark{
		discoveryUpdatedAt: discTime,
		itemUpdatedAt:      iss.UpdatedAt.UTC(),
		latestMsgTime:      latestMsgTime,
		isOpen:             issState == "open",
		suppressed:         uRes != nil && uRes.Suppressed,
		channelName:        channelName,
		permalink:          permalink,
		mentionsSelf:       mentionsSelf,
		captureReason:      captureReason,
		meta:               meta,
	}
	if uRes == nil || uRes.Thread == nil {
		if uRes != nil && uRes.Suppressed {
			m.setWatermark(cfg.Profile, full, fmt.Sprintf("issue:%d", iss.Number), wm)
		} else {
			m.deleteWatermark(cfg.Profile, full, fmt.Sprintf("issue:%d", iss.Number))
		}
		return uRes, nil
	}

	m.setWatermark(cfg.Profile, full, fmt.Sprintf("issue:%d", iss.Number), wm)
	return uRes, nil
}

func (m *Manager) hydrateBranchFull(
	ctx context.Context,
	cfg brainstore.GitHubAccountConfig,
	selfLogin string,
	owner string,
	repo string,
	branch string,
	discoveryTime time.Time,
	incUnread bool,
) (*brainstore.UpsertThreadResult, error) {
	bc, err := m.client.GetBranchCommit(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, branch)
	if err != nil {
		return nil, err
	}
	if isDefaultBranchName(branch, bc.DefaultBranch) {
		return nil, fmt.Errorf("skip default branch %s", branch)
	}

	full := owner + "/" + repo
	threadTS := "branch:" + branch

	var ciRes *CombinedCIResult
	var ciCheckedAt time.Time
	if cfg.CaptureCIEvents && strings.TrimSpace(bc.SHA) != "" {
		ciRes, _ = m.client.GetCombinedCIStatus(ctx, cfg.APIBase, cfg.AuthSource, owner, repo, bc.SHA)
		ciCheckedAt = m.now()
	}

	commitTime := firstNonZeroTime(bc.CommittedAt, discoveryTime, deterministicEpochFallback)
	latestMsgTime := commitTime
	shortSHA := shortCommitSHA(bc.SHA)
	authorLogin := firstNonEmpty(bc.AuthorLogin, selfLogin)
	authorName := firstNonEmpty(bc.AuthorName, authorLogin, "github")
	isSelf := selfLogin == "" || strings.EqualFold(authorLogin, selfLogin)

	commitSummary := strings.TrimSpace(bc.Message)
	if commitSummary == "" {
		commitSummary = "Pushed update to branch " + branch
	}
	pushText := fmt.Sprintf("[Branch %s · %s] %s", branch, firstNonEmpty(shortSHA, "HEAD"), commitSummary)
	pushKey := fmt.Sprintf("gh:branch:%s@%s:%s", full, branch, firstNonEmpty(shortSHA, "head"))

	msgs := []brainstore.ThreadMessage{
		{
			Profile:      cfg.Profile,
			ChannelID:    full,
			MessageTS:    brainstore.FormatGitHubEventTS(commitTime, pushKey),
			ThreadTS:     threadTS,
			AuthorID:     firstNonEmpty(authorLogin, "github"),
			AuthorName:   authorName,
			IsSelf:       isSelf,
			IsBot:        false,
			RawText:      pushText,
			RenderedText: pushText,
			Source:       "gh_branch_push",
			MessageTime:  commitTime,
		},
	}

	ciState := ""
	if ciRes != nil {
		ciState = ciRes.State
		if ciMsg, ok := buildCIMessage(cfg.Profile, full, threadTS, bc.SHA, ciRes, latestMsgTime, commitTime); ok {
			msgs = append(msgs, ciMsg)
			if ciMsg.MessageTime.After(latestMsgTime) {
				latestMsgTime = ciMsg.MessageTime
			}
		}
	}

	channelName := repo + "@" + branch
	permalink := firstNonEmpty(bc.HTMLURL, fmt.Sprintf("https://github.com/%s/%s/tree/%s", owner, repo, branch))
	discTime := maxTime(discoveryTime, commitTime)
	var metaUpdatedAt *time.Time
	if !discTime.IsZero() {
		u := discTime.UTC()
		metaUpdatedAt = &u
	}
	meta := brainstore.GitHubThreadMeta{
		RepoFullName:   full,
		SubjectType:    "Branch",
		Title:          branch,
		HTMLURL:        permalink,
		State:          "active",
		AuthorLogin:    firstNonEmpty(selfLogin, authorLogin),
		IsAuthoredByMe: true,
		HeadBranch:     branch,
		HeadSHA:        strings.TrimSpace(bc.SHA),
		CIStatus:       ciState,
		Reason:         "branch_activity",
		UpdatedAt:      metaUpdatedAt,
	}
	applyCIResultToMeta(&meta, ciRes)

	stageHint := "sync"
	if incUnread {
		stageHint = "hydrated"
	}
	uRes, err := m.store.UpsertThreadWithMessages(ctx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         cfg.Profile,
		WorkspaceID:     firstNonEmpty(selfLogin, cfg.Profile),
		WorkspaceName:   workspaceDisplayName(selfLogin, cfg.Profile),
		ChannelID:       full,
		ChannelName:     channelName,
		ChannelKind:     brainstore.ChannelKindGitHubBranch,
		ThreadTS:        threadTS,
		IsActualThread:  true,
		CaptureReason:   "branch_activity",
		MentionsSelf:    false,
		Permalink:       permalink,
		GitHub:          &meta,
		MarkHydrated:    true,
		IncrementUnread: incUnread,
		Stage:           stageHint,
		Messages:        msgs,
	})
	if err != nil {
		return nil, err
	}
	wm := itemWatermark{
		discoveryUpdatedAt: discTime,
		itemUpdatedAt:      commitTime,
		latestMsgTime:      latestMsgTime,
		headSHA:            strings.TrimSpace(bc.SHA),
		ciState:            ciState,
		ciFingerprint:      computeCIFingerprint(ciRes),
		ciCheckedAt:        ciCheckedAt,
		isOpen:             true,
		suppressed:         uRes != nil && uRes.Suppressed,
		channelName:        channelName,
		permalink:          permalink,
		mentionsSelf:       false,
		captureReason:      "branch_activity",
		meta:               meta,
	}
	if uRes == nil || uRes.Thread == nil {
		if uRes != nil && uRes.Suppressed {
			m.setWatermark(cfg.Profile, full, "branch:"+branch, wm)
		} else {
			m.deleteWatermark(cfg.Profile, full, "branch:"+branch)
		}
		return uRes, nil
	}

	m.setWatermark(cfg.Profile, full, "branch:"+branch, wm)
	return uRes, nil
}

// ComputeCombinedReviewDecision aggregates each reviewer's latest effective review state
// across chronological reviews on pr:
//   - Reviewers are keyed by immutable GitHub User.ID when positive (bridging loginToKey so
//     GitHub username renames and ID-less test fixtures both resolve to the same reviewer).
//   - A reviewer's latest APPROVED or CHANGES_REQUESTED overrides their prior decision.
//   - A DISMISSED review clears that reviewer's prior APPROVED or CHANGES_REQUESTED decision.
//   - A COMMENTED review never overwrites an active APPROVED or CHANGES_REQUESTED by that reviewer.
//   - Re-requesting review from an approver (pr.RequestedReviewers) invalidates their stale APPROVED,
//     while a reviewer with CHANGES_REQUESTED continues blocking until they approve or are dismissed.
//   - Any active CHANGES_REQUESTED yields "CHANGES_REQUESTED"; otherwise any active APPROVED yields
//     "APPROVED"; otherwise pending requested reviewers/teams yield "REVIEW_REQUIRED"; otherwise any
//     non-author comment review yields "COMMENTED"; otherwise "".
func ComputeCombinedReviewDecision(pr *PullRequest, reviews []PullReview) string {
	sorted := sortPullReviewsChronologically(reviews)
	decision, _ := evaluatePullReviews(pr, sorted)
	return decision
}

func sortPullReviewsChronologically(reviews []PullReview) []PullReview {
	sorted := append([]PullReview(nil), reviews...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, tj := sorted[i].SubmittedAt, sorted[j].SubmittedAt
		if !ti.IsZero() && !tj.IsZero() && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if sorted[i].ID != sorted[j].ID && sorted[i].ID > 0 && sorted[j].ID > 0 {
			return sorted[i].ID < sorted[j].ID
		}
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return sorted[i].ID < sorted[j].ID
	})
	return sorted
}

func evaluatePullReviews(pr *PullRequest, sorted []PullReview) (string, map[int]bool) {
	var authorID int64
	var authorLogin string
	if pr != nil {
		authorID = pr.User.ID
		authorLogin = strings.ToLower(strings.TrimSpace(pr.User.Login))
	}
	authorLogins := make(map[string]struct{})
	if authorLogin != "" {
		authorLogins[authorLogin] = struct{}{}
	}
	isAuthor := func(u GitHubUser) bool {
		l := strings.ToLower(strings.TrimSpace(u.Login))
		if authorID > 0 && u.ID > 0 && u.ID == authorID {
			if l != "" {
				authorLogins[l] = struct{}{}
			}
			return true
		}
		if l != "" {
			if _, ok := authorLogins[l]; ok {
				return true
			}
		}
		return false
	}

	effectiveByUser := make(map[string]string)
	activeIdxByUser := make(map[string]int)
	loginToKey := make(map[string]string)

	resolveReviewerKey := func(u GitHubUser) string {
		login := strings.ToLower(strings.TrimSpace(u.Login))
		if u.ID > 0 {
			key := "id:" + strconv.FormatInt(u.ID, 10)
			if login != "" {
				if prevKey, ok := loginToKey[login]; ok && prevKey != key && strings.HasPrefix(prevKey, "login:") {
					if st, hasSt := effectiveByUser[prevKey]; hasSt {
						if _, already := effectiveByUser[key]; !already {
							effectiveByUser[key] = st
							activeIdxByUser[key] = activeIdxByUser[prevKey]
						}
						delete(effectiveByUser, prevKey)
						delete(activeIdxByUser, prevKey)
					}
				}
				loginToKey[login] = key
			}
			return key
		}
		if login == "" {
			return ""
		}
		if mapped, ok := loginToKey[login]; ok {
			return mapped
		}
		key := "login:" + login
		loginToKey[login] = key
		return key
	}

	sawComment := false
	for idx, rev := range sorted {
		if isAuthor(rev.User) {
			continue
		}
		uKey := resolveReviewerKey(rev.User)
		if uKey == "" {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(rev.State)) {
		case "APPROVED":
			effectiveByUser[uKey] = "APPROVED"
			activeIdxByUser[uKey] = idx
		case "CHANGES_REQUESTED":
			effectiveByUser[uKey] = "CHANGES_REQUESTED"
			activeIdxByUser[uKey] = idx
		case "DISMISSED":
			delete(effectiveByUser, uKey)
			delete(activeIdxByUser, uKey)
		case "COMMENTED":
			sawComment = true
		}
	}

	if pr != nil {
		for _, reqUser := range pr.RequestedReviewers {
			var candidateKeys []string
			if reqUser.ID > 0 {
				candidateKeys = append(candidateKeys, "id:"+strconv.FormatInt(reqUser.ID, 10))
			}
			if reqLogin := strings.ToLower(strings.TrimSpace(reqUser.Login)); reqLogin != "" {
				if mapped, ok := loginToKey[reqLogin]; ok {
					candidateKeys = append(candidateKeys, mapped)
				}
				candidateKeys = append(candidateKeys, "login:"+reqLogin)
			}
			for _, k := range candidateKeys {
				if effectiveByUser[k] == "APPROVED" {
					delete(effectiveByUser, k)
					delete(activeIdxByUser, k)
				}
			}
		}
	}

	changesRequested := 0
	approved := 0
	activeEffectiveIdx := make(map[int]bool, len(activeIdxByUser))
	for uKey, st := range effectiveByUser {
		switch st {
		case "CHANGES_REQUESTED":
			changesRequested++
			if idx, ok := activeIdxByUser[uKey]; ok {
				activeEffectiveIdx[idx] = true
			}
		case "APPROVED":
			approved++
			if idx, ok := activeIdxByUser[uKey]; ok {
				activeEffectiveIdx[idx] = true
			}
		}
	}

	if changesRequested > 0 {
		return "CHANGES_REQUESTED", activeEffectiveIdx
	}
	if approved > 0 {
		return "APPROVED", activeEffectiveIdx
	}
	if pr != nil && (len(pr.RequestedReviewers) > 0 || len(pr.RequestedTeams) > 0) {
		return "REVIEW_REQUIRED", activeEffectiveIdx
	}
	if sawComment {
		return "COMMENTED", activeEffectiveIdx
	}
	return "", activeEffectiveIdx
}

func isRenderablePullReview(r PullReview) bool {
	stateUpper := strings.ToUpper(strings.TrimSpace(r.State))
	if stateUpper == "" || stateUpper == "PENDING" {
		return false
	}
	if stateUpper == "COMMENTED" && strings.TrimSpace(r.Body) == "" {
		return false
	}
	return true
}

func selectReviewsForMessages(sorted []PullReview, activeEffectiveIdx map[int]bool, limit int) []PullReview {
	type indexedReview struct {
		idx int
		rev PullReview
	}
	renderable := make([]indexedReview, 0, len(sorted))
	for i, r := range sorted {
		if isRenderablePullReview(r) {
			renderable = append(renderable, indexedReview{idx: i, rev: r})
		}
	}
	if limit <= 0 || len(renderable) <= limit {
		out := make([]PullReview, len(renderable))
		for i, ir := range renderable {
			out[i] = ir.rev
		}
		return out
	}

	cutoff := len(renderable) - limit
	out := make([]PullReview, 0, limit+len(activeEffectiveIdx))
	for i, ir := range renderable {
		if i >= cutoff || activeEffectiveIdx[ir.idx] {
			out = append(out, ir.rev)
		}
	}
	return out
}

func (m *Manager) lookupStoredReviewDecision(ctx context.Context, profile, channelID, threadTS string) string {
	if wm, ok := m.getWatermark(profile, channelID, threadTS); ok {
		if dec := strings.TrimSpace(wm.meta.ReviewDecision); dec != "" {
			return dec
		}
	}
	if m.store == nil || m.store.Base() == nil || m.store.Base().DB() == nil {
		return ""
	}
	var rawMeta string
	err := m.store.Base().DB().QueryRowContext(ctx, `
		SELECT github_meta_json
		FROM brain_slack_threads
		WHERE profile = ? AND LOWER(channel_id) = LOWER(?) AND thread_ts = ?
		LIMIT 1
	`, strings.TrimSpace(profile), strings.TrimSpace(channelID), strings.TrimSpace(threadTS)).Scan(&rawMeta)
	if err != nil {
		return ""
	}
	rawMeta = strings.TrimSpace(rawMeta)
	if rawMeta == "" || rawMeta == "{}" || rawMeta == "null" {
		return ""
	}
	var prevMeta brainstore.GitHubThreadMeta
	if json.Unmarshal([]byte(rawMeta), &prevMeta) != nil {
		return ""
	}
	return strings.TrimSpace(prevMeta.ReviewDecision)
}

func applyCIResultToMeta(meta *brainstore.GitHubThreadMeta, ci *CombinedCIResult) {
	if meta == nil || ci == nil {
		return
	}
	meta.CIStatus = ci.State
	meta.CITotalCount = ci.TotalCount
	meta.CIPassedCount = ci.PassedCount
	meta.CIFailedCount = len(ci.FailedChecks)
	meta.CIPendingCount = ci.PendingCount
	if len(ci.Checks) > 0 {
		meta.CIChecks = append([]brainstore.GitHubCICheck(nil), ci.Checks...)
	} else {
		meta.CIChecks = nil
	}
}

func buildCIMessage(
	profile string,
	repoFull string,
	threadTS string,
	sha string,
	ci *CombinedCIResult,
	latestMsgTime time.Time,
	anchorTime time.Time,
) (brainstore.ThreadMessage, bool) {
	if ci == nil {
		return brainstore.ThreadMessage{}, false
	}
	shortSHA := shortCommitSHA(sha)
	if shortSHA == "" {
		shortSHA = shortCommitSHA(ci.SHA)
	}
	if shortSHA == "" {
		shortSHA = "head"
	}

	ciTime := ci.LatestCompletedAt.UTC()
	if ciTime.IsZero() {
		base := maxTime(latestMsgTime, anchorTime)
		if base.IsZero() {
			base = deterministicEpochFallback
		}
		ciTime = base.Add(time.Second)
	} else if !anchorTime.IsZero() && !ciTime.After(anchorTime) {
		ciTime = anchorTime.Add(time.Second)
	}

	switch ci.State {
	case "failure":
		names := make([]string, 0, len(ci.FailedChecks))
		var lines []string
		for _, fc := range ci.FailedChecks {
			n := strings.TrimSpace(fc.Name)
			if n == "" {
				n = "check"
			}
			names = append(names, strings.ToLower(n))
			conc := firstNonEmpty(fc.Conclusion, "failure")
			line := fmt.Sprintf("- **%s** (`%s`)", n, conc)
			detail := joinNonEmpty(" — ", strings.TrimSpace(fc.Title), strings.TrimSpace(fc.Summary))
			if detail != "" {
				line += ": " + detail
			}
			if u := strings.TrimSpace(fc.DetailsURL); u != "" {
				line += fmt.Sprintf(" (%s)", u)
			}
			lines = append(lines, line)
		}
		sort.Strings(names)
		failedNamesKey := strings.Join(names, ",")
		if failedNamesKey == "" {
			failedNamesKey = "failed"
		}
		key := fmt.Sprintf("gh:ci:%s:failure:%s", shortSHA, failedNamesKey)

		header := fmt.Sprintf("❌ CI failed on commit %s (%d failed of %d checks)", shortSHA, len(ci.FailedChecks), ci.TotalCount)
		text := header
		if len(lines) > 0 {
			text = header + "\n" + strings.Join(lines, "\n")
		}
		return brainstore.ThreadMessage{
			Profile:      profile,
			ChannelID:    repoFull,
			MessageTS:    brainstore.FormatGitHubEventTS(ciTime, key),
			ThreadTS:     threadTS,
			AuthorID:     "github-actions",
			AuthorName:   "GitHub CI",
			IsSelf:       false,
			IsBot:        true,
			RawText:      text,
			RenderedText: text,
			Source:       "gh_ci_failure",
			MessageTime:  ciTime,
		}, true

	case "success":
		if ci.TotalCount <= 0 {
			return brainstore.ThreadMessage{}, false
		}
		key := fmt.Sprintf("gh:ci:%s:success", shortSHA)
		text := fmt.Sprintf("✅ CI passed on commit %s (%d checks)", shortSHA, ci.TotalCount)
		return brainstore.ThreadMessage{
			Profile:      profile,
			ChannelID:    repoFull,
			MessageTS:    brainstore.FormatGitHubEventTS(ciTime, key),
			ThreadTS:     threadTS,
			AuthorID:     "github-actions",
			AuthorName:   "GitHub CI",
			IsSelf:       false,
			IsBot:        true,
			RawText:      text,
			RenderedText: text,
			Source:       "gh_ci_success",
			MessageTime:  ciTime,
		}, true

	default:
		return brainstore.ThreadMessage{}, false
	}
}

func formatInlineReviewCommentText(rc PullReviewComment) string {
	path := strings.TrimSpace(rc.Path)
	line := rc.Line
	if line <= 0 {
		line = rc.OriginalLine
	}
	pathLine := path
	if pathLine != "" && line > 0 {
		pathLine = fmt.Sprintf("%s:%d", pathLine, line)
	}

	var parts []string
	if pathLine != "" {
		parts = append(parts, "📄 `"+pathLine+"`")
	}
	if hunk := compactDiffHunk(rc.DiffHunk, 6); hunk != "" {
		parts = append(parts, "```diff\n"+hunk+"\n```")
	}
	if body := strings.TrimSpace(rc.Body); body != "" {
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n\n")
}

func compactDiffHunk(hunk string, maxLines int) string {
	trimmed := strings.TrimRight(strings.ReplaceAll(hunk, "\r\n", "\n"), "\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func (m *Manager) watermarkMapKey(profile, repoFull, kindKey string) string {
	return strings.ToLower(strings.TrimSpace(profile)) + "|" +
		strings.ToLower(strings.TrimSpace(repoFull)) + "|" +
		strings.TrimSpace(kindKey)
}

func (m *Manager) getWatermark(profile, repoFull, kindKey string) (itemWatermark, bool) {
	k := m.watermarkMapKey(profile, repoFull, kindKey)
	m.cacheMu.Lock()
	wm, ok := m.watermarks[k]
	m.cacheMu.Unlock()
	return wm, ok
}

func (m *Manager) setWatermark(profile, repoFull, kindKey string, wm itemWatermark) {
	k := m.watermarkMapKey(profile, repoFull, kindKey)
	m.cacheMu.Lock()
	m.watermarks[k] = wm
	m.cacheMu.Unlock()
}

func (m *Manager) deleteWatermark(profile, repoFull, kindKey string) {
	k := m.watermarkMapKey(profile, repoFull, kindKey)
	m.cacheMu.Lock()
	delete(m.watermarks, k)
	m.cacheMu.Unlock()
}

// ForgetThreadWatermark evicts any cached in-memory poll watermark for (profile, channelID, threadTS).
func (m *Manager) ForgetThreadWatermark(profile, channelID, threadTS string) {
	if m == nil {
		return
	}
	m.deleteWatermark(profile, channelID, threadTS)
}

// ClearProfileWatermarks evicts all cached in-memory poll watermarks for profile
// (or across all profiles when profile is empty or "all").
func (m *Manager) ClearProfileWatermarks(profile string) {
	if m == nil {
		return
	}
	prof := strings.ToLower(strings.TrimSpace(profile))
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if prof == "" || prof == "all" {
		m.watermarks = make(map[string]itemWatermark)
		return
	}
	prefix := prof + "|"
	for k := range m.watermarks {
		if strings.HasPrefix(k, prefix) {
			delete(m.watermarks, k)
		}
	}
}

func isMentionReason(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	return r == "mention" || r == "team_mention"
}

func prRequestsReviewer(pr *PullRequest, login string) bool {
	login = strings.TrimSpace(login)
	if pr == nil || login == "" {
		return false
	}
	for _, u := range pr.RequestedReviewers {
		if strings.EqualFold(strings.TrimSpace(u.Login), login) {
			return true
		}
	}
	return false
}

func candidateEscalatedOverWatermark(cand candidateMeta, wm itemWatermark) bool {
	if cand.mentionsSelf && !wm.mentionsSelf {
		return true
	}
	if isMentionReason(cand.reason) && !isMentionReason(wm.meta.Reason) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(cand.reason), "review_requested") &&
		!strings.EqualFold(strings.TrimSpace(wm.meta.Reason), "review_requested") {
		return true
	}
	return false
}

func (m *Manager) isCandidateSuppressedByTombstone(
	ctx context.Context,
	profile string,
	repoFull string,
	threadTS string,
	discoveryUpdatedAt time.Time,
	headSHA string,
	candReason string,
	candMentionsSelf bool,
	hasCI bool,
	includeCIEvents bool,
) bool {
	d, err := m.store.GetDismissedThread(ctx, profile, repoFull, threadTS)
	if err != nil || d == nil {
		return false
	}
	if !discoveryUpdatedAt.IsZero() && discoveryUpdatedAt.UTC().UnixNano() > d.DismissedEventNs {
		return false
	}
	if (candMentionsSelf || isMentionReason(candReason)) && !d.MentionsSelf && !isMentionReason(d.GHReason) {
		return false
	}
	if isMentionReason(candReason) && !isMentionReason(d.GHReason) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(candReason), "review_requested") &&
		!strings.EqualFold(strings.TrimSpace(d.GHReason), "review_requested") {
		return false
	}
	if s := strings.TrimSpace(headSHA); s != "" && !strings.EqualFold(s, strings.TrimSpace(d.GHHeadSHA)) {
		return false
	}
	if hasCI && includeCIEvents {
		ci := strings.ToLower(strings.TrimSpace(d.GHCIStatus))
		if ci != "success" && ci != "failure" {
			return false
		}
	}
	return true
}

func (m *Manager) countOpenTrackedPRs(ctx context.Context, profile string) int {
	threads, err := m.store.ListThreads(ctx, brainstore.ThreadFilter{
		Source:  brainstore.ThreadSourceGitHub,
		Profile: profile,
		Kind:    "prs",
		Limit:   500,
	})
	if err != nil {
		return 0
	}
	count := 0
	for _, th := range threads {
		if th.GitHub == nil || strings.EqualFold(th.GitHub.State, "open") {
			count++
		}
	}
	return count
}

func (m *Manager) loadProjectRepoSet(ctx context.Context) map[string]struct{} {
	out := make(map[string]struct{})
	if m.listProjectRepos == nil {
		return out
	}
	rawList, err := m.listProjectRepos(ctx)
	if err != nil {
		return out
	}
	for _, r := range rawList {
		if slug := normalizeRepoPattern(r); strings.Contains(slug, "/") && !strings.HasSuffix(slug, "/*") {
			out[slug] = struct{}{}
		}
	}
	return out
}

func extractBranchCandidates(events []UserEvent, cfg brainstore.GitHubAccountConfig, projectRepos map[string]struct{}) []branchCandidate {
	seen := make(map[string]*branchCandidate)
	var order []string

	for _, ev := range events {
		owner, repo, ok := splitOwnerRepo(ev.Repo.Name)
		if !ok {
			continue
		}
		full := owner + "/" + repo
		if !repoAllowed(full, cfg) {
			continue
		}

		var branch, headSHA, defaultBranch string
		switch ev.Type {
		case "PushEvent":
			var p struct {
				Ref     string `json:"ref"`
				Head    string `json:"head"`
				Deleted bool   `json:"deleted"`
			}
			if json.Unmarshal(ev.Payload, &p) != nil || p.Deleted {
				continue
			}
			if strings.Trim(p.Head, "0") == "" && len(p.Head) >= 7 {
				continue
			}
			if !strings.HasPrefix(p.Ref, "refs/heads/") {
				continue
			}
			branch = strings.TrimSpace(strings.TrimPrefix(p.Ref, "refs/heads/"))
			headSHA = strings.TrimSpace(p.Head)

		case "CreateEvent":
			var p struct {
				RefType      string `json:"ref_type"`
				Ref          string `json:"ref"`
				MasterBranch string `json:"master_branch"`
			}
			if json.Unmarshal(ev.Payload, &p) != nil || !strings.EqualFold(p.RefType, "branch") {
				continue
			}
			branch = strings.TrimSpace(p.Ref)
			defaultBranch = strings.TrimSpace(p.MasterBranch)

		default:
			continue
		}

		if branch == "" || isDefaultBranchName(branch, defaultBranch) {
			continue
		}

		key := strings.ToLower(full) + "@" + branch
		evTime := ev.CreatedAt.UTC()
		if existing, exists := seen[key]; exists {
			if evTime.After(existing.discoveryUpdatedAt) {
				existing.discoveryUpdatedAt = evTime
				if headSHA != "" {
					existing.headSHA = headSHA
				}
			} else if existing.headSHA == "" && headSHA != "" {
				existing.headSHA = headSHA
			}
			continue
		}
		cand := &branchCandidate{
			owner:              owner,
			repo:               repo,
			branch:             branch,
			headSHA:            headSHA,
			discoveryUpdatedAt: evTime,
		}
		seen[key] = cand
		order = append(order, key)
	}

	sort.SliceStable(order, func(i, j int) bool {
		bi := seen[order[i]]
		bj := seen[order[j]]
		_, iProj := projectRepos[strings.ToLower(bi.owner+"/"+bi.repo)]
		_, jProj := projectRepos[strings.ToLower(bj.owner+"/"+bj.repo)]
		if iProj != jProj {
			return iProj
		}
		return bi.discoveryUpdatedAt.After(bj.discoveryUpdatedAt)
	})

	out := make([]branchCandidate, 0, len(order))
	for _, k := range order {
		out = append(out, *seen[k])
	}
	return out
}

func classifyAuthErrorState(err error) AccountState {
	if err == nil {
		return StateConnected
	}
	if errors.Is(err, ErrNoGitHubCredentials) {
		return StateAuthMissing
	}
	msg := err.Error()
	msgLower := strings.ToLower(msg)
	if strings.Contains(msg, "not configured in Vault") ||
		strings.Contains(msg, "gh CLI is not authenticated") ||
		strings.Contains(msg, "gh CLI is not installed") ||
		strings.Contains(msg, "returned HTTP 401") ||
		(strings.Contains(msg, "returned HTTP 403") && !strings.Contains(msgLower, "rate limit")) {
		return StateAuthMissing
	}
	return StateError
}

func pickPollStage(isInitialSync bool, addedCount int, ciChanged bool) string {
	if isInitialSync {
		return "sync"
	}
	if addedCount > 0 || ciChanged {
		return "hydrated"
	}
	return "sync"
}

func parseNotificationSubject(n Notification) (owner, repo string, number int, isPR bool, ok bool) {
	owner, repo, _ = splitOwnerRepo(n.Repository.FullName)
	rawURL := strings.TrimSpace(n.Subject.URL)
	if rawURL != "" {
		path := rawURL
		if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
			path = u.Path
		}
		if idx := strings.Index(path, "/repos/"); idx >= 0 {
			rest := strings.Trim(path[idx+len("/repos/"):], "/")
			parts := strings.Split(rest, "/")
			if len(parts) >= 4 {
				if owner == "" || repo == "" {
					owner = parts[0]
					repo = parts[1]
				}
				num, err := strconv.Atoi(parts[3])
				if err == nil && num > 0 {
					switch strings.ToLower(parts[2]) {
					case "pulls", "pull":
						return owner, repo, num, true, owner != "" && repo != ""
					case "issues":
						subIsPR := strings.EqualFold(strings.TrimSpace(n.Subject.Type), "PullRequest")
						return owner, repo, num, subIsPR, owner != "" && repo != ""
					}
				}
			}
		}
	}
	return "", "", 0, false, false
}

func parseSearchItemRepo(item SearchIssueItem) (owner, repo string, ok bool) {
	if raw := strings.TrimSpace(item.RepositoryURL); raw != "" {
		path := raw
		if u, err := url.Parse(raw); err == nil && u.Path != "" {
			path = u.Path
		}
		if idx := strings.Index(path, "/repos/"); idx >= 0 {
			rest := strings.Trim(path[idx+len("/repos/"):], "/")
			parts := strings.Split(rest, "/")
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				return parts[0], parts[1], true
			}
		}
	}
	if raw := strings.TrimSpace(item.HTMLURL); raw != "" {
		if u, err := url.Parse(raw); err == nil {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				return parts[0], parts[1], true
			}
		}
	}
	return "", "", false
}

func splitOwnerRepo(full string) (owner, repo string, ok bool) {
	clean := normalizeRepoPattern(full)
	o, r, hasSlash := strings.Cut(clean, "/")
	if !hasSlash || o == "" || r == "" || strings.Contains(r, "/") || r == "*" {
		return "", "", false
	}
	// Preserve original casing when full was already a plain "Owner/Repo".
	trimmed := strings.TrimSuffix(strings.Trim(strings.TrimSpace(full), "/"), ".git")
	if origO, origR, origSlash := strings.Cut(trimmed, "/"); origSlash &&
		!strings.Contains(origO, ":") && !strings.Contains(origR, "/") && origO != "" && origR != "" {
		return origO, origR, true
	}
	return o, r, true
}

func normalizeRepoPattern(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimSuffix(s, ".git")
	if strings.HasPrefix(s, "git@") {
		if _, afterColon, ok := strings.Cut(s, ":"); ok {
			s = afterColon
		}
	} else if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			s = u.Path
		}
	}
	s = strings.Trim(s, "/")
	parts := strings.Split(s, "/")
	if len(parts) >= 2 {
		return strings.ToLower(parts[len(parts)-2] + "/" + parts[len(parts)-1])
	}
	return strings.ToLower(s)
}

func repoAllowed(repoFullName string, cfg brainstore.GitHubAccountConfig) bool {
	full := normalizeRepoPattern(repoFullName)
	if full == "" {
		return false
	}
	for _, ig := range cfg.IgnoredRepos {
		if repoMatchesPattern(full, ig) {
			return false
		}
	}
	if len(cfg.WatchedRepos) > 0 {
		for _, w := range cfg.WatchedRepos {
			if repoMatchesPattern(full, w) {
				return true
			}
		}
		return false
	}
	return true
}

func repoMatchesPattern(normalizedFull, rawPattern string) bool {
	pat := normalizeRepoPattern(rawPattern)
	if pat == "" {
		return false
	}
	if pat == "*" || pat == "*/*" {
		return true
	}
	if strings.HasSuffix(pat, "/*") {
		prefix := strings.TrimSuffix(pat, "*")
		return strings.HasPrefix(normalizedFull, prefix)
	}
	if strings.Contains(pat, "/") {
		return normalizedFull == pat
	}
	_, shortRepo, _ := strings.Cut(normalizedFull, "/")
	return shortRepo == pat || normalizedFull == pat
}

func mergeCandidateReason(existing, incoming string) string {
	existing = strings.TrimSpace(existing)
	incoming = strings.TrimSpace(incoming)
	if existing == "" {
		return incoming
	}
	if incoming == "" {
		return existing
	}
	rank := func(r string) int {
		switch strings.ToLower(r) {
		case "review_requested":
			return 6
		case "mention", "team_mention":
			return 5
		case "ci_activity":
			return 3
		case "comment":
			return 2
		case "author":
			return 1
		default:
			return 2
		}
	}
	if rank(incoming) > rank(existing) {
		return incoming
	}
	return existing
}

func mentionsGitHubLogin(text, login string) bool {
	login = strings.ToLower(strings.TrimSpace(login))
	if login == "" || strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	needle := "@" + login
	idx := 0
	for {
		pos := strings.Index(lower[idx:], needle)
		if pos < 0 {
			return false
		}
		absPos := idx + pos
		beforeOK := absPos == 0 || !isGitHubHandleChar(lower[absPos-1])
		afterIdx := absPos + len(needle)
		afterOK := afterIdx >= len(lower) || !isGitHubHandleChar(lower[afterIdx])
		if beforeOK && afterOK {
			return true
		}
		idx = afterIdx
	}
}

func isGitHubHandleChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

func isGitHubBot(u GitHubUser) bool {
	return strings.EqualFold(strings.TrimSpace(u.Type), "Bot") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(u.Login)), "[bot]")
}

func isDefaultBranchName(branch, repoDefault string) bool {
	b := strings.TrimSpace(branch)
	if b == "" {
		return true
	}
	if strings.EqualFold(b, "main") || strings.EqualFold(b, "master") {
		return true
	}
	if d := strings.TrimSpace(repoDefault); d != "" && strings.EqualFold(b, d) {
		return true
	}
	return false
}

func shortCommitSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func workspaceDisplayName(login, profile string) string {
	if l := strings.TrimSpace(login); l != "" {
		return "@" + strings.TrimPrefix(l, "@")
	}
	return firstNonEmpty(profile, "GitHub")
}

func parseThreadNumber(threadTS, prefix string) int {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(threadTS), prefix))
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func firstNonZeroTime(times ...time.Time) time.Time {
	for _, t := range times {
		if !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Time{}
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func joinNonEmpty(sep string, vals ...string) string {
	var parts []string
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, sep)
}
