package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	autoblueprint "github.com/prometeucorp/open-litchi/internal/autonomous/blueprint"
	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	corebp "github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sanitize"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

const (
	runStartTimeout    = 5 * time.Minute
	runNodeCallTimeout = 30 * time.Second
	runEnvWaitTimeout  = 10 * time.Minute
	defaultRunLeaseTTL = 2 * time.Hour
	agyAuthReqPrefix   = "agy-auth-"
)

var errRunTerminal = errors.New("run is already in a terminal state")

type prHeadCheckoutSpec struct {
	repoURL     string
	branch      string
	fetchRef    string
	headRepoURL string
	headSHA     string
}

var runPRHeadSpecs sync.Map // map[string]prHeadCheckoutSpec keyed by runID

func (m *Module) setRunPRHeadSpec(runID string, spec prHeadCheckoutSpec) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	spec.repoURL = strings.TrimSpace(spec.repoURL)
	spec.branch = strings.TrimSpace(spec.branch)
	spec.fetchRef = strings.TrimSpace(spec.fetchRef)
	spec.headRepoURL = strings.TrimSpace(spec.headRepoURL)
	spec.headSHA = strings.TrimSpace(spec.headSHA)
	if spec.repoURL == "" {
		if prev, ok := m.getRunPRHeadSpec(runID); ok && prev.repoURL != "" {
			spec.repoURL = prev.repoURL
		}
	}
	if spec.fetchRef == "" && spec.headRepoURL == "" {
		return
	}
	runPRHeadSpecs.Store(runID, spec)
}

func (m *Module) getRunPRHeadSpec(runID string) (prHeadCheckoutSpec, bool) {
	v, ok := runPRHeadSpecs.Load(strings.TrimSpace(runID))
	if !ok {
		return prHeadCheckoutSpec{}, false
	}
	spec, ok := v.(prHeadCheckoutSpec)
	return spec, ok
}

func (m *Module) resolveRunPRHeadSpec(env *l1store.Environment, run *autostore.AgentRun) (prHeadCheckoutSpec, bool) {
	var runID, prURL string
	if run != nil {
		runID = strings.TrimSpace(run.ID)
		prURL = strings.TrimSpace(run.PRURL)
	}
	if spec, ok := m.getRunPRHeadSpec(runID); ok {
		if spec.repoURL == "" && prURL != "" {
			spec.repoURL = extractGitHubRepoURLFromPRURL(prURL)
		}
		return spec, true
	}
	if env == nil || len(env.Repos) == 0 {
		return prHeadCheckoutSpec{}, false
	}
	prRepoURL := extractGitHubRepoURLFromPRURL(prURL)
	if prRepoURL != "" {
		for _, r := range env.Repos {
			if sameRepoIdentity(r.URL, prRepoURL) {
				ref := strings.TrimSpace(r.Ref)
				headRepo := strings.TrimSpace(r.HeadRepoURL)
				if strings.HasPrefix(ref, "refs/pull/") || headRepo != "" {
					return prHeadCheckoutSpec{
						repoURL:     prRepoURL,
						branch:      strings.TrimSpace(r.Branch),
						fetchRef:    ref,
						headRepoURL: headRepo,
					}, true
				}
			}
		}
		return prHeadCheckoutSpec{}, false
	}
	var candidates []l1store.EnvironmentRepo
	for _, r := range env.Repos {
		if strings.HasPrefix(strings.TrimSpace(r.Ref), "refs/pull/") || strings.TrimSpace(r.HeadRepoURL) != "" {
			candidates = append(candidates, r)
		}
	}
	if len(candidates) == 1 {
		r := candidates[0]
		return prHeadCheckoutSpec{
			repoURL:     strings.TrimSpace(r.URL),
			branch:      strings.TrimSpace(r.Branch),
			fetchRef:    strings.TrimSpace(r.Ref),
			headRepoURL: strings.TrimSpace(r.HeadRepoURL),
		}, true
	}
	return prHeadCheckoutSpec{}, false
}

func clearRunPRHeadSpec(runID string) {
	if id := strings.TrimSpace(runID); id != "" {
		runPRHeadSpecs.Delete(id)
	}
}

type CreateRunRequest struct {
	// Mode A: Attach to an existing Layer 1 Hub Environment.
	EnvironmentID     string `json:"environment_id"`
	ForceAcquireLease bool   `json:"force_acquire_lease"`

	// Mode B: Inline Layer 1 Environment creation parameters.
	ProjectID       string                    `json:"project_id"`
	ProjectSlug     string                    `json:"project_slug"`
	NodeID          string                    `json:"node_id"`
	Provider        string                    `json:"provider"`
	Region          string                    `json:"region"`
	Repos           []l1store.EnvironmentRepo `json:"repos"`
	RepoURL         string                    `json:"repo_url"`
	DefaultBranch        string                    `json:"default_branch"`
	BranchOverrides      map[string]string         `json:"branch_overrides"`
	RefOverrides         map[string]string         `json:"ref_overrides,omitempty"`
	HeadRepoURLOverrides map[string]string         `json:"head_repo_url_overrides,omitempty"`
	TargetRepoURL        string                    `json:"target_repo_url,omitempty"`
	Branch               string                    `json:"branch,omitempty"`
	FetchRef             string                    `json:"fetch_ref,omitempty"`
	HeadRepoURL          string                    `json:"head_repo_url,omitempty"`
	HeadSHA              string                    `json:"head_sha,omitempty"`
	RuntimeType          string                    `json:"runtime_type"`
	VCPU            int                       `json:"vcpu"`
	MemoryMB        int                       `json:"memory_mb"`
	DiskGB          int                       `json:"disk_gb"`
	BlueprintYAML   string                    `json:"blueprint_yaml"`
	Env             map[string]string         `json:"env"`
	Persistent      bool                      `json:"persistent"`
	PublicPreviews  bool                      `json:"public_previews"`
	IdleTimeoutSec  *int                      `json:"idle_timeout_sec"`

	// Layer 2 Autonomous Run fields.
	Title        string  `json:"title"`
	Prompt       string  `json:"prompt"`
	CLIAdapter   string  `json:"cli_adapter"`
	BudgetUSD    float64 `json:"budget_usd"`
	UseLLMProxy  bool    `json:"use_llm_proxy"`
	AutomationID string  `json:"automation_id"`
	TriggerType  string  `json:"trigger_type"`
	TriggerRef   string  `json:"trigger_ref"`
}

type runMessageRequest struct {
	Message           string `json:"message"`
	Reply             string `json:"reply"`
	RequestID         string `json:"request_id"`
	ForceAcquireLease bool   `json:"force_acquire_lease"`
}

type runTakeoverRequest struct {
	Active bool `json:"active"`
}

type runStopRequest struct {
	Force bool `json:"force"`
}

type RunDetailResponse struct {
	Run         *autostore.AgentRun      `json:"run"`
	Environment *hub.EnvironmentResponse `json:"environment,omitempty"`
	Artifacts   []autostore.Artifact     `json:"artifacts"`
	Previews    []hub.PreviewResponse    `json:"previews"`
}

// --- Node -> Server Layer 2 RPC Handlers ---

func (m *Module) handleRunStateRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p autoproto.RunStateNotification
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &l1proto.RPCError{Code: -32602, Message: fmt.Sprintf("invalid run state params: %v", err)}
	}
	if strings.TrimSpace(p.RunID) == "" {
		return nil, &l1proto.RPCError{Code: -32602, Message: "run_id is required"}
	}

	cur, err := m.store.GetRun(ctx, p.RunID)
	if err != nil {
		return nil, fmt.Errorf("get run %s: %w", p.RunID, err)
	}

	nextState := p.State
	if nextState == "" {
		nextState = cur.State
	}
	if !nextState.IsValid() {
		return nil, &l1proto.RPCError{Code: -32602, Message: fmt.Sprintf("invalid run state %q", nextState)}
	}
	if cur.State.IsTerminal() {
		if !nextState.IsTerminal() {
			// A cancelled/stopped run emitted a late non-terminal state from a slow VM start/send;
			// ignore the stale transition and dispatch a best-effort compensating stop.
			envID := cur.EnvironmentID
			runID := cur.ID
			m.hub.SpawnBackground(func() {
				if env, gErr := m.hub.GetEnvironment(m.hub.Context(), envID); gErr == nil && env != nil {
					m.sendCompensatingNodeRunStop(env.NodeID, runID, env.ID)
				}
			})
		}
		return map[string]bool{"ok": true}, nil
	}

	pendingID := p.PendingHumanRequestID
	if nextState == autoproto.RunStateNeedsHuman && pendingID == "" {
		pendingID = cur.PendingHumanRequestID
	}

	if p.TakeoverActive != nil {
		if err := m.store.UpdateRunTakeover(ctx, cur.ID, *p.TakeoverActive); err != nil {
			return nil, fmt.Errorf("update run takeover: %w", err)
		}
	}

	if err := m.store.UpdateRunState(ctx, cur.ID, nextState, pendingID); err != nil {
		return nil, fmt.Errorf("update run state: %w", err)
	}
	m.hub.TouchEnvironmentActivity(cur.EnvironmentID)

	// Release exclusive lease once the run is no longer actively executing
	// (ready_for_review or terminal), and revoke run LLM proxy token on terminal states.
	// Retain priorLeases across non-terminal ready_for_review so follow-up messages
	// can cleanly re-acquire over the restored shared client/SSH lease.
	if nextState.IsTerminal() {
		_ = m.cancelProvisioningRun(cur.ID)
		m.llmProxy.RevokeRun(cur.ID)
		m.releaseRunLease(ctx, cur.ID, cur.EnvironmentID, true)
	} else if nextState == autoproto.RunStateReadyForReview {
		m.releaseRunLease(ctx, cur.ID, cur.EnvironmentID, false)
	}

	if p.State != "" {
		var (
			envBootSeq int64
			cliAdapter string
		)
		if nextState != autoproto.RunStateFailed && nextState != autoproto.RunStateCancelled {
			envBootSeq, cliAdapter = m.startingRunInit(cur.EnvironmentID, cur.ID)
		}
		payload, _ := json.Marshal(struct {
			State                 autoproto.RunState `json:"state"`
			Reason                string             `json:"reason,omitempty"`
			PendingHumanRequestID string             `json:"pending_human_request_id,omitempty"`
			EnvBootSeq            int64              `json:"env_boot_seq,omitempty"`
			CLIAdapter            string             `json:"cli_adapter,omitempty"`
		}{
			State:                 nextState,
			Reason:                p.Reason,
			PendingHumanRequestID: pendingID,
			EnvBootSeq:            envBootSeq,
			CLIAdapter:            cliAdapter,
		})
		ev, err := m.store.AppendRunEvent(ctx, cur.ID, autoproto.EventStateChange, payload)
		if err != nil {
			return nil, fmt.Errorf("append run state_change event: %w", err)
		}
		m.broker.PublishEvent(cur.ID, ev)
	}

	if updated, err := m.store.GetRun(ctx, cur.ID); err == nil {
		m.broker.PublishRun(updated)
		if p.State != "" && p.State != cur.State {
			switch nextState {
			case autoproto.RunStateNeedsHuman, autoproto.RunStateReadyForReview, autoproto.RunStateFailed:
				m.notifier.NotifyAsync(string(nextState), updated, p.Reason)
			}
		}
	}

	return map[string]bool{"ok": true}, nil
}

func (m *Module) handleRunEventRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p autoproto.RunEventNotification
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &l1proto.RPCError{Code: -32602, Message: fmt.Sprintf("invalid run event params: %v", err)}
	}
	if p.RunID == "" || p.Type == "" {
		return nil, &l1proto.RPCError{Code: -32602, Message: "run_id and type are required"}
	}
	payload := p.Payload
	if len(payload) == 0 || !json.Valid(payload) {
		payload = json.RawMessage("{}")
	}

	ev, err := m.store.AppendRunEvent(ctx, p.RunID, p.Type, payload)
	if err != nil {
		return nil, fmt.Errorf("append run event: %w", err)
	}
	if p.Type == autoproto.EventLog {
		if gotAdapter := detectAdapterInitFromLogPayload(payload); gotAdapter != "" {
			envID := strings.TrimSpace(p.EnvID)
			if envID == "" {
				if curRun, gErr := m.store.GetRun(ctx, p.RunID); gErr == nil && curRun != nil {
					envID = curRun.EnvironmentID
				}
			}
			m.observeEnvAdapterInitLog(envID, p.RunID, gotAdapter)
		}
	}
	if p.EnvID != "" {
		m.hub.TouchEnvironmentActivity(p.EnvID)
	}
	m.broker.PublishEvent(p.RunID, ev)

	return map[string]any{"ok": true, "seq": ev.Seq}, nil
}

func (m *Module) handleRunArtifactRPC(ctx context.Context, params json.RawMessage) (any, error) {
	var p autoproto.ArtifactUploadParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &l1proto.RPCError{Code: -32602, Message: fmt.Sprintf("invalid artifact params: %v", err)}
	}
	if strings.TrimSpace(p.RunID) == "" {
		return nil, &l1proto.RPCError{Code: -32602, Message: "run_id is required"}
	}

	data, err := decodeBase64Flexible(p.DataB64)
	if err != nil {
		return nil, &l1proto.RPCError{Code: -32602, Message: fmt.Sprintf("invalid data_b64: %v", err)}
	}

	envID := strings.TrimSpace(p.EnvID)
	if envID == "" {
		if run, gErr := m.store.GetRun(ctx, p.RunID); gErr == nil {
			envID = run.EnvironmentID
		}
	}

	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "artifact"
	}
	kind := strings.TrimSpace(p.Kind)
	if kind == "" {
		kind = "report"
	}
	mimeType := strings.TrimSpace(p.MimeType)
	if mimeType == "" {
		if len(data) > 0 {
			mimeType = http.DetectContentType(data)
		} else {
			mimeType = "application/octet-stream"
		}
	}

	saved, err := m.store.SaveArtifact(ctx, autostore.Artifact{
		ID:            uuid.NewString(),
		RunID:         p.RunID,
		EnvironmentID: envID,
		Name:          name,
		Kind:          kind,
		MimeType:      mimeType,
	}, data)
	if err != nil {
		return nil, fmt.Errorf("save artifact: %w", err)
	}

	evPayload, _ := json.Marshal(struct {
		ID         string `json:"id"`
		ArtifactID string `json:"artifact_id"`
		Name       string `json:"name"`
		Kind       string `json:"kind"`
		MimeType   string `json:"mime_type"`
		URL        string `json:"url"`
		SizeBytes  int64  `json:"size_bytes"`
	}{
		ID:         saved.ID,
		ArtifactID: saved.ID,
		Name:       saved.Name,
		Kind:       saved.Kind,
		MimeType:   saved.MimeType,
		URL:        saved.URL,
		SizeBytes:  saved.SizeBytes,
	})
	ev, err := m.store.AppendRunEvent(ctx, p.RunID, autoproto.EventArtifact, evPayload)
	if err != nil {
		return nil, fmt.Errorf("append artifact event: %w", err)
	}

	m.broker.PublishArtifact(p.RunID, saved)
	m.broker.PublishEvent(p.RunID, ev)

	return autoproto.ArtifactUploadResult{
		ArtifactID: saved.ID,
		URL:        saved.URL,
	}, nil
}

// --- REST Handlers ---

func (m *Module) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := autostore.RunFilter{
		EnvironmentID: strings.TrimSpace(q.Get("environment_id")),
		ProjectID:     strings.TrimSpace(q.Get("project_id")),
		State:         autoproto.RunState(strings.TrimSpace(q.Get("state"))),
	}
	if filter.EnvironmentID != "" {
		if env, err := m.hub.GetEnvironment(r.Context(), filter.EnvironmentID); err == nil && env != nil {
			filter.EnvironmentID = env.ID
		}
	}
	if filter.ProjectID != "" {
		if proj, err := m.hub.Store().GetProjectByIDOrSlug(r.Context(), filter.ProjectID); err == nil && proj != nil {
			filter.ProjectID = proj.ID
		}
	}

	runs, err := m.store.ListRuns(r.Context(), filter)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, runs)
}

func (m *Module) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	var req CreateRunRequest
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	run, status, lease, code, err := m.createAndStartRun(r.Context(), req)
	if err != nil {
		if code != "" || lease != nil {
			hub.WriteAPIError(w, status, hub.APIErrorBody{
				Error: err.Error(),
				Code:  code,
				Lease: lease,
			})
			return
		}
		hub.WriteJSONError(w, status, err.Error())
		return
	}
	hub.WriteJSON(w, status, run)
}

