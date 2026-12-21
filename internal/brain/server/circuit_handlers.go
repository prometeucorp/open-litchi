package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/brain/chat"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	braingithub "github.com/prometeucorp/open-litchi/internal/brain/github"
	brainslack "github.com/prometeucorp/open-litchi/internal/brain/slack"
	brainstore "github.com/prometeucorp/open-litchi/internal/brain/store"
	"github.com/prometeucorp/open-litchi/internal/brain/workspace"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// BrainConfigResponse is returned by GET /api/v1/brain/config & PATCH /api/v1/brain/config.
type BrainConfigResponse struct {
	LiveEnabled           bool               `json:"live_enabled"`
	BrainDir              string             `json:"brain_dir"`
	JevBaseURL            string             `json:"jev_base_url"`
	TypesafeKeyConfigured bool               `json:"typesafe_key_configured"`
	PendingOverseeTotal   int                `json:"pending_oversee_total"`
	Harnesses             []chat.HarnessInfo `json:"harnesses"`
}

func (m *Module) collectBrainConfig(ctx context.Context) (*BrainConfigResponse, error) {
	settings, err := m.store.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	pending, _ := m.store.PendingOverseeCount(ctx)

	typesafeConfigured := false
	if m.hub.Vault() != nil {
		_, typesafeConfigured = m.hub.Vault().LookupKey(ctx, "", "TYPESAFE_API_KEY")
	}

	var harnesses []chat.HarnessInfo
	switch {
	case m.chatMgr != nil:
		harnesses = m.chatMgr.DetectHarnesses(ctx)
	case m.agentRunner != nil:
		harnesses = chat.NewRunnerFallbackProvider(m.agentRunner).Detect(ctx)
	default:
		harnesses = []chat.HarnessInfo{}
	}

	return &BrainConfigResponse{
		LiveEnabled:           settings.LiveEnabled,
		BrainDir:              m.brainDir,
		JevBaseURL:            settings.JevBaseURL,
		TypesafeKeyConfigured: typesafeConfigured,
		PendingOverseeTotal:   pending,
		Harnesses:             harnesses,
	}, nil
}

func (m *Module) enrichThreads(ctx context.Context, threads []brainstore.IncomingThread) []ThreadView {
	return m.enrichThreadsWithPreloaded(ctx, threads, nil)
}

func (m *Module) enrichThreadsWithPreloaded(
	ctx context.Context,
	threads []brainstore.IncomingThread,
	preloaded map[string]circuit.WorkspaceLiveStatus,
) []ThreadView {
	if len(threads) == 0 {
		return []ThreadView{}
	}
	ids := make([]string, len(threads))
	for i := range threads {
		ids[i] = threads[i].ID
	}
	summaries, _ := m.store.ThreadBrainSummaries(ctx, ids)

	var liveByThread map[string]circuit.WorkspaceLiveStatus
	if len(preloaded) > 0 {
		liveByThread = make(map[string]circuit.WorkspaceLiveStatus, len(preloaded))
		for k, v := range preloaded {
			liveByThread[k] = v
		}
	}

	if m.workspaceBridge != nil {
		var missingLinks []circuit.WorkspaceLinkRef
		for _, th := range threads {
			sum := summaries[th.ID]
			if !sum.HasWorkspaceLink && sum.LinkedEnvironmentID == "" && sum.LinkedRunID == "" {
				continue
			}
			if liveByThread != nil {
				if _, ok := liveByThread[th.ID]; ok {
					continue
				}
			}
			missingLinks = append(missingLinks, circuit.WorkspaceLinkRef{
				ThreadID:      th.ID,
				ProjectID:     sum.LinkedProjectID,
				ProjectSlug:   sum.LinkedProjectSlug,
				EnvironmentID: sum.LinkedEnvironmentID,
				RunID:         sum.LinkedRunID,
			})
		}
		if len(missingLinks) > 0 {
			if fetched, err := m.workspaceBridge.InspectWorkspaces(ctx, missingLinks); err == nil && len(fetched) > 0 {
				if liveByThread == nil {
					liveByThread = fetched
				} else {
					for k, v := range fetched {
						liveByThread[k] = v
					}
				}
			}
		}
	}

	out := make([]ThreadView, len(threads))
	for i, th := range threads {
		sum := summaries[th.ID]
		tv := ThreadView{
			IncomingThread:      th,
			PendingOverseeCount: sum.PendingOverseeCount,
			FailedActionCount:   sum.FailedActionCount,
			BrainStatus:         sum.BrainStatus,
			LinkedEnvironmentID: sum.LinkedEnvironmentID,
			LinkedProjectSlug:   sum.LinkedProjectSlug,
			LinkedRunID:         sum.LinkedRunID,
		}

		if liveByThread != nil {
			if st, ok := liveByThread[th.ID]; ok {
				stCopy := st
				if stCopy.ThreadID == "" {
					stCopy.ThreadID = th.ID
				}
				tv.WorkspaceStatus = &stCopy
				tv.LinkedRunID = firstNonEmpty(stCopy.RunID, sum.LinkedRunID)
				tv.LinkedProjectSlug = firstNonEmpty(stCopy.ProjectSlug, sum.LinkedProjectSlug)
				if stCopy.Phase == "inactive" {
					tv.LinkedEnvironmentID = ""
				} else {
					tv.LinkedEnvironmentID = firstNonEmpty(stCopy.EnvironmentID, sum.LinkedEnvironmentID)
				}

				switch {
				case sum.PendingOverseeCount > 0:
					tv.BrainStatus = brainstore.BrainThreadStatusPendingOversee
				case sum.FailedActionCount > 0:
					tv.BrainStatus = brainstore.BrainThreadStatusFailed
				case stCopy.IsActive:
					tv.BrainStatus = brainstore.BrainThreadStatusActiveWorkspace
				default:
					tv.BrainStatus = sum.FallbackBrainStatus
				}

				if sum.HasWorkspaceLink && stCopy.RunID != "" && stCopy.RunID != sum.LinkedRunID {
					_, _ = m.store.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
						ThreadID:      th.ID,
						ProjectID:     stCopy.ProjectID,
						ProjectSlug:   stCopy.ProjectSlug,
						EnvironmentID: stCopy.EnvironmentID,
						LastRunID:     stCopy.RunID,
					})
				}
			} else if m.workspaceBridge != nil && !sum.HasWorkspaceLink && sum.LinkedEnvironmentID == "" && tv.BrainStatus == brainstore.BrainThreadStatusActiveWorkspace {
				tv.BrainStatus = sum.FallbackBrainStatus
			}
		} else if m.workspaceBridge != nil && !sum.HasWorkspaceLink && sum.LinkedEnvironmentID == "" && tv.BrainStatus == brainstore.BrainThreadStatusActiveWorkspace {
			tv.BrainStatus = sum.FallbackBrainStatus
		}

		out[i] = tv
	}
	return out
}

func (m *Module) resolveActiveWorkspaces(
	ctx context.Context,
	profile, source string,
) ([]string, int, map[string]circuit.WorkspaceLiveStatus) {
	if m == nil || m.store == nil || m.workspaceBridge == nil {
		return nil, 0, nil
	}
	wsList, err := m.store.ListThreadWorkspacesByScope(ctx, profile, source)
	if err != nil || len(wsList) == 0 {
		return nil, 0, nil
	}
	links := make([]circuit.WorkspaceLinkRef, len(wsList))
	for i, ws := range wsList {
		links[i] = circuit.WorkspaceLinkRef{
			ThreadID:      ws.ThreadID,
			ProjectID:     ws.ProjectID,
			ProjectSlug:   ws.ProjectSlug,
			EnvironmentID: ws.EnvironmentID,
			RunID:         ws.LastRunID,
		}
	}
	statuses, err := m.workspaceBridge.InspectWorkspaces(ctx, links)
	if err != nil || len(statuses) == 0 {
		return nil, 0, nil
	}
	activeIDs := make([]string, 0, len(wsList))
	for _, ws := range wsList {
		st, ok := statuses[ws.ThreadID]
		if !ok {
			continue
		}
		if st.RunID != "" && st.RunID != ws.LastRunID {
			_, _ = m.store.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
				ThreadID:      ws.ThreadID,
				ProjectID:     st.ProjectID,
				ProjectSlug:   st.ProjectSlug,
				EnvironmentID: st.EnvironmentID,
				LastRunID:     st.RunID,
			})
		}
		if st.IsActive {
			activeIDs = append(activeIDs, ws.ThreadID)
		}
	}
	return activeIDs, len(activeIDs), statuses
}

func (m *Module) countActiveWorkspaces(ctx context.Context, profile, source string) int {
	_, count, _ := m.resolveActiveWorkspaces(ctx, profile, source)
	return count
}

func (m *Module) inspectThreadWorkspaceStatus(ctx context.Context, threadID string) *circuit.WorkspaceLiveStatus {
	if m == nil || m.store == nil || m.workspaceBridge == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	ws, err := m.store.GetThreadWorkspace(ctx, threadID)
	if err != nil || ws == nil {
		return nil
	}
	statuses, err := m.workspaceBridge.InspectWorkspaces(ctx, []circuit.WorkspaceLinkRef{{
		ThreadID:      ws.ThreadID,
		ProjectID:     ws.ProjectID,
		ProjectSlug:   ws.ProjectSlug,
		EnvironmentID: ws.EnvironmentID,
		RunID:         ws.LastRunID,
	}})
	if err != nil {
		return nil
	}
	st, ok := statuses[ws.ThreadID]
	if !ok {
		return nil
	}
	if st.ThreadID == "" {
		st.ThreadID = ws.ThreadID
	}
	return &st
}

