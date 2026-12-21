package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// WorkspaceStatusItem combines stored `slackcli` profile metadata, Open Litchi's
// per-workspace follow configuration, and live WebSocket runtime telemetry.
type WorkspaceStatusItem struct {
	Profile               string                            `json:"profile"`
	WorkspaceID           string                            `json:"workspace_id"`
	WorkspaceName         string                            `json:"workspace_name"`
	WorkspaceURL          string                            `json:"workspace_url,omitempty"`
	UserID                string                            `json:"user_id,omitempty"`
	AuthType              string                            `json:"auth_type"`
	SecretBackend         string                            `json:"secret_backend,omitempty"`
	IsDefaultInCLI        bool                              `json:"is_default_in_cli"`
	StoredInCLI           bool                              `json:"stored_in_cli"`
	WSCapable             bool                              `json:"ws_capable"`
	Enabled               bool                              `json:"enabled"`
	RealtimeEnabled       bool                              `json:"realtime_enabled"`
	CaptureAllDMs         bool                              `json:"capture_all_dms"`
	CaptureMentions       bool                              `json:"capture_mentions"`
	IgnoreBotDMs          bool                              `json:"ignore_bot_dms"`
	DebounceMs            int                               `json:"debounce_ms"`
	MaxWaitMs             int                               `json:"max_wait_ms"`
	FollowedChannelsCount int                               `json:"followed_channels_count"`
	CatalogChannelsCount  int                               `json:"catalog_channels_count"`
	Runtime               brainslack.WorkspaceRuntimeStatus `json:"runtime"`
}

// SlackStatusResponse is returned by GET /api/v1/brain/slack/status.
type SlackStatusResponse struct {
	CLI            brainslack.CLIInfo    `json:"cli"`
	DefaultProfile string                `json:"default_profile,omitempty"`
	LoginJob       LoginJobStatus        `json:"login_job"`
	Workspaces     []WorkspaceStatusItem `json:"workspaces"`
	UnreadTotal    int                   `json:"unread_total"`
}

func (m *Module) collectSlackStatus(ctx context.Context) (*SlackStatusResponse, error) {
	cli := m.slackMgr.Client()
	cliInfo := cli.DetectCLI(ctx)
	defaultProf, storedProfiles, _ := cli.ListProfiles(ctx)

	configs, err := m.store.ListWorkspaceConfigs(ctx)
	if err != nil {
		return nil, err
	}
	cfgByProfile := make(map[string]brainstore.WorkspaceConfig, len(configs))
	for _, c := range configs {
		cfgByProfile[c.Profile] = c
	}

	itemsByProfile := make(map[string]*WorkspaceStatusItem)
	for _, sp := range storedProfiles {
		cfg, hasCfg := cfgByProfile[sp.Profile]
		if !hasCfg {
			cfg = brainstore.DefaultWorkspaceConfig(sp.Profile, sp.WorkspaceID, sp.WorkspaceName, sp.WorkspaceURL)
		}
		wsID := firstNonEmpty(sp.WorkspaceID, cfg.WorkspaceID)
		wsName := firstNonEmpty(sp.WorkspaceName, cfg.WorkspaceName, sp.Profile)
		wsURL := firstNonEmpty(sp.WorkspaceURL, cfg.WorkspaceURL)

		// Persist discovered workspace name/ID/URL if config existed with blank metadata.
		if hasCfg && ((cfg.WorkspaceID == "" && wsID != "") || (cfg.WorkspaceName == "" && wsName != "") || (cfg.WorkspaceURL == "" && wsURL != "")) {
			cfg.WorkspaceID = wsID
			cfg.WorkspaceName = wsName
			cfg.WorkspaceURL = wsURL
			_, _ = m.store.UpsertWorkspaceConfig(ctx, cfg)
		}

		itemsByProfile[sp.Profile] = &WorkspaceStatusItem{
			Profile:         sp.Profile,
			WorkspaceID:     wsID,
			WorkspaceName:   wsName,
			WorkspaceURL:    wsURL,
			UserID:          sp.UserID,
			AuthType:        firstNonEmpty(sp.AuthType, "unknown"),
			SecretBackend:   sp.SecretBackend,
			IsDefaultInCLI:  sp.IsDefault,
			StoredInCLI:     true,
			WSCapable:       sp.WSCapable,
			Enabled:         cfg.Enabled,
			RealtimeEnabled: cfg.RealtimeEnabled,
			CaptureAllDMs:   cfg.CaptureAllDMs,
			CaptureMentions: cfg.CaptureMentions,
			IgnoreBotDMs:    cfg.IgnoreBotDMs,
			DebounceMs:      cfg.DebounceMs,
			MaxWaitMs:       cfg.MaxWaitMs,
			Runtime:         m.slackMgr.RuntimeStatus(sp.Profile),
		}
	}

	// Include any configured workspace in SQLite whose slackcli profile was removed externally.
	for _, cfg := range configs {
		if _, exists := itemsByProfile[cfg.Profile]; exists {
			continue
		}
		itemsByProfile[cfg.Profile] = &WorkspaceStatusItem{
			Profile:         cfg.Profile,
			WorkspaceID:     cfg.WorkspaceID,
			WorkspaceName:   firstNonEmpty(cfg.WorkspaceName, cfg.Profile),
			WorkspaceURL:    cfg.WorkspaceURL,
			AuthType:        "missing",
			StoredInCLI:     false,
			WSCapable:       false,
			Enabled:         cfg.Enabled,
			RealtimeEnabled: cfg.RealtimeEnabled,
			CaptureAllDMs:   cfg.CaptureAllDMs,
			CaptureMentions: cfg.CaptureMentions,
			IgnoreBotDMs:    cfg.IgnoreBotDMs,
			DebounceMs:      cfg.DebounceMs,
			MaxWaitMs:       cfg.MaxWaitMs,
			Runtime:         m.slackMgr.RuntimeStatus(cfg.Profile),
		}
	}

	out := make([]WorkspaceStatusItem, 0, len(itemsByProfile))
	for _, item := range itemsByProfile {
		chans, _ := m.store.ListChannels(ctx, item.Profile)
		item.CatalogChannelsCount = len(chans)
		followed := 0
		for _, ch := range chans {
			if ch.Followed != nil && *ch.Followed && !ch.IsDMLike() {
				followed++
			}
		}
		item.FollowedChannelsCount = followed
		if item.UserID == "" && item.Runtime.SelfUserID != "" {
			item.UserID = item.Runtime.SelfUserID
		}
		out = append(out, *item)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Enabled != out[j].Enabled {
			return out[i].Enabled
		}
		if out[i].IsDefaultInCLI != out[j].IsDefaultInCLI {
			return out[i].IsDefaultInCLI
		}
		return strings.ToLower(out[i].WorkspaceName) < strings.ToLower(out[j].WorkspaceName)
	})

	m.loginMu.Lock()
	job := m.loginJob
	m.loginMu.Unlock()

	unread, _ := m.store.TotalUnreadCount(ctx)

	return &SlackStatusResponse{
		CLI:            cliInfo,
		DefaultProfile: defaultProf,
		LoginJob:       job,
		Workspaces:     out,
		UnreadTotal:    unread,
	}, nil
}