func (m *Module) createAndStartRun(
	ctx context.Context,
	req CreateRunRequest,
) (*autostore.AgentRun, int, *l1store.LeaseInfo, string, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, http.StatusBadRequest, nil, "", errors.New("prompt is required")
	}

	runID := "run_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	shortID := runID[4:12]

	var (
		envID           string
		projectID       string
		blueprintYAML   string
		ownsEnvironment bool
		prior           *priorLeaseOwner
	)

	if targetEnv := strings.TrimSpace(req.EnvironmentID); targetEnv != "" {
		// Mode A: Attach to an existing Hub environment.
		env, err := m.hub.GetEnvironment(ctx, targetEnv)
		if errors.Is(err, l1store.ErrNotFound) {
			return nil, http.StatusNotFound, nil, "", errors.New("environment not found")
		}
		if err != nil {
			return nil, http.StatusInternalServerError, nil, "", err
		}
		if env.State == l1proto.EnvStateDestroyed {
			return nil, http.StatusConflict, nil, "environment_destroyed", errors.New("cannot attach run to a destroyed environment")
		}

		// SECURITY / CONCURRENCY: NEVER allow force_acquire_lease to preempt
		// another active autonomous run on the same environment.
		if activeRun, aErr := m.store.GetActiveRunByEnvironment(ctx, env.ID); aErr == nil && activeRun != nil {
			curLease := env.Lease
			curLease.ActiveSSHConnections = m.hub.ActiveStreamCount(env.ID)
			return nil, http.StatusConflict, &curLease, "environment_leased",
				fmt.Errorf("environment %s already has an active autonomous run (%s)", env.ID, activeRun.ID)
		}
		if env.Lease.Mode == l1store.LeaseModeExclusive && env.Lease.OwnerType == l1store.LeaseOwnerAutonomous &&
			(env.Lease.ExpiresAt == nil || time.Now().UTC().Before(env.Lease.ExpiresAt.UTC())) {
			curLease := env.Lease
			curLease.ActiveSSHConnections = m.hub.ActiveStreamCount(env.ID)
			return nil, http.StatusConflict, &curLease, "environment_leased",
				fmt.Errorf("environment %s is exclusively leased by autonomous run %s", env.ID, env.Lease.OwnerID)
		}

		// Remember prior non-autonomous owner (e.g. "client" or "ssh") so we restore
		// shared ownership when the attached run finishes.
		if env.Lease.Mode != l1store.LeaseModeNone && env.Lease.OwnerType != "" && env.Lease.OwnerType != l1store.LeaseOwnerAutonomous {
			prior = &priorLeaseOwner{
				ownerType: env.Lease.OwnerType,
				ownerID:   env.Lease.OwnerID,
			}
		}

		envID = env.ID
		projectID = env.ProjectID
		blueprintYAML = env.BlueprintYAML
		if strings.TrimSpace(blueprintYAML) == "" && projectID != "" {
			if proj, pErr := m.hub.Store().GetProject(ctx, projectID); pErr == nil {
				blueprintYAML = proj.BlueprintYAML
			}
		}
		ownsEnvironment = false
	} else {
		// Mode B: Provision a dedicated Layer 1 environment inline.
		projLookup := strings.TrimSpace(req.ProjectID)
		if projLookup == "" {
			projLookup = strings.TrimSpace(req.ProjectSlug)
		}
		if projLookup != "" {
			proj, err := m.hub.Store().GetProjectByIDOrSlug(ctx, projLookup)
			if errors.Is(err, l1store.ErrNotFound) {
				return nil, http.StatusNotFound, nil, "", errors.New("project not found")
			}
			if err != nil {
				return nil, http.StatusInternalServerError, nil, "", err
			}
			projectID = proj.ID
			if strings.TrimSpace(req.BlueprintYAML) == "" {
				blueprintYAML = proj.BlueprintYAML
			}
		}
		if strings.TrimSpace(req.BlueprintYAML) != "" {
			blueprintYAML = req.BlueprintYAML
		}

		// Validate blueprint & agent config before provisioning an L1 environment.
		bpCheck, err := corebp.Parse([]byte(blueprintYAML))
		if err != nil {
			return nil, http.StatusBadRequest, nil, "", fmt.Errorf("invalid blueprint_yaml: %w", err)
		}
		if _, err := autoblueprint.DecodeAgent(bpCheck); err != nil {
			return nil, http.StatusBadRequest, nil, "", err
		}

		branchOverrides := make(map[string]string, len(req.BranchOverrides)+1)
		for k, v := range req.BranchOverrides {
			branchOverrides[k] = v
		}
		if len(branchOverrides) == 0 {
			if b := strings.TrimSpace(req.Branch); b != "" {
				branchOverrides["*"] = b
			} else {
				branchOverrides["*"] = "litchi/" + shortID
			}
		}
		refOverrides := make(map[string]string, len(req.RefOverrides)+1)
		for k, v := range req.RefOverrides {
			if strings.TrimSpace(v) != "" {
				refOverrides[k] = strings.TrimSpace(v)
			}
		}
		if len(refOverrides) == 0 && strings.TrimSpace(req.FetchRef) != "" {
			refOverrides["*"] = strings.TrimSpace(req.FetchRef)
		}
		headRepoOverrides := make(map[string]string, len(req.HeadRepoURLOverrides)+1)
		for k, v := range req.HeadRepoURLOverrides {
			if strings.TrimSpace(v) != "" {
				headRepoOverrides[k] = strings.TrimSpace(v)
			}
		}
		if len(headRepoOverrides) == 0 && strings.TrimSpace(req.HeadRepoURL) != "" {
			headRepoOverrides["*"] = strings.TrimSpace(req.HeadRepoURL)
		}
		repos := req.Repos
		if len(repos) == 0 && strings.TrimSpace(req.RepoURL) != "" {
			defBranch := firstNonEmpty(strings.TrimSpace(req.DefaultBranch), "main")
			workBranch := firstNonEmpty(
				strings.TrimSpace(branchOverrides["workspace"]),
				strings.TrimSpace(branchOverrides["*"]),
				strings.TrimSpace(branchOverrides[""]),
				strings.TrimSpace(req.Branch),
				"litchi/"+shortID,
			)
			workRef := firstNonEmpty(
				strings.TrimSpace(refOverrides["workspace"]),
				strings.TrimSpace(refOverrides["*"]),
				strings.TrimSpace(refOverrides[""]),
				strings.TrimSpace(req.FetchRef),
			)
			workHeadRepo := firstNonEmpty(
				strings.TrimSpace(headRepoOverrides["workspace"]),
				strings.TrimSpace(headRepoOverrides["*"]),
				strings.TrimSpace(headRepoOverrides[""]),
				strings.TrimSpace(req.HeadRepoURL),
			)
			repos = []l1store.EnvironmentRepo{{
				Name:          "workspace",
				URL:           strings.TrimSpace(req.RepoURL),
				Branch:        workBranch,
				DefaultBranch: defBranch,
				Ref:           workRef,
				HeadRepoURL:   workHeadRepo,
				Path:          "/workspace",
				Primary:       true,
			}}
		}

		envName := strings.TrimSpace(req.Title)
		if envName == "" {
			envName = "run-" + shortID
		}
		envResp, _, err := m.hub.CreateEnvironment(ctx, hub.CreateEnvironmentRequest{
			Name:                 envName,
			ProjectID:            projectID,
			NodeID:               strings.TrimSpace(req.NodeID),
			Provider:             strings.TrimSpace(req.Provider),
			Region:               strings.TrimSpace(req.Region),
			Repos:                repos,
			BranchOverrides:      branchOverrides,
			RefOverrides:         refOverrides,
			HeadRepoURLOverrides: headRepoOverrides,
			RuntimeType:          strings.TrimSpace(req.RuntimeType),
			VCPU:                 req.VCPU,
			MemoryMB:             req.MemoryMB,
			DiskGB:               req.DiskGB,
			BlueprintYAML:        blueprintYAML,
			Env:                  req.Env,
			Persistent:           req.Persistent,
			PublicPreviews:       req.PublicPreviews,
			IdleTimeoutSec:       req.IdleTimeoutSec,
			WaitReady:            false,
			RequireAutonomous:    true,
		})
		if err != nil {
			status := http.StatusServiceUnavailable
			if strings.Contains(strings.ToLower(err.Error()), "invalid") {
				status = http.StatusBadRequest
			}
			return nil, status, nil, "", err
		}
		envID = envResp.ID
		projectID = envResp.ProjectID
		blueprintYAML = envResp.BlueprintYAML
		ownsEnvironment = true
	}

	bp, err := corebp.Parse([]byte(blueprintYAML))
	if err != nil {
		if ownsEnvironment {
			_ = m.hub.DestroyEnvironment(ctx, envID, true)
		}
		return nil, http.StatusBadRequest, nil, "", fmt.Errorf("invalid blueprint_yaml: %w", err)
	}
	agentSpec, err := autoblueprint.DecodeAgent(bp)
	if err != nil {
		if ownsEnvironment {
			_ = m.hub.DestroyEnvironment(ctx, envID, true)
		}
		return nil, http.StatusBadRequest, nil, "", err
	}

	cliAdapter := strings.TrimSpace(req.CLIAdapter)
	if cliAdapter == "" {
		cliAdapter = agentSpec.DefaultCLI
	}
	cliAdapter = autoblueprint.NormalizeDefaultCLI(cliAdapter)

	budgetUSD := req.BudgetUSD
	if budgetUSD <= 0 && agentSpec.MaxBudgetUSD > 0 {
		budgetUSD = agentSpec.MaxBudgetUSD
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = deriveRunTitle(prompt)
	}

	triggerType := strings.TrimSpace(req.TriggerType)
	if triggerType == "" {
		triggerType = "ui"
	}

	initialState := autoproto.RunStateProvisioning
	run := autostore.AgentRun{
		ID:              runID,
		EnvironmentID:   envID,
		ProjectID:       projectID,
		AutomationID:    strings.TrimSpace(req.AutomationID),
		TriggerType:     triggerType,
		TriggerRef:      strings.TrimSpace(req.TriggerRef),
		Title:           title,
		Prompt:          prompt,
		CLIAdapter:      cliAdapter,
		State:           initialState,
		BudgetUSD:       budgetUSD,
		OwnsEnvironment: ownsEnvironment,
	}

	forceLease := req.ForceAcquireLease || ownsEnvironment
	if _, err := m.store.CreateRunWithLease(ctx, run, defaultRunLeaseTTL, forceLease); err != nil {
		if ownsEnvironment {
			_ = m.hub.DestroyEnvironment(ctx, envID, true)
		}
		var conflict *l1store.LeaseConflictError
		if errors.As(err, &conflict) {
			cur := conflict.Current
			cur.ActiveSSHConnections = m.hub.ActiveStreamCount(envID)
			return nil, http.StatusConflict, &cur, "environment_leased", err
		}
		if errors.Is(err, l1store.ErrEnvironmentLeased) {
			var curLease *l1store.LeaseInfo
			if e, gErr := m.hub.GetEnvironment(ctx, envID); gErr == nil && e != nil {
				l := e.Lease
				l.ActiveSSHConnections = m.hub.ActiveStreamCount(envID)
				curLease = &l
			}
			return nil, http.StatusConflict, curLease, "environment_leased", err
		}
		return nil, http.StatusInternalServerError, nil, "", err
	}

	if prior != nil {
		m.priorMu.Lock()
		m.priorLeases[runID] = *prior
		m.priorMu.Unlock()
	}

	statePayload, _ := json.Marshal(map[string]any{"state": initialState})
	if ev, aErr := m.store.AppendRunEvent(ctx, runID, autoproto.EventStateChange, statePayload); aErr == nil {
		m.broker.PublishEvent(runID, ev)
	}

	stored, err := m.store.GetRun(ctx, runID)
	if err != nil {
		return nil, http.StatusInternalServerError, nil, "", err
	}
	m.broker.PublishRun(stored)

	timeoutSec := int(bp.TimeoutDuration().Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 3600
	}

	extraEnvCopy := make(map[string]string, len(req.Env))
	for k, v := range req.Env {
		extraEnvCopy[k] = hub.SanitizeSecretValue(k, v)
	}
	m.setRunRuntimeOpts(runID, runRuntimeOpts{
		timeoutSec:    timeoutSec,
		extraEnv:      extraEnvCopy,
		forceLLMProxy: req.UseLLMProxy,
	})
	m.setRunPRHeadSpec(runID, prHeadCheckoutSpec{
		repoURL:     firstNonEmpty(req.TargetRepoURL, req.RepoURL),
		branch:      req.Branch,
		fetchRef:    req.FetchRef,
		headRepoURL: req.HeadRepoURL,
		headSHA:     req.HeadSHA,
	})

	runExecCtx, runCancel := context.WithCancel(m.hub.Context())
	ctrl := &provisioningRunCtrl{
		ctx:        runExecCtx,
		cancel:     runCancel,
		queueOpen:  true,
		replayDone: make(chan struct{}),
	}
	m.followupMu.Lock()
	m.provisioningRuns[stored.ID] = ctrl
	m.followupMu.Unlock()

	m.hub.SpawnBackground(func() {
		m.startRunAsync(*stored, timeoutSec, extraEnvCopy, req.UseLLMProxy, ctrl)
	})

	return stored, http.StatusCreated, nil, "", nil
}