// NotifyWorkspaceActivity inspects live Environment & AgentRun state for any Brain
// threads linked to envID, runID, or triggerThreadID and broadcasts real-time
// "workspace_updated" WebSocket envelopes with updated active workspace totals.
func (m *Module) NotifyWorkspaceActivity(ctx context.Context, envID, runID, triggerThreadID string) {
	if m == nil || m.store == nil || m.workspaceBridge == nil {
		return
	}
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	triggerThreadID = strings.TrimSpace(triggerThreadID)
	if envID == "" && runID == "" && triggerThreadID == "" {
		return
	}

	byThread := make(map[string]brainstore.ThreadWorkspace)
	if envID != "" || runID != "" {
		if matched, err := m.store.FindThreadWorkspacesByEnvOrRun(ctx, envID, runID); err == nil {
			for _, ws := range matched {
				byThread[ws.ThreadID] = ws
			}
		}
	}
	if triggerThreadID != "" {
		if _, exists := byThread[triggerThreadID]; !exists {
			if ws, err := m.store.GetThreadWorkspace(ctx, triggerThreadID); err == nil && ws != nil {
				byThread[ws.ThreadID] = *ws
			} else if errors.Is(err, l1store.ErrNotFound) && (envID != "" || runID != "") {
				if th, tErr := m.store.GetThread(ctx, triggerThreadID); tErr == nil && th != nil {
					shouldLink := true
					if inspected, iErr := m.workspaceBridge.InspectWorkspaces(ctx, []circuit.WorkspaceLinkRef{{
						ThreadID:      triggerThreadID,
						EnvironmentID: envID,
						RunID:         runID,
					}}); iErr == nil {
						if st, ok := inspected[triggerThreadID]; ok && !st.IsActive && isDestroyedOrMissingWorkspaceState(st) {
							shouldLink = false
						}
					}
					if shouldLink {
						if up, uErr := m.store.UpsertThreadWorkspace(ctx, brainstore.ThreadWorkspace{
							ThreadID:      triggerThreadID,
							EnvironmentID: envID,
							LastRunID:     runID,
						}); uErr == nil && up != nil {
							byThread[up.ThreadID] = *up
						}
					}
				}
			}
		}
	}
	if len(byThread) == 0 {
		return
	}

	for tid, ws := range byThread {
		needUpsert := false
		next := ws
		if envID != "" && next.EnvironmentID != envID {
			next.EnvironmentID = envID
			needUpsert = true
		}
		if runID != "" && next.LastRunID != runID {
			next.LastRunID = runID
			needUpsert = true
		}
		if needUpsert {
			if up, err := m.store.UpsertThreadWorkspace(ctx, next); err == nil && up != nil {
				byThread[tid] = *up
			}
		}
	}

	_, activeTotal, allStatuses := m.resolveActiveWorkspaces(ctx, "", "")
	unreadTotal, _ := m.store.TotalUnreadCount(ctx)
	pendingTotal, _ := m.store.PendingOverseeCount(ctx)

	for tid, ws := range byThread {
		var stCopy circuit.WorkspaceLiveStatus
		hasStatus := false
		if allStatuses != nil {
			if st, ok := allStatuses[tid]; ok {
				stCopy = st
				hasStatus = true
			}
		}
		if !hasStatus {
			if fetched, err := m.workspaceBridge.InspectWorkspaces(ctx, []circuit.WorkspaceLinkRef{{
				ThreadID:      ws.ThreadID,
				ProjectID:     ws.ProjectID,
				ProjectSlug:   ws.ProjectSlug,
				EnvironmentID: ws.EnvironmentID,
				RunID:         ws.LastRunID,
			}}); err == nil {
				if st, ok := fetched[tid]; ok {
					stCopy = st
					hasStatus = true
				}
			}
		}
		if !hasStatus {
			continue
		}
		if stCopy.ThreadID == "" {
			stCopy.ThreadID = tid
		}
		pTotal := pendingTotal
		aTotal := activeTotal
		stVal := stCopy
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                  "workspace_updated",
			ThreadID:              tid,
			WorkspaceStatus:       &stVal,
			UnreadTotal:           unreadTotal,
			PendingOverseeTotal:   &pTotal,
			ActiveWorkspacesTotal: &aTotal,
		})
	}
}

func (m *Module) enrichSingleThread(ctx context.Context, th brainstore.IncomingThread) ThreadView {
	views := m.enrichThreads(ctx, []brainstore.IncomingThread{th})
	if len(views) == 1 {
		return views[0]
	}
	return ThreadView{IncomingThread: th}
}

func (m *Module) buildThreadDetailPayload(
	ctx context.Context,
	th brainstore.IncomingThread,
	msgs []brainstore.ThreadMessage,
	removedIDs []string,
) map[string]any {
	tv := m.enrichSingleThread(ctx, th)
	var latestRun *brainstore.FlowRun
	if run, err := m.store.GetLatestFlowRunForThread(ctx, th.ID); err == nil {
		latestRun = run
	}
	actions, err := m.store.ListActionItems(ctx, brainstore.ActionItemFilter{
		ThreadID: th.ID,
		Limit:    100,
	})
	if err != nil || actions == nil {
		actions = []brainstore.ActionItem{}
	}
	var linkedWS *brainstore.ThreadWorkspace
	if ws, err := m.store.GetThreadWorkspace(ctx, th.ID); err == nil {
		linkedWS = ws
	}

	resp := map[string]any{
		"thread":           tv,
		"messages":         msgs,
		"latest_run":       latestRun,
		"actions":          actions,
		"workspace":        linkedWS,
		"workspace_status": tv.WorkspaceStatus,
	}
	if len(removedIDs) > 0 {
		resp["removed_thread_ids"] = removedIDs
	}
	return resp
}

// ---------------------------------------------------------------------------
// 1. Config Endpoints
// ---------------------------------------------------------------------------

func (m *Module) handleGetBrainConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := m.collectBrainConfig(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, cfg)
}

func (m *Module) handleUpdateBrainConfig(w http.ResponseWriter, r *http.Request) {
	var patch brainstore.BrainSettingsPatch
	if err := hub.DecodeJSON(r, &patch); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := m.store.UpdateSettings(r.Context(), patch); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cfg, err := m.collectBrainConfig(r.Context())
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	unread, _ := m.store.TotalUnreadCount(r.Context())
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                "brain_config",
		BrainConfig:         cfg,
		UnreadTotal:         unread,
		PendingOverseeTotal: &cfg.PendingOverseeTotal,
	})
	hub.WriteJSON(w, http.StatusOK, cfg)
}

// ---------------------------------------------------------------------------
// 2. Flows & Dry-Run Simulation Endpoints
// ---------------------------------------------------------------------------

type flowUpsertBody struct {
	Flow    *workspace.FlowSpec `json:"flow"`
	RawYAML string              `json:"raw_yaml"`
}

func decodeFlowUpsertRequest(r *http.Request) (flow *workspace.FlowSpec, rawYAML string, err error) {
	var raw json.RawMessage
	if err := hub.DecodeJSON(r, &raw); err != nil {
		return nil, "", err
	}
	var env flowUpsertBody
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", err
	}
	if env.Flow != nil || strings.TrimSpace(env.RawYAML) != "" {
		return env.Flow, env.RawYAML, nil
	}
	var direct workspace.FlowSpec
	if err := json.Unmarshal(raw, &direct); err != nil {
		return nil, "", err
	}
	return &direct, direct.RawYAML, nil
}

func (m *Module) handleListFlows(w http.ResponseWriter, r *http.Request) {
	flows, err := m.workspace.ListFlows()
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"flows": flows,
	})
}

func (m *Module) handleCreateFlow(w http.ResponseWriter, r *http.Request) {
	spec, rawYAML, err := decodeFlowUpsertRequest(r)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var saved *workspace.FlowSpec
	if strings.TrimSpace(rawYAML) != "" {
		idHint := ""
		if spec != nil {
			idHint = strings.TrimSpace(spec.ID)
		}
		parsed, pErr := m.parseAndValidateFlowYAML(idHint, rawYAML)
		if pErr != nil {
			writeWorkspaceOrDAGError(w, pErr)
			return
		}
		saved, err = m.workspace.PutFlowYAML(parsed.ID, rawYAML)
	} else if spec != nil {
		if _, dErr := circuit.ValidateDAG(*spec); dErr != nil {
			writeWorkspaceOrDAGError(w, dErr)
			return
		}
		saved, err = m.workspace.PutFlow(*spec)
	} else {
		hub.WriteJSONError(w, http.StatusBadRequest, "flow or raw_yaml is required")
		return
	}
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusCreated, map[string]any{
		"flow": saved,
	})
}

func (m *Module) handleUpdateFlow(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	spec, rawYAML, err := decodeFlowUpsertRequest(r)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var saved *workspace.FlowSpec
	if strings.TrimSpace(rawYAML) != "" {
		if _, pErr := m.parseAndValidateFlowYAML(id, rawYAML); pErr != nil {
			writeWorkspaceOrDAGError(w, pErr)
			return
		}
		saved, err = m.workspace.PutFlowYAML(id, rawYAML)
	} else if spec != nil {
		if strings.TrimSpace(spec.ID) == "" {
			spec.ID = id
		} else if spec.ID != id {
			hub.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("flow id %q does not match path %q", spec.ID, id))
			return
		}
		if _, dErr := circuit.ValidateDAG(*spec); dErr != nil {
			writeWorkspaceOrDAGError(w, dErr)
			return
		}
		saved, err = m.workspace.PutFlow(*spec)
	} else {
		hub.WriteJSONError(w, http.StatusBadRequest, "flow or raw_yaml is required")
		return
	}
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"flow": saved,
	})
}

