package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// GitHubAccountStatusItem combines stored SQLite GitHubAccountConfig fields with
// live polling runtime telemetry for REST & WebSocket status payloads.
type GitHubAccountStatusItem struct {
	brainstore.GitHubAccountConfig
	Runtime braingithub.AccountRuntimeStatus `json:"runtime"`
}

// GitHubStatusResponse is returned by GET /api/v1/brain/github/status and
// broadcast over WebSocket as Kind: "github_status".
type GitHubStatusResponse struct {
	CLI             braingithub.CLIInfo       `json:"cli"`
	VaultConfigured bool                      `json:"vault_configured"`
	DetectedUser    *braingithub.GitHubUser   `json:"detected_user,omitempty"`
	DetectedAuth    string                    `json:"detected_auth,omitempty"`
	Accounts        []GitHubAccountStatusItem `json:"accounts"`
	UnreadTotal     int                       `json:"unread_total"`
}

func (m *Module) invalidateGitHubDiscoveryCache() {
	m.ghDetectMu.Lock()
	m.ghDetectedUser = nil
	m.ghDetectedAuth = ""
	m.ghDetectedAt = time.Time{}
	m.ghDetectMu.Unlock()
}

func (m *Module) detectGitHubUser(
	ctx context.Context,
	cliInfo braingithub.CLIInfo,
	vaultConfigured bool,
) (*braingithub.GitHubUser, string) {
	m.ghDetectMu.Lock()
	if !m.ghDetectedAt.IsZero() &&
		time.Since(m.ghDetectedAt) < 45*time.Second &&
		m.ghDetectedVaultFlag == vaultConfigured &&
		m.ghDetectedCLIFlag == cliInfo.LoggedIn {
		var uCopy *braingithub.GitHubUser
		if m.ghDetectedUser != nil {
			cp := *m.ghDetectedUser
			uCopy = &cp
		}
		auth := m.ghDetectedAuth
		m.ghDetectMu.Unlock()
		return uCopy, auth
	}
	m.ghDetectMu.Unlock()

	ghCli := m.githubMgr.Client()
	_, resolvedSrc, rErr := ghCli.ResolveToken(ctx, "auto")
	if rErr != nil {
		m.ghDetectMu.Lock()
		m.ghDetectedUser = nil
		m.ghDetectedAuth = ""
		m.ghDetectedAt = time.Now()
		m.ghDetectedVaultFlag = vaultConfigured
		m.ghDetectedCLIFlag = cliInfo.LoggedIn
		m.ghDetectMu.Unlock()
		return nil, ""
	}

	uCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	u, src, err := ghCli.GetAuthenticatedUser(uCtx, "", "auto")
	authOut := firstNonEmpty(src, resolvedSrc)
	if err != nil || u == nil {
		m.ghDetectMu.Lock()
		m.ghDetectedUser = nil
		m.ghDetectedAuth = authOut
		m.ghDetectedAt = time.Now()
		m.ghDetectedVaultFlag = vaultConfigured
		m.ghDetectedCLIFlag = cliInfo.LoggedIn
		m.ghDetectMu.Unlock()
		return nil, authOut
	}

	cp := *u
	m.ghDetectMu.Lock()
	m.ghDetectedUser = &cp
	m.ghDetectedAuth = authOut
	m.ghDetectedAt = time.Now()
	m.ghDetectedVaultFlag = vaultConfigured
	m.ghDetectedCLIFlag = cliInfo.LoggedIn
	m.ghDetectMu.Unlock()

	retCopy := cp
	return &retCopy, authOut
}