func (m *Module) startRunAsync(run autostore.AgentRun, timeoutSec int, extraEnv map[string]string, forceLLMProxy bool, ctrl *provisioningRunCtrl) {
	defer m.finishProvisioningRun(run.ID, ctrl)

	runExecCtx := m.hub.Context()
	if ctrl != nil && ctrl.ctx != nil {
		runExecCtx = ctrl.ctx
	}

	ctx, cancel := context.WithTimeout(runExecCtx, runEnvWaitTimeout)
	defer cancel()

	// 1. Ensure the underlying Layer 1 Environment is running (auto-resuming if
	//    hibernated, or waiting on EnvBroker if still creating/resuming).
	env, err := m.waitForEnvironmentRunning(ctx, run.EnvironmentID)
	if runExecCtx.Err() != nil || m.isProvisioningRunStopped(ctrl) {
		return
	}
	if err != nil {
		m.failRunStart(run.ID, run.EnvironmentID, err.Error(), nil)
		return
	}
	if env.NodeID == "" {
		m.failRunStart(run.ID, run.EnvironmentID, "environment has no assigned node", nil)
		return
	}
	curRun, gErr := m.store.GetRun(runExecCtx, run.ID)
	if gErr != nil || curRun == nil || curRun.State.IsTerminal() {
		return
	}

	if prSpec, ok := m.resolveRunPRHeadSpec(env, curRun); ok {
		if err := m.ensurePRHeadCheckedOut(runExecCtx, env, prSpec.repoURL, prSpec.branch, prSpec.fetchRef, prSpec.headRepoURL, prSpec.headSHA); err != nil {
			m.failRunStart(run.ID, run.EnvironmentID, err.Error(), nil)
			return
		}
	}

	// 2. Build runtime env and selective per-provider LLM proxy configuration.
	runEnv, _ := m.hub.Vault().EnvSecrets(ctx, env.ProjectID)
	if runEnv == nil {
		runEnv = map[string]string{}
	}
	for k, v := range extraEnv {
		if strings.TrimSpace(k) != "" {
			runEnv[k] = v
		}
	}
	m.injectRunGitIdentityEnv(ctx, firstNonEmpty(strings.TrimSpace(run.ProjectID), strings.TrimSpace(env.ProjectID)), run.OwnsEnvironment, runEnv)
	llmCfg := m.buildLLMProxyConfig(ctx, run.ID, env.ID, env.ProjectID, run.CLIAdapter, run.BudgetUSD, runEnv, forceLLMProxy)

	// 3. Dispatch node.run.start to the node's Layer 2 plugin.
	canonicalAdapter := canonicalCLIAdapter(run.CLIAdapter)
	bootSeq, _, _, _ := m.inspectEnvBootHistory(runExecCtx, env)
	for attempt := 0; bootSeq == 0 && attempt < 5 && runExecCtx.Err() == nil; attempt++ {
		time.Sleep(5 * time.Millisecond)
		bootSeq, _, _, _ = m.inspectEnvBootHistory(runExecCtx, env)
	}
	m.beginEnvRunStart(env.ID, run.ID, bootSeq, canonicalAdapter)
	startCtx, startCancel := context.WithTimeout(runExecCtx, runStartTimeout)
	defer startCancel()

	err = m.hub.NodeHub().CallNode(startCtx, env.NodeID, autoproto.RPCNodeRunStart, autoproto.RunStartParams{
		RunID:      run.ID,
		EnvID:      env.ID,
		CLIAdapter: canonicalAdapter,
		Prompt:     run.Prompt,
		TimeoutSec: timeoutSec,
		Env:        runEnv,
		LLMProxy:   llmCfg,
	}, nil)
	if runExecCtx.Err() != nil || m.isProvisioningRunStopped(ctrl) {
		m.clearEnvRunStarting(env.ID, run.ID)
		m.sendCompensatingNodeRunStop(env.NodeID, run.ID, env.ID)
		return
	}
	if err != nil {
		m.clearEnvRunStarting(env.ID, run.ID)
		tokens := make([]string, 0, len(runEnv)+1)
		if llmCfg != nil && llmCfg.Token != "" {
			tokens = append(tokens, llmCfg.Token)
		}
		for k, v := range runEnv {
			if hub.IsGitIdentityEnvKey(k) {
				continue
			}
			if len(v) >= 8 {
				tokens = append(tokens, v)
			}
		}
		m.failRunStart(run.ID, env.ID, err.Error(), tokens)
		return
	}

	if freshBootSeq, _, _, _ := m.inspectEnvBootHistory(runExecCtx, env); freshBootSeq > 0 {
		bootSeq = freshBootSeq
	}
	m.markEnvRunInitialized(env.ID, run.ID, bootSeq, canonicalAdapter)
	m.clearEnvRunStarting(env.ID, run.ID)

	// Mark run as running if the node hasn't already pushed a newer state transition.
	bgCtx, bgCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer bgCancel()
	if !m.isProvisioningRunStopped(ctrl) && runExecCtx.Err() == nil {
		if cur, gErr := m.store.GetRun(bgCtx, run.ID); gErr == nil && cur != nil && cur.State == autoproto.RunStateProvisioning && cur.PendingHumanRequestID == "" {
			if uErr := m.store.UpdateRunState(bgCtx, run.ID, autoproto.RunStateRunning, ""); uErr == nil {
				payloadMap := map[string]any{
					"state":       autoproto.RunStateRunning,
					"cli_adapter": canonicalAdapter,
				}
				if bootSeq > 0 {
					payloadMap["env_boot_seq"] = bootSeq
				}
				statePayload, _ := json.Marshal(payloadMap)
				if ev, aErr := m.store.AppendRunEvent(bgCtx, run.ID, autoproto.EventStateChange, statePayload); aErr == nil {
					m.broker.PublishEvent(run.ID, ev)
				}
				if updated, gErr2 := m.store.GetRun(bgCtx, run.ID); gErr2 == nil {
					m.broker.PublishRun(updated)
				}
			}
		}
	}

	// Drain any early follow-up messages queued while the environment/run was provisioning,
	// popping one message at a time so stop/cancel immediately aborts remaining queued messages.
	for {
		if runExecCtx.Err() != nil || m.isProvisioningRunStopped(ctrl) {
			return
		}
		m.followupMu.Lock()
		if ctrl == nil || ctrl.stopped || !ctrl.queueOpen {
			if ctrl != nil && m.provisioningRuns[run.ID] == ctrl {
				delete(m.provisioningRuns, run.ID)
			}
			m.followupMu.Unlock()
			break
		}
		if len(ctrl.followups) == 0 {
			ctrl.queueOpen = false
			if m.provisioningRuns[run.ID] == ctrl {
				delete(m.provisioningRuns, run.ID)
			}
			m.followupMu.Unlock()
			break
		}
		nextMsg := ctrl.followups[0]
		ctrl.followups = ctrl.followups[1:]
		m.followupMu.Unlock()

		if runExecCtx.Err() != nil || m.isProvisioningRunStopped(ctrl) {
			return
		}
		if cur, gErr := m.store.GetRun(runExecCtx, run.ID); gErr != nil || cur == nil || cur.State.IsTerminal() {
			return
		}

		sendCtx, sendCancel := context.WithTimeout(runExecCtx, runNodeCallTimeout)
		sendErr := m.hub.NodeHub().CallNode(sendCtx, env.NodeID, autoproto.RPCNodeRunSendMessage, autoproto.RunMessageParams{
			RunID:      run.ID,
			EnvID:      env.ID,
			CLIAdapter: run.CLIAdapter,
			Message:    nextMsg,
		}, nil)
		sendCancel()
		if runExecCtx.Err() != nil || m.isProvisioningRunStopped(ctrl) {
			m.sendCompensatingNodeRunStop(env.NodeID, run.ID, env.ID)
			return
		}
		if sendErr != nil {
			log.Printf("[autonomous] failed to replay queued provisioning follow-up on run %s: %v", run.ID, sendErr)
		}
	}
}

func (m *Module) waitForEnvironmentRunning(ctx context.Context, envID string) (*l1store.Environment, error) {
	// Subscribe BEFORE reading state so we never miss a fast provisioning transition.
	ch, unsub := m.hub.Broker().Subscribe(envID)
	defer unsub()

	env, err := m.hub.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, err
	}
	switch env.State {
	case l1proto.EnvStateRunning:
		return env, nil
	case l1proto.EnvStateHibernated:
		if _, rErr := m.hub.ResumeEnvironment(ctx, env.ID, hub.ResumeEnvironmentRequest{WaitReady: true}); rErr != nil {
			return nil, fmt.Errorf("resume environment %s: %w", env.ID, rErr)
		}
		return m.hub.GetEnvironment(ctx, env.ID)
	case l1proto.EnvStateError:
		msg := env.ErrorMessage
		if msg == "" {
			msg = "environment entered error state"
		}
		return nil, fmt.Errorf("environment %s failed: %s", env.ID, msg)
	case l1proto.EnvStateDestroyed:
		return nil, fmt.Errorf("environment %s was destroyed", env.ID)
	}

	// Wait for creating/resuming/hibernating environment to finish transitioning.
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case msg, open := <-ch:
			if !open {
				return m.hub.GetEnvironment(ctx, envID)
			}
			if msg.Environment == nil {
				continue
			}
			switch msg.Environment.State {
			case l1proto.EnvStateRunning:
				return m.hub.GetEnvironment(ctx, envID)
			case l1proto.EnvStateError:
				errMsg := msg.Environment.ErrorMessage
				if errMsg == "" {
					errMsg = "environment entered error state"
				}
				return nil, fmt.Errorf("environment %s failed: %s", envID, errMsg)
			case l1proto.EnvStateDestroyed:
				return nil, fmt.Errorf("environment %s was destroyed", envID)
			}
		case <-poll.C:
			cur, gErr := m.hub.GetEnvironment(ctx, envID)
			if gErr != nil {
				return nil, gErr
			}
			switch cur.State {
			case l1proto.EnvStateRunning:
				return cur, nil
			case l1proto.EnvStateError:
				errMsg := cur.ErrorMessage
				if errMsg == "" {
					errMsg = "environment entered error state"
				}
				return nil, fmt.Errorf("environment %s failed: %s", envID, errMsg)
			case l1proto.EnvStateDestroyed:
				return nil, fmt.Errorf("environment %s was destroyed", envID)
			}
		}
	}
}

func (m *Module) failRunStart(runID, envID, rawErr string, redactTokens []string) {
	errMsg := sanitize.RedactTokens(rawErr, redactTokens...)
	log.Printf("[autonomous] run %s failed to start on env %s: %s", runID, envID, errMsg)

	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = m.cancelProvisioningRun(runID)
	m.llmProxy.RevokeRun(runID)
	m.releaseRunLease(bgCtx, runID, envID, true)

	if _, err := m.store.GetRun(bgCtx, runID); errors.Is(err, l1store.ErrNotFound) {
		return
	}
	if err := m.store.UpdateRunState(bgCtx, runID, autoproto.RunStateFailed, ""); err != nil {
		return
	}

	errPayload, _ := json.Marshal(map[string]any{
		"message": errMsg,
		"phase":   "start",
	})
	if ev, aErr := m.store.AppendRunEvent(bgCtx, runID, autoproto.EventError, errPayload); aErr == nil {
		m.broker.PublishEvent(runID, ev)
	}
	statePayload, _ := json.Marshal(map[string]any{
		"state":  autoproto.RunStateFailed,
		"reason": errMsg,
	})
	if ev, aErr := m.store.AppendRunEvent(bgCtx, runID, autoproto.EventStateChange, statePayload); aErr == nil {
		m.broker.PublishEvent(runID, ev)
	}
	if updated, gErr := m.store.GetRun(bgCtx, runID); gErr == nil {
		m.broker.PublishRun(updated)
		m.notifier.NotifyAsync("failed", updated, errMsg)
	}
}

func (m *Module) cancelProvisioningRun(runID string) <-chan struct{} {
	m.followupMu.Lock()
	ctrl := m.provisioningRuns[runID]
	if ctrl == nil {
		m.followupMu.Unlock()
		return nil
	}
	ctrl.stopped = true
	ctrl.queueOpen = false
	ctrl.followups = nil
	delete(m.provisioningRuns, runID)
	cancelFn := ctrl.cancel
	doneCh := ctrl.replayDone
	m.followupMu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	return doneCh
}

func waitProvisioningRunDone(doneCh <-chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), runNodeCallTimeout)
	defer cancel()
	waitProvisioningRunDoneCtx(ctx, doneCh)
}

func waitProvisioningRunDoneCtx(ctx context.Context, doneCh <-chan struct{}) {
	if doneCh == nil {
		return
	}
	select {
	case <-doneCh:
	case <-ctx.Done():
	}
}

func (m *Module) sendCompensatingNodeRunStop(nodeID, runID, envID string) {
	if m.hub.Context().Err() != nil || nodeID == "" || !m.hub.NodeHub().IsNodeOnline(nodeID) {
		return
	}
	stopCtx, cancel := context.WithTimeout(m.hub.Context(), 5*time.Second)
	defer cancel()
	if active, aErr := m.store.GetActiveRunByEnvironment(stopCtx, envID); aErr == nil && active != nil && active.ID != runID {
		return
	}
	_ = m.hub.NodeHub().CallNode(stopCtx, nodeID, autoproto.RPCNodeRunStop, autoproto.RunActionParams{
		RunID: runID,
		EnvID: envID,
		Force: true,
	}, nil)
}

func (m *Module) finishProvisioningRun(runID string, ctrl *provisioningRunCtrl) {
	m.followupMu.Lock()
	if cur := m.provisioningRuns[runID]; cur == ctrl {
		cur.queueOpen = false
		delete(m.provisioningRuns, runID)
	}
	m.followupMu.Unlock()
	if ctrl != nil {
		if ctrl.cancel != nil {
			ctrl.cancel()
		}
		ctrl.markDone()
	}
}

func (m *Module) isProvisioningRunStopped(ctrl *provisioningRunCtrl) bool {
	if ctrl == nil {
		return false
	}
	m.followupMu.Lock()
	stopped := ctrl.stopped
	m.followupMu.Unlock()
	return stopped
}

func (m *Module) enqueueProvisioningFollowupIfNotStarted(ctx context.Context, runID, envID, msg string) (*autostore.RunEvent, bool, error) {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return nil, false, nil
	}
	m.followupMu.Lock()
	ctrl := m.provisioningRuns[runID]
	if ctrl == nil || !ctrl.queueOpen || ctrl.stopped {
		m.followupMu.Unlock()
		return nil, false, nil
	}
	ctrl.followups = append(ctrl.followups, trimmed)
	m.followupMu.Unlock()

	evPayload, _ := json.Marshal(map[string]any{"message": trimmed})
	ev, err := m.store.AppendRunEvent(ctx, runID, autoproto.EventUserMessage, evPayload)
	if err != nil {
		return nil, true, err
	}
	m.broker.PublishEvent(runID, ev)
	m.hub.TouchEnvironmentActivity(envID)
	return ev, true, nil
}

func (m *Module) releaseRunLease(ctx context.Context, runID, envID string, clearPrior bool) {
	if clearPrior {
		_ = m.cancelProvisioningRun(runID)
		clearRunPRHeadSpec(runID)
	}
	m.priorMu.Lock()
	prior, hasPrior := m.priorLeases[runID]
	if clearPrior {
		delete(m.priorLeases, runID)
		delete(m.runOpts, runID)
	}
	m.priorMu.Unlock()

	if hasPrior {
		_ = m.hub.Store().ReleaseEnvironmentLease(ctx, envID, runID, prior.ownerType, prior.ownerID)
	} else {
		_ = m.hub.Store().ReleaseEnvironmentLease(ctx, envID, runID, "", "")
	}
}

func (m *Module) getPriorLease(runID string) (priorLeaseOwner, bool) {
	m.priorMu.Lock()
	defer m.priorMu.Unlock()
	p, ok := m.priorLeases[runID]
	return p, ok
}

func (m *Module) setPriorLease(runID string, prior priorLeaseOwner) {
	m.priorMu.Lock()
	m.priorLeases[runID] = prior
	m.priorMu.Unlock()
}

func (m *Module) setRunRuntimeOpts(runID string, opts runRuntimeOpts) {
	envCopy := make(map[string]string, len(opts.extraEnv))
	for k, v := range opts.extraEnv {
		envCopy[k] = v
	}
	opts.extraEnv = envCopy
	m.priorMu.Lock()
	m.runOpts[runID] = opts
	m.priorMu.Unlock()
}

func (m *Module) getRunRuntimeOpts(runID string) runRuntimeOpts {
	m.priorMu.Lock()
	opts := m.runOpts[runID]
	m.priorMu.Unlock()
	if len(opts.extraEnv) > 0 {
		cp := make(map[string]string, len(opts.extraEnv))
		for k, v := range opts.extraEnv {
			cp[k] = v
		}
		opts.extraEnv = cp
	}
	return opts
}

func (m *Module) resolveRunTimeoutSec(ctx context.Context, env *l1store.Environment) int {
	blueprintYAML := ""
	if env != nil {
		blueprintYAML = strings.TrimSpace(env.BlueprintYAML)
		if blueprintYAML == "" && env.ProjectID != "" {
			if proj, err := m.hub.Store().GetProject(ctx, env.ProjectID); err == nil && proj != nil {
				blueprintYAML = strings.TrimSpace(proj.BlueprintYAML)
			}
		}
	}
	if blueprintYAML != "" {
		if bp, err := corebp.Parse([]byte(blueprintYAML)); err == nil {
			if sec := int(bp.TimeoutDuration().Seconds()); sec > 0 {
				return sec
			}
		}
	}
	return 3600
}

func (m *Module) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	artifacts, err := m.store.ListArtifacts(r.Context(), run.ID)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	envResp, previews := m.loadRunEnvAndPreviews(r.Context(), run.EnvironmentID, r)
	hub.WriteJSON(w, http.StatusOK, RunDetailResponse{
		Run:         run,
		Environment: envResp,
		Artifacts:   artifacts,
		Previews:    previews,
	})
}

func (m *Module) handleDeleteRun(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	destroyEnv := run.OwnsEnvironment
	if raw := strings.TrimSpace(r.URL.Query().Get("destroy_environment")); raw != "" {
		if parsed, pErr := strconv.ParseBool(raw); pErr == nil {
			destroyEnv = parsed
		}
	}

	doneCh := m.cancelProvisioningRun(run.ID)
	delWaitCtx, delWaitCancel := context.WithTimeout(r.Context(), 10*time.Second)
	waitProvisioningRunDoneCtx(delWaitCtx, doneCh)
	delWaitCancel()

	if env, gErr := m.hub.GetEnvironment(r.Context(), run.EnvironmentID); gErr == nil && env != nil {
		otherRunActive := false
		if active, aErr := m.store.GetActiveRunByEnvironment(r.Context(), env.ID); aErr == nil && active != nil && active.ID != run.ID {
			otherRunActive = true
		}
		if !otherRunActive && env.NodeID != "" && m.hub.NodeHub().IsNodeOnline(env.NodeID) {
			stopCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			_ = m.hub.NodeHub().CallNode(stopCtx, env.NodeID, autoproto.RPCNodeRunStop, autoproto.RunActionParams{
				RunID: run.ID,
				EnvID: env.ID,
				Force: true,
			}, nil)
			cancel()
		}
	}

	m.llmProxy.RevokeRun(run.ID)
	m.releaseRunLease(r.Context(), run.ID, run.EnvironmentID, true)

	if err := m.store.DeleteRun(r.Context(), run.ID); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if destroyEnv && run.EnvironmentID != "" {
		if dErr := m.hub.DestroyEnvironment(r.Context(), run.EnvironmentID, true); dErr != nil {
			log.Printf("[autonomous] best-effort destroy environment %s for deleted run %s failed: %v", run.EnvironmentID, run.ID, dErr)
		}
	}

	hub.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (m *Module) handleRunMessage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req runMessageRequest
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		msg = strings.TrimSpace(req.Reply)
	}
	if msg == "" {
		hub.WriteJSONError(w, http.StatusBadRequest, "message is required")
		return
	}

	ev, err := m.deliverMessageToRun(r.Context(), id, msg, strings.TrimSpace(req.RequestID), req.ForceAcquireLease)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if errors.Is(err, errRunTerminal) {
		hub.WriteJSONError(w, http.StatusConflict, err.Error())
		return
	}
	var conflict *l1store.LeaseConflictError
	if errors.As(err, &conflict) {
		cur := conflict.Current
		hub.WriteAPIError(w, http.StatusConflict, hub.APIErrorBody{
			Error: err.Error(),
			Code:  "environment_leased",
			Lease: &cur,
		})
		return
	}
	if err != nil {
		hub.WriteNodeRPCError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "event": ev})
}