func (m *Module) handleDeleteFlow(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := m.workspace.DeleteFlow(id); err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (m *Module) parseAndValidateFlowYAML(idHint, rawYAML string) (*workspace.FlowSpec, error) {
	parsed, err := m.workspace.ParseFlowYAML(rawYAML)
	if err != nil && idHint != "" {
		// Retry injecting top-level id if omitted in raw_yaml.
		withID := fmt.Sprintf("id: %s\n%s", idHint, rawYAML)
		parsed, err = m.workspace.ParseFlowYAML(withID)
	}
	if err != nil {
		return nil, err
	}
	if idHint != "" && parsed.ID == "" {
		parsed.ID = idHint
	}
	if _, err := circuit.ValidateDAG(*parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func (m *Module) handleSimulateFlow(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FlowID            string              `json:"flow_id"`
		Flow              *workspace.FlowSpec `json:"flow"`
		RawYAML           string              `json:"raw_yaml"`
		ThreadID          string              `json:"thread_id"`
		CalibrationCaseID string              `json:"calibration_case_id"`
		RunAgents         bool                `json:"run_agents"`
		TestInput         *struct {
			Source         string `json:"source"`
			ChannelName    string `json:"channel_name"`
			ChannelKind    string `json:"channel_kind"`
			AuthorName     string `json:"author_name"`
			Text           string `json:"text"`
			MentionsSelf   bool   `json:"mentions_self"`
			RepoFullName   string `json:"repo_full_name"`
			PRNumber       int    `json:"pr_number"`
			HeadBranch     string `json:"head_branch"`
			BaseBranch     string `json:"base_branch"`
			CIStatus       string `json:"ci_status"`
			ReviewDecision string `json:"review_decision"`
			IsAuthoredByMe *bool  `json:"is_authored_by_me"`
			MessageSource  string `json:"message_source"`
		} `json:"test_input"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var flowSpec workspace.FlowSpec
	switch {
	case strings.TrimSpace(body.RawYAML) != "":
		idHint := firstNonEmpty(strings.TrimSpace(body.FlowID), "draft-simulation")
		parsed, pErr := m.parseAndValidateFlowYAML(idHint, body.RawYAML)
		if pErr != nil {
			writeWorkspaceOrDAGError(w, pErr)
			return
		}
		flowSpec = *parsed
	case body.Flow != nil && len(body.Flow.Nodes) > 0:
		flowSpec = *body.Flow
		if strings.TrimSpace(flowSpec.ID) == "" {
			flowSpec.ID = firstNonEmpty(strings.TrimSpace(body.FlowID), "draft-simulation")
		}
	case strings.TrimSpace(body.FlowID) != "":
		loaded, gErr := m.workspace.GetFlow(strings.TrimSpace(body.FlowID))
		if gErr != nil {
			writeWorkspaceOrDAGError(w, gErr)
			return
		}
		flowSpec = *loaded
	default:
		flows, lErr := m.workspace.ListFlows()
		if lErr != nil {
			hub.WriteJSONError(w, http.StatusInternalServerError, lErr.Error())
			return
		}
		if len(flows) == 0 {
			hub.WriteJSONError(w, http.StatusBadRequest, "no circuit flows available to simulate")
			return
		}
		flowSpec = flows[0]
	}

	var (
		thread        brainstore.IncomingThread
		messages      []brainstore.ThreadMessage
		triggerSource = "simulate"
	)

	switch {
	case body.TestInput != nil && strings.TrimSpace(body.TestInput.Text) != "":
		triggerSource = "simulate_custom"
		rawSource := strings.ToLower(strings.TrimSpace(body.TestInput.Source))
		chKind := strings.ToLower(strings.TrimSpace(body.TestInput.ChannelKind))
		if rawSource == "" && strings.HasPrefix(chKind, "github_") {
			rawSource = brainstore.ThreadSourceGitHub
		}
		author := firstNonEmpty(strings.TrimSpace(body.TestInput.AuthorName), "Colega")
		txt := strings.TrimSpace(body.TestInput.Text)
		now := time.Now().UTC()
		sampleTS := fmt.Sprintf("%d.000100", now.Unix())

		if rawSource == brainstore.ThreadSourceGitHub {
			switch chKind {
			case brainstore.ChannelKindGitHubPR, brainstore.ChannelKindGitHubIssue, brainstore.ChannelKindGitHubBranch:
			default:
				chKind = brainstore.ChannelKindGitHubPR
			}
			rawChName := strings.TrimPrefix(strings.TrimSpace(body.TestInput.ChannelName), "#")
			repoFull := strings.TrimSpace(body.TestInput.RepoFullName)
			if repoFull == "" {
				cand := rawChName
				if idx := strings.IndexAny(cand, "#@ "); idx > 0 {
					cand = cand[:idx]
				}
				if strings.Contains(cand, "/") {
					repoFull = normalizeProjectRepoRef(cand)
				} else if cand != "" {
					repoFull = "acme/" + cand
				} else {
					repoFull = "acme/backend"
				}
			}
			shortRepo := repoFull
			if idx := strings.LastIndex(repoFull, "/"); idx >= 0 && idx+1 < len(repoFull) {
				shortRepo = repoFull[idx+1:]
			}

			num := body.TestInput.PRNumber
			if chKind == brainstore.ChannelKindGitHubBranch {
				num = 0
			} else if num <= 0 {
				num = 42
			}
			headBranch := firstNonEmpty(strings.TrimSpace(body.TestInput.HeadBranch), "feat/simulation")
			baseBranch := firstNonEmpty(strings.TrimSpace(body.TestInput.BaseBranch), "main")

			var subjectType, threadTS, chName, permalink, ghState string
			switch chKind {
			case brainstore.ChannelKindGitHubIssue:
				subjectType = "Issue"
				threadTS = fmt.Sprintf("issue:%d", num)
				chName = firstNonEmpty(rawChName, fmt.Sprintf("%s#%d", shortRepo, num))
				permalink = fmt.Sprintf("https://github.com/%s/issues/%d", repoFull, num)
				headBranch = ""
				baseBranch = ""
				ghState = "open"
			case brainstore.ChannelKindGitHubBranch:
				subjectType = "Branch"
				threadTS = "branch:" + headBranch
				chName = firstNonEmpty(rawChName, fmt.Sprintf("%s@%s", shortRepo, headBranch))
				permalink = fmt.Sprintf("https://github.com/%s/tree/%s", repoFull, headBranch)
				baseBranch = ""
				ghState = "active"
			default:
				subjectType = "PullRequest"
				threadTS = fmt.Sprintf("pr:%d", num)
				chName = firstNonEmpty(rawChName, fmt.Sprintf("%s#%d", shortRepo, num))
				permalink = fmt.Sprintf("https://github.com/%s/pull/%d", repoFull, num)
				ghState = "open"
			}

			isAuthoredByMe := true
			if body.TestInput.IsAuthoredByMe != nil {
				isAuthoredByMe = *body.TestInput.IsAuthoredByMe
			}
			ciStatus := strings.ToLower(strings.TrimSpace(body.TestInput.CIStatus))
			reviewDecision := strings.ToUpper(strings.TrimSpace(body.TestInput.ReviewDecision))
			msgSource := strings.TrimSpace(body.TestInput.MessageSource)
			if msgSource == "" {
				switch {
				case ciStatus == "failure":
					msgSource = "gh_ci_failure"
				case reviewDecision == "CHANGES_REQUESTED":
					msgSource = "gh_review_changes_requested"
				case chKind == brainstore.ChannelKindGitHubBranch:
					msgSource = "gh_branch_push"
				case chKind == brainstore.ChannelKindGitHubPR:
					msgSource = "gh_review_comment"
				default:
					msgSource = "gh_issue_comment"
				}
			}

			reason := "comment"
			if body.TestInput.MentionsSelf {
				reason = "mention"
			} else if ciStatus == "failure" {
				reason = "ci_activity"
			}

			thread = brainstore.IncomingThread{
				ID:             "sim_custom_input",
				Source:         brainstore.ThreadSourceGitHub,
				Profile:        "github:simulate",
				WorkspaceID:    repoFull,
				WorkspaceName:  "GitHub",
				ChannelID:      repoFull,
				ChannelName:    chName,
				ChannelKind:    chKind,
				ThreadTS:       threadTS,
				IsActualThread: true,
				MentionsSelf:   body.TestInput.MentionsSelf,
				LastAuthorName: author,
				FirstMessageTS: sampleTS,
				LastMessageTS:  sampleTS,
				PreviewText:    txt,
				MessageCount:   1,
				Permalink:      permalink,
				GitHub: &brainstore.GitHubThreadMeta{
					RepoFullName:   repoFull,
					SubjectType:    subjectType,
					Number:         num,
					Title:          chName,
					State:          ghState,
					AuthorLogin:    author,
					IsAuthoredByMe: isAuthoredByMe,
					HeadBranch:     headBranch,
					BaseBranch:     baseBranch,
					CIStatus:       ciStatus,
					ReviewDecision: reviewDecision,
					Reason:         reason,
				},
				FirstSeenAt: now,
				LastEventAt: now,
			}
			messages = []brainstore.ThreadMessage{{
				ThreadID:     thread.ID,
				Profile:      thread.Profile,
				ChannelID:    thread.ChannelID,
				MessageTS:    sampleTS,
				ThreadTS:     threadTS,
				AuthorID:     author,
				AuthorName:   author,
				IsBot:        ciStatus == "failure",
				RawText:      txt,
				RenderedText: txt,
				Source:       msgSource,
				MessageTime:  now,
				CreatedAt:    now,
			}}
		} else {
			chName := strings.TrimPrefix(strings.TrimSpace(body.TestInput.ChannelName), "#")
			if chName == "" {
				chName = "incidents"
			}
			switch chKind {
			case "public_channel", "private_channel", "dm", "mpim":
			default:
				chKind = "public_channel"
			}
			chID := "C_SIM"
			if chKind == "dm" {
				chID = "D_SIM"
			}
			thread = brainstore.IncomingThread{
				ID:             "sim_custom_input",
				Source:         brainstore.ThreadSourceSlack,
				Profile:        "simulate",
				WorkspaceID:    "T_SIM",
				WorkspaceName:  "Test Workspace",
				ChannelID:      chID,
				ChannelName:    chName,
				ChannelKind:    chKind,
				ThreadTS:       sampleTS,
				IsActualThread: chKind != "dm",
				MentionsSelf:   body.TestInput.MentionsSelf,
				LastAuthorName: author,
				FirstMessageTS: sampleTS,
				LastMessageTS:  sampleTS,
				PreviewText:    txt,
				MessageCount:   1,
				FirstSeenAt:    now,
				LastEventAt:    now,
			}
			messages = []brainstore.ThreadMessage{{
				ThreadID:     thread.ID,
				Profile:      thread.Profile,
				ChannelID:    thread.ChannelID,
				MessageTS:    sampleTS,
				ThreadTS:     sampleTS,
				AuthorID:     "U_SIM_AUTHOR",
				AuthorName:   author,
				RawText:      txt,
				RenderedText: txt,
				Source:       "simulate",
				MessageTime:  now,
				CreatedAt:    now,
			}}
		}

	case strings.TrimSpace(body.CalibrationCaseID) != "":
		cal, cErr := m.store.GetCalibrationCase(r.Context(), strings.TrimSpace(body.CalibrationCaseID))
		if errors.Is(cErr, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "calibration case not found")
			return
		}
		if cErr != nil {
			hub.WriteJSONError(w, http.StatusInternalServerError, cErr.Error())
			return
		}
		triggerSource = "calibration_replay"
		if cal.ThreadID != "" {
			if th, dbMsgs, tErr := m.store.GetThreadDetail(r.Context(), cal.ThreadID); tErr == nil && th != nil {
				thread = *th
				messages = dbMsgs
			}
		}
		if thread.ID == "" {
			thread = brainstore.IncomingThread{
				ID:            firstNonEmpty(cal.ThreadID, cal.ID),
				Profile:       "replay",
				WorkspaceName: "Calibration Replay",
				ChannelID:     "C_REPLAY",
				ChannelName:   "calibration-replay",
				ChannelKind:   "public_channel",
				ThreadTS:      firstNonEmpty(cal.MessageTS, "1734300000.000100"),
				LastMessageTS: firstNonEmpty(cal.MessageTS, "1734300000.000100"),
				MentionsSelf:  true,
			}
		}
		if len(cal.MessagesSnapshot) > 0 {
			messages = cal.MessagesSnapshot
		}

	case strings.TrimSpace(body.ThreadID) != "":
		th, msgs, tErr := m.store.GetThreadDetail(r.Context(), strings.TrimSpace(body.ThreadID))
		if errors.Is(tErr, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
			return
		}
		if tErr != nil {
			hub.WriteJSONError(w, http.StatusInternalServerError, tErr.Error())
			return
		}
		thread = *th
		messages = msgs

	default:
		// If no thread_id or calibration_case_id was specified, pick the most recent stored thread
		// (matching the flow's target source when GitHub-only) or synthesize a self-contained sample thread.
		wantGitHub := flowTargetsGitHubOnly(flowSpec)
		filter := brainstore.ThreadFilter{Limit: 1}
		if wantGitHub {
			filter.Source = brainstore.ThreadSourceGitHub
		}
		recent, _ := m.store.ListThreads(r.Context(), filter)
		if len(recent) > 0 {
			if th, msgs, tErr := m.store.GetThreadDetail(r.Context(), recent[0].ID); tErr == nil && th != nil {
				thread = *th
				messages = msgs
			}
		}
		if thread.ID == "" {
			now := time.Now().UTC()
			sampleTS := fmt.Sprintf("%d.000100", now.Unix())
			if wantGitHub {
				thread = brainstore.IncomingThread{
					ID:             "sim_sample_github_pr",
					Source:         brainstore.ThreadSourceGitHub,
					Profile:        "github:sample",
					WorkspaceID:    "acme/backend",
					WorkspaceName:  "GitHub",
					ChannelID:      "acme/backend",
					ChannelName:    "backend#42 · Fix webhook timeout retry",
					ChannelKind:    brainstore.ChannelKindGitHubPR,
					ThreadTS:       "pr:42",
					IsActualThread: true,
					MentionsSelf:   true,
					LastAuthorName: "Alice",
					FirstMessageTS: sampleTS,
					LastMessageTS:  sampleTS,
					PreviewText:    "CI check unit-tests failed and review requested nil-check on webhook handler.",
					MessageCount:   1,
					Permalink:      "https://github.com/acme/backend/pull/42",
					GitHub: &brainstore.GitHubThreadMeta{
						RepoFullName:   "acme/backend",
						SubjectType:    "PullRequest",
						Number:         42,
						Title:          "Fix webhook timeout retry",
						State:          "open",
						AuthorLogin:    "octocat",
						IsAuthoredByMe: true,
						HeadBranch:     "fix/webhook-timeout",
						BaseBranch:     "main",
						CIStatus:       "failure",
						ReviewDecision: "CHANGES_REQUESTED",
						Reason:         "ci_activity",
					},
					FirstSeenAt: now,
					LastEventAt: now,
				}
				messages = []brainstore.ThreadMessage{{
					ThreadID:     thread.ID,
					Profile:      thread.Profile,
					ChannelID:    thread.ChannelID,
					MessageTS:    sampleTS,
					ThreadTS:     "pr:42",
					AuthorID:     "alice",
					AuthorName:   "Alice",
					RawText:      "⚠️ Changes requested: webhook retry loop needs a context deadline check; unit-tests CI job failed.",
					RenderedText: "⚠️ Changes requested: webhook retry loop needs a context deadline check; unit-tests CI job failed.",
					Source:       "gh_review_changes_requested",
					MessageTime:  now,
					CreatedAt:    now,
				}}
			} else {
				thread = brainstore.IncomingThread{
					ID:             "sim_sample_thread",
					Source:         brainstore.ThreadSourceSlack,
					Profile:        "sample",
					WorkspaceID:    "T_SAMPLE",
					WorkspaceName:  "Sample Workspace",
					ChannelID:      "C_INCIDENTS",
					ChannelName:    "incidents",
					ChannelKind:    "public_channel",
					ThreadTS:       sampleTS,
					IsActualThread: true,
					MentionsSelf:   true,
					LastAuthorName: "Alice",
					FirstMessageTS: sampleTS,
					LastMessageTS:  sampleTS,
					PreviewText:    "Prod 500 timeout bug on webhook handler — can we investigate?",
					MessageCount:   1,
					FirstSeenAt:    now,
					LastEventAt:    now,
				}
				messages = []brainstore.ThreadMessage{{
					ThreadID:     thread.ID,
					Profile:      thread.Profile,
					ChannelID:    thread.ChannelID,
					MessageTS:    sampleTS,
					ThreadTS:     sampleTS,
					AuthorID:     "U_ALICE",
					AuthorName:   "Alice",
					RawText:      "Prod 500 timeout bug on webhook handler — can we investigate and patch the repo?",
					RenderedText: "Prod 500 timeout bug on webhook handler — can we investigate and patch the repo?",
					Source:       "simulate",
					MessageTime:  now,
					CreatedAt:    now,
				}}
			}
		}
	}

	settings, _ := m.store.GetSettings(r.Context())
	res, err := m.engine.ExecuteFlow(r.Context(), circuit.RunInput{
		Flow:          flowSpec,
		Thread:        thread,
		Messages:      messages,
		Mode:          brainstore.FlowRunModeDryRun,
		TriggerSource: triggerSource,
		JevBaseURL:    settings.JevBaseURL,
		RunAgents:     body.RunAgents,
	})
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}

	proposed := res.ProposedActions
	if proposed == nil {
		proposed = []brainstore.ActionItem{}
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"run":              res.Run,
		"proposed_actions": proposed,
	})
}

// ---------------------------------------------------------------------------
// 3. On-Demand Thread Processing & Live Brain Hook
// ---------------------------------------------------------------------------

func (m *Module) handleProcessThread(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		FlowID string `json:"flow_id"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	th, msgs, err := m.store.GetThreadDetail(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	flowSpec, found, err := m.selectFlowForThread(*th, msgs, strings.TrimSpace(body.FlowID), true)
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	if !found {
		hub.WriteJSONError(w, http.StatusBadRequest, "no circuit flows available")
		return
	}

	res, err := m.runLiveFlowAndBroadcast(r.Context(), flowSpec, *th, msgs, "manual")
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}

	actions := res.PersistedItems
	if actions == nil {
		actions = []brainstore.ActionItem{}
	}
	_, activeTotal, preloadedWS := m.resolveActiveWorkspaces(r.Context(), "", "")
	var wsStatus *circuit.WorkspaceLiveStatus
	if preloadedWS != nil {
		if st, ok := preloadedWS[id]; ok {
			cp := st
			if cp.ThreadID == "" {
				cp.ThreadID = id
			}
			wsStatus = &cp
		}
	}
	if wsStatus == nil {
		wsStatus = m.inspectThreadWorkspaceStatus(r.Context(), id)
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"run":                     res.Run,
		"actions":                 actions,
		"workspace":               res.Workspace,
		"workspace_status":        wsStatus,
		"active_workspaces_total": activeTotal,
	})
}

func isDestroyedOrMissingWorkspaceState(st circuit.WorkspaceLiveStatus) bool {
	if strings.EqualFold(strings.TrimSpace(st.Phase), "inactive") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(st.EnvironmentState)) {
	case "destroyed", "destroying", "missing", "error":
		return true
	default:
		return false
	}
}

func (m *Module) handleWorkspaceFollowup(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "thread id is required")
		return
	}
	if m.workspaceBridge == nil {
		hub.WriteJSONError(w, http.StatusServiceUnavailable, "workspace bridge is not configured")
		return
	}

	var body struct {
		Prompt      string `json:"prompt"`
		Message     string `json:"message"`
		CLIAdapter  string `json:"cli_adapter"`
		ProjectID   string `json:"project_id"`
		ProjectSlug string `json:"project_slug"`
	}
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prompt := firstNonEmpty(strings.TrimSpace(body.Message), strings.TrimSpace(body.Prompt))
	if prompt == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "message or prompt is required")
		return
	}

	unlock := m.lockThreadFlow(id)
	defer unlock()

	th, msgs, err := m.store.GetThreadDetail(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "thread not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	ws, wsErr := m.store.GetThreadWorkspace(r.Context(), id)
	if wsErr != nil && !errors.Is(wsErr, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusInternalServerError, wsErr.Error())
		return
	}

	var (
		projectSlug    string
		existingEnvID  string
		existingRunID  string
		reuseWorkspace bool
		repoURL        string
		branch         string
		prURL          string
		fetchRef       string
		headRepoURL    string
		headSHA        string
		threadTitle    string
		actionAdapter  string
	)
	if ws != nil {
		projectSlug = strings.TrimSpace(ws.ProjectSlug)
		existingEnvID = strings.TrimSpace(ws.EnvironmentID)
		existingRunID = strings.TrimSpace(ws.LastRunID)
		reuseWorkspace = existingEnvID != "" || existingRunID != ""
		if reuseWorkspace {
			if inspected, iErr := m.workspaceBridge.InspectWorkspaces(r.Context(), []circuit.WorkspaceLinkRef{{
				ThreadID:      ws.ThreadID,
				ProjectID:     ws.ProjectID,
				ProjectSlug:   ws.ProjectSlug,
				EnvironmentID: ws.EnvironmentID,
				RunID:         ws.LastRunID,
			}}); iErr == nil {
				if st, ok := inspected[id]; ok && isDestroyedOrMissingWorkspaceState(st) {
					projectSlug = ""
					existingEnvID = ""
					existingRunID = ""
					reuseWorkspace = false
				}
			}
		}
	}

	if actions, aErr := m.store.ListActionItems(r.Context(), brainstore.ActionItemFilter{
		ThreadID: id,
		Limit:    50,
	}); aErr == nil {
		for _, act := range actions {
			if act.Kind != brainstore.ActionKindLitchiWorkspace {
				continue
			}
			pay := act.Payload
			if len(act.FinalPayload) > 0 {
				pay = act.FinalPayload
			}
			if projectSlug == "" {
				projectSlug = followupPayloadString(pay, "project_slug")
			}
			if repoURL == "" {
				repoURL = followupPayloadString(pay, "repo_url")
			}
			if branch == "" {
				branch = followupPayloadString(pay, "branch")
			}
			if prURL == "" {
				prURL = followupPayloadString(pay, "pr_url")
			}
			if fetchRef == "" {
				fetchRef = followupPayloadString(pay, "fetch_ref")
			}
			if headRepoURL == "" {
				headRepoURL = followupPayloadString(pay, "head_repo_url")
			}
			if headSHA == "" {
				headSHA = followupPayloadString(pay, "head_sha")
			}
			if actionAdapter == "" {
				actionAdapter = firstNonEmpty(followupPayloadString(pay, "cli_adapter"), followupPayloadString(pay, "cli_harness"))
			}
			if threadTitle == "" {
				threadTitle = firstNonEmpty(followupPayloadString(pay, "title"), strings.TrimSpace(act.Title))
			}
			break
		}
	}

	if th.GitHub != nil {
		repoFull := strings.TrimSpace(th.GitHub.RepoFullName)
		if repoFull == "" && strings.Contains(strings.TrimSpace(th.ChannelID), "/") {
			repoFull = strings.TrimSpace(th.ChannelID)
		}
		if repoURL == "" && repoFull != "" {
			repoURL = "https://github.com/" + repoFull + ".git"
		}
		if hb := strings.TrimSpace(th.GitHub.HeadBranch); hb != "" && (branch == "" || !reuseWorkspace) {
			branch = hb
		}
		isPR := th.GitHub.Number > 0 && (th.ChannelKind == brainstore.ChannelKindGitHubPR || strings.EqualFold(strings.TrimSpace(th.GitHub.SubjectType), "PullRequest"))
		if isPR {
			if prURL == "" {
				prURL = firstNonEmpty(strings.TrimSpace(th.GitHub.HTMLURL), strings.TrimSpace(th.Permalink))
			}
			fetchRef = fmt.Sprintf("refs/pull/%d/head", th.GitHub.Number)
			if hurl := strings.TrimSpace(th.GitHub.HeadRepoCloneURL); hurl != "" {
				headRepoURL = hurl
			} else if hrf := strings.TrimSpace(th.GitHub.HeadRepoFullName); hrf != "" && headRepoURL == "" {
				headRepoURL = "https://github.com/" + hrf + ".git"
			}
			if hsha := strings.TrimSpace(th.GitHub.HeadSHA); hsha != "" {
				headSHA = hsha
			}
		}
		if threadTitle == "" {
			threadTitle = strings.TrimSpace(th.GitHub.Title)
		}
	}
	if repoURL == "" {
		if explicitRepo := circuit.ExtractExplicitRepoForThread(*th, msgs, prompt); explicitRepo != "" {
			repoURL = "https://github.com/" + explicitRepo + ".git"
		}
	}

	explicitProject := firstNonEmpty(strings.TrimSpace(body.ProjectID), strings.TrimSpace(body.ProjectSlug))
	projects, _ := m.workspaceBridge.ListProjects(r.Context())
	if explicitProject != "" && !strings.EqualFold(explicitProject, "auto") {
		projectSlug = explicitProject
		for _, p := range projects {
			if p.ID == explicitProject || strings.EqualFold(p.Slug, explicitProject) {
				projectSlug = firstNonEmpty(p.Slug, p.ID)
				break
			}
		}
	} else if !reuseWorkspace && (projectSlug == "" || strings.EqualFold(projectSlug, "auto")) {
		if repoURL != "" {
			projectSlug = circuit.MatchProjectByRepo(projects, repoURL)
		} else {
			projectSlug = circuit.ResolveProjectSlugForThread(projects, *th, msgs)
		}
	} else if strings.EqualFold(projectSlug, "auto") {
		projectSlug = ""
	}

	if !reuseWorkspace && projectSlug == "" && repoURL == "" {
		hub.WriteJSONError(w, http.StatusNotFound, "no project or repository found to launch workspace for thread")
		return
	}
	if threadTitle == "" {
		threadTitle = firstNonEmpty(
			circuit.DefaultWorkspaceTitleForThread(*th, msgs),
			strings.TrimSpace(th.ChannelName),
			"workspace-"+id,
		)
	}
	cliAdapter := firstNonEmpty(strings.TrimSpace(body.CLIAdapter), actionAdapter)

	res, err := m.workspaceBridge.LaunchWorkspace(r.Context(), circuit.WorkspaceLaunchInput{
		ThreadID:              id,
		ProjectSlug:           projectSlug,
		Title:                 threadTitle,
		Prompt:                prompt,
		CLIAdapter:            cliAdapter,
		RunMode:               "agent_run",
		RepoURL:               repoURL,
		Branch:                branch,
		PRURL:                 prURL,
		FetchRef:              fetchRef,
		HeadRepoURL:           headRepoURL,
		HeadSHA:               headSHA,
		ExistingEnvironmentID: existingEnvID,
		ExistingRunID:         existingRunID,
		ReuseWorkspace:        reuseWorkspace,
	})
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(brainslack.RedactSecrets(err.Error())))
		return
	}

	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer postCancel()

	var savedWS *brainstore.ThreadWorkspace
	if res.EnvironmentID != "" || res.RunID != "" {
		up, uErr := m.store.UpsertThreadWorkspace(postCtx, brainstore.ThreadWorkspace{
			ThreadID:      id,
			ProjectID:     res.ProjectID,
			ProjectSlug:   res.ProjectSlug,
			EnvironmentID: res.EnvironmentID,
			LastRunID:     res.RunID,
		})
		if uErr != nil {
			hub.WriteJSONError(w, http.StatusInternalServerError, uErr.Error())
			return
		}
		savedWS = up
	} else if ws != nil {
		savedWS = ws
	}

	_, activeTotal, allStatuses := m.resolveActiveWorkspaces(postCtx, "", "")
	var liveStatus *circuit.WorkspaceLiveStatus
	if allStatuses != nil {
		if st, ok := allStatuses[id]; ok {
			cp := st
			if cp.ThreadID == "" {
				cp.ThreadID = id
			}
			liveStatus = &cp
		}
	}
	if liveStatus == nil {
		liveStatus = m.inspectThreadWorkspaceStatus(postCtx, id)
	}

	unreadTotal, _ := m.store.TotalUnreadCount(postCtx)
	pendingTotal, _ := m.store.PendingOverseeCount(postCtx)
	if liveStatus != nil {
		stBroadcast := *liveStatus
		var wsCopy *brainstore.ThreadWorkspace
		if savedWS != nil {
			cp := *savedWS
			wsCopy = &cp
		}
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                  "workspace_updated",
			ThreadID:              id,
			Workspace:             wsCopy,
			WorkspaceStatus:       &stBroadcast,
			UnreadTotal:           unreadTotal,
			PendingOverseeTotal:   &pendingTotal,
			ActiveWorkspacesTotal: &activeTotal,
		})
	}

	respMode := strings.TrimSpace(res.Mode)
	if !res.Reused || respMode == "" || respMode == "new_run" || respMode == "new_environment" {
		respMode = "launched"
	}

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"mode":                    respMode,
		"environment_id":          res.EnvironmentID,
		"run_id":                  res.RunID,
		"workspace":               savedWS,
		"workspace_status":        liveStatus,
		"active_workspaces_total": activeTotal,
	})
}