func (m *Module) collectGitHubStatus(ctx context.Context) (*GitHubStatusResponse, error) {
	ghCli := m.githubMgr.Client()
	cliInfo := ghCli.DetectCLI(ctx)
	vaultConfigured := ghCli.HasVaultToken(ctx)

	configs, err := m.store.ListGitHubAccountConfigs(ctx)
	if err != nil {
		return nil, err
	}

	detectedUser, detectedAuth := m.detectGitHubUser(ctx, cliInfo, vaultConfigured)

	accounts := make([]GitHubAccountStatusItem, 0, max(1, len(configs)))
	if len(configs) > 0 {
		for _, cfg := range configs {
			if cfg.WatchedRepos == nil {
				cfg.WatchedRepos = []string{}
			}
			if cfg.IgnoredRepos == nil {
				cfg.IgnoredRepos = []string{}
			}
			rt := m.githubMgr.RuntimeStatus(cfg.Profile)
			if cfg.Login == "" && rt.Login != "" {
				cfg.Login = rt.Login
			}
			if detectedAuth == "" && rt.ResolvedAuth != "" {
				detectedAuth = rt.ResolvedAuth
			}
			accounts = append(accounts, GitHubAccountStatusItem{
				GitHubAccountConfig: cfg,
				Runtime:             rt,
			})
		}
	} else if detectedUser != nil && strings.TrimSpace(detectedUser.Login) != "" {
		prof := "github:" + strings.ToLower(strings.TrimSpace(detectedUser.Login))
		defCfg := brainstore.DefaultGitHubAccountConfig(prof, detectedUser.Login, detectedUser.Name)
		rt := m.githubMgr.RuntimeStatus(defCfg.Profile)
		if rt.Login == "" {
			rt.Login = detectedUser.Login
		}
		if rt.ResolvedAuth == "" {
			rt.ResolvedAuth = detectedAuth
		}
		accounts = append(accounts, GitHubAccountStatusItem{
			GitHubAccountConfig: defCfg,
			Runtime:             rt,
		})
	} else if vaultConfigured || cliInfo.LoggedIn {
		defCfg := brainstore.DefaultGitHubAccountConfig(brainstore.DefaultGitHubProfile, "", "")
		rt := m.githubMgr.RuntimeStatus(defCfg.Profile)
		if rt.ResolvedAuth == "" {
			rt.ResolvedAuth = detectedAuth
		}
		accounts = append(accounts, GitHubAccountStatusItem{
			GitHubAccountConfig: defCfg,
			Runtime:             rt,
		})
	}

	unread, _ := m.store.TotalUnreadCount(ctx)

	return &GitHubStatusResponse{
		CLI:             cliInfo,
		VaultConfigured: vaultConfigured,
		DetectedUser:    detectedUser,
		DetectedAuth:    detectedAuth,
		Accounts:        accounts,
		UnreadTotal:     unread,
	}, nil
}

func (m *Module) broadcastGitHubStatusNow() {
	sCtx, cancel := context.WithTimeout(m.hub.Context(), 5*time.Second)
	defer cancel()
	st, err := m.collectGitHubStatus(sCtx)
	if err != nil {
		return
	}
	m.broker.Publish(BrainStreamEnvelope{
		Kind:         "github_status",
		GitHubStatus: st,
		UnreadTotal:  st.UnreadTotal,
	})
}