func (m *Module) deliverMessageToRun(ctx context.Context, runID, msg, reqID string, forceAcquireLease bool) (*autostore.RunEvent, error) {
	run, err := m.store.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.State.IsTerminal() {
		return nil, fmt.Errorf("%w: run %s is %s", errRunTerminal, run.ID, run.State)
	}

	if (run.State == autoproto.RunStateProvisioning || run.State == autoproto.RunStateQueued) &&
		reqID == "" && run.PendingHumanRequestID == "" {
		ev, queued, qErr := m.enqueueProvisioningFollowupIfNotStarted(ctx, run.ID, run.EnvironmentID, msg)
		if qErr != nil {
			return nil, qErr
		}
		if queued {
			return ev, nil
		}
	}

	env, err := m.hub.GetEnvironment(ctx, run.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if env.NodeID == "" {
		return nil, fmt.Errorf("%w: environment has no assigned node", hub.ErrNodeOffline)
	}

	// SECURITY / CONCURRENCY: NEVER preempt another active autonomous run or
	// another unexpired exclusive lease (even when force_acquire_lease is set).
	if activeRun, aErr := m.store.GetActiveRunByEnvironment(ctx, env.ID); aErr == nil && activeRun != nil && activeRun.ID != run.ID {
		cur := env.Lease
		cur.ActiveSSHConnections = m.hub.ActiveStreamCount(env.ID)
		return nil, &l1store.LeaseConflictError{Current: cur}
	}
	leaseActive := env.Lease.ExpiresAt == nil || time.Now().UTC().Before(env.Lease.ExpiresAt.UTC())
	if leaseActive && env.Lease.Mode == l1store.LeaseModeExclusive && env.Lease.OwnerID != run.ID {
		cur := env.Lease
		cur.ActiveSSHConnections = m.hub.ActiveStreamCount(env.ID)
		return nil, &l1store.LeaseConflictError{Current: cur}
	}

	// Re-acquire exclusive autonomous lease if released while idle/ready_for_review.
	// Allow re-acquiring over the run's remembered shared prior lease (e.g. client/SSH)
	// or when force_acquire_lease is explicitly passed for a non-autonomous shared lease.
	forceLease := false
	prior, hasPrior := m.getPriorLease(run.ID)
	var capturedPrior *priorLeaseOwner
	if leaseActive && env.Lease.Mode == l1store.LeaseModeShared {
		if hasPrior && env.Lease.OwnerType == prior.ownerType && env.Lease.OwnerID == prior.ownerID {
			forceLease = true
		} else if forceAcquireLease && env.Lease.OwnerType != l1store.LeaseOwnerAutonomous {
			forceLease = true
			if !hasPrior && env.Lease.OwnerType != "" {
				capturedPrior = &priorLeaseOwner{
					ownerType: env.Lease.OwnerType,
					ownerID:   env.Lease.OwnerID,
				}
			}
		}
	}
	if _, lErr := m.hub.Store().AcquireEnvironmentLease(ctx, env.ID, l1store.LeaseModeExclusive, l1store.LeaseOwnerAutonomous, run.ID, defaultRunLeaseTTL, forceLease); lErr != nil {
		var conflict *l1store.LeaseConflictError
		if errors.As(lErr, &conflict) {
			conflict.Current.ActiveSSHConnections = m.hub.ActiveStreamCount(env.ID)
		}
		return nil, lErr
	}
	if capturedPrior != nil {
		m.setPriorLease(run.ID, *capturedPrior)
	}

	if run.TakeoverActive && m.activeRunVNCConnCount(run.ID) == 0 {
		m.clearRunTakeoverIfNoVNC(ctx, run.ID, "followup_turn", false)
		run.TakeoverActive = false
	}

	// Auto-resume hibernated environment transparently when a follow-up message arrives,
	// AND re-initialize Layer 2 runtime state via RPCNodeRunStart whenever the VM was
	// already resumed at Layer 1 (e.g. opening the Run/Browser view) without an L2
	// RPCNodeRunStart in the current VM boot cycle.
	switch env.State {
	case l1proto.EnvStateHibernated:
		if _, rErr := m.hub.ResumeEnvironment(ctx, env.ID, hub.ResumeEnvironmentRequest{WaitReady: true}); rErr != nil {
			m.releaseRunLease(ctx, run.ID, env.ID, false)
			return nil, rErr
		}
		env, err = m.hub.GetEnvironment(ctx, env.ID)
		if err != nil {
			m.releaseRunLease(ctx, run.ID, env.ID, false)
			return nil, err
		}
		return m.reinitAndStartRunWithPrompt(ctx, env, run, msg, "resumed_from_hibernation", true)

	case l1proto.EnvStateCreating, l1proto.EnvStateResuming, l1proto.EnvStateHibernating:
		env, err = m.waitForEnvironmentRunning(ctx, env.ID)
		if err != nil {
			m.releaseRunLease(ctx, run.ID, run.EnvironmentID, false)
			return nil, err
		}
		return m.reinitAndStartRunWithPrompt(ctx, env, run, msg, "resumed_from_hibernation", true)

	case l1proto.EnvStateRunning:
		if m.needsRunStartOnRunningEnv(ctx, env, run) {
			return m.reinitAndStartRunWithPrompt(ctx, env, run, msg, "resumed_from_hibernation", false)
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, runNodeCallTimeout)
	defer cancel()

	// Recovery guard for Antigravity runs whose PendingHumanRequestID was previously
	// clobbered in SQLite while an unanswered auth_login human_request remains active.
	autoRestoredPendingReq := false
	prevRunState := run.State
	if isAgyCLIAdapterName(run.CLIAdapter) && reqID == "" && run.PendingHumanRequestID == "" {
		if unansweredReqID := m.findUnansweredAuthLoginRequestID(ctx, run.ID); unansweredReqID != "" {
			if uErr := m.store.UpdateRunState(ctx, run.ID, autoproto.RunStateNeedsHuman, unansweredReqID); uErr == nil {
				autoRestoredPendingReq = true
				run.State = autoproto.RunStateNeedsHuman
				run.PendingHumanRequestID = unansweredReqID
				if updated, gErr := m.store.GetRun(ctx, run.ID); gErr == nil {
					m.broker.PublishRun(updated)
				}
			}
		}
	}

	if reqID != "" || run.PendingHumanRequestID != "" {
		targetReqID := reqID
		if targetReqID == "" {
			targetReqID = run.PendingHumanRequestID
		}
		replyErr := m.hub.NodeHub().CallNode(callCtx, env.NodeID, autoproto.RPCNodeRunHumanReply, autoproto.RunHumanReplyParams{
			RunID:     run.ID,
			EnvID:     env.ID,
			RequestID: targetReqID,
			Reply:     msg,
		}, nil)
		if replyErr == nil {
			return m.finalizeHumanReply(ctx, env.ID, run.ID, targetReqID, msg)
		}
		if autoRestoredPendingReq && strings.Contains(strings.ToLower(replyErr.Error()), "no pending human request") {
			_ = m.store.UpdateRunState(ctx, run.ID, prevRunState, "")
			run.State = prevRunState
			run.PendingHumanRequestID = ""
			if updated, gErr := m.store.GetRun(ctx, run.ID); gErr == nil {
				m.broker.PublishRun(updated)
			}
		} else {
			return nil, replyErr
		}
	}

	stateSeqBefore := m.latestRunStateEventSeq(ctx, run.ID)
	if err := m.hub.NodeHub().CallNode(callCtx, env.NodeID, autoproto.RPCNodeRunSendMessage, autoproto.RunMessageParams{
		RunID:      run.ID,
		EnvID:      env.ID,
		CLIAdapter: run.CLIAdapter,
		Message:    msg,
	}, nil); err != nil {
		if isAgyLoginInProgressErr(err) {
			if !isAgyCLIAdapterName(run.CLIAdapter) {
				// Self-healing fallback for non-Antigravity runs on v0.4.3+ nodes where
				// an uninitialized post-resume VM fell back to blueprint default_cli=antigravity:
				// RPCNodeRunStart cancels the stray agy login, restores ClaudeAuth/LLMProxy/Env,
				// and runs the configured CLIAdapter with Prompt=msg.
				return m.reinitAndStartRunWithPrompt(ctx, env, run, msg, "reinitialized_cli_adapter", false)
			}
			// Antigravity run with missing PendingHumanRequestID in SQLite: restore
			// needs_human + latest auth_login request ID so <AuthLoginCard> surfaces cleanly.
			restoredReqID := m.findLatestAuthLoginRequestID(ctx, run.ID)
			if uErr := m.store.UpdateRunState(ctx, run.ID, autoproto.RunStateNeedsHuman, restoredReqID); uErr == nil {
				if updated, gErr := m.store.GetRun(ctx, run.ID); gErr == nil {
					m.broker.PublishRun(updated)
				}
			}
			if isAuthLoginControlReply(msg) {
				replyCtx, replyCancel := context.WithTimeout(ctx, runNodeCallTimeout)
				defer replyCancel()
				if rErr := m.hub.NodeHub().CallNode(replyCtx, env.NodeID, autoproto.RPCNodeRunHumanReply, autoproto.RunHumanReplyParams{
					RunID:     run.ID,
					EnvID:     env.ID,
					RequestID: restoredReqID,
					Reply:     msg,
				}, nil); rErr == nil {
					return m.finalizeHumanReply(ctx, env.ID, run.ID, restoredReqID, msg)
				}
			}
		}
		return nil, err
	}

	stateSeqAfter := m.latestRunStateEventSeq(ctx, run.ID)
	if cur, gErr := m.store.GetRun(ctx, run.ID); gErr == nil && cur != nil {
		if stateSeqAfter == stateSeqBefore &&
			cur.PendingHumanRequestID == "" &&
			cur.State != autoproto.RunStateNeedsHuman &&
			!cur.State.IsTerminal() &&
			cur.State != autoproto.RunStateRunning {
			if uErr := m.store.UpdateRunState(ctx, run.ID, autoproto.RunStateRunning, ""); uErr == nil {
				if updated, gErr2 := m.store.GetRun(ctx, run.ID); gErr2 == nil {
					m.broker.PublishRun(updated)
				}
			}
		} else if stateSeqAfter > stateSeqBefore || cur.State != run.State || cur.PendingHumanRequestID != run.PendingHumanRequestID {
			m.broker.PublishRun(cur)
		}
	}

	m.hub.TouchEnvironmentActivity(env.ID)
	evPayload, _ := json.Marshal(map[string]any{"message": msg})
	ev, err := m.store.AppendRunEvent(ctx, run.ID, autoproto.EventUserMessage, evPayload)
	if err != nil {
		return nil, err
	}
	m.broker.PublishEvent(run.ID, ev)
	return ev, nil
}

func (m *Module) finalizeHumanReply(ctx context.Context, envID, runID, reqID, msg string) (*autostore.RunEvent, error) {
	evPayload := m.buildHumanReplyEventPayload(ctx, runID, reqID, msg)
	ev, err := m.store.AppendRunEvent(ctx, runID, autoproto.EventHumanReply, evPayload)
	if err != nil {
		return nil, err
	}
	m.broker.PublishEvent(runID, ev)
	m.hub.TouchEnvironmentActivity(envID)

	if cur, gErr := m.store.GetRun(ctx, runID); gErr == nil && cur != nil {
		if (reqID != "" && cur.PendingHumanRequestID == reqID) || (cur.PendingHumanRequestID == "" && cur.State == autoproto.RunStateNeedsHuman) {
			nextState := cur.State
			if nextState == autoproto.RunStateNeedsHuman {
				nextState = autoproto.RunStateRunning
			}
			if uErr := m.store.UpdateRunState(ctx, runID, nextState, ""); uErr == nil {
				if updated, gErr2 := m.store.GetRun(ctx, runID); gErr2 == nil {
					m.broker.PublishRun(updated)
				}
			}
		} else {
			m.broker.PublishRun(cur)
		}
	}
	return ev, nil
}

func (m *Module) reinitAndStartRunWithPrompt(
	ctx context.Context,
	env *l1store.Environment,
	run *autostore.AgentRun,
	msg string,
	stateReason string,
	releaseLeaseOnErr bool,
) (*autostore.RunEvent, error) {
	if run != nil && run.TakeoverActive && m.activeRunVNCConnCount(run.ID) == 0 {
		m.clearRunTakeoverIfNoVNC(ctx, run.ID, "followup_turn", false)
		run.TakeoverActive = false
	}
	canonicalAdapter := canonicalCLIAdapter(run.CLIAdapter)
	runEnv, _ := m.hub.Vault().EnvSecrets(ctx, env.ProjectID)
	if runEnv == nil {
		runEnv = map[string]string{}
	}
	opts := m.getRunRuntimeOpts(run.ID)
	for k, v := range opts.extraEnv {
		if strings.TrimSpace(k) != "" {
			runEnv[k] = v
		}
	}
	if prSpec, ok := m.resolveRunPRHeadSpec(env, run); ok {
		if err := m.ensurePRHeadCheckedOut(ctx, env, prSpec.repoURL, prSpec.branch, prSpec.fetchRef, prSpec.headRepoURL, prSpec.headSHA); err != nil {
			if releaseLeaseOnErr {
				m.releaseRunLease(ctx, run.ID, env.ID, false)
			}
			return nil, err
		}
	}
	m.injectRunGitIdentityEnv(ctx, firstNonEmpty(strings.TrimSpace(run.ProjectID), strings.TrimSpace(env.ProjectID)), run.OwnsEnvironment, runEnv)
	llmCfg := m.buildLLMProxyConfig(ctx, run.ID, env.ID, env.ProjectID, canonicalAdapter, run.BudgetUSD, runEnv, opts.forceLLMProxy)
	timeoutSec := opts.timeoutSec
	if timeoutSec <= 0 {
		timeoutSec = m.resolveRunTimeoutSec(ctx, env)
	}

	existingEvents, _ := m.store.ListRunEvents(ctx, run.ID, 0)
	startPrompt := buildResumedRunPrompt(run, existingEvents, msg)

	stateSeqBefore := m.latestRunStateEventSeq(ctx, run.ID)
	bootSeq, _, _, _ := m.inspectEnvBootHistory(ctx, env)
	m.beginEnvRunStart(env.ID, run.ID, bootSeq, canonicalAdapter)

	startCtx, startCancel := context.WithTimeout(ctx, runStartTimeout)
	defer startCancel()
	callErr := m.hub.NodeHub().CallNode(startCtx, env.NodeID, autoproto.RPCNodeRunStart, autoproto.RunStartParams{
		RunID:      run.ID,
		EnvID:      env.ID,
		CLIAdapter: canonicalAdapter,
		Prompt:     startPrompt,
		TimeoutSec: timeoutSec,
		Env:        runEnv,
		LLMProxy:   llmCfg,
	}, nil)
	m.clearEnvRunStarting(env.ID, run.ID)
	if callErr != nil {
		tokens := make([]string, 0, len(runEnv)+1)
		if llmCfg != nil && llmCfg.Token != "" {
			tokens = append(tokens, llmCfg.Token)
		}
		for k, v := range runEnv {
			if hub.IsGitIdentityEnvKey(k) {
				continue
			}
			if len(v) >= 8 {
				tokens = append(tokens, v)
			}
		}
		if releaseLeaseOnErr {
			m.releaseRunLease(ctx, run.ID, env.ID, false)
		}
		return nil, errors.New(sanitize.RedactTokens(callErr.Error(), tokens...))
	}

	if freshBootSeq, _, _, _ := m.inspectEnvBootHistory(ctx, env); freshBootSeq > 0 {
		bootSeq = freshBootSeq
	}
	m.markEnvRunInitialized(env.ID, run.ID, bootSeq, canonicalAdapter)

	stateSeqAfter := m.latestRunStateEventSeq(ctx, run.ID)
	if cur, gErr := m.store.GetRun(ctx, run.ID); gErr == nil && cur != nil {
		if stateSeqAfter == stateSeqBefore &&
			cur.PendingHumanRequestID == "" &&
			cur.State != autoproto.RunStateNeedsHuman &&
			!cur.State.IsTerminal() &&
			cur.State != autoproto.RunStateRunning {
			if uErr := m.store.UpdateRunState(ctx, run.ID, autoproto.RunStateRunning, ""); uErr == nil {
				payloadMap := map[string]any{
					"state":       autoproto.RunStateRunning,
					"reason":      stateReason,
					"cli_adapter": canonicalAdapter,
				}
				if bootSeq > 0 {
					payloadMap["env_boot_seq"] = bootSeq
				}
				statePayload, _ := json.Marshal(payloadMap)
				if stEv, aErr := m.store.AppendRunEvent(ctx, run.ID, autoproto.EventStateChange, statePayload); aErr == nil {
					m.broker.PublishEvent(run.ID, stEv)
				}
				if updated, gErr2 := m.store.GetRun(ctx, run.ID); gErr2 == nil {
					m.broker.PublishRun(updated)
				}
			}
		} else {
			m.broker.PublishRun(cur)
			if stateSeqAfter == stateSeqBefore && cur.State == autoproto.RunStateRunning && cur.PendingHumanRequestID == "" {
				payloadMap := map[string]any{
					"state":       autoproto.RunStateRunning,
					"reason":      stateReason,
					"cli_adapter": canonicalAdapter,
				}
				if bootSeq > 0 {
					payloadMap["env_boot_seq"] = bootSeq
				}
				statePayload, _ := json.Marshal(payloadMap)
				if stEv, aErr := m.store.AppendRunEvent(ctx, run.ID, autoproto.EventStateChange, statePayload); aErr == nil {
					m.broker.PublishEvent(run.ID, stEv)
				}
			}
		}
	}

	m.hub.TouchEnvironmentActivity(env.ID)
	userPayload := map[string]any{
		"message":     msg,
		"cli_adapter": canonicalAdapter,
	}
	if bootSeq > 0 {
		userPayload["env_boot_seq"] = bootSeq
	}
	evPayload, _ := json.Marshal(userPayload)
	ev, err := m.store.AppendRunEvent(ctx, run.ID, autoproto.EventUserMessage, evPayload)
	if err != nil {
		return nil, err
	}
	m.broker.PublishEvent(run.ID, ev)
	return ev, nil
}

const (
	maxResumedPromptTotalRunes      = 16000
	maxResumedGoalRunes             = 3000
	defaultResumedConversationRunes = 11000
	minResumedConversationRunes     = 2500
	maxResumedTurnEntryRunes        = 2800
	maxResumedToolBurstRunes        = 500
)

func truncatePromptRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	const suffix = " … [truncated]"
	suffixLen := utf8.RuneCountInString(suffix)
	runes := []rune(s)
	if maxRunes <= suffixLen {
		return string(runes[:maxRunes])
	}
	return strings.TrimRight(string(runes[:maxRunes-suffixLen]), " \t") + suffix
}

func summarizeToolCallForContinuity(raw json.RawMessage) string {
	var p struct {
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return ""
	}
	var inMap map[string]any
	if len(p.Input) > 0 && json.Unmarshal(p.Input, &inMap) == nil {
		for _, key := range []string{"command", "cmd", "file_path", "path", "Path", "TargetFile", "url", "query"} {
			if v, ok := inMap[key].(string); ok && strings.TrimSpace(v) != "" {
				clean := strings.Join(strings.Fields(v), " ")
				return fmt.Sprintf("%s(%s)", name, truncatePromptRunes(clean, 140))
			}
		}
	}
	return truncatePromptRunes(name, 80)
}

// buildResumedRunPrompt constructs a clean, token-bounded (~16,000 chars max)
// Session Continuity Prompt whenever RPCNodeRunStart re-initializes an existing
// AgentRun after VM hibernate/resume or CLI adapter re-init.
func buildResumedRunPrompt(run *autostore.AgentRun, events []autostore.RunEvent, msg string) string {
	hasPriorTurns := false
	for _, ev := range events {
		switch ev.Type {
		case autoproto.EventAssistantMessage, autoproto.EventUserMessage, autoproto.EventToolCall:
			hasPriorTurns = true
		}
		if hasPriorTurns {
			break
		}
	}

	origTitle := ""
	origPrompt := ""
	if run != nil {
		origTitle = strings.TrimSpace(run.Title)
		origPrompt = strings.TrimSpace(run.Prompt)
	}
	trimmedMsg := strings.TrimSpace(msg)

	if !hasPriorTurns {
		if origPrompt != "" && origPrompt != trimmedMsg {
			if trimmedMsg == "" {
				return origPrompt
			}
			return origPrompt + "\n\nFollow-up instruction from user:\n" + msg
		}
		return msg
	}

	var entries []string
	var pendingTools []string
	flushPendingTools := func() {
		if len(pendingTools) == 0 {
			return
		}
		total := len(pendingTools)
		show := pendingTools
		prefix := ""
		if total > 5 {
			show = pendingTools[total-5:]
			prefix = fmt.Sprintf("(%d earlier tool calls) -> ", total-5)
		}
		joined := prefix + strings.Join(show, "; ")
		entries = append(entries, "[Actions]: "+truncatePromptRunes(joined, maxResumedToolBurstRunes))
		pendingTools = nil
	}

	for _, ev := range events {
		switch ev.Type {
		case autoproto.EventToolCall:
			if summary := summarizeToolCallForContinuity(ev.Payload); summary != "" {
				pendingTools = append(pendingTools, summary)
			}
		case autoproto.EventUserMessage:
			var p struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && strings.TrimSpace(p.Message) != "" {
				flushPendingTools()
				entries = append(entries, "[User]: "+truncatePromptRunes(strings.TrimSpace(p.Message), maxResumedTurnEntryRunes))
			}
		case autoproto.EventAssistantMessage:
			var p struct {
				Text    string `json:"text"`
				Message string `json:"message"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				text := strings.TrimSpace(p.Text)
				if text == "" {
					text = strings.TrimSpace(p.Message)
				}
				if text != "" {
					flushPendingTools()
					entries = append(entries, "[Assistant]: "+truncatePromptRunes(text, maxResumedTurnEntryRunes))
				}
			}
		case autoproto.EventProgress:
			if isAuthProgressEvent(ev.Payload) {
				continue
			}
			var p struct {
				Phase   string `json:"phase"`
				Summary string `json:"summary"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && strings.TrimSpace(p.Summary) != "" {
				flushPendingTools()
				phase := strings.TrimSpace(p.Phase)
				if phase != "" {
					entries = append(entries, fmt.Sprintf("[Progress (%s)]: %s", phase, truncatePromptRunes(strings.TrimSpace(p.Summary), 400)))
				} else {
					entries = append(entries, "[Progress]: "+truncatePromptRunes(strings.TrimSpace(p.Summary), 400))
				}
			}
		case autoproto.EventHumanRequest:
			var p struct {
				Kind     string `json:"kind"`
				Question string `json:"question"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Kind != "auth_login" && strings.TrimSpace(p.Question) != "" {
				flushPendingTools()
				entries = append(entries, "[Agent Question]: "+truncatePromptRunes(strings.TrimSpace(p.Question), 600))
			}
		case autoproto.EventHumanReply:
			var p struct {
				Kind     string `json:"kind"`
				Redacted bool   `json:"redacted"`
				Reply    string `json:"reply"`
				Message  string `json:"message"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && !p.Redacted && p.Kind != "auth_login" {
				rep := strings.TrimSpace(p.Reply)
				if rep == "" {
					rep = strings.TrimSpace(p.Message)
				}
				if rep != "" && !strings.Contains(strings.ToLower(rep), "(redacted)") {
					flushPendingTools()
					entries = append(entries, "[User Reply]: "+truncatePromptRunes(rep, 1500))
				}
			}
		}
	}
	flushPendingTools()

	header := "[OPEN LITCHI SESSION CONTINUITY — RESUMED AGENT RUN]\n" +
		"You are resuming an ongoing Open Litchi Agent Run in the same /workspace directory after a VM resume or CLI session restart.\n" +
		"The filesystem state, branches, and git commits from earlier turns are already present in /workspace (run `git status` / `git log -n 5` if helpful to verify current workspace state).\n" +
		"Use the original run goal and prior conversation transcript below for continuity, and respond directly to the Current User Message at the end without redoing already-completed work."

	var goalBuilder strings.Builder
	goalBuilder.WriteString("## Original Run Goal\n")
	if origTitle != "" {
		goalBuilder.WriteString("Title: ")
		goalBuilder.WriteString(truncatePromptRunes(origTitle, 240))
		goalBuilder.WriteString("\n")
	}
	if origPrompt != "" {
		goalBuilder.WriteString(truncatePromptRunes(origPrompt, maxResumedGoalRunes))
	} else {
		goalBuilder.WriteString("(none)")
	}
	goalSection := goalBuilder.String()

	currentSectionHeader := "## Current User Message (respond to this now)\n"
	msgRunes := utf8.RuneCountInString(msg)
	fixedOverhead := utf8.RuneCountInString(header) + utf8.RuneCountInString(goalSection) + utf8.RuneCountInString(currentSectionHeader) + 64

	convBudget := defaultResumedConversationRunes
	if avail := maxResumedPromptTotalRunes - fixedOverhead - msgRunes; avail < convBudget {
		convBudget = avail
	}
	if convBudget < minResumedConversationRunes {
		convBudget = minResumedConversationRunes
	}

	transcript := formatBoundedTranscriptEntries(entries, convBudget)
	var out strings.Builder
	out.WriteString(header)
	out.WriteString("\n\n")
	out.WriteString(goalSection)
	if transcript != "" {
		out.WriteString("\n\n## Prior Conversation & Key Actions\n")
		out.WriteString(transcript)
	}
	out.WriteString("\n\n")
	out.WriteString(currentSectionHeader)
	maxMsgBudget := maxResumedPromptTotalRunes - utf8.RuneCountInString(out.String())
	if maxMsgBudget < 1000 {
		maxMsgBudget = 1000
	}
	out.WriteString(truncatePromptRunes(msg, maxMsgBudget))
	return out.String()
}

func formatBoundedTranscriptEntries(entries []string, maxRunes int) string {
	if len(entries) == 0 || maxRunes <= 0 {
		return ""
	}
	totalRunes := 0
	for i, e := range entries {
		if i > 0 {
			totalRunes += 2
		}
		totalRunes += utf8.RuneCountInString(e)
	}
	if totalRunes <= maxRunes {
		return strings.Join(entries, "\n\n")
	}

	const marker = "[... earlier middle turns trimmed for context window ...]"
	markerRunes := utf8.RuneCountInString(marker) + 4

	// Always prioritize preserving the most recent user/assistant exchanges (~88% of budget),
	// while keeping the earliest entry (~12% of budget) when space permits so oldest middle is trimmed.
	tailBudget := maxRunes - markerRunes
	headBudget := 0
	if tailBudget > 1600 {
		headBudget = tailBudget / 8
		if headBudget > 1200 {
			headBudget = 1200
		}
		tailBudget -= headBudget
	}

	var tail []string
	usedTail := 0
	lastTailIdx := len(entries)
	for i := len(entries) - 1; i >= 0; i-- {
		cost := utf8.RuneCountInString(entries[i])
		if len(tail) > 0 {
			cost += 2
		}
		if usedTail+cost > tailBudget {
			if len(tail) == 0 {
				tail = append(tail, truncatePromptRunes(entries[i], tailBudget))
				lastTailIdx = i
			}
			break
		}
		tail = append(tail, entries[i])
		usedTail += cost
		lastTailIdx = i
	}
	for l, r := 0, len(tail)-1; l < r; l, r = l+1, r-1 {
		tail[l], tail[r] = tail[r], tail[l]
	}

	var head []string
	usedHead := 0
	for i := 0; i < lastTailIdx && headBudget > 0; i++ {
		cost := utf8.RuneCountInString(entries[i])
		if len(head) > 0 {
			cost += 2
		}
		if usedHead+cost > headBudget {
			break
		}
		head = append(head, entries[i])
		usedHead += cost
	}

	var parts []string
	if len(head) > 0 {
		parts = append(parts, head...)
	}
	if len(head)+len(tail) < len(entries) {
		parts = append(parts, fmt.Sprintf("[... %d earlier turn items omitted for brevity ...]", len(entries)-len(head)-len(tail)))
	}
	parts = append(parts, tail...)
	return strings.Join(parts, "\n\n")
}

func isAgyCLIAdapterName(adapter string) bool {
	switch strings.ToLower(strings.TrimSpace(adapter)) {
	case "antigravity", "agy":
		return true
	default:
		return false
	}
}

func isAgyLoginInProgressErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "google antigravity login is in progress")
}

func isAuthLoginControlReply(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	lower := strings.ToLower(trimmed)
	switch lower {
	case "retry", "new link", "generate new link", "novo link", "gerar novo link", "cancel", "cancelar":
		return true
	}
	if strings.HasPrefix(lower, "http://localhost") || strings.HasPrefix(lower, "https://localhost") || strings.HasPrefix(lower, "http://127.0.0.1") {
		return true
	}
	if strings.HasPrefix(trimmed, "4/") && !strings.ContainsAny(trimmed, " \t\r\n") {
		return true
	}
	return false
}

func (m *Module) inspectEnvBootHistory(ctx context.Context, env *l1store.Environment) (latestRunningSeq int64, latestRunningAt time.Time, latestRunningReason string, sawHibernated bool) {
	if env == nil || m == nil || m.hub == nil {
		return 0, time.Time{}, "", false
	}
	events, err := m.hub.Store().ListEnvironmentEvents(ctx, env.ID, 0)
	if err != nil {
		return 0, time.Time{}, "", false
	}
	for _, ev := range events {
		if ev.Type != l1proto.EnvEventStateChange {
			continue
		}
		var payload struct {
			State  l1proto.EnvState `json:"state"`
			Reason string           `json:"reason"`
		}
		if json.Unmarshal(ev.Payload, &payload) != nil {
			continue
		}
		switch payload.State {
		case l1proto.EnvStateHibernating, l1proto.EnvStateHibernated, l1proto.EnvStateResuming:
			sawHibernated = true
		case l1proto.EnvStateRunning:
			latestRunningSeq = ev.Seq
			latestRunningAt = ev.CreatedAt.UTC()
			latestRunningReason = strings.TrimSpace(payload.Reason)
		}
	}
	return latestRunningSeq, latestRunningAt, latestRunningReason, sawHibernated
}

func detectAdapterInitFromLogPayload(raw json.RawMessage) string {
	var p struct {
		Subtype        string `json:"subtype"`
		CLIAdapter     string `json:"cli_adapter"`
		ConversationID string `json:"conversation_id"`
		ThreadID       string `json:"thread_id"`
		SessionIDCamel string `json:"sessionID"`
		SessionIDSnake string `json:"session_id"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	if strings.TrimSpace(p.CLIAdapter) != "" {
		return canonicalCLIAdapter(p.CLIAdapter)
	}
	if strings.TrimSpace(p.ConversationID) != "" {
		return "antigravity"
	}
	if strings.TrimSpace(p.ThreadID) != "" {
		return "codex"
	}
	if strings.TrimSpace(p.SessionIDCamel) != "" {
		return "opencode"
	}
	if strings.TrimSpace(p.Subtype) == "init" && strings.TrimSpace(p.SessionIDSnake) != "" {
		return "claude-code"
	}
	return ""
}

func isAuthProgressEvent(raw json.RawMessage) bool {
	var p struct {
		Phase   string `json:"phase"`
		Summary string `json:"summary"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(p.Phase), "auth") {
		return true
	}
	lower := strings.ToLower(p.Summary)
	return strings.Contains(lower, "sign-in link expired") ||
		strings.Contains(lower, "antigravity sign-in") ||
		strings.Contains(lower, "authentication expired")
}

func isAuthOrExpiredStateReason(reason string) bool {
	lower := strings.ToLower(strings.TrimSpace(reason))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "sign-in") ||
		strings.Contains(lower, "signin") ||
		strings.Contains(lower, "auth") ||
		strings.Contains(lower, "oauth") ||
		strings.Contains(lower, "login") ||
		strings.Contains(lower, "expired")
}