func (m *Module) handleDeleteThreadWorkspace(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "thread id is required")
		return
	}

	unlock := m.lockThreadFlow(id)
	defer unlock()

	ws, err := m.store.GetThreadWorkspace(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		activeTotal := m.countActiveWorkspaces(r.Context(), "", "")
		hub.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":                      true,
			"active_workspaces_total": activeTotal,
		})
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	deletedEnvID := strings.TrimSpace(ws.EnvironmentID)
	if deletedEnvID == "" && m.workspaceBridge != nil {
		if st := m.inspectThreadWorkspaceStatus(r.Context(), id); st != nil {
			deletedEnvID = strings.TrimSpace(st.EnvironmentID)
		}
	}
	if deletedEnvID != "" && m.workspaceBridge != nil {
		if dErr := m.workspaceBridge.DestroyWorkspace(r.Context(), deletedEnvID); dErr != nil {
			hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(brainslack.RedactSecrets(dErr.Error())))
			return
		}
	}

	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer postCancel()

	if err := m.store.DeleteThreadWorkspace(postCtx, id); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	activeTotal := m.countActiveWorkspaces(postCtx, "", "")
	unreadTotal, _ := m.store.TotalUnreadCount(postCtx)
	pendingTotal, _ := m.store.PendingOverseeCount(postCtx)
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                  "workspace_updated",
		ThreadID:              id,
		Workspace:             nil,
		WorkspaceStatus:       nil,
		UnreadTotal:           unreadTotal,
		PendingOverseeTotal:   &pendingTotal,
		ActiveWorkspacesTotal: &activeTotal,
	})

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"deleted_environment_id":  deletedEnvID,
		"active_workspaces_total": activeTotal,
	})
}

