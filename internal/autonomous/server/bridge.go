package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// WorkspaceLaunchRequest carries parameters for launching or following up on a
// 1:1 development workspace (Layer 1 Environment + optional Layer 2 AgentRun)
// via a control-plane IoC bridge without introducing cross-layer imports.
type WorkspaceLaunchRequest struct {
	ThreadID              string
	ProjectSlug           string
	Title                 string
	Prompt                string
	CLIAdapter            string
	RunMode               string // "agent_run" (default) | "environment_only"
	RepoURL               string
	Branch                string
	PRURL                 string
	FetchRef              string
	HeadRepoURL           string
	HeadSHA               string
	ExistingEnvironmentID string
	ExistingRunID         string
	ReuseWorkspace        bool
}

// WorkspaceLaunchOutcome describes the Environment and/or AgentRun created or
// reused by LaunchWorkspace.
type WorkspaceLaunchOutcome struct {
	ProjectID     string `json:"project_id"`
	ProjectSlug   string `json:"project_slug"`
	EnvironmentID string `json:"environment_id"`
	RunID         string `json:"run_id,omitempty"`
	Reused        bool   `json:"reused"`
	Mode          string `json:"mode"` // "followup_message" | "attached_run" | "new_run" | "reused_environment" | "new_environment"
}

// WorkspaceLiveInspection reports the derived Layer 1 Environment + Layer 2
// AgentRun lifecycle phase and latest human-readable activity summary for a
// control-plane workspace link (zero Layer 3 imports).
type WorkspaceLiveInspection struct {
	ThreadID             string `json:"thread_id"`
	ProjectID            string `json:"project_id,omitempty"`
	ProjectSlug          string `json:"project_slug"`
	EnvironmentID        string `json:"environment_id"`
	EnvironmentName      string `json:"environment_name,omitempty"`
	EnvironmentState     string `json:"environment_state,omitempty"`
	Branch               string `json:"branch,omitempty"`
	RunID                string `json:"run_id,omitempty"`
	RunTitle             string `json:"run_title,omitempty"`
	RunState             string `json:"run_state,omitempty"`
	CLIAdapter           string `json:"cli_adapter,omitempty"`
	TakeoverActive       bool   `json:"takeover_active,omitempty"`
	PendingHumanQuestion string `json:"pending_human_question,omitempty"`
	PRURL                string `json:"pr_url,omitempty"`
	Phase                string `json:"phase"`
	IsActive             bool   `json:"is_active"`
	IsWorking            bool   `json:"is_working"`
	ActivitySummary      string `json:"activity_summary,omitempty"`
	StartedAt            string `json:"started_at,omitempty"`
	UpdatedAt            string `json:"updated_at,omitempty"`
	FinishedAt           string `json:"finished_at,omitempty"`
}

// LaunchRun creates and asynchronously starts a Layer 2 AgentRun.
func (m *Module) LaunchRun(ctx context.Context, req CreateRunRequest) (*autostore.AgentRun, error) {
	if m == nil {
		return nil, errors.New("autonomous server module is not initialized")
	}
	run, _, _, _, err := m.createAndStartRun(ctx, req)
	return run, err
}

// SendRunMessage delivers a follow-up message (or human reply) to an existing AgentRun.
func (m *Module) SendRunMessage(ctx context.Context, runID, message string, forceAcquireLease bool) (*autostore.RunEvent, error) {
	if m == nil {
		return nil, errors.New("autonomous server module is not initialized")
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, errors.New("run_id is required")
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		return nil, errors.New("message is required")
	}
	return m.deliverMessageToRun(ctx, id, msg, "", forceAcquireLease)
}

// GetRun returns an AgentRun by ID.
func (m *Module) GetRun(ctx context.Context, runID string) (*autostore.AgentRun, error) {
	if m == nil {
		return nil, errors.New("autonomous server module is not initialized")
	}
	return m.store.GetRun(ctx, strings.TrimSpace(runID))
}

// GetActiveRunByEnvironment returns the currently non-terminal active AgentRun on envID, if any.
func (m *Module) GetActiveRunByEnvironment(ctx context.Context, envID string) (*autostore.AgentRun, error) {
	if m == nil {
		return nil, errors.New("autonomous server module is not initialized")
	}
	return m.store.GetActiveRunByEnvironment(ctx, strings.TrimSpace(envID))
}