func (m *Module) requestStatusBroadcast() {
	select {
	case m.statusSignalCh <- struct{}{}:
	default:
	}
}

func (m *Module) runStatusBroadcastLoop() {
	ctx := m.hub.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.statusSignalCh:
			// Coalesce bursts of WS counter/hydration status notifications into one broadcast.
			timer := time.NewTimer(25 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			// Drain any signal queued during the coalesce window before snapshotting.
			select {
			case <-m.statusSignalCh:
			default:
			}
			m.broadcastSlackStatusNow()
			m.broadcastGitHubStatusNow()
		}
	}
}

func (m *Module) broadcastSlackStatus() {
	m.requestStatusBroadcast()
}

func (m *Module) broadcastSlackStatusNow() {
	sCtx, cancel := context.WithTimeout(m.hub.Context(), 5*time.Second)
	defer cancel()
	st, err := m.collectSlackStatus(sCtx)
	if err != nil {
		return
	}
	m.broker.Publish(BrainStreamEnvelope{
		Kind:        "slack_status",
		Status:      st,
		UnreadTotal: st.UnreadTotal,
	})
}

func (m *Module) handleSlackStatus(w http.ResponseWriter, r *http.Request) {
	if q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh"))); q == "1" || q == "true" {
		m.slackMgr.Client().InvalidateCaches()
		_ = m.slackMgr.Reconcile(r.Context())
	}
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleAuthLoginAuto(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceURL string `json:"workspace_url"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cliInfo := m.slackMgr.Client().DetectCLI(r.Context())
	if !cliInfo.Installed {
		hub.WriteJSONError(w, http.StatusPreconditionFailed, "slackcli is not installed. Install it from https://slackcli.dev first.")
		return
	}

	now := time.Now().UTC()
	m.loginMu.Lock()
	if m.loginJob.Running {
		job := m.loginJob
		m.loginMu.Unlock()
		hub.WriteJSON(w, http.StatusAccepted, map[string]any{
			"ok":        true,
			"login_job": job,
		})
		return
	}
	m.loginJob = LoginJobStatus{
		Running:      true,
		WorkspaceURL: strings.TrimSpace(body.WorkspaceURL),
		StartedAt:    &now,
	}
	jobSnapshot := m.loginJob
	m.loginMu.Unlock()

	m.broadcastSlackStatus()

	wsURL := strings.TrimSpace(body.WorkspaceURL)
	m.hub.SpawnBackground(func() {
		err := m.slackMgr.Client().LoginAuto(m.hub.Context(), wsURL)
		fin := time.Now().UTC()
		m.loginMu.Lock()
		m.loginJob.Running = false
		m.loginJob.FinishedAt = &fin
		if err != nil {
			m.loginJob.Error = brainslack.RedactSecrets(err.Error())
		} else {
			m.loginJob.Error = ""
		}
		m.loginMu.Unlock()
		if err == nil {
			m.afterAuthUpdated(m.hub.Context())
		} else {
			_ = m.slackMgr.Reconcile(m.hub.Context())
			m.broadcastSlackStatus()
		}
	})

	hub.WriteJSON(w, http.StatusAccepted, map[string]any{
		"ok":        true,
		"login_job": jobSnapshot,
	})
}

func (m *Module) syncWorkspaceCatalogAsync(profile string) {
	prof := strings.TrimSpace(profile)
	if prof == "" {
		return
	}
	m.hub.SpawnBackground(func() {
		sCtx, cancel := context.WithTimeout(m.hub.Context(), 90*time.Second)
		defer cancel()
		catChans, catUsers, sErr := m.slackMgr.Client().SyncCatalog(sCtx, prof)
		if sErr != nil {
			log.Printf("[brain-slack] background catalog sync for %s failed: %s", prof, brainslack.RedactSecrets(sErr.Error()))
			return
		}
		if len(catUsers) > 0 {
			_ = m.store.UpsertUsers(sCtx, prof, catUsers)
		}
		_ = m.store.ReplaceWorkspaceCatalog(sCtx, prof, catChans)
		m.broadcastSlackStatus()
	})
}

func (m *Module) afterAuthUpdated(ctx context.Context) {
	_ = m.slackMgr.RecoverUnhealthyWorkers(ctx)
	m.broadcastSlackStatus()

	configs, err := m.store.ListWorkspaceConfigs(ctx)
	if err != nil {
		return
	}
	for _, cfg := range configs {
		if !cfg.Enabled {
			continue
		}
		if chans, _ := m.store.ListChannels(ctx, cfg.Profile); len(chans) == 0 {
			m.syncWorkspaceCatalogAsync(cfg.Profile)
		}
	}
}

func (m *Module) handleAuthParseCurl(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Curl string `json:"curl"`
	}
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := m.slackMgr.Client().LoginParseCurl(r.Context(), body.Curl); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, brainslack.RedactSecrets(err.Error()))
		return
	}
	m.afterAuthUpdated(r.Context())
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleAuthLoginBrowser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceURL  string `json:"workspace_url"`
		WorkspaceName string `json:"workspace_name"`
		Profile       string `json:"profile"`
		XoxcToken     string `json:"xoxc_token"`
		XoxdToken     string `json:"xoxd_token"`
	}
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := m.slackMgr.Client().LoginBrowserTokens(r.Context(), brainslack.BrowserLoginParams{
		WorkspaceURL:  body.WorkspaceURL,
		WorkspaceName: body.WorkspaceName,
		Profile:       body.Profile,
		XoxcToken:     body.XoxcToken,
		XoxdToken:     body.XoxdToken,
	}); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, brainslack.RedactSecrets(err.Error()))
		return
	}
	m.afterAuthUpdated(r.Context())
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleAuthLoginToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token         string `json:"token"`
		WorkspaceName string `json:"workspace_name"`
		Profile       string `json:"profile"`
	}
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := m.slackMgr.Client().LoginAppToken(r.Context(), body.Token, body.WorkspaceName, body.Profile); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, brainslack.RedactSecrets(err.Error()))
		return
	}
	m.broadcastSlackStatus()
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleVerifyWorkspace(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	whoami, err := m.slackMgr.Client().VerifyProfile(r.Context(), profile)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, brainslack.RedactSecrets(err.Error()))
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"whoami": whoami,
	})
}

func (m *Module) handleUpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}

	var patch struct {
		WorkspaceID     *string `json:"workspace_id"`
		WorkspaceName   *string `json:"workspace_name"`
		WorkspaceURL    *string `json:"workspace_url"`
		Enabled         *bool   `json:"enabled"`
		RealtimeEnabled *bool   `json:"realtime_enabled"`
		CaptureAllDMs   *bool   `json:"capture_all_dms"`
		CaptureMentions *bool   `json:"capture_mentions"`
		IgnoreBotDMs    *bool   `json:"ignore_bot_dms"`
		DebounceMs      *int    `json:"debounce_ms"`
		MaxWaitMs       *int    `json:"max_wait_ms"`
	}
	if err := hub.DecodeJSON(r, &patch); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	existing, err := m.store.GetWorkspaceConfig(r.Context(), profile)
	wasEnabled := false
	var next brainstore.WorkspaceConfig
	if errors.Is(err, l1store.ErrNotFound) {
		var wsID, wsName, wsURL string
		_, stored, _ := m.slackMgr.Client().ListProfiles(r.Context())
		for _, sp := range stored {
			if sp.Profile == profile {
				wsID = sp.WorkspaceID
				wsName = sp.WorkspaceName
				wsURL = sp.WorkspaceURL
				break
			}
		}
		next = brainstore.DefaultWorkspaceConfig(profile, wsID, wsName, wsURL)
	} else if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	} else {
		wasEnabled = existing.Enabled
		next = *existing
	}

	if patch.WorkspaceID != nil {
		next.WorkspaceID = strings.TrimSpace(*patch.WorkspaceID)
	}
	if patch.WorkspaceName != nil {
		next.WorkspaceName = strings.TrimSpace(*patch.WorkspaceName)
	}
	if patch.WorkspaceURL != nil {
		next.WorkspaceURL = strings.TrimSpace(*patch.WorkspaceURL)
	}
	if patch.Enabled != nil {
		next.Enabled = *patch.Enabled
	}
	if patch.RealtimeEnabled != nil {
		next.RealtimeEnabled = *patch.RealtimeEnabled
	}
	if patch.CaptureAllDMs != nil {
		next.CaptureAllDMs = *patch.CaptureAllDMs
	}
	if patch.CaptureMentions != nil {
		next.CaptureMentions = *patch.CaptureMentions
	}
	if patch.IgnoreBotDMs != nil {
		next.IgnoreBotDMs = *patch.IgnoreBotDMs
	}
	if patch.DebounceMs != nil {
		next.DebounceMs = *patch.DebounceMs
	}
	if patch.MaxWaitMs != nil {
		next.MaxWaitMs = *patch.MaxWaitMs
	}

	if _, err := m.store.UpsertWorkspaceConfig(r.Context(), next); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := m.slackMgr.Reconcile(r.Context()); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Auto-populate the workspace's channel & user catalog in the background on first enable.
	if !wasEnabled && next.Enabled {
		if chans, _ := m.store.ListChannels(r.Context(), profile); len(chans) == 0 {
			m.syncWorkspaceCatalogAsync(profile)
		}
	}

	m.broadcastSlackStatus()
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleReconnectWorkspace(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	if err := m.slackMgr.ForceReconnect(r.Context(), profile); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.broadcastSlackStatus()
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

func (m *Module) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	removeCreds := r.URL.Query().Get("remove_credentials") == "true"
	if err := m.store.DeleteWorkspaceConfig(r.Context(), profile); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = m.slackMgr.Reconcile(r.Context())
	if removeCreds {
		if err := m.slackMgr.Client().RemoveProfile(r.Context(), profile); err != nil {
			hub.WriteJSONError(w, http.StatusBadRequest, brainslack.RedactSecrets(err.Error()))
			return
		}
	}
	m.broadcastSlackStatus()
	st, err := m.collectSlackStatus(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, st)
}

type channelsCatalogResponse struct {
	Profile  string               `json:"profile"`
	Channels []brainstore.Channel `json:"channels"`
	Counts   struct {
		Total    int `json:"total"`
		Followed int `json:"followed"`
		Channels int `json:"channels"`
		DMs      int `json:"dms"`
	} `json:"counts"`
}

func buildChannelsResponse(profile string, list []brainstore.Channel) channelsCatalogResponse {
	var resp channelsCatalogResponse
	resp.Profile = profile
	resp.Channels = list
	if resp.Channels == nil {
		resp.Channels = []brainstore.Channel{}
	}
	resp.Counts.Total = len(resp.Channels)
	for _, ch := range resp.Channels {
		if ch.IsDMLike() {
			resp.Counts.DMs++
		} else {
			resp.Counts.Channels++
			if ch.Followed != nil && *ch.Followed {
				resp.Counts.Followed++
			}
		}
	}
	return resp
}

func (m *Module) handleListWorkspaceChannels(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	list, err := m.store.ListChannels(r.Context(), profile)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, buildChannelsResponse(profile, list))
}

func (m *Module) handleSyncWorkspaceChannels(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	if profile == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	chans, users, err := m.slackMgr.Client().SyncCatalog(r.Context(), profile)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, brainslack.RedactSecrets(err.Error()))
		return
	}
	if len(users) > 0 {
		_ = m.store.UpsertUsers(r.Context(), profile, users)
	}
	if err := m.store.ReplaceWorkspaceCatalog(r.Context(), profile, chans); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.broadcastSlackStatus()
	list, err := m.store.ListChannels(r.Context(), profile)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, buildChannelsResponse(profile, list))
}

func (m *Module) handleUpdateChannelFollow(w http.ResponseWriter, r *http.Request) {
	profile := strings.TrimSpace(r.PathValue("profile"))
	channelID := strings.TrimSpace(r.PathValue("channel_id"))
	if profile == "" || channelID == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "profile and channel_id are required")
		return
	}
	var body struct {
		Followed    *bool  `json:"followed"`
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Kind        string `json:"kind"`
	}
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var wsID string
	if cfg, err := m.store.GetWorkspaceConfig(r.Context(), profile); err == nil && cfg != nil {
		wsID = cfg.WorkspaceID
	}

	updated, err := m.store.SetChannelFollowed(r.Context(), profile, channelID, body.Followed, &brainstore.Channel{
		Profile:     profile,
		ChannelID:   channelID,
		WorkspaceID: wsID,
		Name:        body.Name,
		DisplayName: body.DisplayName,
		Kind:        body.Kind,
	})
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.broadcastSlackStatus()
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"channel": updated,
	})
}

func (m *Module) handleSyncRecent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source    string `json:"source"`
		Profile   string `json:"profile"`
		ChannelID string `json:"channel_id"`
		Limit     int    `json:"limit"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	source := strings.ToLower(strings.TrimSpace(body.Source))
	prof := strings.TrimSpace(body.Profile)
	chID := strings.TrimSpace(body.ChannelID)

	if source == brainstore.ThreadSourceGitHub || (source == "" && strings.HasPrefix(strings.ToLower(prof), "github")) {
		touched, err := m.githubMgr.SyncRecent(r.Context(), prof, body.Limit)
		if err != nil {
			hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(err.Error()))
			return
		}
		m.requestStatusBroadcast()
		hub.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"threads_synced": touched,
		})
		return
	}

	touched, err := m.slackMgr.SyncRecent(r.Context(), prof, chID, body.Limit)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, brainslack.RedactSecrets(err.Error()))
		return
	}

	if source == "" && (prof == "" || prof == "all") && chID == "" {
		ghTouched, ghErr := m.githubMgr.SyncRecent(r.Context(), "", body.Limit)
		if ghErr == nil {
			touched += ghTouched
			m.requestStatusBroadcast()
		} else if !errors.Is(ghErr, braingithub.ErrNoGitHubCredentials) {
			hasEnabledGH := false
			if ghConfigs, lErr := m.store.ListGitHubAccountConfigs(r.Context()); lErr == nil {
				for _, gc := range ghConfigs {
					if gc.Enabled {
						hasEnabledGH = true
						break
					}
				}
			}
			if hasEnabledGH && touched == 0 {
				hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(ghErr.Error()))
				return
			}
		}
	}

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"threads_synced": touched,
	})
}