func (m *Module) needsRunStartOnRunningEnv(ctx context.Context, env *l1store.Environment, run *autostore.AgentRun) bool {
	if env == nil || run == nil {
		return false
	}
	wantAdapter := canonicalCLIAdapter(run.CLIAdapter)
	curBootSeq, bootAt, bootReason, sawHibernated := m.inspectEnvBootHistory(ctx, env)

	events, err := m.store.ListRunEvents(ctx, run.ID, 0)
	if err != nil {
		if m.isEnvRunInitialized(env.ID, run.ID, curBootSeq, wantAdapter) {
			return false
		}
		return m.isEnvFlaggedForReinit(env.ID)
	}

	var (
		lastRunExecAt         time.Time
		lastCheckpointBootSeq int64
		lastCheckpointAdapter string
		lastCheckpointSeq     int64
		hasMatchingCheckpoint bool
		latestBootInitAdapter string
		latestBootInitSeq     int64
	)
	for _, ev := range events {
		evAt := ev.CreatedAt.UTC()
		switch ev.Type {
		case autoproto.EventLog:
			if bootAt.IsZero() || !evAt.Before(bootAt) {
				if gotAdapter := detectAdapterInitFromLogPayload(ev.Payload); gotAdapter != "" {
					latestBootInitAdapter = gotAdapter
					latestBootInitSeq = ev.Seq
					if gotAdapter == wantAdapter {
						lastRunExecAt = evAt
					}
				}
			}
		case autoproto.EventAssistantMessage,
			autoproto.EventToolCall,
			autoproto.EventToolResult,
			autoproto.EventPlan:
			lastRunExecAt = evAt
		case autoproto.EventProgress:
			if !isAuthProgressEvent(ev.Payload) {
				lastRunExecAt = evAt
			}
		case autoproto.EventUserMessage:
			var payload struct {
				EnvBootSeq int64  `json:"env_boot_seq"`
				CLIAdapter string `json:"cli_adapter"`
			}
			if json.Unmarshal(ev.Payload, &payload) == nil && payload.EnvBootSeq > 0 {
				lastCheckpointBootSeq = payload.EnvBootSeq
				if strings.TrimSpace(payload.CLIAdapter) != "" {
					lastCheckpointAdapter = canonicalCLIAdapter(payload.CLIAdapter)
				} else {
					lastCheckpointAdapter = ""
				}
				lastCheckpointSeq = ev.Seq
				if curBootSeq > 0 && payload.EnvBootSeq == curBootSeq &&
					(lastCheckpointAdapter == "" || lastCheckpointAdapter == wantAdapter) {
					hasMatchingCheckpoint = true
				}
			}
		case autoproto.EventStateChange:
			var payload struct {
				State      autoproto.RunState `json:"state"`
				Reason     string             `json:"reason"`
				EnvBootSeq int64              `json:"env_boot_seq"`
				CLIAdapter string             `json:"cli_adapter"`
			}
			if json.Unmarshal(ev.Payload, &payload) == nil {
				if payload.EnvBootSeq > 0 && payload.State != autoproto.RunStateFailed && payload.State != autoproto.RunStateCancelled {
					lastCheckpointBootSeq = payload.EnvBootSeq
					if strings.TrimSpace(payload.CLIAdapter) != "" {
						lastCheckpointAdapter = canonicalCLIAdapter(payload.CLIAdapter)
					} else {
						lastCheckpointAdapter = ""
					}
					lastCheckpointSeq = ev.Seq
					if curBootSeq > 0 && payload.EnvBootSeq == curBootSeq &&
						(lastCheckpointAdapter == "" || lastCheckpointAdapter == wantAdapter) {
						hasMatchingCheckpoint = true
					}
				}
				if !isAuthOrExpiredStateReason(payload.Reason) {
					switch payload.State {
					case autoproto.RunStateRunning, autoproto.RunStateVerifying, autoproto.RunStateReadyForReview:
						lastRunExecAt = evAt
					}
				}
			}
		}
	}

	// If the latest adapter init log in the current boot (>= bootAt) came from a
	// different adapter than canonicalCLIAdapter(run.CLIAdapter), and has not been
	// superseded by a newer explicit checkpoint for wantAdapter in curBootSeq,
	// we MUST dispatch RPCNodeRunStart to heal the adapter mismatch!
	if latestBootInitAdapter != "" && latestBootInitAdapter != wantAdapter {
		supersededByExplicitReinit := lastCheckpointSeq > latestBootInitSeq &&
			(curBootSeq == 0 || lastCheckpointBootSeq == curBootSeq) &&
			lastCheckpointAdapter == wantAdapter
		if !supersededByExplicitReinit {
			return true
		}
	}

	if m.isEnvRunInitialized(env.ID, run.ID, curBootSeq, wantAdapter) {
		return false
	}
	if m.isEnvFlaggedForReinit(env.ID) {
		return true
	}

	if curBootSeq > 0 {
		checkpointMatchesNow := lastCheckpointBootSeq == curBootSeq &&
			(lastCheckpointAdapter == "" || lastCheckpointAdapter == wantAdapter) &&
			hasMatchingCheckpoint
		initLogMatchesNow := latestBootInitAdapter == wantAdapter
		if !checkpointMatchesNow && !initLogMatchesNow {
			return true
		}
		return false
	}

	if !bootAt.IsZero() {
		if lastRunExecAt.IsZero() {
			if strings.EqualFold(bootReason, "resumed") || sawHibernated {
				return true
			}
			if !run.CreatedAt.IsZero() && bootAt.After(run.CreatedAt.UTC()) {
				return true
			}
			return false
		}
		if bootAt.After(lastRunExecAt) {
			return true
		}
		if (strings.EqualFold(bootReason, "resumed") || sawHibernated) && !lastRunExecAt.After(bootAt) && lastCheckpointBootSeq == 0 {
			return true
		}
		return false
	}
	if env.StartedAt != nil && !lastRunExecAt.IsZero() && env.StartedAt.UTC().After(lastRunExecAt) {
		return true
	}
	return false
}