// LaunchWorkspace launches a new workspace or reuses an existing 1:1 thread workspace
// (sending a follow-up message to an active run or attaching a new run to the existing
// environment so duplicate VMs are never spawned).
func (m *Module) LaunchWorkspace(ctx context.Context, req WorkspaceLaunchRequest) (*WorkspaceLaunchOutcome, error) {
	if m == nil {
		return nil, errors.New("autonomous server module is not initialized")
	}

	runMode := strings.ToLower(strings.TrimSpace(req.RunMode))
	if runMode == "" {
		runMode = "agent_run"
	}

	cliAdapter := strings.TrimSpace(req.CLIAdapter)
	if strings.EqualFold(cliAdapter, "claude") {
		cliAdapter = "claude-code"
	}

	threadRef := strings.TrimSpace(req.ThreadID)
	repoURL := strings.TrimSpace(req.RepoURL)
	branch := strings.TrimSpace(req.Branch)
	prURL := strings.TrimSpace(req.PRURL)
	targetRepoURL := firstNonEmpty(repoURL, extractGitHubRepoURLFromPRURL(prURL))
	fetchRef := strings.TrimSpace(req.FetchRef)
	headRepoURL := strings.TrimSpace(req.HeadRepoURL)
	headSHA := strings.TrimSpace(req.HeadSHA)
	prompt := strings.TrimSpace(req.Prompt)
	title := strings.TrimSpace(req.Title)
	if prompt == "" && runMode != "environment_only" {
		if title != "" {
			prompt = title
		} else if threadRef != "" {
			prompt = "Investigate and address engineering task for thread " + threadRef
		} else {
			prompt = "Investigate and address engineering task"
		}
	}
	if title == "" {
		if prompt != "" {
			title = deriveRunTitle(prompt)
		} else if threadRef != "" {
			title = "workspace-" + shortBridgeRef(threadRef)
		} else {
			title = "brain-workspace"
		}
	}

	if req.ReuseWorkspace && (strings.TrimSpace(req.ExistingRunID) != "" || strings.TrimSpace(req.ExistingEnvironmentID) != "") {
		existingRunID := strings.TrimSpace(req.ExistingRunID)
		existingEnvID := strings.TrimSpace(req.ExistingEnvironmentID)

		var existingRun *autostore.AgentRun
		if existingRunID != "" {
			if r, err := m.store.GetRun(ctx, existingRunID); err == nil && r != nil {
				existingRun = r
				if existingEnvID == "" {
					existingEnvID = r.EnvironmentID
				}
			}
		}

		if existingEnvID != "" {
			env, envErr := m.hub.GetEnvironment(ctx, existingEnvID)
			if envErr == nil && env != nil && env.State != l1proto.EnvStateDestroyed && env.State != l1proto.EnvStateError {
				projID := env.ProjectID
				projSlug := m.lookupProjectSlug(ctx, projID, req.ProjectSlug)

				if runMode == "environment_only" {
					if env.State == l1proto.EnvStateHibernated {
						_, _ = m.hub.ResumeEnvironment(ctx, env.ID, hub.ResumeEnvironmentRequest{WaitReady: false})
					} else if env.State == l1proto.EnvStateRunning && (fetchRef != "" || headRepoURL != "") {
						if err := m.ensurePRHeadCheckedOut(ctx, env, targetRepoURL, branch, fetchRef, headRepoURL, headSHA); err != nil {
							return nil, err
						}
					}
					m.hub.TouchEnvironmentActivity(env.ID)
					return &WorkspaceLaunchOutcome{
						ProjectID:     projID,
						ProjectSlug:   projSlug,
						EnvironmentID: env.ID,
						RunID:         existingRunID,
						Reused:        true,
						Mode:          "reused_environment",
					}, nil
				}

				candidate := existingRun
				if candidate == nil || candidate.EnvironmentID != env.ID || candidate.State.IsTerminal() {
					if active, aErr := m.store.GetActiveRunByEnvironment(ctx, env.ID); aErr == nil && active != nil {
						candidate = active
					} else {
						candidate = nil
					}
				}

				if candidate != nil && !candidate.State.IsTerminal() {
					candPRURL := strings.TrimSpace(candidate.PRURL)
					if candPRURL == "" {
						candPRURL = prURL
					}
					candTargetRepoURL := firstNonEmpty(targetRepoURL, extractGitHubRepoURLFromPRURL(candPRURL))
					if fetchRef != "" || headRepoURL != "" {
						storedSpec, _ := m.getRunPRHeadSpec(candidate.ID)
						effectiveTargetRepo := firstNonEmpty(candTargetRepoURL, storedSpec.repoURL)
						if env.State == l1proto.EnvStateRunning {
							if err := m.ensurePRHeadCheckedOut(ctx, env, effectiveTargetRepo, branch, fetchRef, headRepoURL, headSHA); err != nil {
								return nil, err
							}
						} else if _, _, rErr := resolveEnvTargetRepoDirAndBranch(env, effectiveTargetRepo, headRepoURL); rErr != nil {
							return nil, fmt.Errorf("PR head sync failed: %w", rErr)
						}
						m.setRunPRHeadSpec(candidate.ID, prHeadCheckoutSpec{
							repoURL:     effectiveTargetRepo,
							branch:      branch,
							fetchRef:    fetchRef,
							headRepoURL: headRepoURL,
							headSHA:     headSHA,
						})
					}
					if prURL != "" && strings.TrimSpace(candidate.PRURL) == "" {
						_ = m.store.UpdateRunPRURL(ctx, candidate.ID, prURL)
					}
					if _, msgErr := m.SendRunMessage(ctx, candidate.ID, prompt, true); msgErr == nil {
						return &WorkspaceLaunchOutcome{
							ProjectID:     projID,
							ProjectSlug:   projSlug,
							EnvironmentID: env.ID,
							RunID:         candidate.ID,
							Reused:        true,
							Mode:          "followup_message",
						}, nil
					} else if cur, gErr := m.store.GetRun(ctx, candidate.ID); gErr != nil || cur == nil || !cur.State.IsTerminal() {
						return nil, msgErr
					}
				}

				attachTargetRepoURL := targetRepoURL
				if attachTargetRepoURL == "" && prURL == "" && existingRun != nil && existingRun.EnvironmentID == env.ID {
					attachTargetRepoURL = extractGitHubRepoURLFromPRURL(existingRun.PRURL)
				}
				attachedRun, err := m.LaunchRun(ctx, CreateRunRequest{
					EnvironmentID:     env.ID,
					ForceAcquireLease: true,
					TargetRepoURL:     attachTargetRepoURL,
					Branch:            branch,
					FetchRef:          fetchRef,
					HeadRepoURL:       headRepoURL,
					HeadSHA:           headSHA,
					Title:             title,
					Prompt:            prompt,
					CLIAdapter:        cliAdapter,
					TriggerType:       "brain_thread",
					TriggerRef:        threadRef,
				})
				if err != nil {
					return nil, err
				}
				if prURL != "" {
					_ = m.store.UpdateRunPRURL(ctx, attachedRun.ID, prURL)
				}
				if fetchRef != "" || headRepoURL != "" {
					m.setRunPRHeadSpec(attachedRun.ID, prHeadCheckoutSpec{
						repoURL:     attachTargetRepoURL,
						branch:      branch,
						fetchRef:    fetchRef,
						headRepoURL: headRepoURL,
						headSHA:     headSHA,
					})
				}
				return &WorkspaceLaunchOutcome{
					ProjectID:     projID,
					ProjectSlug:   projSlug,
					EnvironmentID: env.ID,
					RunID:         attachedRun.ID,
					Reused:        true,
					Mode:          "attached_run",
				}, nil
			}
		}
	}

	proj, err := m.resolveBridgeProject(ctx, req.ProjectSlug, targetRepoURL)
	if err != nil {
		return nil, err
	}
	var projID, projSlug string
	if proj != nil {
		projID = proj.ID
		projSlug = proj.Slug
		if projSlug == "" {
			projSlug = proj.ID
		}
	}

	branchOverrides := buildBridgeBranchOverrides(proj, targetRepoURL, branch)
	refOverrides := buildBridgeBranchOverrides(proj, targetRepoURL, fetchRef)
	headRepoOverrides := buildBridgeBranchOverrides(proj, targetRepoURL, headRepoURL)
	useAdHocRepo := (proj == nil || len(proj.EffectiveRepos()) == 0) && targetRepoURL != ""

	if runMode == "environment_only" {
		var envRepos []l1store.EnvironmentRepo
		if useAdHocRepo {
			envRepos = []l1store.EnvironmentRepo{{
				Name:          "workspace",
				URL:           targetRepoURL,
				Branch:        firstNonEmpty(branch, "main"),
				DefaultBranch: "main",
				Ref:           fetchRef,
				HeadRepoURL:   headRepoURL,
				Path:          "/workspace",
				Primary:       true,
			}}
		}
		envResp, _, err := m.hub.CreateEnvironment(ctx, hub.CreateEnvironmentRequest{
			Name:                 title,
			ProjectID:            projID,
			ProjectSlug:          projSlug,
			Repos:                envRepos,
			BranchOverrides:      branchOverrides,
			RefOverrides:         refOverrides,
			HeadRepoURLOverrides: headRepoOverrides,
			Persistent:           true,
			WaitReady:            false,
		})
		if err != nil {
			return nil, err
		}
		if projID == "" {
			projID = envResp.ProjectID
		}
		return &WorkspaceLaunchOutcome{
			ProjectID:     projID,
			ProjectSlug:   projSlug,
			EnvironmentID: envResp.ID,
			Reused:        false,
			Mode:          "new_environment",
		}, nil
	}

	createReq := CreateRunRequest{
		ProjectID:            projID,
		ProjectSlug:          projSlug,
		BranchOverrides:      branchOverrides,
		RefOverrides:         refOverrides,
		HeadRepoURLOverrides: headRepoOverrides,
		TargetRepoURL:        targetRepoURL,
		Branch:               branch,
		FetchRef:             fetchRef,
		HeadRepoURL:          headRepoURL,
		HeadSHA:              headSHA,
		Persistent:           true,
		Title:                title,
		Prompt:               prompt,
		CLIAdapter:           cliAdapter,
		TriggerType:          "brain_thread",
		TriggerRef:           threadRef,
	}
	if useAdHocRepo {
		createReq.RepoURL = targetRepoURL
	}

	newRun, err := m.LaunchRun(ctx, createReq)
	if err != nil {
		return nil, err
	}
	if prURL != "" {
		_ = m.store.UpdateRunPRURL(ctx, newRun.ID, prURL)
	}
	if projID == "" {
		projID = newRun.ProjectID
	}
	return &WorkspaceLaunchOutcome{
		ProjectID:     projID,
		ProjectSlug:   projSlug,
		EnvironmentID: newRun.EnvironmentID,
		RunID:         newRun.ID,
		Reused:        false,
		Mode:          "new_run",
	}, nil
}