func (m *Module) handleGitHubStatus(w http.ResponseWriter, r *http.Request) {
	if q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh"))); q == "1" || q == "true" {
		m.invalidateGitHubDiscoveryCache()
		m.githubMgr.Client().InvalidateCaches()
		_ = m.githubMgr.Reconcile(r.Context())
	}
	st, err := m.collectGitHubStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleUpdateGitHubAccount(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}

	var patch struct {
		Login                 *string   `json:"login"`
		Name                  *string   `json:"name"`
		APIBase               *string   `json:"api_base"`
		AuthSource            *string   `json:"auth_source"`
		Enabled               *bool     `json:"enabled"`
		PollIntervalSec       *int      `json:"poll_interval_sec"`
		CaptureNotifications  *bool     `json:"capture_notifications"`
		CaptureAuthoredPRs    *bool     `json:"capture_authored_prs"`
		CaptureReviewRequests *bool     `json:"capture_review_requests"`
		CaptureCIEvents       *bool     `json:"capture_ci_events"`
		CaptureBranches       *bool     `json:"capture_branches"`
		WatchedRepos          *[]string `json:"watched_repos"`
		IgnoredRepos          *[]string `json:"ignored_repos"`
		MarkReadOnGitHub      *bool     `json:"mark_read_on_github"`
	}
	if err := hub.DecodeJSON(r, &patch); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	existing, err := m.store.GetGitHubAccountConfig(r.Context(), profile)
	wasEnabled := false
	var next brainstore.GitHubAccountConfig
	if errors.Is(err, l1store.ErrNotFound) {
		loginHint := ""
		if strings.HasPrefix(strings.ToLower(profile), "github:") {
			loginHint = strings.TrimSpace(profile[len("github:"):])
		}
		next = brainstore.DefaultGitHubAccountConfig(profile, loginHint, "")
	} else if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	} else {
		wasEnabled = existing.Enabled
		next = *existing
	}

	if patch.Login != nil {
		next.Login = strings.TrimSpace(*patch.Login)
	}
	if patch.Name != nil {
		next.Name = strings.TrimSpace(*patch.Name)
	}
	if patch.APIBase != nil {
		next.APIBase = strings.TrimSpace(*patch.APIBase)
	}
	if patch.AuthSource != nil {
		next.AuthSource = strings.TrimSpace(*patch.AuthSource)
	}
	if patch.Enabled != nil {
		next.Enabled = *patch.Enabled
	}
	if patch.PollIntervalSec != nil {
		next.PollIntervalSec = *patch.PollIntervalSec
	}
	if patch.CaptureNotifications != nil {
		next.CaptureNotifications = *patch.CaptureNotifications
	}
	if patch.CaptureAuthoredPRs != nil {
		next.CaptureAuthoredPRs = *patch.CaptureAuthoredPRs
	}
	if patch.CaptureReviewRequests != nil {
		next.CaptureReviewRequests = *patch.CaptureReviewRequests
	}
	if patch.CaptureCIEvents != nil {
		next.CaptureCIEvents = *patch.CaptureCIEvents
	}
	if patch.CaptureBranches != nil {
		next.CaptureBranches = *patch.CaptureBranches
	}
	if patch.WatchedRepos != nil {
		next.WatchedRepos = append([]string(nil), (*patch.WatchedRepos)...)
	}
	if patch.IgnoredRepos != nil {
		next.IgnoredRepos = append([]string(nil), (*patch.IgnoredRepos)...)
	}
	if patch.MarkReadOnGitHub != nil {
		next.MarkReadOnGitHub = *patch.MarkReadOnGitHub
	}

	if !wasEnabled && next.Enabled && strings.TrimSpace(next.Login) == "" {
		uCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		u, _, uErr := m.githubMgr.Client().GetAuthenticatedUser(uCtx, next.APIBase, next.AuthSource)
		cancel()
		if uErr == nil && u != nil {
			next.Login = strings.TrimSpace(u.Login)
			if strings.TrimSpace(next.Name) == "" {
				next.Name = strings.TrimSpace(u.Name)
			}
		}
	}

	saved, err := m.store.UpsertGitHubAccountConfig(r.Context(), next)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	m.invalidateGitHubDiscoveryCache()

	if !wasEnabled && saved.Enabled {
		_ = m.workspace.EnsureStarterFlow("35-github-prs")
	}

	if err := m.githubMgr.Reconcile(r.Context()); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, braingithub.RedactSecrets(err.Error()))
		return
	}

	if !wasEnabled && saved.Enabled {
		prof := saved.Profile
		m.hub.SpawnBackground(func() {
			sCtx, cancel := context.WithTimeout(m.hub.Context(), 60*time.Second)
			defer cancel()
			if _, sErr := m.githubMgr.SyncRecent(sCtx, prof, 25); sErr != nil && m.hub.Context().Err() == nil {
				log.Printf("[brain-github] initial sync-recent for %s failed: %s", prof, braingithub.RedactSecrets(sErr.Error()))
			}
			m.requestStatusBroadcast()
		})
	}

	m.requestStatusBroadcast()
	st, err := m.collectGitHubStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleVerifyGitHubAccount(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}

	var body struct {
		APIBase    string `json:"api_base"`
		AuthSource string `json:"auth_source"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	apiBase := ""
	authSource := "auto"
	cfg, cfgErr := m.store.GetGitHubAccountConfig(r.Context(), profile)
	if cfgErr == nil && cfg != nil {
		apiBase = cfg.APIBase
		authSource = cfg.AuthSource
	}
	if strings.TrimSpace(body.APIBase) != "" {
		apiBase = strings.TrimSpace(body.APIBase)
	}
	if strings.TrimSpace(body.AuthSource) != "" {
		authSource = strings.TrimSpace(body.AuthSource)
	}

	u, src, err := m.githubMgr.Client().GetAuthenticatedUser(r.Context(), apiBase, authSource)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(err.Error()))
		return
	}

	if cfg != nil && ((cfg.Login == "" && u.Login != "") || (cfg.Name == "" && u.Name != "")) {
		if cfg.Login == "" {
			cfg.Login = u.Login
		}
		if cfg.Name == "" {
			cfg.Name = u.Name
		}
		_, _ = m.store.UpsertGitHubAccountConfig(r.Context(), *cfg)
	}

	m.invalidateGitHubDiscoveryCache()
	m.requestStatusBroadcast()

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"user":          u,
		"resolved_auth": src,
	})
}

func (m *Module) handleSyncGitHubAccount(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	synced, err := m.githubMgr.ForceSync(r.Context(), profile)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "github account not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(err.Error()))
		return
	}
	m.requestStatusBroadcast()
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"threads_synced": synced,
	})
}

func (m *Module) handleDeleteGitHubAccount(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	if err := m.store.DeleteGitHubAccountConfig(r.Context(), profile); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.invalidateGitHubDiscoveryCache()
	_ = m.githubMgr.Reconcile(r.Context())
	m.requestStatusBroadcast()

	st, err := m.collectGitHubStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleGitHubSyncRecent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Profile string `json:"profile"`
		Limit   int    `json:"limit"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	touched, err := m.githubMgr.SyncRecent(r.Context(), strings.TrimSpace(body.Profile), body.Limit)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(err.Error()))
		return
	}
	m.requestStatusBroadcast()
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"threads_synced": touched,
	})
}