func followupPayloadString(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	raw, ok := m[key]
	if !ok || raw == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if s == "<nil>" {
		return ""
	}
	return s
}

func (m *Module) selectFlowForThread(
	th brainstore.IncomingThread,
	msgs []brainstore.ThreadMessage,
	explicitFlowID string,
	fallbackToFirst bool,
) (workspace.FlowSpec, bool, error) {
	if explicitFlowID != "" {
		f, err := m.workspace.GetFlow(explicitFlowID)
		if err != nil {
			return workspace.FlowSpec{}, false, err
		}
		return *f, true, nil
	}

	flows, err := m.workspace.ListFlows()
	if err != nil {
		return workspace.FlowSpec{}, false, err
	}
	for _, f := range flows {
		if !f.Enabled {
			continue
		}
		if ok, _ := circuit.MatchesFlowTrigger(f, th, msgs); ok {
			return f, true, nil
		}
	}
	if fallbackToFirst {
		for _, f := range flows {
			if f.Enabled {
				return f, true, nil
			}
		}
		if len(flows) > 0 {
			return flows[0], true, nil
		}
	}
	return workspace.FlowSpec{}, false, nil
}

func (m *Module) runLiveFlowAndBroadcast(
	ctx context.Context,
	flowSpec workspace.FlowSpec,
	th brainstore.IncomingThread,
	msgs []brainstore.ThreadMessage,
	triggerSource string,
) (*circuit.RunResult, error) {
	if tid := strings.TrimSpace(th.ID); tid != "" {
		unlock := m.lockThreadFlow(tid)
		defer unlock()
	}
	settings, _ := m.store.GetSettings(ctx)
	res, err := m.engine.ExecuteFlow(ctx, circuit.RunInput{
		Flow:          flowSpec,
		Thread:        th,
		Messages:      msgs,
		Mode:          brainstore.FlowRunModeLive,
		TriggerSource: triggerSource,
		JevBaseURL:    settings.JevBaseURL,
	})
	if err != nil {
		return nil, err
	}

	unread, _ := m.store.TotalUnreadCount(ctx)
	pending, _ := m.store.PendingOverseeCount(ctx)

	if res.Run != nil {
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                "flow_run",
			FlowRun:             res.Run,
			UnreadTotal:         unread,
			PendingOverseeTotal: &pending,
		})
	}
	for i := range res.SupersededItems {
		itemCopy := res.SupersededItems[i]
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                "action_item_upsert",
			ActionItem:          &itemCopy,
			UnreadTotal:         unread,
			PendingOverseeTotal: &pending,
		})
	}
	for i := range res.PersistedItems {
		itemCopy := res.PersistedItems[i]
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                "action_item_upsert",
			ActionItem:          &itemCopy,
			UnreadTotal:         unread,
			PendingOverseeTotal: &pending,
		})
	}
	if refreshedTh, refreshedMsgs, tErr := m.store.GetThreadDetail(ctx, th.ID); tErr == nil && refreshedTh != nil {
		_, activeTotal, preloaded := m.resolveActiveWorkspaces(ctx, "", "")
		views := m.enrichThreadsWithPreloaded(ctx, []brainstore.IncomingThread{*refreshedTh}, preloaded)
		var tv ThreadView
		if len(views) == 1 {
			tv = views[0]
		} else {
			tv = m.enrichSingleThread(ctx, *refreshedTh)
		}
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                  "thread_upsert",
			Thread:                &tv,
			Messages:              refreshedMsgs,
			UnreadTotal:           unread,
			PendingOverseeTotal:   &pending,
			ActiveWorkspacesTotal: &activeTotal,
		})
		if res.Workspace != nil && tv.WorkspaceStatus != nil {
			stCopy := *tv.WorkspaceStatus
			pCopy := pending
			aCopy := activeTotal
			m.broker.Publish(BrainStreamEnvelope{
				Kind:                  "workspace_updated",
				ThreadID:              th.ID,
				WorkspaceStatus:       &stCopy,
				UnreadTotal:           unread,
				PendingOverseeTotal:   &pCopy,
				ActiveWorkspacesTotal: &aCopy,
			})
		}
	}

	return res, nil
}