func (m *Module) resolveBridgeProject(ctx context.Context, slugOrID, repoURL string) (*l1store.Project, error) {
	key := strings.TrimSpace(slugOrID)
	repoURL = strings.TrimSpace(repoURL)
	if key != "" && !strings.EqualFold(key, "auto") {
		proj, err := m.hub.Store().GetProjectByIDOrSlug(ctx, key)
		if err != nil {
			return nil, err
		}
		if repoURL == "" || len(proj.EffectiveRepos()) == 0 || projectContainsRepoURL(*proj, repoURL) {
			return proj, nil
		}
		// An explicit repoURL was also supplied, and proj's configured repos do NOT
		// include repoURL (e.g. stale heuristic project_slug on an unregistered repo
		// thread). Never silently drop repoURL onto the wrong project; fall through to
		// match repoURL against registered projects or clone repoURL directly.
	}
	projects, err := m.hub.Store().ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	if repoURL != "" {
		for i := range projects {
			if len(projects[i].EffectiveRepos()) > 0 && projectContainsRepoURL(projects[i], repoURL) {
				p := projects[i]
				return &p, nil
			}
		}
		return nil, nil
	}
	if len(projects) == 1 {
		p := projects[0]
		return &p, nil
	}
	if len(projects) > 1 {
		return nil, errors.New("multiple projects registered; specify a project_slug or repo_url")
	}
	return nil, nil
}

func repoURLMatches(candURL, targetURL string) bool {
	return sameRepoIdentity(candURL, targetURL)
}

func projectContainsRepoURL(proj l1store.Project, repoURL string) bool {
	repos := proj.EffectiveRepos()
	if len(repos) == 0 || strings.TrimSpace(repoURL) == "" {
		return false
	}
	for _, r := range repos {
		if repoURLMatches(r.URL, repoURL) {
			return true
		}
	}
	return false
}

func buildBridgeBranchOverrides(proj *l1store.Project, repoURL, val string) map[string]string {
	val = strings.TrimSpace(val)
	if val == "" {
		return nil
	}
	overrides := map[string]string{}
	if proj != nil {
		repos := proj.EffectiveRepos()
		targetName := ""
		if strings.TrimSpace(repoURL) != "" {
			for _, r := range repos {
				if repoURLMatches(r.URL, repoURL) {
					targetName = strings.TrimSpace(r.Name)
					break
				}
			}
		}
		if targetName == "" {
			for _, r := range repos {
				if r.Primary && strings.TrimSpace(r.Name) != "" {
					targetName = strings.TrimSpace(r.Name)
					break
				}
			}
		}
		if targetName == "" && len(repos) > 0 {
			targetName = strings.TrimSpace(repos[0].Name)
		}
		if targetName != "" {
			overrides[targetName] = val
		} else {
			overrides["*"] = val
		}
		return overrides
	}
	overrides["*"] = val
	return overrides
}

func (m *Module) lookupProjectSlug(ctx context.Context, projectID, fallback string) string {
	if strings.TrimSpace(projectID) != "" {
		if p, err := m.hub.Store().GetProject(ctx, projectID); err == nil && p != nil {
			if p.Slug != "" {
				return p.Slug
			}
			return p.ID
		}
	}
	fb := strings.TrimSpace(fallback)
	if strings.EqualFold(fb, "auto") {
		return ""
	}
	return fb
}