func (m *Module) handlePostGitHubThreadComment(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "thread id is required")
		return
	}
	if m.githubMgr == nil || m.githubMgr.Client() == nil {
		hub.WriteJSONError(w, http.StatusServiceUnavailable, "github manager is not configured")
		return
	}

	var req struct {
		Body               string `json:"body"`
		Text               string `json:"text"`
		InReplyToCommentID int64  `json:"in_reply_to_comment_id"`
	}
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	commentBody := firstNonEmpty(strings.TrimSpace(req.Body), strings.TrimSpace(req.Text))
	if commentBody == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "comment body is required")
		return
	}

	th, err := m.store.GetThread(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if !strings.EqualFold(strings.TrimSpace(th.Source), brainstore.ThreadSourceGitHub) ||
		th.GitHub == nil ||
		strings.TrimSpace(th.GitHub.RepoFullName) == "" ||
		th.GitHub.Number <= 0 {
		hub.WriteJSONError(w, http.StatusBadRequest, "thread must be a GitHub Pull Request or Issue")
		return
	}

	repoFull := strings.Trim(strings.TrimSuffix(strings.TrimSpace(th.GitHub.RepoFullName), ".git"), "/")
	owner, repo, hasSlash := strings.Cut(repoFull, "/")
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if !hasSlash || owner == "" || repo == "" || strings.Contains(repo, "/") {
		hub.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid GitHub repository %q", th.GitHub.RepoFullName))
		return
	}

	apiBase := ""
	authSource := "auto"
	if cfg, cfgErr := m.store.GetGitHubAccountConfig(r.Context(), th.Profile); cfgErr == nil && cfg != nil {
		apiBase = cfg.APIBase
		if strings.TrimSpace(cfg.AuthSource) != "" {
			authSource = cfg.AuthSource
		}
	} else if accts, lErr := m.store.ListGitHubAccountConfigs(r.Context()); lErr == nil && len(accts) > 0 {
		apiBase = accts[0].APIBase
		if strings.TrimSpace(accts[0].AuthSource) != "" {
			authSource = accts[0].AuthSource
		}
	}

	posted, err := m.githubMgr.Client().PostComment(
		r.Context(),
		apiBase,
		authSource,
		owner,
		repo,
		th.GitHub.Number,
		commentBody,
		req.InReplyToCommentID,
	)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(err.Error()))
		return
	}

	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
	defer postCancel()

	// Immediately ingest the newly created comment into SQLite using the exact same
	// deterministic event key used by HydrateThreadEx so it deduplicates seamlessly.
	commentTime := posted.CreatedAt.UTC()
	if commentTime.IsZero() {
		commentTime = posted.UpdatedAt.UTC()
	}
	if commentTime.IsZero() {
		commentTime = time.Now().UTC()
	}
	msgSource := "gh_issue_comment"
	eventKey := fmt.Sprintf("gh:issue_comment:%d", posted.ID)
	renderedText := commentBody
	var attachments []brainstore.SlackAttachmentMeta
	if posted.IsReviewComment || (req.InReplyToCommentID > 0 && strings.Contains(posted.HTMLURL, "#discussion_r")) {
		msgSource = "gh_review_comment"
		eventKey = fmt.Sprintf("gh:review_comment:%d", posted.ID)
		if p := strings.TrimSpace(posted.Path); p != "" {
			pathLine := p
			if posted.Line > 0 {
				pathLine = fmt.Sprintf("%s:%d", p, posted.Line)
			}
			renderedText = "📄 `" + pathLine + "`\n\n" + commentBody
		}
		attachments = []brainstore.SlackAttachmentMeta{{
			Title:   fmt.Sprintf("review_comment:%d", posted.ID),
			FromURL: strings.TrimSpace(posted.HTMLURL),
		}}
	}
	authorLogin := strings.TrimSpace(posted.User.Login)
	authorName := firstNonEmpty(strings.TrimSpace(posted.User.Name), authorLogin, "You")
	_, _ = m.store.UpsertThreadWithMessages(postCtx, brainstore.UpsertThreadInput{
		Source:          brainstore.ThreadSourceGitHub,
		Profile:         th.Profile,
		WorkspaceID:     th.WorkspaceID,
		WorkspaceName:   th.WorkspaceName,
		ChannelID:       firstNonEmpty(th.ChannelID, owner+"/"+repo),
		ChannelName:     th.ChannelName,
		ChannelKind:     th.ChannelKind,
		ThreadTS:        th.ThreadTS,
		IsActualThread:  th.IsActualThread,
		CaptureReason:   th.CaptureReason,
		MentionsSelf:    th.MentionsSelf,
		Permalink:       th.Permalink,
		GitHub:          th.GitHub,
		MarkHydrated:    th.HydratedAt != nil,
		IncrementUnread: false,
		Messages: []brainstore.ThreadMessage{{
			ThreadID:     th.ID,
			Profile:      th.Profile,
			ChannelID:    firstNonEmpty(th.ChannelID, owner+"/"+repo),
			MessageTS:    brainstore.FormatGitHubEventTS(commentTime, eventKey),
			ThreadTS:     th.ThreadTS,
			AuthorID:     firstNonEmpty(authorLogin, "self"),
			AuthorName:   authorName,
			IsSelf:       true,
			RawText:      renderedText,
			RenderedText: renderedText,
			Attachments:  attachments,
			Source:       msgSource,
			MessageTime:  commentTime,
		}},
	})

	uRes, hErr := m.githubMgr.HydrateThreadEx(postCtx, id)
	if hErr == nil && uRes != nil && uRes.Thread != nil {
		// HydrateThreadEx triggers onIncomingThreadUpsert (superseding stale pending drafts
		// and broadcasting thread_upsert); also emit thread_updated for any listener watching that alias.
		tv := m.enrichSingleThread(postCtx, *uRes.Thread)
		unread, _ := m.store.TotalUnreadCount(postCtx)
		pending, _ := m.store.PendingOverseeCount(postCtx)
		activeTotal := m.countActiveWorkspaces(postCtx, "", "")
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                  "thread_updated",
			ThreadID:              uRes.Thread.ID,
			Thread:                &tv,
			Messages:              uRes.Messages,
			RemovedThreadIDs:      uRes.RemovedThreadIDs,
			Stage:                 "hydrated",
			UnreadTotal:           unread,
			PendingOverseeTotal:   &pending,
			ActiveWorkspacesTotal: &activeTotal,
		})
		hub.WriteJSON(w, http.StatusOK, m.buildThreadDetailPayload(postCtx, *uRes.Thread, uRes.Messages, uRes.RemovedThreadIDs))
		return
	}

	// Fallback if GitHub read-back failed transiently after PostComment already succeeded.
	m.supersedePendingRepliesOnSelfMessage(postCtx, id)
	refreshedTh, refreshedMsgs, dErr := m.store.GetThreadDetail(postCtx, id)
	if dErr != nil || refreshedTh == nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(firstNonEmptyErr(hErr, dErr)))
		return
	}
	tv := m.enrichSingleThread(postCtx, *refreshedTh)
	unread, _ := m.store.TotalUnreadCount(postCtx)
	pending, _ := m.store.PendingOverseeCount(postCtx)
	activeTotal := m.countActiveWorkspaces(postCtx, "", "")
	for _, kind := range []string{"thread_upsert", "thread_updated"} {
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                  kind,
			ThreadID:              refreshedTh.ID,
			Thread:                &tv,
			Messages:              refreshedMsgs,
			Stage:                 "hydrated",
			UnreadTotal:           unread,
			PendingOverseeTotal:   &pending,
			ActiveWorkspacesTotal: &activeTotal,
		})
	}
	hub.WriteJSON(w, http.StatusOK, m.buildThreadDetailPayload(postCtx, *refreshedTh, refreshedMsgs, nil))
}

func firstNonEmptyErr(errs ...error) string {
	for _, err := range errs {
		if err != nil {
			return err.Error()
		}
	}
	return "unknown error"
}