func latestThreadMessageIsSelf(msgs []brainstore.ThreadMessage) bool {
	if len(msgs) == 0 {
		return false
	}
	return msgs[len(msgs)-1].IsSelf
}

// supersedePendingRepliesOnSelfMessage clears stale pending reply/reaction/comment drafts
// when the operator has already replied directly in Slack or GitHub.
func (m *Module) supersedePendingRepliesOnSelfMessage(ctx context.Context, threadID string) {
	superseded, err := m.store.SupersedePendingActionsForThread(
		ctx,
		threadID,
		"",
		[]string{
			brainstore.ActionKindSlackReply,
			brainstore.ActionKindSlackReaction,
			brainstore.ActionKindGitHubComment,
		},
		"Superseded by operator reply",
	)
	if err != nil || len(superseded) == 0 {
		return
	}
	unread, _ := m.store.TotalUnreadCount(ctx)
	pending, _ := m.store.PendingOverseeCount(ctx)
	for i := range superseded {
		itemCopy := superseded[i]
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                "action_item_upsert",
			ActionItem:          &itemCopy,
			UnreadTotal:         unread,
			PendingOverseeTotal: &pending,
		})
	}
}

// maybeTriggerLiveBrain implements the Live Brain auto-triage hook on OnThreadUpsert:
//   - NEVER auto-runs when stage == "sync" (backfill).
//   - Runs asynchronously when live_enabled == true, (stage == "hydrated" || !thread.IsActualThread),
//     and !store.HasLiveFlowRun(ctx, thread.ID, thread.LastMessageTS), picking the first matching
//     enabled flow by ascending priority.
func (m *Module) maybeTriggerLiveBrain(th brainstore.IncomingThread, msgs []brainstore.ThreadMessage, stage string) {
	if strings.EqualFold(strings.TrimSpace(stage), "sync") {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(stage), "hydrated") && th.IsActualThread {
		return
	}
	threadID := strings.TrimSpace(th.ID)
	if threadID == "" {
		return
	}

	msgsCopy := append([]brainstore.ThreadMessage(nil), msgs...)

	// If a per-thread Live Brain worker is already active for threadID, mark it dirty
	// with the newest snapshot so it re-evaluates after its current flow completes.
	m.liveMu.Lock()
	if job, busy := m.liveThreads[threadID]; busy {
		job.dirty = true
		job.latestTh = th
		job.latestMsgs = msgsCopy
		m.liveMu.Unlock()
		return
	}
	m.liveMu.Unlock()

	ctx := m.hub.Context()
	settings, err := m.store.GetSettings(ctx)
	if err != nil || !settings.LiveEnabled {
		return
	}

	m.liveMu.Lock()
	if job, busy := m.liveThreads[threadID]; busy {
		job.dirty = true
		job.latestTh = th
		job.latestMsgs = msgsCopy
		m.liveMu.Unlock()
		return
	}
	job := &liveThreadJob{
		dirty:      true,
		latestTh:   th,
		latestMsgs: msgsCopy,
	}
	m.liveThreads[threadID] = job
	m.liveMu.Unlock()

	m.hub.SpawnBackground(func() {
		defer func() {
			m.liveMu.Lock()
			if m.liveThreads[threadID] == job {
				delete(m.liveThreads, threadID)
			}
			m.liveMu.Unlock()
		}()

		for {
			m.liveMu.Lock()
			if !job.dirty || m.hub.Context().Err() != nil {
				delete(m.liveThreads, threadID)
				m.liveMu.Unlock()
				return
			}
			job.dirty = false
			curTh := job.latestTh
			curMsgs := job.latestMsgs
			m.liveMu.Unlock()

			runCtx, cancel := context.WithTimeout(m.hub.Context(), 3*time.Minute)
			curSettings, sErr := m.store.GetSettings(runCtx)
			if sErr != nil || !curSettings.LiveEnabled {
				cancel()
				continue
			}

			if dbTh, dbMsgs, gErr := m.store.GetThreadDetail(runCtx, threadID); gErr == nil && dbTh != nil {
				curTh = *dbTh
				if len(dbMsgs) > 0 {
					curMsgs = dbMsgs
				}
			} else if errors.Is(gErr, l1store.ErrNotFound) {
				cancel()
				return
			}

			if latestThreadMessageIsSelf(curMsgs) {
				m.supersedePendingRepliesOnSelfMessage(runCtx, curTh.ID)
			}

			dedupTS := strings.TrimSpace(curTh.LastMessageTS)
			if ran, hErr := m.store.HasLiveFlowRun(runCtx, curTh.ID, dedupTS); hErr == nil && !ran {
				flowSpec, found, fErr := m.selectFlowForThread(curTh, curMsgs, "", false)
				if fErr != nil {
					log.Printf("[brain-live] list flows failed for thread %s: %v", threadID, fErr)
				} else if found {
					if _, rErr := m.runLiveFlowAndBroadcast(runCtx, flowSpec, curTh, curMsgs, "ws"); rErr != nil && m.hub.Context().Err() == nil {
						log.Printf("[brain-live] flow %s execution failed for thread %s: %v", flowSpec.ID, threadID, rErr)
					}
				}
			}
			cancel()
		}
	})
}

// ---------------------------------------------------------------------------
// 4. Context Docs & CLI Agents Endpoints
// ---------------------------------------------------------------------------

func (m *Module) handleListContextDocs(w http.ResponseWriter, r *http.Request) {
	docs, err := m.workspace.ListContextDocs()
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"docs": docs,
	})
}

func (m *Module) handlePutContextDoc(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimSpace(r.PathValue("filename"))
	var body struct {
		Content string `json:"content"`
	}
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	doc, err := m.workspace.PutContextDoc(filename, body.Content)
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"doc": doc,
	})
}

func (m *Module) handleDeleteContextDoc(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimSpace(r.PathValue("filename"))
	if err := m.workspace.DeleteContextDoc(filename); err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type agentUpsertBody struct {
	Agent   *workspace.AgentSpec `json:"agent"`
	RawYAML string               `json:"raw_yaml"`
}

func decodeAgentUpsertRequest(r *http.Request) (spec *workspace.AgentSpec, rawYAML string, err error) {
	var raw json.RawMessage
	if err := hub.DecodeJSON(r, &raw); err != nil {
		return nil, "", err
	}
	var env agentUpsertBody
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", err
	}
	if env.Agent != nil || strings.TrimSpace(env.RawYAML) != "" {
		return env.Agent, env.RawYAML, nil
	}
	var direct workspace.AgentSpec
	if err := json.Unmarshal(raw, &direct); err != nil {
		return nil, "", err
	}
	return &direct, direct.RawYAML, nil
}

func (m *Module) handleListAgents(w http.ResponseWriter, r *http.Request) {
	list, err := m.workspace.ListAgents()
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"agents": list,
	})
}

func (m *Module) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	spec, rawYAML, err := decodeAgentUpsertRequest(r)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var saved *workspace.AgentSpec
	if strings.TrimSpace(rawYAML) != "" {
		idHint := ""
		if spec != nil {
			idHint = strings.TrimSpace(spec.ID)
		}
		saved, err = m.workspace.PutAgentYAML(idHint, rawYAML)
	} else if spec != nil {
		saved, err = m.workspace.PutAgent(*spec)
	} else {
		hub.WriteJSONError(w, http.StatusBadRequest, "agent or raw_yaml is required")
		return
	}
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusCreated, map[string]any{
		"agent": saved,
	})
}