func shortBridgeRef(s string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, s)
	clean = strings.Trim(clean, "-")
	if len(clean) > 12 {
		clean = clean[:12]
	}
	if clean == "" {
		return "thread"
	}
	return strings.ToLower(clean)
}

// DeriveWorkspacePhase maps Layer 1 Environment state + optional Layer 2 AgentRun
// state/takeover into the canonical workspace Phase, IsActive, and IsWorking flags.
func DeriveWorkspacePhase(envState string, hasRun bool, runState autoproto.RunState, takeoverActive bool) (phase string, isActive bool, isWorking bool) {
	_ = takeoverActive
	switch {
	case (envState == "destroyed" || envState == "destroying" || envState == "missing") && (!hasRun || !runState.IsActive()):
		phase = "inactive"
	case envState == "error" && (!hasRun || !runState.IsActive()):
		phase = "failed"
	case hasRun:
		switch {
		case runState == autoproto.RunStateNeedsHuman:
			phase = "needs_human"
		case runState == autoproto.RunStateQueued || runState == autoproto.RunStateProvisioning ||
			((envState == "creating" || envState == "resuming") && runState.IsActive()):
			phase = "provisioning"
		case runState == autoproto.RunStateRunning || runState == autoproto.RunStateVerifying:
			phase = "running"
		case runState == autoproto.RunStateReadyForReview:
			if envState == "hibernated" || envState == "hibernating" {
				phase = "hibernated"
			} else {
				phase = "ready_for_review"
			}
		case runState == autoproto.RunStateCompleted:
			phase = "completed"
		case runState == autoproto.RunStateFailed:
			phase = "failed"
		case runState == autoproto.RunStateCancelled:
			switch envState {
			case "running":
				phase = "environment_ready"
			case "hibernated", "hibernating":
				phase = "hibernated"
			default:
				phase = "inactive"
			}
		default:
			phase = "inactive"
		}
	default:
		switch envState {
		case "creating", "resuming":
			phase = "provisioning"
		case "running":
			phase = "environment_ready"
		case "hibernated", "hibernating":
			phase = "hibernated"
		default:
			phase = "inactive"
		}
	}
	isWorking = phase == "provisioning" || phase == "running" || phase == "needs_human"
	isActive = isWorking || phase == "ready_for_review" || phase == "environment_ready"
	return phase, isActive, isWorking
}

// ExtractEnvironmentPrimaryBranch returns the primary repository's checked-out
// branch (falling back to DefaultBranch) from repos.
func ExtractEnvironmentPrimaryBranch(repos []l1store.EnvironmentRepo) string {
	for _, r := range repos {
		if r.Primary {
			if b := strings.TrimSpace(r.Branch); b != "" {
				return b
			}
			if b := strings.TrimSpace(r.DefaultBranch); b != "" {
				return b
			}
		}
	}
	for _, r := range repos {
		if b := strings.TrimSpace(r.Branch); b != "" {
			return b
		}
		if b := strings.TrimSpace(r.DefaultBranch); b != "" {
			return b
		}
	}
	return ""
}

// InspectWorkspaceLink inspects the live Layer 1 Environment and latest Layer 2
// AgentRun associated with a workspace link, deriving canonical Phase, IsActive,
// IsWorking, PendingHumanQuestion, and latest human-readable ActivitySummary.
func (m *Module) InspectWorkspaceLink(
	ctx context.Context,
	projectID, projectSlug, envID, runID, threadID string,
) WorkspaceLiveInspection {
	projectID = strings.TrimSpace(projectID)
	projectSlug = strings.TrimSpace(projectSlug)
	if strings.EqualFold(projectSlug, "auto") {
		projectSlug = ""
	}
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	threadID = strings.TrimSpace(threadID)

	out := WorkspaceLiveInspection{
		ThreadID:      threadID,
		ProjectID:     projectID,
		ProjectSlug:   projectSlug,
		EnvironmentID: envID,
		Phase:         "inactive",
	}
	if m == nil {
		return out
	}

	var env *l1store.Environment
	envState := ""
	loadEnv := func(targetEnvID string) {
		if targetEnvID == "" || m.hub == nil || m.hub.Store() == nil {
			return
		}
		e, err := m.hub.Store().GetEnvironment(ctx, targetEnvID)
		if err == nil && e != nil {
			env = e
			envState = string(e.State)
		} else if errors.Is(err, l1store.ErrNotFound) {
			env = nil
			envState = "missing"
		}
	}
	if envID != "" {
		loadEnv(envID)
	}

	run := m.resolveInspectedRun(ctx, envID, envState, runID, threadID)
	if run != nil {
		if runEnvID := strings.TrimSpace(run.EnvironmentID); runEnvID != "" && runEnvID != envID {
			envID = runEnvID
			loadEnv(envID)
		}
		if projectID == "" && strings.TrimSpace(run.ProjectID) != "" {
			projectID = strings.TrimSpace(run.ProjectID)
		}
	}
	if env != nil && projectID == "" && strings.TrimSpace(env.ProjectID) != "" {
		projectID = strings.TrimSpace(env.ProjectID)
	}
	if m.hub != nil && m.hub.Store() != nil {
		if projectID != "" {
			if slug := m.lookupProjectSlug(ctx, projectID, projectSlug); slug != "" {
				projectSlug = slug
			}
		} else if projectSlug != "" {
			if p, err := m.hub.Store().GetProjectByIDOrSlug(ctx, projectSlug); err == nil && p != nil {
				projectID = p.ID
				if p.Slug != "" {
					projectSlug = p.Slug
				}
			}
		}
	}

	out.ProjectID = projectID
	out.ProjectSlug = projectSlug
	out.EnvironmentID = envID
	out.EnvironmentState = envState
	if env != nil {
		out.EnvironmentName = strings.TrimSpace(env.Name)
		out.Branch = ExtractEnvironmentPrimaryBranch(env.Repos)
	}

	var runState autoproto.RunState
	hasRun := run != nil
	takeoverActive := false
	if run != nil {
		runState = run.State
		takeoverActive = run.TakeoverActive
		out.RunID = run.ID
		out.RunTitle = strings.TrimSpace(run.Title)
		out.RunState = string(run.State)
		out.CLIAdapter = strings.TrimSpace(run.CLIAdapter)
		out.TakeoverActive = run.TakeoverActive
		out.PRURL = strings.TrimSpace(run.PRURL)
	}

	phase, isActive, isWorking := DeriveWorkspacePhase(envState, hasRun, runState, takeoverActive)
	out.Phase = phase
	out.IsActive = isActive
	out.IsWorking = isWorking

	var latestUpdated time.Time
	considerUpdated := func(t time.Time) {
		if !t.IsZero() && t.After(latestUpdated) {
			latestUpdated = t
		}
	}

	if env != nil {
		considerUpdated(env.UpdatedAt)
		considerUpdated(env.CreatedAt)
		if env.LastActivityAt != nil {
			considerUpdated(*env.LastActivityAt)
		}
	}
	if run != nil {
		latestTurnStartedAt := m.deriveLatestTurnStartedAt(ctx, run)
		if !latestTurnStartedAt.IsZero() {
			out.StartedAt = latestTurnStartedAt.UTC().Format(time.RFC3339)
			considerUpdated(latestTurnStartedAt)
		} else if run.StartedAt != nil && !run.StartedAt.IsZero() {
			out.StartedAt = run.StartedAt.UTC().Format(time.RFC3339)
		} else if !run.CreatedAt.IsZero() {
			out.StartedAt = run.CreatedAt.UTC().Format(time.RFC3339)
		}
		if run.StartedAt != nil && !run.StartedAt.IsZero() {
			considerUpdated(*run.StartedAt)
		}
		considerUpdated(run.CreatedAt)
		if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
			out.FinishedAt = run.FinishedAt.UTC().Format(time.RFC3339)
			considerUpdated(*run.FinishedAt)
		}

		activity, question, evTime := m.extractRunActivitySummary(ctx, run, phase)
		out.ActivitySummary = activity
		out.PendingHumanQuestion = question
		considerUpdated(evTime)
	} else if env != nil {
		if env.StartedAt != nil && !env.StartedAt.IsZero() {
			out.StartedAt = env.StartedAt.UTC().Format(time.RFC3339)
		} else if !env.CreatedAt.IsZero() {
			out.StartedAt = env.CreatedAt.UTC().Format(time.RFC3339)
		}
	}

	if out.ActivitySummary == "" {
		switch {
		case (env != nil && (env.State == l1proto.EnvStateCreating || env.State == l1proto.EnvStateResuming)) ||
			(run != nil && (run.State == autoproto.RunStateProvisioning || run.State == autoproto.RunStateQueued)):
			out.ActivitySummary = "Provisioning VM & preparing repository..."
		case env != nil && env.State == l1proto.EnvStateError && strings.TrimSpace(env.ErrorMessage) != "":
			out.ActivitySummary = truncateSingleLineBridge(env.ErrorMessage, 160)
		}
	}

	if !latestUpdated.IsZero() {
		out.UpdatedAt = latestUpdated.UTC().Format(time.RFC3339)
	}
	return out
}