func (m *Module) handleOpenInSlack(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID string `json:"workspace_id"`
		Profile     string `json:"profile"`
		ChannelID   string `json:"channel_id"`
		ThreadTS    string `json:"thread_ts"`
		MessageTS   string `json:"message_ts"`
		OpenNative  bool   `json:"open_native"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	wsID := strings.TrimSpace(body.WorkspaceID)
	if wsID == "" && strings.TrimSpace(body.Profile) != "" {
		if cfg, err := m.store.GetWorkspaceConfig(r.Context(), body.Profile); err == nil && cfg != nil {
			wsID = cfg.WorkspaceID
		}
	}
	deepLink := brainslack.BuildSlackDeepLink(wsID, body.ChannelID, body.ThreadTS, body.MessageTS)
	if !strings.HasPrefix(deepLink, "slack://") || strings.ContainsAny(deepLink, "\r\n\x00") {
		hub.WriteJSONError(w, http.StatusBadRequest, "invalid slack deep link")
		return
	}

	openedNative := false
	if body.OpenNative && runtime.GOOS == "darwin" {
		if err := exec.CommandContext(r.Context(), "open", deepLink).Run(); err == nil {
			openedNative = true
		}
	}

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"deep_link":     deepLink,
		"opened_native": openedNative,
	})
}

func (m *Module) handleListThreads(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		if n, err := strconv.Atoi(rawOffset); err == nil && n >= 0 {
			offset = n
		}
	}
	rawKind := strings.TrimSpace(q.Get("kind"))
	activeOnly := q.Get("active_only") == "true" || strings.EqualFold(rawKind, "active")

	activeIDs, activeTotal, preloadedWS := m.resolveActiveWorkspaces(r.Context(), "", "")

	filter := brainstore.ThreadFilter{
		Source:      q.Get("source"),
		Profile:     q.Get("profile"),
		Kind:        rawKind,
		UnreadOnly:  q.Get("unread_only") == "true" || strings.EqualFold(rawKind, "unread"),
		OverseeOnly: q.Get("oversee_only") == "true" || strings.EqualFold(rawKind, "oversee"),
		Query:       q.Get("q"),
		Cursor:      q.Get("cursor"),
		Limit:       limit,
		Offset:      offset,
	}
	if activeOnly {
		filter.FilterByThreadIDs = true
		filter.ActiveThreadIDs = activeIDs
	}

	pageRes, err := m.store.ListThreadsCursor(r.Context(), filter)
	if errors.Is(err, brainstore.ErrInvalidCursor) {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	views := m.enrichThreadsWithPreloaded(r.Context(), pageRes.Threads, preloadedWS)
	hasMore := pageRes.HasMore
	nextCursor := pageRes.NextCursor

	unread, _ := m.store.TotalUnreadCount(r.Context())
	pendingOversee, _ := m.store.PendingOverseeCount(r.Context())
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"threads":                 views,
		"has_more":                hasMore,
		"next_cursor":             nextCursor,
		"unread_total":            unread,
		"pending_oversee_total":   pendingOversee,
		"active_workspaces_total": activeTotal,
	})
}

func (m *Module) handleGetThread(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	th, msgs, err := m.store.GetThreadDetail(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, m.buildThreadDetailPayload(r.Context(), *th, msgs, nil))
}

func (m *Module) handleHydrateThread(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	th, err := m.store.GetThread(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var res *brainstore.UpsertThreadResult
	if th.Source == brainstore.ThreadSourceGitHub {
		res, err = m.githubMgr.HydrateThreadEx(r.Context(), id)
		if errors.Is(err, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
			return
		}
		if err != nil {
			hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(err.Error()))
			return
		}
	} else {
		res, err = m.slackMgr.HydrateThreadEx(r.Context(), id)
		if errors.Is(err, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
			return
		}
		if err != nil {
			hub.WriteJSONError(w, http.StatusBadGateway, brainslack.RedactSecrets(err.Error()))
			return
		}
	}
	if res == nil || res.Thread == nil {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	hub.WriteJSON(w, http.StatusOK, m.buildThreadDetailPayload(r.Context(), *res.Thread, res.Messages, res.RemovedThreadIDs))
}

func (m *Module) handleMarkThreadRead(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	th, err := m.store.MarkThreadRead(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if th.Source == brainstore.ThreadSourceGitHub && th.GitHub != nil && strings.TrimSpace(th.GitHub.NotificationID) != "" {
		if cfg, cfgErr := m.store.GetGitHubAccountConfig(r.Context(), th.Profile); cfgErr == nil && cfg != nil && cfg.MarkReadOnGitHub {
			notifID := strings.TrimSpace(th.GitHub.NotificationID)
			apiBase := cfg.APIBase
			authSrc := cfg.AuthSource
			m.hub.SpawnBackground(func() {
				bgCtx, cancel := context.WithTimeout(m.hub.Context(), 10*time.Second)
				defer cancel()
				if mErr := m.githubMgr.Client().MarkNotificationThreadRead(bgCtx, apiBase, authSrc, notifID); mErr != nil && m.hub.Context().Err() == nil {
					log.Printf("[brain-github] mark notification %s read failed: %s", notifID, braingithub.RedactSecrets(mErr.Error()))
				}
			})
		}
	}

	tv := m.enrichSingleThread(r.Context(), *th)
	unread, _ := m.store.TotalUnreadCount(r.Context())
	pending, _ := m.store.PendingOverseeCount(r.Context())
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                "threads_read",
		Thread:              &tv,
		UnreadTotal:         unread,
		PendingOverseeTotal: &pending,
	})
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"thread":                tv,
		"unread_total":          unread,
		"pending_oversee_total": pending,
	})
}

func normalizeThreadScope(profile, source string) string {
	src := strings.ToLower(strings.TrimSpace(source))
	if src == brainstore.ThreadSourceSlack || src == brainstore.ThreadSourceGitHub {
		return "source:" + src
	}
	prof := strings.TrimSpace(profile)
	if prof == "all" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(prof), "source:") {
		sub := strings.ToLower(strings.TrimSpace(prof[len("source:"):]))
		if sub == brainstore.ThreadSourceSlack || sub == brainstore.ThreadSourceGitHub {
			return "source:" + sub
		}
		return ""
	}
	return prof
}

func (m *Module) handleMarkAllThreadsRead(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Profile string `json:"profile"`
		Source  string `json:"source"`
	}
	_ = hub.DecodeJSONOptional(r, &body)
	scopeProfile := normalizeThreadScope(body.Profile, body.Source)

	type ghMarkReadTarget struct {
		apiBase    string
		authSource string
		notifID    string
	}
	var toMark []ghMarkReadTarget
	if scopeProfile != "source:slack" && m.githubMgr != nil {
		if ghConfigs, cfgErr := m.store.ListGitHubAccountConfigs(r.Context()); cfgErr == nil && len(ghConfigs) > 0 {
			markCfgByProfile := make(map[string]brainstore.GitHubAccountConfig, len(ghConfigs))
			for _, cfg := range ghConfigs {
				if !cfg.MarkReadOnGitHub {
					continue
				}
				if scopeProfile != "" && scopeProfile != "source:github" && cfg.Profile != scopeProfile {
					continue
				}
				markCfgByProfile[cfg.Profile] = cfg
			}
			if len(markCfgByProfile) > 0 {
				filter := brainstore.ThreadFilter{
					Source:     brainstore.ThreadSourceGitHub,
					UnreadOnly: true,
					Limit:      500,
				}
				if scopeProfile != "" && scopeProfile != "source:github" {
					filter.Profile = scopeProfile
				}
				seenNotifs := make(map[string]struct{})
				for pages := 0; pages < 20; pages++ {
					pageRes, lErr := m.store.ListThreadsCursor(r.Context(), filter)
					if lErr != nil {
						break
					}
					for _, th := range pageRes.Threads {
						if th.GitHub == nil {
							continue
						}
						notifID := strings.TrimSpace(th.GitHub.NotificationID)
						if notifID == "" {
							continue
						}
						cfg, ok := markCfgByProfile[th.Profile]
						if !ok {
							continue
						}
						dedupKey := cfg.Profile + "|" + notifID
						if _, dup := seenNotifs[dedupKey]; dup {
							continue
						}
						seenNotifs[dedupKey] = struct{}{}
						toMark = append(toMark, ghMarkReadTarget{
							apiBase:    cfg.APIBase,
							authSource: cfg.AuthSource,
							notifID:    notifID,
						})
					}
					if !pageRes.HasMore || pageRes.NextCursor == "" {
						break
					}
					filter.Cursor = pageRes.NextCursor
				}
			}
		}
	}

	if err := m.store.MarkAllThreadsRead(r.Context(), scopeProfile); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if len(toMark) > 0 {
		m.hub.SpawnBackground(func() {
			const maxConcurrent = 4
			sem := make(chan struct{}, maxConcurrent)
			var wg sync.WaitGroup
			for _, item := range toMark {
				if m.hub.Context().Err() != nil {
					break
				}
				item := item
				sem <- struct{}{}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					if m.hub.Context().Err() != nil {
						return
					}
					bgCtx, cancel := context.WithTimeout(m.hub.Context(), 10*time.Second)
					defer cancel()
					if mErr := m.githubMgr.Client().MarkNotificationThreadRead(bgCtx, item.apiBase, item.authSource, item.notifID); mErr != nil && m.hub.Context().Err() == nil {
						log.Printf("[brain-github] mark notification %s read failed: %s", item.notifID, braingithub.RedactSecrets(mErr.Error()))
					}
				}()
			}
			wg.Wait()
		})
	}

	unread, _ := m.store.TotalUnreadCount(r.Context())
	pending, _ := m.store.PendingOverseeCount(r.Context())
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                "threads_read",
		Profile:             scopeProfile,
		UnreadTotal:         unread,
		PendingOverseeTotal: &pending,
	})
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"profile":      scopeProfile,
		"unread_total": unread,
	})
}

func (m *Module) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "thread id is required")
		return
	}
	deleted, err := m.store.DeleteThread(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	m.liveMu.Lock()
	if job, ok := m.liveThreads[id]; ok {
		job.dirty = false
		delete(m.liveThreads, id)
	}
	m.liveMu.Unlock()

	if m.githubMgr != nil {
		m.githubMgr.ForgetThreadWatermark(deleted.Profile, deleted.ChannelID, deleted.ThreadTS)
		if deleted.GitHub != nil && strings.TrimSpace(deleted.GitHub.HeadBranch) != "" {
			m.githubMgr.ForgetThreadWatermark(deleted.Profile, deleted.ChannelID, "branch:"+strings.TrimSpace(deleted.GitHub.HeadBranch))
		}
	}

	unreadTotal, _ := m.store.TotalUnreadCount(r.Context())
	pendingTotal, _ := m.store.PendingOverseeCount(r.Context())
	activeTotal := m.countActiveWorkspaces(r.Context(), "", "")
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                  "thread_deleted",
		Profile:               deleted.Profile,
		RemovedThreadIDs:      []string{id},
		UnreadTotal:           unreadTotal,
		PendingOverseeTotal:   &pendingTotal,
		ActiveWorkspacesTotal: &activeTotal,
	})
	if deleted.Source == brainstore.ThreadSourceGitHub {
		m.requestStatusBroadcast()
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"deleted_id":              id,
		"unread_total":            unreadTotal,
		"pending_oversee_total":   pendingTotal,
		"active_workspaces_total": activeTotal,
	})
}

func (m *Module) handleClearThreads(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	scopeProfile := normalizeThreadScope(q.Get("profile"), q.Get("source"))
	if err := m.store.ClearThreads(r.Context(), scopeProfile); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if m.githubMgr != nil && scopeProfile != "source:slack" {
		wmScope := scopeProfile
		if wmScope == "source:github" {
			wmScope = ""
		}
		m.githubMgr.ClearProfileWatermarks(wmScope)
	}
	unread, _ := m.store.TotalUnreadCount(r.Context())
	pending, _ := m.store.PendingOverseeCount(r.Context())
	activeTotal := m.countActiveWorkspaces(r.Context(), "", "")
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                  "threads_cleared",
		Profile:               scopeProfile,
		UnreadTotal:           unread,
		PendingOverseeTotal:   &pending,
		ActiveWorkspacesTotal: &activeTotal,
	})
	m.requestStatusBroadcast()
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"profile":                 scopeProfile,
		"unread_total":            unread,
		"pending_oversee_total":   pending,
		"active_workspaces_total": activeTotal,
	})
}

func (m *Module) handleBrainEventsWS(w http.ResponseWriter, r *http.Request) {
	// SECURITY: Default AcceptOptions enforces strict same-origin verification whenever
	// an Origin header is present (blocking cross-site WebSocket hijacking from untrusted
	// pages or preview subdomains) while still permitting non-browser CLI/test clients.
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	wsCtx, cancel := context.WithCancel(m.hub.Context())
	defer cancel()

	subCh, unsub := m.broker.Subscribe()
	defer unsub()

	go func() {
		for {
			if _, _, rErr := ws.Read(wsCtx); rErr != nil {
				cancel()
				return
			}
		}
	}()

	writeEnvelope := func(env BrainStreamEnvelope) error {
		b, mErr := json.Marshal(env)
		if mErr != nil {
			return mErr
		}
		wCtx, wCancel := context.WithTimeout(wsCtx, 10*time.Second)
		defer wCancel()
		return ws.Write(wCtx, websocket.MessageText, b)
	}

	// Always emit an immediate post-subscribe handshake frame BEFORE any fallible CLI status
	// check so browser clients unconditionally resynchronize missed inbox threads on reconnect.
	initialUnread, _ := m.store.TotalUnreadCount(wsCtx)
	initialPending, _ := m.store.PendingOverseeCount(wsCtx)
	initialActive := m.countActiveWorkspaces(wsCtx, "", "")
	if err := writeEnvelope(BrainStreamEnvelope{
		Kind:                  "subscribed",
		UnreadTotal:           initialUnread,
		PendingOverseeTotal:   &initialPending,
		ActiveWorkspacesTotal: &initialActive,
	}); err != nil {
		return
	}

	if cfgSnap, cErr := m.collectBrainConfig(wsCtx); cErr == nil {
		if err := writeEnvelope(BrainStreamEnvelope{
			Kind:                "brain_config",
			BrainConfig:         cfgSnap,
			UnreadTotal:         initialUnread,
			PendingOverseeTotal: &cfgSnap.PendingOverseeTotal,
		}); err != nil {
			return
		}
	}

	if st, sErr := m.collectSlackStatus(wsCtx); sErr == nil {
		if err := writeEnvelope(BrainStreamEnvelope{
			Kind:                "slack_status",
			Status:              st,
			UnreadTotal:         st.UnreadTotal,
			PendingOverseeTotal: &initialPending,
		}); err != nil {
			return
		}
	}

	if ghSt, gErr := m.collectGitHubStatus(wsCtx); gErr == nil {
		if err := writeEnvelope(BrainStreamEnvelope{
			Kind:                "github_status",
			GitHubStatus:        ghSt,
			UnreadTotal:         ghSt.UnreadTotal,
			PendingOverseeTotal: &initialPending,
		}); err != nil {
			return
		}
	}

	for {
		select {
		case <-wsCtx.Done():
			return
		case env, ok := <-subCh:
			if !ok {
				return
			}
			if err := writeEnvelope(env); err != nil {
				return
			}
		}
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