func (m *Module) latestRunStateEventSeq(ctx context.Context, runID string) int64 {
	events, err := m.store.ListRunEvents(ctx, runID, 0)
	if err != nil {
		return 0
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == autoproto.EventStateChange {
			return events[i].Seq
		}
	}
	return 0
}

func (m *Module) findLatestAuthLoginRequestID(ctx context.Context, runID string) string {
	events, err := m.store.ListRunEvents(ctx, runID, 0)
	if err != nil {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type != autoproto.EventHumanRequest {
			continue
		}
		var payload struct {
			RequestID string `json:"request_id"`
			Kind      string `json:"kind"`
		}
		if json.Unmarshal(ev.Payload, &payload) == nil && payload.Kind == "auth_login" && strings.TrimSpace(payload.RequestID) != "" {
			return strings.TrimSpace(payload.RequestID)
		}
	}
	return ""
}

func (m *Module) findUnansweredAuthLoginRequestID(ctx context.Context, runID string) string {
	events, err := m.store.ListRunEvents(ctx, runID, 0)
	if err != nil || len(events) == 0 {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		switch ev.Type {
		case autoproto.EventHumanRequest:
			var payload struct {
				RequestID string `json:"request_id"`
				Kind      string `json:"kind"`
			}
			if json.Unmarshal(ev.Payload, &payload) == nil && payload.Kind == "auth_login" && strings.TrimSpace(payload.RequestID) != "" {
				return strings.TrimSpace(payload.RequestID)
			}
			return ""
		case autoproto.EventHumanReply,
			autoproto.EventAssistantMessage,
			autoproto.EventToolCall,
			autoproto.EventToolResult,
			autoproto.EventPlan,
			autoproto.EventProgress:
			return ""
		case autoproto.EventStateChange:
			var payload struct {
				State  autoproto.RunState `json:"state"`
				Reason string             `json:"reason"`
			}
			if json.Unmarshal(ev.Payload, &payload) == nil {
				switch payload.State {
				case autoproto.RunStateReadyForReview,
					autoproto.RunStateCompleted,
					autoproto.RunStateFailed,
					autoproto.RunStateCancelled,
					autoproto.RunStateVerifying:
					return ""
				case autoproto.RunStateRunning:
					switch strings.TrimSpace(payload.Reason) {
					case "human replied", "agent starting", "processing follow-up message":
						return ""
					}
				}
			}
		}
	}
	return ""
}

func (m *Module) isAuthLoginHumanRequest(ctx context.Context, runID, reqID string) bool {
	if strings.HasPrefix(reqID, agyAuthReqPrefix) {
		return true
	}
	if reqID == "" {
		return false
	}
	events, err := m.store.ListRunEvents(ctx, runID, 0)
	if err != nil {
		return false
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type != autoproto.EventHumanRequest {
			continue
		}
		var payload struct {
			RequestID string `json:"request_id"`
			Kind      string `json:"kind"`
		}
		if json.Unmarshal(ev.Payload, &payload) == nil && payload.RequestID == reqID {
			return payload.Kind == "auth_login"
		}
	}
	return false
}

func (m *Module) buildHumanReplyEventPayload(ctx context.Context, runID, reqID, msg string) json.RawMessage {
	if m.isAuthLoginHumanRequest(ctx, runID, reqID) {
		switch strings.ToLower(strings.TrimSpace(msg)) {
		case "retry", "new link", "generate new link", "novo link", "gerar novo link":
			b, _ := json.Marshal(map[string]any{
				"request_id": reqID,
				"reply":      "Requested a new sign-in link",
				"message":    "Requested a new sign-in link",
				"kind":       "auth_login",
			})
			return b
		case "cancel", "cancelar":
			b, _ := json.Marshal(map[string]any{
				"request_id": reqID,
				"reply":      "Cancelled Antigravity sign-in",
				"message":    "Cancelled Antigravity sign-in",
				"kind":       "auth_login",
			})
			return b
		default:
			b, _ := json.Marshal(map[string]any{
				"request_id": reqID,
				"reply":      "Authorization code submitted (redacted)",
				"message":    "Authorization code submitted (redacted)",
				"redacted":   true,
				"kind":       "auth_login",
			})
			return b
		}
	}
	b, _ := json.Marshal(map[string]any{
		"request_id": reqID,
		"reply":      msg,
		"message":    msg,
	})
	return b
}

func (m *Module) handleRunTakeover(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req runTakeoverRequest
	if err := hub.DecodeJSON(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	env, err := m.hub.GetEnvironment(r.Context(), run.EnvironmentID)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if env.NodeID == "" {
		hub.WriteJSONError(w, http.StatusServiceUnavailable, "environment has no assigned node")
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), runNodeCallTimeout)
	defer cancel()

	if err := m.hub.NodeHub().CallNode(callCtx, env.NodeID, autoproto.RPCNodeRunTakeover, autoproto.RunTakeoverParams{
		RunID:  run.ID,
		EnvID:  env.ID,
		Active: req.Active,
	}, nil); err != nil {
		hub.WriteNodeRPCError(w, err)
		return
	}

	if err := m.store.UpdateRunTakeover(r.Context(), run.ID, req.Active); err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.hub.TouchEnvironmentActivity(env.ID)

	evPayload, _ := json.Marshal(map[string]any{"active": req.Active})
	ev, err := m.store.AppendRunEvent(r.Context(), run.ID, autoproto.EventTakeoverChange, evPayload)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.broker.PublishEvent(run.ID, ev)

	updated, err := m.store.GetRun(r.Context(), run.ID)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.broker.PublishRun(updated)
	hub.WriteJSON(w, http.StatusOK, updated)
}

func (m *Module) handleRunStop(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req runStopRequest
	if err := hub.DecodeJSONOptional(r, &req); err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	env, err := m.hub.GetEnvironment(r.Context(), run.EnvironmentID)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	wasTerminal := run.State.IsTerminal()
	wasProvisioning := run.State == autoproto.RunStateProvisioning
	doneCh := m.cancelProvisioningRun(run.ID)
	stopWaitCtx, stopWaitCancel := context.WithTimeout(r.Context(), runNodeCallTimeout)
	waitProvisioningRunDoneCtx(stopWaitCtx, doneCh)
	stopWaitCancel()

	otherRunActive := false
	if active, aErr := m.store.GetActiveRunByEnvironment(r.Context(), env.ID); aErr == nil && active != nil && active.ID != run.ID {
		otherRunActive = true
	}

	nodeReady := env.NodeID != "" && m.hub.NodeHub().IsNodeOnline(env.NodeID)
	if !nodeReady && !wasProvisioning && !otherRunActive {
		if env.NodeID == "" {
			hub.WriteJSONError(w, http.StatusServiceUnavailable, "environment has no assigned node")
			return
		}
		hub.WriteNodeRPCError(w, hub.ErrNodeOffline)
		return
	}

	if nodeReady && !otherRunActive {
		callCtx, cancel := context.WithTimeout(r.Context(), runNodeCallTimeout)
		stopErr := m.hub.NodeHub().CallNode(callCtx, env.NodeID, autoproto.RPCNodeRunStop, autoproto.RunActionParams{
			RunID: run.ID,
			EnvID: env.ID,
			Force: req.Force,
		}, nil)
		cancel()
		if stopErr != nil && !((wasProvisioning || wasTerminal) && strings.Contains(strings.ToLower(stopErr.Error()), "not found")) {
			hub.WriteNodeRPCError(w, stopErr)
			return
		}
	}

	m.llmProxy.RevokeRun(run.ID)
	_ = m.store.UpdateRunTakeover(r.Context(), run.ID, false)
	if !otherRunActive {
		m.releaseRunLease(r.Context(), run.ID, env.ID, true)
	}

	if wasTerminal {
		if updated, gErr := m.store.GetRun(r.Context(), run.ID); gErr == nil {
			hub.WriteJSON(w, http.StatusOK, updated)
			return
		}
		hub.WriteJSON(w, http.StatusOK, run)
		return
	}

	_ = m.store.UpdateRunState(r.Context(), run.ID, autoproto.RunStateCancelled, "")
	statePayload, _ := json.Marshal(map[string]any{
		"state":  autoproto.RunStateCancelled,
		"reason": "stopped_by_user",
	})
	if ev, aErr := m.store.AppendRunEvent(r.Context(), run.ID, autoproto.EventStateChange, statePayload); aErr == nil {
		m.broker.PublishEvent(run.ID, ev)
	}
	if updated, gErr := m.store.GetRun(r.Context(), run.ID); gErr == nil {
		m.broker.PublishRun(updated)
		hub.WriteJSON(w, http.StatusOK, updated)
		return
	}
	hub.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (m *Module) handleListRunEvents(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if _, err := m.store.GetRun(r.Context(), id); errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	} else if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	events, err := m.store.ListRunEvents(r.Context(), id, afterSeq)
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.WriteJSON(w, http.StatusOK, events)
}

func (m *Module) handleRunDiff(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	res, err := m.hub.EnvGitDiff(r.Context(), run.EnvironmentID, strings.TrimSpace(r.URL.Query().Get("repo")))
	if err != nil {
		hub.WriteNodeRPCError(w, err)
		return
	}
	hub.WriteJSON(w, http.StatusOK, res)
}