func (m *Module) resolveInspectedRun(
	ctx context.Context,
	envID, envState, runID, threadID string,
) *autostore.AgentRun {
	if m == nil || m.store == nil || m.store.Base() == nil {
		return nil
	}
	db := m.store.Base().DB()

	// 1. Prefer any currently active run on envID.
	if envID != "" {
		if active, err := m.store.GetActiveRunByEnvironment(ctx, envID); err == nil && active != nil {
			return active
		}
	}

	type runCandidate struct {
		run   *autostore.AgentRun
		rowid int64
	}
	loadByID := func(id string) *runCandidate {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil
		}
		r, err := m.store.GetRun(ctx, id)
		if err != nil || r == nil {
			return nil
		}
		var rid int64
		_ = db.QueryRowContext(ctx, `SELECT rowid FROM agent_runs WHERE id = ?`, r.ID).Scan(&rid)
		return &runCandidate{run: r, rowid: rid}
	}
	queryNewestID := func(query string, args ...any) *runCandidate {
		var id string
		var rid int64
		err := db.QueryRowContext(ctx, query, args...).Scan(&id, &rid)
		if err != nil || strings.TrimSpace(id) == "" {
			return nil
		}
		r, rErr := m.store.GetRun(ctx, id)
		if rErr != nil || r == nil {
			return nil
		}
		return &runCandidate{run: r, rowid: rid}
	}

	var triggerCand *runCandidate
	if threadID != "" {
		triggerCand = queryNewestID(`
			SELECT id, rowid
			FROM agent_runs
			WHERE trigger_type = 'brain_thread' AND trigger_ref = ?
			ORDER BY created_at DESC, rowid DESC
			LIMIT 1
		`, threadID)
		if triggerCand != nil && triggerCand.run.State.IsActive() {
			return triggerCand.run
		}
	}

	var latestEnvCand *runCandidate
	if envID != "" {
		latestEnvCand = queryNewestID(`
			SELECT id, rowid
			FROM agent_runs
			WHERE environment_id = ?
			ORDER BY created_at DESC, rowid DESC
			LIMIT 1
		`, envID)
	}

	explicitCand := loadByID(runID)

	var candidates []*runCandidate
	if latestEnvCand != nil {
		candidates = append(candidates, latestEnvCand)
	}
	if explicitCand != nil {
		// Only consider explicitCand if envID matches (or envID was empty).
		if envID == "" || explicitCand.run.EnvironmentID == envID {
			candidates = append(candidates, explicitCand)
		}
	}
	if triggerCand != nil {
		envDead := envID == "" || envState == "missing" || envState == "destroyed" || envState == "destroying" || envState == "error"
		if envDead || triggerCand.run.EnvironmentID == envID {
			candidates = append(candidates, triggerCand)
		}
	}
	if len(candidates) == 0 && explicitCand != nil {
		return explicitCand.run
	}

	var best *runCandidate
	for _, c := range candidates {
		if c == nil || c.run == nil {
			continue
		}
		if best == nil {
			best = c
			continue
		}
		if c.run.CreatedAt.After(best.run.CreatedAt) ||
			(c.run.CreatedAt.Equal(best.run.CreatedAt) && c.rowid > best.rowid) {
			best = c
		}
	}
	if best != nil {
		return best.run
	}
	return nil
}