func (m *Module) handlePutAgent(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	spec, rawYAML, err := decodeAgentUpsertRequest(r)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var saved *workspace.AgentSpec
	if strings.TrimSpace(rawYAML) != "" {
		saved, err = m.workspace.PutAgentYAML(id, rawYAML)
	} else if spec != nil {
		if strings.TrimSpace(spec.ID) == "" {
			spec.ID = id
		} else if spec.ID != id {
			hub.WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("agent id %q does not match path %q", spec.ID, id))
			return
		}
		saved, err = m.workspace.PutAgent(*spec)
	} else {
		hub.WriteJSONError(w, http.StatusBadRequest, "agent or raw_yaml is required")
		return
	}
	if err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"agent": saved,
	})
}

func (m *Module) handleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := m.workspace.DeleteAgent(id); err != nil {
		writeWorkspaceOrDAGError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// 5. Oversee Action Items & Calibration Cases Endpoints
// ---------------------------------------------------------------------------

func (m *Module) handleListActions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	actions, err := m.store.ListActionItems(r.Context(), brainstore.ActionItemFilter{
		ThreadID: q.Get("thread_id"),
		Status:   q.Get("status"),
		Limit:    limit,
	})
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if actions == nil {
		actions = []brainstore.ActionItem{}
	}
	pending, _ := m.store.PendingOverseeCount(r.Context())
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"actions":               actions,
		"pending_oversee_total": pending,
	})
}