func (m *Module) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	art, err := m.store.GetArtifact(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "artifact not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	data, err := os.ReadFile(art.StoragePath)
	if errors.Is(err, os.ErrNotExist) {
		hub.WriteJSONError(w, http.StatusNotFound, "artifact file not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	mimeType := art.MimeType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	safeName := strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(filepath.Base(art.Name))
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if safeName != "" && safeName != "." && safeName != "/" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, safeName))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// --- WebSocket Handlers ---

func (m *Module) handleRunEventsWS(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		hub.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	wsCtx, cancel := context.WithCancel(m.hub.Context())
	defer cancel()

	// Subscribe to both RunBroker and the bound Environment's L1 EnvBroker BEFORE snapshot read.
	runCh, unsubRun := m.broker.Subscribe(run.ID)
	defer unsubRun()
	envCh, unsubEnv := m.hub.Broker().Subscribe(run.EnvironmentID)
	defer unsubEnv()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, rErr := ws.Read(wsCtx); rErr != nil {
				cancel()
				return
			}
		}
	}()

	writeEnvelope := func(env RunStreamEnvelope) error {
		b, mErr := json.Marshal(env)
		if mErr != nil {
			return mErr
		}
		wCtx, wCancel := context.WithTimeout(wsCtx, 10*time.Second)
		defer wCancel()
		return ws.Write(wCtx, websocket.MessageText, b)
	}

	if fresh, gErr := m.store.GetRun(wsCtx, run.ID); gErr == nil {
		if err := writeEnvelope(RunStreamEnvelope{Kind: "run", Run: fresh}); err != nil {
			return
		}
	}

	envResp, previews := m.loadRunEnvAndPreviews(wsCtx, run.EnvironmentID, r)
	if envResp != nil {
		if err := writeEnvelope(RunStreamEnvelope{Kind: "environment", Environment: envResp}); err != nil {
			return
		}
	}

	sentArtifacts := make(map[string]struct{})
	if afterSeq == 0 {
		if arts, lErr := m.store.ListArtifacts(wsCtx, run.ID); lErr == nil {
			for i := range arts {
				art := arts[i]
				sentArtifacts[art.ID] = struct{}{}
				if err := writeEnvelope(RunStreamEnvelope{Kind: "artifact", Artifact: &art}); err != nil {
					return
				}
			}
		}
		for i := range previews {
			prev := previews[i]
			if err := writeEnvelope(RunStreamEnvelope{Kind: "preview", Preview: &prev}); err != nil {
				return
			}
		}
	}

	seenSeqs := make(map[int64]struct{})
	if events, lErr := m.store.ListRunEvents(wsCtx, run.ID, afterSeq); lErr == nil {
		for i := range events {
			ev := events[i]
			seenSeqs[ev.Seq] = struct{}{}
			if err := writeEnvelope(RunStreamEnvelope{Kind: "event", Event: &ev}); err != nil {
				return
			}
		}
	}

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-wsCtx.Done():
			return
		case <-readDone:
			return
		case <-pingTicker.C:
			pCtx, pCancel := context.WithTimeout(wsCtx, 5*time.Second)
			pErr := ws.Ping(pCtx)
			pCancel()
			if pErr != nil {
				return
			}
		case msg, ok := <-runCh:
			if !ok {
				return
			}
			if msg.Kind == "event" && msg.Event != nil {
				if msg.Event.Seq <= afterSeq {
					continue
				}
				if _, dup := seenSeqs[msg.Event.Seq]; dup {
					continue
				}
				seenSeqs[msg.Event.Seq] = struct{}{}
			}
			if msg.Kind == "artifact" && msg.Artifact != nil {
				if _, dup := sentArtifacts[msg.Artifact.ID]; dup {
					continue
				}
				sentArtifacts[msg.Artifact.ID] = struct{}{}
			}
			if err := writeEnvelope(msg); err != nil {
				return
			}
		case envMsg, ok := <-envCh:
			if !ok {
				envCh = nil
				continue
			}
			switch envMsg.Kind {
			case "environment":
				if envMsg.Environment != nil {
					if err := writeEnvelope(RunStreamEnvelope{Kind: "environment", Environment: envMsg.Environment}); err != nil {
						return
					}
				}
			case "preview":
				if envMsg.Preview != nil {
					if err := writeEnvelope(RunStreamEnvelope{Kind: "preview", Preview: envMsg.Preview}); err != nil {
						return
					}
				}
			}
		}
	}
}

// handleRunVNCWS proxies noVNC binary WebSocket frames <-> 127.0.0.1:5900 inside
// the run's bound L1 environment via Hub.OpenEnvTCP(ctx, envID, 5900).
func (m *Module) handleRunVNCWS(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	run, err := m.store.GetRun(r.Context(), id)
	if errors.Is(err, l1store.ErrNotFound) {
		hub.WriteJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		hub.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if env, gErr := m.hub.GetEnvironment(r.Context(), run.EnvironmentID); gErr == nil && env != nil {
		if env.State == l1proto.EnvStateHibernated {
			hub.WriteAPIError(w, http.StatusConflict, hub.APIErrorBody{
				Error: "environment is hibernated",
				Code:  "environment_hibernated",
				State: string(env.State),
			})
			return
		}
	}

	stream, err := m.hub.OpenEnvTCP(r.Context(), run.EnvironmentID, l1proto.PortVNC)
	if err != nil {
		hub.WriteNodeRPCError(w, err)
		return
	}
	defer stream.Close()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{"binary"},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(16 << 20)

	m.acquireRunVNCConn(run.ID)
	defer func() {
		if m.releaseRunVNCConn(run.ID) == 0 {
			baseCtx := m.hub.Context()
			if baseCtx == nil || baseCtx.Err() != nil {
				baseCtx = context.Background()
			}
			cleanupCtx, cleanupCancel := context.WithTimeout(baseCtx, 5*time.Second)
			defer cleanupCancel()
			m.clearRunTakeoverIfNoVNC(cleanupCtx, run.ID, "vnc_disconnected", true)
		}
	}()

	ctx, cancel := context.WithCancel(m.hub.Context())
	defer cancel()

	wsConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer wsConn.Close()

	spliceBidirectional(ctx, cancel, wsConn, stream)
}

func (m *Module) acquireRunVNCConn(runID string) int {
	runID = strings.TrimSpace(runID)
	if m == nil || runID == "" {
		return 0
	}
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	m.activeVNCConns[runID]++
	return m.activeVNCConns[runID]
}

func (m *Module) releaseRunVNCConn(runID string) int {
	runID = strings.TrimSpace(runID)
	if m == nil || runID == "" {
		return 0
	}
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	cur := m.activeVNCConns[runID] - 1
	if cur <= 0 {
		delete(m.activeVNCConns, runID)
		return 0
	}
	m.activeVNCConns[runID] = cur
	return cur
}

func (m *Module) activeRunVNCConnCount(runID string) int {
	runID = strings.TrimSpace(runID)
	if m == nil || runID == "" {
		return 0
	}
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	return m.activeVNCConns[runID]
}

func (m *Module) clearRunTakeoverIfNoVNC(ctx context.Context, runID, reason string, preserveNeedsHuman bool) {
	runID = strings.TrimSpace(runID)
	if m == nil || m.store == nil || runID == "" {
		return
	}
	if m.activeRunVNCConnCount(runID) > 0 {
		return
	}
	cur, err := m.store.GetRun(ctx, runID)
	if err != nil || cur == nil || !cur.TakeoverActive {
		return
	}
	if preserveNeedsHuman && cur.State == autoproto.RunStateNeedsHuman {
		return
	}
	if m.activeRunVNCConnCount(runID) > 0 {
		return
	}
	if err := m.store.UpdateRunTakeover(ctx, cur.ID, false); err != nil {
		return
	}

	if m.hub != nil && strings.TrimSpace(cur.EnvironmentID) != "" {
		if env, eErr := m.hub.GetEnvironment(ctx, cur.EnvironmentID); eErr == nil && env != nil &&
			env.State == l1proto.EnvStateRunning && env.NodeID != "" && m.hub.NodeHub().IsNodeOnline(env.NodeID) {
			rpcCtx, rpcCancel := context.WithTimeout(ctx, 3*time.Second)
			_ = m.hub.NodeHub().CallNode(rpcCtx, env.NodeID, autoproto.RPCNodeRunTakeover, autoproto.RunTakeoverParams{
				RunID:  cur.ID,
				EnvID:  env.ID,
				Active: false,
			}, nil)
			rpcCancel()
		}
	}

	evPayload, _ := json.Marshal(map[string]any{
		"active": false,
		"reason": reason,
	})
	if ev, aErr := m.store.AppendRunEvent(ctx, cur.ID, autoproto.EventTakeoverChange, evPayload); aErr == nil {
		m.broker.PublishEvent(cur.ID, ev)
	}
	if updated, gErr := m.store.GetRun(ctx, cur.ID); gErr == nil && updated != nil {
		m.broker.PublishRun(updated)
	}
}

// --- Helpers ---

func (m *Module) loadRunEnvAndPreviews(ctx context.Context, envID string, r *http.Request) (*hub.EnvironmentResponse, []hub.PreviewResponse) {
	if envID == "" {
		return nil, []hub.PreviewResponse{}
	}
	env, err := m.hub.GetEnvironment(ctx, envID)
	if err != nil || env == nil {
		return nil, []hub.PreviewResponse{}
	}

	cp := *env
	cp.Lease.ActiveSSHConnections = m.hub.ActiveStreamCount(env.ID)

	rawPrevs, _ := m.hub.Store().ListEnvironmentPreviews(ctx, env.ID)
	previews := make([]hub.PreviewResponse, 0, len(rawPrevs))
	baseURL := strings.TrimRight(strings.TrimSpace(m.hub.Config().PublicURL), "/")
	if baseURL == "" && r != nil && strings.TrimSpace(r.Host) != "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		baseURL = scheme + "://" + strings.TrimSpace(r.Host)
	}
	previewDomain := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(m.hub.Config().PreviewDomain)), "https://"), "http://")
	previewDomain = strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(previewDomain, "*."), "."), "/")
	previewScheme := strings.ToLower(strings.TrimSpace(m.hub.Config().PreviewScheme))
	if previewScheme != "https" && previewScheme != "http" {
		if strings.HasPrefix(strings.ToLower(baseURL), "https://") {
			previewScheme = "https"
		} else {
			previewScheme = "http"
		}
	}

	for _, p := range rawPrevs {
		fallback := p.Path
		if baseURL != "" {
			fallback = baseURL + p.Path
		}
		primaryURL := fallback
		if previewDomain != "" && cp.Slug != "" {
			primaryURL = fmt.Sprintf("%s://%s-%d.%s/", previewScheme, cp.Slug, p.VMPort, previewDomain)
		}
		previews = append(previews, hub.PreviewResponse{
			EnvironmentPreview: p,
			URL:                primaryURL,
			FallbackURL:        fallback,
		})
	}

	sshHost := cp.ID + ".litchi.internal"
	if cp.Slug != "" {
		sshHost = cp.Slug + ".litchi.internal"
	}
	workspaceRoot := "/workspace"
	projectRoot := workspaceRoot
	workspaceEntry := corebp.WorkspaceEntryPrimary
	if bp, bErr := corebp.Parse([]byte(cp.BlueprintYAML)); bErr == nil {
		if wsRoot := strings.TrimSpace(bp.Workspace.Root); wsRoot != "" {
			workspaceRoot = wsRoot
			projectRoot = workspaceRoot
		}
		workspaceEntry = bp.EffectiveWorkspaceEntry()
	}
	if workspaceEntry != corebp.WorkspaceEntryWorkspace && len(cp.Repos) > 0 {
		primary := cp.Repos[0]
		for _, repo := range cp.Repos {
			if repo.Primary {
				primary = repo
				break
			}
		}
		if p := strings.TrimSpace(primary.Path); p != "" && p != "." {
			if strings.HasPrefix(p, "/") {
				projectRoot = p
			} else {
				projectRoot = strings.TrimRight(workspaceRoot, "/") + "/" + strings.TrimPrefix(p, "/")
			}
		}
	}

	return &hub.EnvironmentResponse{
		Environment:    cp,
		SSHHost:        sshHost,
		WorkspaceRoot:  workspaceRoot,
		ProjectRoot:    projectRoot,
		WorkspaceEntry: workspaceEntry,
		Previews:       previews,
	}, previews
}

func deriveRunTitle(prompt string) string {
	line := prompt
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	const maxRunes = 80
	if utf8.RuneCountInString(line) <= maxRunes {
		return line
	}
	runes := []rune(line)
	return string(runes[:maxRunes-1]) + "…"
}

func parseAfterSeq(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("after_seq"))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid after_seq %q", raw)
	}
	return v, nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	cleaned := strings.TrimSpace(s)
	if cleaned == "" {
		return []byte{}, nil
	}
	if b, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(cleaned)
}

func (m *Module) injectRunGitIdentityEnv(ctx context.Context, projectID string, ownsEnvironment bool, runEnv map[string]string) {
	if m == nil || m.hub == nil || runEnv == nil {
		return
	}
	hasCallerIdentity := strings.TrimSpace(runEnv["GIT_AUTHOR_NAME"]) != "" ||
		strings.TrimSpace(runEnv["GIT_AUTHOR_EMAIL"]) != "" ||
		strings.TrimSpace(runEnv["GIT_COMMITTER_NAME"]) != "" ||
		strings.TrimSpace(runEnv["GIT_COMMITTER_EMAIL"]) != ""

	// If caller supplied GIT_CONFIG_GLOBAL (e.g. a forwarded git/gitconfig) without
	// explicit GIT_AUTHOR_* env overrides, preserve GIT_CONFIG_GLOBAL rather than
	// overriding it with Hub's identity.
	if strings.TrimSpace(runEnv["GIT_CONFIG_GLOBAL"]) != "" && !hasCallerIdentity {
		return
	}
	if hasCallerIdentity {
		runEnv["LITCHI_RUN_EXPLICIT_GIT_IDENTITY"] = "1"
		if strings.TrimSpace(runEnv["GIT_COMMITTER_NAME"]) == "" && strings.TrimSpace(runEnv["GIT_AUTHOR_NAME"]) != "" {
			runEnv["GIT_COMMITTER_NAME"] = runEnv["GIT_AUTHOR_NAME"]
		}
		if strings.TrimSpace(runEnv["GIT_COMMITTER_EMAIL"]) == "" && strings.TrimSpace(runEnv["GIT_AUTHOR_EMAIL"]) != "" {
			runEnv["GIT_COMMITTER_EMAIL"] = runEnv["GIT_AUTHOR_EMAIL"]
		}
		if strings.TrimSpace(runEnv["GIT_AUTHOR_NAME"]) == "" && strings.TrimSpace(runEnv["GIT_COMMITTER_NAME"]) != "" {
			runEnv["GIT_AUTHOR_NAME"] = runEnv["GIT_COMMITTER_NAME"]
		}
		if strings.TrimSpace(runEnv["GIT_AUTHOR_EMAIL"]) == "" && strings.TrimSpace(runEnv["GIT_COMMITTER_EMAIL"]) != "" {
			runEnv["GIT_AUTHOR_EMAIL"] = runEnv["GIT_COMMITTER_EMAIL"]
		}
		return
	}
	// When attaching to a pre-existing Layer 1 Environment (!ownsEnvironment),
	// Hub.CreateEnvironment / Hub.ResumeEnvironment already ran injectEnvironmentGitIdentity
	// (respecting any CLI-forwarded git/gitconfig + SSH signing key in the VM's base env).
	// Do not override the VM's base GIT_AUTHOR_* with Hub's default identity.
	if !ownsEnvironment {
		return
	}

	id := m.hub.ResolveGitIdentity(ctx, projectID)
	if strings.TrimSpace(id.EffectiveName) != "" {
		runEnv["GIT_AUTHOR_NAME"] = id.EffectiveName
		runEnv["GIT_COMMITTER_NAME"] = id.EffectiveName
	}
	if strings.TrimSpace(id.EffectiveEmail) != "" {
		runEnv["GIT_AUTHOR_EMAIL"] = id.EffectiveEmail
		runEnv["GIT_COMMITTER_EMAIL"] = id.EffectiveEmail
	}
}