type rawRecentRunEvent struct {
	seq       int64
	evType    autoproto.EventType
	payload   string
	createdAt time.Time
}

func (m *Module) deriveLatestTurnStartedAt(ctx context.Context, run *autostore.AgentRun) time.Time {
	if m == nil || m.store == nil || m.store.Base() == nil || run == nil {
		return time.Time{}
	}
	db := m.store.Base().DB()
	rows, err := db.QueryContext(ctx, `
		SELECT seq, type, payload_json, created_at
		FROM run_events
		WHERE run_id = ?
		  AND type IN ('user_message', 'human_reply', 'state_change')
		ORDER BY seq DESC
		LIMIT 60
	`, run.ID)
	if err != nil {
		return time.Time{}
	}
	var ctrl []rawRecentRunEvent
	for rows.Next() {
		var seq int64
		var typeStr, payloadStr string
		var createdRaw any
		if sErr := rows.Scan(&seq, &typeStr, &payloadStr, &createdRaw); sErr != nil {
			continue
		}
		ctrl = append(ctrl, rawRecentRunEvent{
			seq:       seq,
			evType:    autoproto.EventType(strings.TrimSpace(typeStr)),
			payload:   payloadStr,
			createdAt: l1store.ParseSQLiteTime(createdRaw, time.Time{}),
		})
	}
	_ = rows.Close()
	if len(ctrl) == 0 {
		return time.Time{}
	}

	// 1. Skip trailing end-of-turn / pause state_change events (ready_for_review,
	//    verifying, needs_human, or terminal) so we land inside the current/latest turn.
	idx := 0
	for idx < len(ctrl) {
		ev := ctrl[idx]
		if ev.evType != autoproto.EventStateChange {
			break
		}
		st := parseStateChangeRunState(ev.payload)
		if st == autoproto.RunStateQueued || st == autoproto.RunStateProvisioning || st == autoproto.RunStateRunning {
			break
		}
		idx++
	}
	if idx >= len(ctrl) {
		return time.Time{}
	}

	hasPriorTurnBoundaryAfter := func(from int) bool {
		for k := from + 1; k < len(ctrl); k++ {
			if ctrl[k].evType != autoproto.EventStateChange {
				continue
			}
			switch parseStateChangeRunState(ctrl[k].payload) {
			case autoproto.RunStateReadyForReview,
				autoproto.RunStateNeedsHuman,
				autoproto.RunStateCompleted,
				autoproto.RunStateFailed,
				autoproto.RunStateCancelled:
				return true
			}
		}
		return false
	}

	// 2. Walk backward through the current/latest turn's start events until we hit
	//    the previous turn/pause boundary.
	var (
		candidate        time.Time
		userTriggerAt    time.Time
		sawFollowupTurn  bool
		sawPriorBoundary bool
	)
	for ; idx < len(ctrl); idx++ {
		ev := ctrl[idx]
		switch ev.evType {
		case autoproto.EventHumanReply:
			if !ev.createdAt.IsZero() {
				candidate = ev.createdAt
			}
			return candidate

		case autoproto.EventUserMessage:
			if !userTriggerAt.IsZero() {
				// Already captured a newer user_message in this un-bounded segment.
				return candidate
			}
			if !ev.createdAt.IsZero() {
				candidate = ev.createdAt
				userTriggerAt = ev.createdAt
			}
			sawFollowupTurn = true

		case autoproto.EventStateChange:
			st := parseStateChangeRunState(ev.payload)
			switch st {
			case autoproto.RunStateReadyForReview,
				autoproto.RunStateNeedsHuman,
				autoproto.RunStateCompleted,
				autoproto.RunStateFailed,
				autoproto.RunStateCancelled:
				sawPriorBoundary = true
				if !candidate.IsZero() {
					return candidate
				}
				return time.Time{}

			case autoproto.RunStateQueued, autoproto.RunStateProvisioning, autoproto.RunStateRunning:
				if !ev.createdAt.IsZero() {
					if !userTriggerAt.IsZero() {
						if hasPriorTurnBoundaryAfter(idx) {
							candidate = ev.createdAt
						} else if diff := userTriggerAt.Sub(ev.createdAt); diff >= 0 && diff <= 30*time.Second {
							candidate = ev.createdAt
						} else {
							return candidate
						}
					} else {
						candidate = ev.createdAt
					}
				}
			}
		}
	}

	if (sawFollowupTurn || sawPriorBoundary) && !candidate.IsZero() {
		if !sawPriorBoundary && run.StartedAt != nil && !run.StartedAt.IsZero() && candidate.Before(*run.StartedAt) {
			return *run.StartedAt
		}
		return candidate
	}
	return time.Time{}
}