func (m *Module) handleApproveAction(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Payload         map[string]any `json:"payload"`
		EditedPayload   map[string]any `json:"edited_payload"`
		CalibrationNote string         `json:"calibration_note"`
		AppendRule      bool           `json:"append_rule"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	claimed, err := m.store.ClaimActionForExecution(
		r.Context(),
		id,
		brainstore.ActionStatusPendingOversee,
		brainstore.ActionStatusFailed,
	)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "action item not found")
		return
	}
	if errors.Is(err, brainstore.ErrActionStateConflict) {
		if claimed != nil && claimed.Status == brainstore.ActionStatusExecuted {
			var existingWS *brainstore.ThreadWorkspace
			var wsStatus *circuit.WorkspaceLiveStatus
			if claimed.ThreadID != "" {
				if ws, gErr := m.store.GetThreadWorkspace(r.Context(), claimed.ThreadID); gErr == nil {
					existingWS = ws
				}
				wsStatus = m.inspectThreadWorkspaceStatus(r.Context(), claimed.ThreadID)
			}
			pending, _ := m.store.PendingOverseeCount(r.Context())
			activeNow := m.countActiveWorkspaces(r.Context(), "", "")
			hub.WriteJSON(w, http.StatusOK, map[string]any{
				"action":                  claimed,
				"workspace":               existingWS,
				"workspace_status":        wsStatus,
				"calibration_case":        nil,
				"pending_oversee_total":   pending,
				"active_workspaces_total": activeNow,
			})
			return
		}
		hub.WriteJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	unreadPre, _ := m.store.TotalUnreadCount(r.Context())
	pendingPre, _ := m.store.PendingOverseeCount(r.Context())
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                "action_item_upsert",
		ActionItem:          claimed,
		UnreadTotal:         unreadPre,
		PendingOverseeTotal: &pendingPre,
	})

	editedPayload := body.Payload
	if len(editedPayload) == 0 && len(body.EditedPayload) > 0 {
		editedPayload = body.EditedPayload
	}
	basePayload := claimed.Payload
	if len(claimed.FinalPayload) > 0 {
		basePayload = claimed.FinalPayload
	}
	payloadChanged := payloadMeaningfullyEdited(basePayload, editedPayload)

	execTimeout := 2 * time.Minute
	if ttl := m.store.ActionClaimTTL(); ttl > 0 {
		scaled := (ttl * 2) / 3
		if scaled < 5*time.Millisecond {
			scaled = 5 * time.Millisecond
		}
		if scaled < execTimeout {
			execTimeout = scaled
		}
	}
	execCtx, execCancel := context.WithTimeout(r.Context(), execTimeout)
	defer execCancel()

	executedItem, updatedWS, execErr := m.engine.ExecuteActionItem(execCtx, *claimed, editedPayload)

	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer postCancel()

	unread, _ := m.store.TotalUnreadCount(postCtx)
	pending, _ := m.store.PendingOverseeCount(postCtx)

	if executedItem != nil {
		m.broker.Publish(BrainStreamEnvelope{
			Kind:                "action_item_upsert",
			ActionItem:          executedItem,
			UnreadTotal:         unread,
			PendingOverseeTotal: &pending,
		})
	}
	var approvedWSStatus *circuit.WorkspaceLiveStatus
	var approvedActiveTotal int
	hasApprovedActiveTotal := false
	if claimed.ThreadID != "" {
		_, activeTotal, preloaded := m.resolveActiveWorkspaces(postCtx, "", "")
		approvedActiveTotal = activeTotal
		hasApprovedActiveTotal = true
		if preloaded != nil {
			if st, ok := preloaded[claimed.ThreadID]; ok {
				cp := st
				approvedWSStatus = &cp
			}
		}
		if th, msgs, tErr := m.store.GetThreadDetail(postCtx, claimed.ThreadID); tErr == nil && th != nil {
			views := m.enrichThreadsWithPreloaded(postCtx, []brainstore.IncomingThread{*th}, preloaded)
			var tv ThreadView
			if len(views) == 1 {
				tv = views[0]
			} else {
				tv = m.enrichSingleThread(postCtx, *th)
			}
			if approvedWSStatus == nil && tv.WorkspaceStatus != nil {
				cp := *tv.WorkspaceStatus
				approvedWSStatus = &cp
			}
			m.broker.Publish(BrainStreamEnvelope{
				Kind:                  "thread_upsert",
				Thread:                &tv,
				Messages:              msgs,
				UnreadTotal:           unread,
				PendingOverseeTotal:   &pending,
				ActiveWorkspacesTotal: &activeTotal,
			})
		}
		if approvedWSStatus != nil && (updatedWS != nil || claimed.Kind == brainstore.ActionKindLitchiWorkspace) {
			stCopy := *approvedWSStatus
			pCopy := pending
			aCopy := activeTotal
			m.broker.Publish(BrainStreamEnvelope{
				Kind:                  "workspace_updated",
				ThreadID:              claimed.ThreadID,
				WorkspaceStatus:       &stCopy,
				UnreadTotal:           unread,
				PendingOverseeTotal:   &pCopy,
				ActiveWorkspacesTotal: &aCopy,
			})
		}
	}

	if errors.Is(execErr, brainstore.ErrActionStateConflict) {
		hub.WriteJSONError(w, http.StatusConflict, execErr.Error())
		return
	}
	if execErr != nil {
		hub.WriteJSONError(w, http.StatusBadGateway, braingithub.RedactSecrets(brainslack.RedactSecrets(execErr.Error())))
		return
	}

	if updatedWS == nil && claimed.ThreadID != "" {
		if ws, gErr := m.store.GetThreadWorkspace(postCtx, claimed.ThreadID); gErr == nil {
			updatedWS = ws
		}
	}

	var calCase *brainstore.CalibrationCase
	note := strings.TrimSpace(body.CalibrationNote)
	if payloadChanged || note != "" || body.AppendRule {
		expected := note
		if expected == "" {
			expected = fmt.Sprintf("Edited %s payload during Oversee approval", claimed.Kind)
		}
		ruleAdded := ""
		if body.AppendRule && expected != "" {
			ruleAdded = expected
			_ = m.workspace.AppendMarkdownBullet("calibration_rules.md", ruleAdded)
		}
		calCase = m.recordCalibrationCase(postCtx, *claimed, "edited", expected, ruleAdded)
	}

	if approvedWSStatus == nil && claimed.ThreadID != "" {
		approvedWSStatus = m.inspectThreadWorkspaceStatus(postCtx, claimed.ThreadID)
	}
	if !hasApprovedActiveTotal {
		approvedActiveTotal = m.countActiveWorkspaces(postCtx, "", "")
	}

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"action":                  executedItem,
		"workspace":               updatedWS,
		"workspace_status":        approvedWSStatus,
		"calibration_case":        calCase,
		"pending_oversee_total":   pending,
		"active_workspaces_total": approvedActiveTotal,
	})
}

func (m *Module) handleRejectAction(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Reason           string `json:"reason"`
		ExpectedBehavior string `json:"expected_behavior"`
		AppendRule       bool   `json:"append_rule"`
		DismissOnly      bool   `json:"dismiss_only"`
	}
	if err := hub.DecodeJSONOptional(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	rawReason := strings.TrimSpace(body.Reason)
	rawExpected := strings.TrimSpace(body.ExpectedBehavior)
	ruleToAdd := ""
	if !body.DismissOnly && body.AppendRule {
		ruleToAdd = firstNonEmpty(rawExpected, rawReason)
	}

	defaultReason := "Rejected during Oversee"
	if body.DismissOnly {
		defaultReason = "Dismissed"
	}
	reason := firstNonEmpty(rawReason, rawExpected, defaultReason)
	expected := firstNonEmpty(rawExpected, reason)

	updatedItem, err := m.store.RejectActionItemWithOptions(r.Context(), id, brainstore.RejectActionOptions{
		Reason:      reason,
		DismissOnly: body.DismissOnly,
		RuleSaved:   false,
	})
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "action item not found")
		return
	}
	if errors.Is(err, brainstore.ErrActionStateConflict) {
		hub.WriteJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer postCancel()

	var calCase *brainstore.CalibrationCase
	var ruleSaveErr error
	if !body.DismissOnly {
		ruleAdded := ""
		if ruleToAdd != "" {
			if aErr := m.workspace.AppendMarkdownBullet("calibration_rules.md", ruleToAdd); aErr != nil {
				ruleSaveErr = aErr
				log.Printf("[brain] append calibration_rules.md failed for action %s: %v", id, aErr)
			} else {
				ruleAdded = ruleToAdd
				if marked, mErr := m.store.MarkActionRuleSaved(postCtx, updatedItem.ID); mErr != nil {
					ruleSaveErr = mErr
					log.Printf("[brain] mark rule_saved failed for action %s: %v", id, mErr)
				} else if marked != nil {
					updatedItem = marked
				}
			}
		}
		calCase = m.recordCalibrationCase(postCtx, *updatedItem, "rejected", expected, ruleAdded)
	}

	unread, _ := m.store.TotalUnreadCount(postCtx)
	pending, _ := m.store.PendingOverseeCount(postCtx)
	m.broker.Publish(BrainStreamEnvelope{
		Kind:                "action_item_upsert",
		ActionItem:          updatedItem,
		UnreadTotal:         unread,
		PendingOverseeTotal: &pending,
	})
	if updatedItem.ThreadID != "" {
		if th, msgs, tErr := m.store.GetThreadDetail(postCtx, updatedItem.ThreadID); tErr == nil && th != nil {
			tv := m.enrichSingleThread(postCtx, *th)
			m.broker.Publish(BrainStreamEnvelope{
				Kind:                "thread_upsert",
				Thread:              &tv,
				Messages:            msgs,
				UnreadTotal:         unread,
				PendingOverseeTotal: &pending,
			})
		}
	}

	if ruleSaveErr != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, fmt.Sprintf("action rejected, but failed to save calibration rule: %v", ruleSaveErr))
		return
	}

	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"action":                updatedItem,
		"calibration_case":      calCase,
		"pending_oversee_total": pending,
	})
}

func (m *Module) recordCalibrationCase(
	ctx context.Context,
	item brainstore.ActionItem,
	verdict string,
	expected string,
	ruleAdded string,
) *brainstore.CalibrationCase {
	var flowID, msgTS string
	if item.FlowRunID != "" {
		if fr, err := m.store.GetFlowRun(ctx, item.FlowRunID); err == nil && fr != nil {
			flowID = fr.FlowID
			msgTS = fr.MessageTS
		}
	}
	var snap []brainstore.ThreadMessage
	if item.ThreadID != "" {
		if th, msgs, err := m.store.GetThreadDetail(ctx, item.ThreadID); err == nil {
			snap = msgs
			if msgTS == "" && th != nil {
				msgTS = th.LastMessageTS
			}
		}
	}
	saved, err := m.store.InsertCalibrationCase(ctx, brainstore.CalibrationCase{
		ThreadID:         item.ThreadID,
		MessageTS:        msgTS,
		FlowID:           flowID,
		ActionItemID:     item.ID,
		Verdict:          verdict,
		ExpectedBehavior: expected,
		RuleAdded:        ruleAdded,
		MessagesSnapshot: snap,
	})
	if err != nil {
		return nil
	}
	return saved
}

func (m *Module) handleListCalibrationCases(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	cases, err := m.store.ListCalibrationCases(r.Context(), limit)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cases == nil {
		cases = []brainstore.CalibrationCase{}
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"cases": cases,
	})
}

func (m *Module) handleCreateCalibrationCase(w http.ResponseWriter, r *http.Request) {
	var body brainstore.CalibrationCase
	if err := hub.DecodeJSON(r, &body); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.MessagesSnapshot) == 0 && strings.TrimSpace(body.ThreadID) != "" {
		if th, msgs, err := m.store.GetThreadDetail(r.Context(), body.ThreadID); err == nil {
			body.MessagesSnapshot = msgs
			if body.MessageTS == "" && th != nil {
				body.MessageTS = th.LastMessageTS
			}
		}
	}
	if strings.TrimSpace(body.RuleAdded) != "" {
		_ = m.workspace.AppendMarkdownBullet("calibration_rules.md", body.RuleAdded)
	}
	saved, err := m.store.InsertCalibrationCase(r.Context(), body)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusCreated, map[string]any{
		"calibration_case": saved,
	})
}

func (m *Module) handleDeleteCalibrationCase(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := m.store.DeleteCalibrationCase(r.Context(), id); err != nil {
		if errors.Is(err, l1store.ErrNotFound) {
			hub.WriteJSONError(w, http.StatusNotFound, "calibration case not found")
			return
		}
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// 6. Historical Flow Runs Endpoints
// ---------------------------------------------------------------------------

func (m *Module) handleListFlowRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 30
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	runs, err := m.store.ListFlowRuns(r.Context(), brainstore.FlowRunFilter{
		FlowID:   q.Get("flow_id"),
		ThreadID: q.Get("thread_id"),
		Mode:     q.Get("mode"),
		Limit:    limit,
	})
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if runs == nil {
		runs = []brainstore.FlowRun{}
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"runs": runs,
	})
}

func (m *Module) handleGetFlowRun(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	run, err := m.store.GetFlowRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "flow run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	actions, err := m.store.ListActionItems(r.Context(), brainstore.ActionItemFilter{
		FlowRunID: run.ID,
		Limit:     100,
	})
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(actions) == 0 && run.Mode == brainstore.FlowRunModeDryRun {
		actions = reconstructDryRunActions(*run)
	}
	if actions == nil {
		actions = []brainstore.ActionItem{}
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{
		"run":     run,
		"actions": actions,
	})
}

func reconstructDryRunActions(run brainstore.FlowRun) []brainstore.ActionItem {
	var rawEntries []map[string]any
	hasOutboxNode := false

	for _, tr := range run.NodeTraces {
		if tr.NodeType == workspace.NodeTypeOutbox {
			hasOutboxNode = true
		}
		if tr.NodeType != workspace.NodeTypeOutbox || tr.Status != brainstore.NodeStatusActivated || tr.Output == nil {
			continue
		}
		rawEntries = append(rawEntries, extractMapSlice(tr.Output["dispatched_actions"])...)
	}

	if len(rawEntries) == 0 && !hasOutboxNode {
		for _, tr := range run.NodeTraces {
			if tr.Status != brainstore.NodeStatusActivated || tr.Output == nil {
				continue
			}
			switch tr.NodeType {
			case workspace.NodeTypeAgent:
				for _, m := range extractMapSlice(tr.Output["drafts"]) {
					if _, ok := m["source_node_id"]; !ok {
						m["source_node_id"] = tr.NodeID
					}
					rawEntries = append(rawEntries, m)
				}
			case workspace.NodeTypeLitchiWorkspace:
				if dm, ok := toStringAnyMap(tr.Output["draft"]); ok {
					if _, hasSrc := dm["source_node_id"]; !hasSrc {
						dm["source_node_id"] = tr.NodeID
					}
					rawEntries = append(rawEntries, dm)
				}
			}
		}
	}

	out := make([]brainstore.ActionItem, 0, len(rawEntries))
	for idx, entry := range rawEntries {
		kind := strings.TrimSpace(fmt.Sprint(entry["kind"]))
		if kind == "" || kind == "<nil>" {
			continue
		}
		policy := strings.TrimSpace(fmt.Sprint(entry["policy"]))
		if policy == "" || policy == "<nil>" {
			policy = brainstore.ActionPolicyOversee
		}
		srcNode := strings.TrimSpace(fmt.Sprint(entry["source_node_id"]))
		if srcNode == "<nil>" {
			srcNode = ""
		}
		title := strings.TrimSpace(fmt.Sprint(entry["title"]))
		if title == "<nil>" {
			title = ""
		}
		rationale := strings.TrimSpace(fmt.Sprint(entry["rationale"]))
		if rationale == "<nil>" {
			rationale = ""
		}
		conf, _ := anyToFloat64(entry["confidence"])
		blast, _ := anyToFloat64(entry["blast_radius"])
		payload, _ := toStringAnyMap(entry["payload"])
		if payload == nil {
			payload = map[string]any{}
		}
		out = append(out, brainstore.ActionItem{
			ID:           fmt.Sprintf("sim_%d", idx+1),
			ThreadID:     run.ThreadID,
			FlowRunID:    run.ID,
			SourceNodeID: srcNode,
			Kind:         kind,
			Policy:       policy,
			Status:       brainstore.ActionStatusPendingOversee,
			Title:        title,
			Rationale:    rationale,
			Confidence:   conf,
			BlastRadius:  blast,
			Payload:      payload,
			CreatedAt:    run.CreatedAt,
			UpdatedAt:    run.CreatedAt,
		})
	}
	return out
}

func extractMapSlice(raw any) []map[string]any {
	if raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case []map[string]any:
		out := make([]map[string]any, 0, len(typed))
		for _, m := range typed {
			if cp, ok := toStringAnyMap(m); ok {
				out = append(out, cp)
			}
		}
		return out
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if m, ok := toStringAnyMap(item); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func toStringAnyMap(raw any) (map[string]any, bool) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp, true
}

func anyToFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func payloadMeaningfullyEdited(orig, edited map[string]any) bool {
	if len(edited) == 0 {
		return false
	}
	for k, v := range edited {
		origVal, exists := orig[k]
		if !exists {
			if v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
				return true
			}
			continue
		}
		if !reflect.DeepEqual(normalizeJSONNumberValue(origVal), normalizeJSONNumberValue(v)) {
			return true
		}
	}
	return false
}

func normalizeJSONNumberValue(v any) any {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float32:
		return float64(n)
	default:
		return v
	}
}

func writeWorkspaceOrDAGError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workspace.ErrNotFound) || errors.Is(err, l1store.ErrNotFound):
		hub.WriteJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, workspace.ErrInvalidName) ||
		errors.Is(err, workspace.ErrInvalidSpec) ||
		errors.Is(err, circuit.ErrCycleDetected) ||
		errors.Is(err, circuit.ErrInvalidFlow):
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
	default:
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func flowTargetsGitHubOnly(flow workspace.FlowSpec) bool {
	toStrings := func(raw any) []string {
		switch v := raw.(type) {
		case []string:
			return v
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if s := strings.TrimSpace(fmt.Sprint(item)); s != "" && s != "<nil>" {
					out = append(out, s)
				}
			}
			return out
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return []string{s}
			}
		}
		return nil
	}

	for _, n := range flow.Nodes {
		if n.Type != workspace.NodeTypeTrigger || n.Config == nil {
			continue
		}
		sources := toStrings(n.Config["sources"])
		if len(sources) > 0 {
			allGH := true
			for _, s := range sources {
				if !strings.EqualFold(strings.TrimSpace(s), brainstore.ThreadSourceGitHub) {
					allGH = false
					break
				}
			}
			if allGH {
				return true
			}
		}
		kinds := toStrings(n.Config["channel_kinds"])
		if len(kinds) > 0 {
			allGHKinds := true
			for _, k := range kinds {
				kl := strings.ToLower(strings.TrimSpace(k))
				if kl != "github" && !strings.HasPrefix(kl, "github_") {
					allGHKinds = false
					break
				}
			}
			if allGHKinds {
				return true
			}
		}
	}
	return false
}