const prHeadSyncShellScript = `set -eu
sync_done=0
askpass=""
cleanup() {
  rc=$?
  if [ -n "$askpass" ]; then rm -f "$askpass"; fi
  if [ "$sync_done" -eq 0 ] && [ "$rc" -ne 0 ]; then
    sync_done=1
    printf '__LITCHI_PR_SYNC_ERR__:repository sync command exited with status %s\n' "$rc"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
die() { sync_done=1; printf '__LITCHI_PR_SYNC_ERR__:%s\n' "$1"; exit 1; }
ok() { sync_done=1; printf '__LITCHI_PR_SYNC_OK__\n'; exit 0; }
qgit() { git "$@" >/dev/null 2>&1; }
repo_dir="$1"; branch="$2"; fetch_ref="$3"; head_repo="$4"
if [ ! -d "$repo_dir/.git" ] && [ ! -f "$repo_dir/.git" ]; then
  ok
fi
cd "$repo_dir" || die "failed to enter repository directory $repo_dir"
export GIT_TERMINAL_PROMPT=0
tok="${GITHUB_TOKEN:-${GH_TOKEN:-${GIT_TOKEN:-}}}"
if [ -n "$tok" ] && [ -z "${GIT_ASKPASS:-}" ]; then
  askpass="$(mktemp /tmp/litchi-askpass.XXXXXX)"
  chmod 700 "$askpass"
  cat >"$askpass" <<'EOF'
#!/bin/sh
case "$1" in
  *Username*|*username*) printf '%s\n' "x-access-token" ;;
  *) printf '%s\n' "${GITHUB_TOKEN:-${GH_TOKEN:-${GIT_TOKEN:-}}}" ;;
esac
EOF
  export GIT_ASKPASS="$askpass"
fi
fetched=0
if [ -n "$fetch_ref" ] && qgit fetch --no-tags -- origin "$fetch_ref"; then
  fetched=1
fi
if [ "$fetched" -eq 0 ] && [ -n "$head_repo" ]; then
  spec="${branch:-$fetch_ref}"
  if [ -n "$spec" ] && qgit fetch --no-tags -- "$head_repo" "$spec"; then
    fetched=1
  fi
fi
[ "$fetched" -eq 1 ] || die "failed to fetch PR head"
target_sha="$(git rev-parse --verify --quiet "FETCH_HEAD^{commit}" 2>/dev/null || true)"
[ -n "$target_sha" ] || die "failed to resolve fetched PR head commit"
dirty="$(git status --porcelain --untracked-files=no 2>/dev/null || true)"
cur_branch="$(git symbolic-ref --quiet --short HEAD 2>/dev/null || true)"
last_synced="$(git config --get litchi.lastSyncedPRHead 2>/dev/null || true)"
if [ -n "$branch" ]; then
  branch_sha="$(git rev-parse --verify --quiet "refs/heads/$branch^{commit}" 2>/dev/null || true)"
  origin_sha="$(git rev-parse --verify --quiet "refs/remotes/origin/$branch^{commit}" 2>/dev/null || true)"
  if [ -z "$branch_sha" ]; then
    [ -z "$dirty" ] || die "working tree has uncommitted changes; refusing to overwrite while checking out $branch"
    qgit checkout -q -b "$branch" "$target_sha" || die "failed to check out branch $branch at $target_sha"
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  elif [ "$branch_sha" = "$target_sha" ]; then
    if [ "$cur_branch" != "$branch" ]; then
      [ -z "$dirty" ] || die "working tree has uncommitted changes; refusing to switch to $branch"
      qgit checkout -q "$branch" || die "failed to switch to branch $branch"
    fi
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  elif [ -z "$last_synced" ] && [ -n "$origin_sha" ] && [ "$branch_sha" = "$origin_sha" ]; then
    [ -z "$dirty" ] || die "working tree has uncommitted changes; refusing to overwrite $branch"
    qgit checkout -q -B "$branch" "$target_sha" || die "failed to check out branch $branch at $target_sha"
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  elif qgit merge-base --is-ancestor "$target_sha" "$branch_sha"; then
    if [ "$cur_branch" != "$branch" ]; then
      [ -z "$dirty" ] || die "working tree has uncommitted changes; refusing to switch to $branch"
      qgit checkout -q "$branch" || die "failed to switch to branch $branch"
    fi
    if [ -z "$last_synced" ]; then qgit config litchi.lastSyncedPRHead "$target_sha" || true; fi
  elif qgit merge-base --is-ancestor "$branch_sha" "$target_sha"; then
    [ -z "$dirty" ] || die "working tree has uncommitted changes; cannot fast-forward $branch to PR head"
    if [ "$cur_branch" != "$branch" ]; then
      qgit checkout -q "$branch" || die "failed to switch to branch $branch"
    fi
    qgit merge --ff-only -q "$target_sha" || die "failed to fast-forward $branch to $target_sha"
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  else
    die "local branch '$branch' has commits missing from fetched PR head ($target_sha); refusing to discard local commits"
  fi
else
  head_cur="$(git rev-parse --verify --quiet "HEAD^{commit}" 2>/dev/null || true)"
  origin_cur=""
  if [ -n "$cur_branch" ]; then
    origin_cur="$(git rev-parse --verify --quiet "refs/remotes/origin/$cur_branch^{commit}" 2>/dev/null || true)"
  fi
  if [ "$head_cur" = "$target_sha" ]; then
    if [ -n "$cur_branch" ]; then
      [ -z "$dirty" ] || die "working tree has uncommitted changes; refusing to detach HEAD"
      qgit checkout -q --detach "$target_sha" || die "failed to detach HEAD at $target_sha"
    fi
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  elif [ -z "$last_synced" ] && [ -n "$cur_branch" ] && [ -n "$origin_cur" ] && [ "$head_cur" = "$origin_cur" ]; then
    [ -z "$dirty" ] || die "working tree has uncommitted changes; refusing to detach HEAD"
    qgit checkout -q --detach "$target_sha" || die "failed to detach HEAD at $target_sha"
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  elif [ -n "$head_cur" ] && qgit merge-base --is-ancestor "$target_sha" "$head_cur"; then
    if [ -z "$last_synced" ]; then qgit config litchi.lastSyncedPRHead "$target_sha" || true; fi
  elif [ -z "$head_cur" ] || qgit merge-base --is-ancestor "$head_cur" "$target_sha"; then
    [ -z "$dirty" ] || die "working tree has uncommitted changes; cannot fast-forward HEAD to PR head"
    qgit checkout -q --detach "$target_sha" || die "failed to detach HEAD at $target_sha"
    qgit config litchi.lastSyncedPRHead "$target_sha" || true
  else
    die "local HEAD has commits missing from fetched PR head ($target_sha); refusing to discard local commits"
  fi
fi
if [ -n "$head_repo" ] && [ -n "$branch" ]; then
  orig_url="$(git remote get-url origin 2>/dev/null || true)"
  n_orig="${orig_url%/}"; n_orig="${n_orig%.git}"
  n_head="${head_repo%/}"; n_head="${n_head%.git}"
  case "$n_orig" in ssh://git@*) n_orig="https://${n_orig#ssh://git@}" ;; git@*:*) _r="${n_orig#git@}"; n_orig="https://${_r%%:*}/${_r#*:}" ;; esac
  case "$n_head" in ssh://git@*) n_head="https://${n_head#ssh://git@}" ;; git@*:*) _r="${n_head#git@}"; n_head="https://${_r%%:*}/${_r#*:}" ;; esac
  n_orig="$(printf '%s\n' "$n_orig" | tr '[:upper:]' '[:lower:]')"
  n_head="$(printf '%s\n' "$n_head" | tr '[:upper:]' '[:lower:]')"
  if [ "$n_orig" != "$n_head" ]; then
    if qgit remote get-url fork; then
      qgit remote set-url fork "$head_repo" || true
    else
      qgit remote add fork "$head_repo" || true
    fi
    qgit config "branch.$branch.remote" fork || true
    qgit config "branch.$branch.pushRemote" fork || true
    qgit config "branch.$branch.merge" "refs/heads/$branch" || true
  fi
fi
ok
`

func isSafePRSyncArg(s string) bool {
	if strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func isSafePRSyncNoSpace(s string) bool {
	if !isSafePRSyncArg(s) {
		return false
	}
	return !strings.ContainsAny(s, " \t\r\n")
}

func isHexCommitSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func isGitHubRepoURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(s), "git@github.com:") {
		return true
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			return strings.EqualFold(u.Hostname(), "github.com")
		}
	}
	return false
}

func trimRepoGitSuffix(p string) string {
	for strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	if len(p) >= 4 && strings.EqualFold(p[len(p)-4:], ".git") {
		p = p[:len(p)-4]
	}
	for strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

func normalizeRepoIdentityURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			scheme := strings.ToLower(u.Scheme)
			if scheme == "file" {
				return trimRepoGitSuffix(filepath.ToSlash(filepath.Clean(u.Path)))
			}
			host := strings.ToLower(u.Hostname())
			port := u.Port()
			isDefPort := (scheme == "http" && port == "80") ||
				(scheme == "https" && port == "443") ||
				(scheme == "ssh" && port == "22") ||
				(scheme == "git" && port == "9418")
			if port != "" && !isDefPort {
				if strings.Contains(host, ":") {
					host = "[" + host + "]:" + port
				} else {
					host = host + ":" + port
				}
			}
			p := strings.ToLower(trimRepoGitSuffix(strings.TrimPrefix(u.Path, "/")))
			if p == "" {
				return host
			}
			return host + "/" + p
		}
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return trimRepoGitSuffix(filepath.ToSlash(filepath.Clean(s)))
	}
	afterAt := s
	if atIdx := strings.IndexByte(s, '@'); atIdx >= 0 && !strings.ContainsAny(s[:atIdx], "/:\\") {
		afterAt = s[atIdx+1:]
	}
	if cIdx := strings.IndexByte(afterAt, ':'); cIdx > 0 &&
		!strings.ContainsAny(afterAt[:cIdx], "/\\") &&
		!(cIdx == 1 && len(afterAt) > 2 && (afterAt[2] == '\\' || afterAt[2] == '/')) &&
		!strings.HasPrefix(afterAt[cIdx+1:], ":") {
		host := strings.ToLower(afterAt[:cIdx])
		p := strings.ToLower(trimRepoGitSuffix(strings.TrimPrefix(afterAt[cIdx+1:], "/")))
		if p == "" {
			return host
		}
		return host + "/" + p
	}
	return strings.ToLower(trimRepoGitSuffix(s))
}

func sameRepoIdentity(urlA, urlB string) bool {
	a := strings.TrimSpace(urlA)
	b := strings.TrimSpace(urlB)
	if a == "" || b == "" {
		return false
	}
	if isGitHubRepoURL(a) && isGitHubRepoURL(b) {
		if owA, rpA, errA := parseGitHubRepo(a); errA == nil && owA != "" && rpA != "" {
			if owB, rpB, errB := parseGitHubRepo(b); errB == nil && owB != "" && rpB != "" {
				return strings.EqualFold(owA+"/"+rpA, owB+"/"+rpB)
			}
		}
	}
	normA := normalizeRepoIdentityURL(a)
	normB := normalizeRepoIdentityURL(b)
	return normA != "" && strings.EqualFold(normA, normB)
}

func extractGitHubRepoURLFromPRURL(prURL string) string {
	raw := strings.TrimSpace(prURL)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 4 && parts[0] != "" && parts[1] != "" && strings.EqualFold(parts[2], "pull") {
		return fmt.Sprintf("https://github.com/%s/%s.git", parts[0], parts[1])
	}
	return ""
}

func resolveEnvTargetRepoDirAndBranch(
	env *l1store.Environment,
	targetRepoURL, headRepoURL string,
) (repoDir, repoBranch string, err error) {
	workspaceRoot := "/workspace"
	projectRoot := workspaceRoot
	if env == nil {
		return projectRoot, "", nil
	}
	if bp, parseErr := corebp.Parse([]byte(env.BlueprintYAML)); parseErr == nil {
		if wsRoot := strings.TrimSpace(bp.Workspace.Root); wsRoot != "" {
			workspaceRoot = wsRoot
			projectRoot = workspaceRoot
		}
	}
	if len(env.Repos) == 0 {
		return projectRoot, "", nil
	}

	targetSelector := strings.TrimSpace(targetRepoURL)
	headSelector := strings.TrimSpace(headRepoURL)

	var target l1store.EnvironmentRepo
	matched := false

	switch {
	case targetSelector != "":
		for _, r := range env.Repos {
			if sameRepoIdentity(r.URL, targetSelector) {
				target = r
				matched = true
				break
			}
		}
		if !matched {
			for _, r := range env.Repos {
				if strings.EqualFold(strings.TrimSpace(r.Name), targetSelector) {
					target = r
					matched = true
					break
				}
			}
		}
		if !matched {
			return "", "", fmt.Errorf("target repository %q is not present in environment %s", targetSelector, env.ID)
		}

	case headSelector != "":
		var headMatches []l1store.EnvironmentRepo
		for _, r := range env.Repos {
			if sameRepoIdentity(r.HeadRepoURL, headSelector) {
				headMatches = append(headMatches, r)
			}
		}
		if len(headMatches) == 0 {
			for _, r := range env.Repos {
				if sameRepoIdentity(r.URL, headSelector) {
					headMatches = append(headMatches, r)
				}
			}
		}
		if len(headMatches) == 1 {
			target = headMatches[0]
			matched = true
		} else if len(headMatches) > 1 {
			return "", "", fmt.Errorf("head repository %q matches multiple repositories in environment %s", headSelector, env.ID)
		} else if len(env.Repos) == 1 {
			target = env.Repos[0]
			matched = true
		} else {
			return "", "", fmt.Errorf("head repository %q does not match any repository in multi-repo environment %s", headSelector, env.ID)
		}

	default:
		var prRefMatches []l1store.EnvironmentRepo
		for _, r := range env.Repos {
			if strings.HasPrefix(strings.TrimSpace(r.Ref), "refs/pull/") {
				prRefMatches = append(prRefMatches, r)
			}
		}
		if len(prRefMatches) == 1 {
			target = prRefMatches[0]
			matched = true
		} else if len(prRefMatches) > 1 {
			return "", "", fmt.Errorf("ambiguous target repository in environment %s: multiple repositories have pull request refs", env.ID)
		} else if len(env.Repos) == 1 {
			target = env.Repos[0]
			matched = true
		} else {
			var primaryMatches []l1store.EnvironmentRepo
			for _, r := range env.Repos {
				if r.Primary {
					primaryMatches = append(primaryMatches, r)
				}
			}
			if len(primaryMatches) == 1 {
				target = primaryMatches[0]
				matched = true
			} else {
				return "", "", fmt.Errorf("ambiguous target repository in multi-repo environment %s; specify target_repo_url", env.ID)
			}
		}
	}

	repoBranch = strings.TrimSpace(target.Branch)
	p := strings.TrimSpace(target.Path)
	if p != "" && p != "." {
		if strings.HasPrefix(p, "/") {
			projectRoot = p
		} else {
			projectRoot = strings.TrimRight(workspaceRoot, "/") + "/" + strings.TrimPrefix(p, "/")
		}
	} else if p == "" {
		if name := strings.TrimSpace(target.Name); name != "" && !(len(env.Repos) == 1 && name == "workspace") {
			projectRoot = strings.TrimRight(workspaceRoot, "/") + "/" + name
		}
	}
	return projectRoot, repoBranch, nil
}

// ensurePRHeadCheckedOut ensures that a reused environment or older remote VM agent
// has fetched and checked out the PR head (via origin refs/pull/<num>/head or fork
// headRepoURL) while preserving unpushed local commits and refusing destructive resets.
func (m *Module) ensurePRHeadCheckedOut(
	ctx context.Context,
	env *l1store.Environment,
	targetRepoURL, branch, fetchRef, headRepoURL, headSHA string,
) error {
	if m == nil || m.hub == nil || env == nil {
		return nil
	}
	targetRepoURL = strings.TrimSpace(targetRepoURL)
	fetchRef = strings.TrimSpace(fetchRef)
	headRepoURL = strings.TrimSpace(headRepoURL)
	branch = strings.TrimSpace(branch)
	headSHA = strings.TrimSpace(headSHA)
	if fetchRef == "" && headRepoURL == "" {
		return nil
	}

	repoDir, envBranch, err := resolveEnvTargetRepoDirAndBranch(env, targetRepoURL, headRepoURL)
	if err != nil {
		return fmt.Errorf("PR head sync failed: %w", err)
	}
	if branch == "" {
		branch = envBranch
	}
	if !isSafePRSyncArg(repoDir) || !isSafePRSyncNoSpace(branch) || !isSafePRSyncNoSpace(fetchRef) || !isSafePRSyncNoSpace(headRepoURL) {
		return errors.New("PR head sync failed: invalid repository sync parameters")
	}
	if headSHA != "" && !isHexCommitSHA(headSHA) {
		headSHA = ""
	}
	if strings.TrimSpace(env.NodeID) == "" || !m.hub.NodeHub().IsNodeOnline(env.NodeID) {
		return nil
	}

	execCtx, cancel := context.WithTimeout(ctx, runNodeCallTimeout)
	defer cancel()

	stream, err := m.hub.NodeHub().OpenNodeStream(env.NodeID, l1proto.StreamHeader{
		Kind:  l1proto.StreamPTY,
		EnvID: env.ID,
		Command: []string{
			"/bin/sh",
			"-c",
			prHeadSyncShellScript,
			"litchi-pr-sync",
			repoDir,
			branch,
			fetchRef,
			headRepoURL,
			headSHA,
		},
	})
	if err != nil {
		if errors.Is(err, hub.ErrNodeOffline) {
			return nil
		}
		return fmt.Errorf("PR head sync failed: %w", err)
	}
	stopClose := context.AfterFunc(execCtx, func() {
		_ = stream.Close()
	})
	defer func() {
		stopClose()
		_ = stream.Close()
	}()

	rawOut, _ := io.ReadAll(io.LimitReader(stream, 32*1024))
	outStr := string(rawOut)
	if idx := strings.Index(outStr, "__LITCHI_PR_SYNC_ERR__:"); idx >= 0 {
		msg := outStr[idx+len("__LITCHI_PR_SYNC_ERR__:"):]
		if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
			msg = msg[:nl]
		}
		msg = strings.TrimSpace(msg)
		if msg == "" {
			msg = "repository checkout sync error"
		}
		return fmt.Errorf("PR head sync failed: %s", msg)
	}
	if execCtx.Err() != nil {
		return fmt.Errorf("PR head sync failed: %w", execCtx.Err())
	}
	if strings.TrimSpace(outStr) == "" {
		return nil
	}
	if !strings.Contains(outStr, "__LITCHI_PR_SYNC_OK__") {
		return fmt.Errorf("PR head sync failed: %s", strings.TrimSpace(outStr))
	}
	return nil
}

func spliceBidirectional(ctx context.Context, cancel context.CancelFunc, a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer cancel()
		_, _ = io.Copy(b, a)
	}()

	go func() {
		defer wg.Done()
		defer cancel()
		_, _ = io.Copy(a, b)
	}()

	<-ctx.Done()
	_ = a.Close()
	_ = b.Close()
	wg.Wait()
}