func (m *Module) extractRunActivitySummary(
	ctx context.Context,
	run *autostore.AgentRun,
	phase string,
) (activitySummary string, pendingQuestion string, latestEventTime time.Time) {
	if m == nil || m.store == nil || m.store.Base() == nil || run == nil {
		return "", "", time.Time{}
	}
	db := m.store.Base().DB()
	rows, err := db.QueryContext(ctx, `
		SELECT seq, type, payload_json, created_at
		FROM run_events
		WHERE run_id = ?
		ORDER BY seq DESC
		LIMIT 25
	`, run.ID)
	if err != nil {
		return "", "", time.Time{}
	}
	var events []rawRecentRunEvent
	for rows.Next() {
		var seq int64
		var typeStr, payloadStr string
		var createdRaw any
		if sErr := rows.Scan(&seq, &typeStr, &payloadStr, &createdRaw); sErr != nil {
			continue
		}
		events = append(events, rawRecentRunEvent{
			seq:       seq,
			evType:    autoproto.EventType(strings.TrimSpace(typeStr)),
			payload:   payloadStr,
			createdAt: l1store.ParseSQLiteTime(createdRaw, time.Time{}),
		})
	}
	_ = rows.Close()

	if len(events) > 0 && !events[0].createdAt.IsZero() {
		latestEventTime = events[0].createdAt
	}

	isNeedsHuman := run.State == autoproto.RunStateNeedsHuman
	if isNeedsHuman {
		wantReqID := strings.TrimSpace(run.PendingHumanRequestID)
		if wantReqID != "" {
			answeredInTail := false
			for _, ev := range events {
				if ev.evType == autoproto.EventHumanReply && parseHumanRequestID(ev.payload) == wantReqID {
					answeredInTail = true
					break
				}
				if ev.evType == autoproto.EventHumanRequest && parseHumanRequestID(ev.payload) == wantReqID {
					if q := parseHumanRequestQuestion(ev.payload); q != "" {
						pendingQuestion = truncateSingleLineBridge(q, 500)
						activitySummary = truncateSingleLineBridge(q, 160)
						break
					}
				}
			}
			if pendingQuestion == "" && !answeredInTail {
				hrRows, qErr := db.QueryContext(ctx, `
					SELECT seq, payload_json
					FROM run_events
					WHERE run_id = ? AND type = ?
					ORDER BY seq DESC
					LIMIT 25
				`, run.ID, string(autoproto.EventHumanRequest))
				if qErr == nil {
					var matchedSeq int64
					var matchedPayload string
					for hrRows.Next() {
						var hrSeq int64
						var hrPayload string
						if hrRows.Scan(&hrSeq, &hrPayload) == nil && parseHumanRequestID(hrPayload) == wantReqID {
							matchedSeq = hrSeq
							matchedPayload = hrPayload
							break
						}
					}
					_ = hrRows.Close()
					if matchedSeq > 0 && !m.hasHumanReplyForRequestAfterSeq(ctx, run.ID, matchedSeq, wantReqID) {
						if q := parseHumanRequestQuestion(matchedPayload); q != "" {
							pendingQuestion = truncateSingleLineBridge(q, 500)
							activitySummary = truncateSingleLineBridge(q, 160)
						}
					}
				}
			}
		} else {
			// Defensive fallback when run.State == RunStateNeedsHuman but PendingHumanRequestID is empty:
			// reject any EventHumanRequest whose seq is older than a newer reply, assistant/tool turn, or non-human state_change.
			supersededInTail := false
			for _, ev := range events {
				if isHumanRequestSupersedingEvent(ev.evType, ev.payload) {
					supersededInTail = true
					break
				}
				if ev.evType == autoproto.EventHumanRequest {
					if q := parseHumanRequestQuestion(ev.payload); q != "" {
						pendingQuestion = truncateSingleLineBridge(q, 500)
						activitySummary = truncateSingleLineBridge(q, 160)
					}
					break
				}
			}
			if pendingQuestion == "" && !supersededInTail {
				var hrSeq int64
				var hrPayload string
				if qErr := db.QueryRowContext(ctx, `
					SELECT seq, payload_json
					FROM run_events
					WHERE run_id = ? AND type = ?
					ORDER BY seq DESC
					LIMIT 1
				`, run.ID, string(autoproto.EventHumanRequest)).Scan(&hrSeq, &hrPayload); qErr == nil && hrSeq > 0 {
					if !m.hasSupersedingRunEventAfterSeq(ctx, run.ID, hrSeq) {
						if q := parseHumanRequestQuestion(hrPayload); q != "" {
							pendingQuestion = truncateSingleLineBridge(q, 500)
							activitySummary = truncateSingleLineBridge(q, 160)
						}
					}
				}
			}
		}
	}

	if activitySummary != "" {
		return activitySummary, pendingQuestion, latestEventTime
	}

	isFailed := run.State == autoproto.RunStateFailed || phase == "failed"
	scanSummaryFromEvents := func(list []rawRecentRunEvent, initialSawCompletion bool) (string, bool) {
		sawNewerCompletion := initialSawCompletion
		for _, ev := range list {
			if ev.evType == autoproto.EventAssistantMessage ||
				(ev.evType == autoproto.EventStateChange && parseStateChangeRunState(ev.payload) == autoproto.RunStateReadyForReview) {
				sawNewerCompletion = true
			}
			if ev.evType == autoproto.EventProgress && sawNewerCompletion && isAuthProgressEvent(json.RawMessage(ev.payload)) {
				continue
			}
			if ev.evType == autoproto.EventStateChange && !isNeedsHuman && !isFailed &&
				isAuthOrExpiredStateReason(parseStateChangeReason(ev.payload)) {
				continue
			}
			if s := summarizeRunEventPayload(ev.evType, ev.payload, isFailed, isNeedsHuman); s != "" {
				return truncateSingleLineBridge(s, 160), sawNewerCompletion
			}
		}
		return "", sawNewerCompletion
	}

	sawCompletion := false
	activitySummary, sawCompletion = scanSummaryFromEvents(events, sawCompletion)
	if activitySummary == "" && len(events) >= 25 {
		fbRows, fbErr := db.QueryContext(ctx, `
			SELECT seq, type, payload_json, created_at
			FROM run_events
			WHERE run_id = ?
			  AND type IN ('assistant_message', 'progress', 'tool_call', 'plan', 'error', 'user_message', 'human_reply', 'state_change')
			ORDER BY seq DESC
			LIMIT 15
		`, run.ID)
		if fbErr == nil {
			var fbEvents []rawRecentRunEvent
			for fbRows.Next() {
				var seq int64
				var typeStr, payloadStr string
				var createdRaw any
				if fbRows.Scan(&seq, &typeStr, &payloadStr, &createdRaw) == nil {
					fbEvents = append(fbEvents, rawRecentRunEvent{
						seq:       seq,
						evType:    autoproto.EventType(strings.TrimSpace(typeStr)),
						payload:   payloadStr,
						createdAt: l1store.ParseSQLiteTime(createdRaw, time.Time{}),
					})
				}
			}
			_ = fbRows.Close()
			activitySummary, _ = scanSummaryFromEvents(fbEvents, sawCompletion)
		}
	}
	return activitySummary, pendingQuestion, latestEventTime
}

func (m *Module) hasHumanReplyForRequestAfterSeq(ctx context.Context, runID string, afterSeq int64, wantReqID string) bool {
	if m == nil || m.store == nil || m.store.Base() == nil {
		return false
	}
	rows, err := m.store.Base().DB().QueryContext(ctx, `
		SELECT payload_json
		FROM run_events
		WHERE run_id = ? AND seq > ? AND type = ?
		ORDER BY seq DESC
	`, runID, afterSeq, string(autoproto.EventHumanReply))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var payload string
		if rows.Scan(&payload) == nil {
			rid := parseHumanRequestID(payload)
			if rid == "" || rid == wantReqID {
				return true
			}
		}
	}
	return false
}

func (m *Module) hasSupersedingRunEventAfterSeq(ctx context.Context, runID string, afterSeq int64) bool {
	if m == nil || m.store == nil || m.store.Base() == nil {
		return false
	}
	rows, err := m.store.Base().DB().QueryContext(ctx, `
		SELECT type, payload_json
		FROM run_events
		WHERE run_id = ? AND seq > ?
		ORDER BY seq DESC
	`, runID, afterSeq)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var typeStr, payload string
		if rows.Scan(&typeStr, &payload) == nil {
			if isHumanRequestSupersedingEvent(autoproto.EventType(strings.TrimSpace(typeStr)), payload) {
				return true
			}
		}
	}
	return false
}

func parseHumanRequestID(payloadJSON string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil || m == nil {
		return ""
	}
	return strings.TrimSpace(firstNonEmpty(
		bridgeMapString(m, "request_id"),
		bridgeMapString(m, "id"),
	))
}

func parseStateChangeRunState(payloadJSON string) autoproto.RunState {
	var m map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil || m == nil {
		return ""
	}
	return autoproto.RunState(strings.TrimSpace(bridgeMapString(m, "state")))
}

func parseStateChangeReason(payloadJSON string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil || m == nil {
		return ""
	}
	return bridgeMapString(m, "reason")
}

func isHumanRequestSupersedingEvent(evType autoproto.EventType, payloadJSON string) bool {
	switch evType {
	case autoproto.EventHumanReply, autoproto.EventAssistantMessage, autoproto.EventToolCall:
		return true
	case autoproto.EventStateChange:
		st := parseStateChangeRunState(payloadJSON)
		return st == autoproto.RunStateRunning ||
			st == autoproto.RunStateVerifying ||
			st == autoproto.RunStateReadyForReview ||
			st.IsTerminal()
	default:
		return false
	}
}

func parseHumanRequestQuestion(payloadJSON string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil || m == nil {
		return ""
	}
	return firstNonEmpty(
		bridgeMapString(m, "question"),
		bridgeMapString(m, "reason"),
		bridgeMapString(m, "prompt"),
		bridgeMapString(m, "message"),
		bridgeMapString(m, "text"),
	)
}

func summarizeRunEventPayload(evType autoproto.EventType, payloadJSON string, isFailed bool, isNeedsHuman bool) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil || m == nil {
		return ""
	}
	switch evType {
	case autoproto.EventProgress:
		return firstNonEmpty(
			bridgeMapString(m, "summary"),
			bridgeMapString(m, "phase"),
			bridgeMapString(m, "message"),
			bridgeMapString(m, "text"),
		)
	case autoproto.EventError:
		if !isFailed {
			return ""
		}
		return firstNonEmpty(
			bridgeMapString(m, "message"),
			bridgeMapString(m, "error"),
			bridgeMapString(m, "text"),
		)
	case autoproto.EventToolCall:
		name := firstNonEmpty(
			bridgeMapString(m, "name"),
			bridgeMapString(m, "tool"),
			bridgeMapString(m, "recipient_name"),
		)
		detail := extractToolCallDetail(m)
		if name != "" && detail != "" {
			return name + ": " + detail
		}
		if name != "" {
			return "Running " + name
		}
		return detail
	case autoproto.EventAssistantMessage, autoproto.EventPlan:
		raw := firstNonEmpty(
			bridgeMapString(m, "text"),
			bridgeMapString(m, "thinking"),
			bridgeMapString(m, "message"),
			bridgeMapString(m, "summary"),
		)
		return firstNonEmptyLineBridge(raw)
	case autoproto.EventStateChange:
		return bridgeMapString(m, "reason")
	case autoproto.EventHumanReply, autoproto.EventUserMessage:
		raw := firstNonEmpty(
			bridgeMapString(m, "reply"),
			bridgeMapString(m, "message"),
			bridgeMapString(m, "text"),
		)
		return firstNonEmptyLineBridge(raw)
	case autoproto.EventHumanRequest:
		if !isNeedsHuman {
			return ""
		}
		return firstNonEmpty(
			bridgeMapString(m, "question"),
			bridgeMapString(m, "reason"),
		)
	default:
		return ""
	}
}

func extractToolCallDetail(m map[string]any) string {
	keys := []string{"command", "cmd", "file_path", "path", "target_file", "file", "pattern", "query", "url", "description"}
	if rawIn, ok := m["input"]; ok && rawIn != nil {
		switch inVal := rawIn.(type) {
		case map[string]any:
			for _, k := range keys {
				if v := bridgeMapString(inVal, k); v != "" {
					return firstNonEmptyLineBridge(v)
				}
			}
		case string:
			trimmed := strings.TrimSpace(inVal)
			if strings.HasPrefix(trimmed, "{") {
				var parsed map[string]any
				if json.Unmarshal([]byte(trimmed), &parsed) == nil {
					for _, k := range keys {
						if v := bridgeMapString(parsed, k); v != "" {
							return firstNonEmptyLineBridge(v)
						}
					}
				}
			} else if trimmed != "" {
				return firstNonEmptyLineBridge(trimmed)
			}
		}
	}
	for _, k := range keys {
		if v := bridgeMapString(m, k); v != "" {
			return firstNonEmptyLineBridge(v)
		}
	}
	return ""
}

func bridgeMapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case fmt.Stringer:
		return strings.TrimSpace(s.String())
	case float64, int, int64, bool:
		return strings.TrimSpace(fmt.Sprint(s))
	case sql.NullString:
		return strings.TrimSpace(s.String)
	default:
		return ""
	}
}

func firstNonEmptyLineBridge(s string) string {
	for _, line := range strings.Split(s, "\n") {
		clean := strings.TrimSpace(line)
		clean = strings.TrimLeft(clean, "#*-•> ")
		clean = strings.TrimSpace(clean)
		if clean != "" {
			return clean
		}
	}
	return ""
}

func truncateSingleLineBridge(s string, maxRunes int) string {
	single := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if single == "" || maxRunes <= 0 {
		return single
	}
	if utf8.RuneCountInString(single) <= maxRunes {
		return single
	}
	runes := []rune(single)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
