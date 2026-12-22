//go:build !coreonly

package main

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

const (
	brainCompiledIn                 = true
	assistantActivityThrottleWindow = 800 * time.Millisecond
)

func attachBrainServer(h *hub.Hub, cfg serverConfig, autoMod any) error {
	if !cfg.Brain {
		return nil
	}
	brainDir := strings.TrimSpace(cfg.BrainDir)
	if brainDir == "" && strings.TrimSpace(cfg.DataDir) != "" {
		brainDir = filepath.Join(cfg.DataDir, "brain")
	}
	am, _ := autoMod.(*autoserver.Module)
	brainMod, err := brainserver.Attach(h, brainserver.Config{
		BrainDir: brainDir,
		WorkspaceBridge: &litchiWorkspaceBridge{
			hub:  h,
			auto: am,
		},
	})
	if err != nil {
		return err
	}
	wireBrainWorkspaceLifecycleHooks(h, brainMod, am, assistantActivityThrottleWindow)
	return nil
}

func wireBrainWorkspaceLifecycleHooks(
	h *hub.Hub,
	brainMod *brainserver.Module,
	am *autoserver.Module,
	throttleInterval time.Duration,
) {
	if h == nil || brainMod == nil {
		return
	}
	if throttleInterval <= 0 {
		throttleInterval = assistantActivityThrottleWindow
	}

	notifyAsync := func(envID, runID, triggerThreadID string) {
		h.SpawnBackground(func() {
			nCtx, cancel := context.WithTimeout(h.Context(), 5*time.Second)
			defer cancel()
			brainMod.NotifyWorkspaceActivity(nCtx, envID, runID, triggerThreadID)
		})
	}

	h.RegisterEnvLifecycleHook(hub.EnvLifecycleHook{
		AfterResume: func(_ context.Context, env *l1store.Environment) {
			if env != nil {
				notifyAsync(env.ID, "", "")
			}
		},
		OnStateChange: func(_ context.Context, env *l1store.Environment, _, _ l1proto.EnvState, _ string) {
			if env != nil {
				notifyAsync(env.ID, "", "")
			}
		},
	})

	if am != nil && am.Broker() != nil {
		throttler := newRunActivityThrottler(throttleInterval, func(runID string) {
			notifyAsync("", runID, "")
		})
		unsub := am.Broker().RegisterObserver(func(env autoserver.RunStreamEnvelope) {
			if env.Run != nil {
				trigThreadID := ""
				if env.Run.TriggerType == "brain_thread" {
					trigThreadID = strings.TrimSpace(env.Run.TriggerRef)
				}
				throttler.markImmediate(env.Run.ID, env.Run.State.IsTerminal())
				notifyAsync(env.Run.EnvironmentID, env.Run.ID, trigThreadID)
				return
			}
			if env.Event != nil {
				runID := strings.TrimSpace(env.Event.RunID)
				if runID == "" {
					return
				}
				switch env.Event.Type {
				case autoproto.EventHumanRequest,
					autoproto.EventProgress,
					autoproto.EventToolCall,
					autoproto.EventError,
					autoproto.EventStateChange,
					autoproto.EventTakeoverChange:
					throttler.markImmediate(runID, false)
					notifyAsync("", runID, "")
				case autoproto.EventAssistantMessage, autoproto.EventPlan:
					throttler.trigger(runID)
				}
			}
		})
		h.RegisterCloseHook(func() {
			unsub()
			throttler.Close()
		})
	}
}

type runThrottleState struct {
	lastSent time.Time
	timer    *time.Timer
}

type runActivityThrottler struct {
	mu       sync.Mutex
	closed   bool
	interval time.Duration
	emit     func(runID string)
	states   map[string]*runThrottleState
}

func newRunActivityThrottler(interval time.Duration, emit func(runID string)) *runActivityThrottler {
	return &runActivityThrottler{
		interval: interval,
		emit:     emit,
		states:   make(map[string]*runThrottleState),
	}
}

func (t *runActivityThrottler) trigger(runID string) {
	runID = strings.TrimSpace(runID)
	if t == nil || runID == "" || t.emit == nil {
		return
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	now := time.Now()
	st, ok := t.states[runID]
	if !ok {
		st = &runThrottleState{}
		t.states[runID] = st
	}
	elapsed := now.Sub(st.lastSent)
	if st.lastSent.IsZero() || elapsed >= t.interval {
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.lastSent = now
		t.mu.Unlock()
		t.emit(runID)
		return
	}
	if st.timer == nil {
		wait := t.interval - elapsed
		rid := runID
		st.timer = time.AfterFunc(wait, func() {
			t.mu.Lock()
			if t.closed {
				t.mu.Unlock()
				return
			}
			cur, exists := t.states[rid]
			if !exists {
				t.mu.Unlock()
				return
			}
			cur.timer = nil
			cur.lastSent = time.Now()
			t.mu.Unlock()
			t.emit(rid)
		})
	}
	t.mu.Unlock()
}

func (t *runActivityThrottler) markImmediate(runID string, terminal bool) {
	runID = strings.TrimSpace(runID)
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	st, ok := t.states[runID]
	if ok && st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	if terminal {
		delete(t.states, runID)
		return
	}
	if !ok {
		st = &runThrottleState{}
		t.states[runID] = st
	}
	st.lastSent = time.Now()
}

func (t *runActivityThrottler) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.closed = true
	for _, st := range t.states {
		if st != nil && st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
	}
	t.states = make(map[string]*runThrottleState)
	t.mu.Unlock()
}

// litchiWorkspaceBridge adapts Layer 1 *hub.Hub and Layer 2 *autoserver.Module
// to circuit.WorkspaceBridge inside cmd/litchi-server so internal/brain and
// internal/autonomous have zero direct or transitive imports of each other.
type litchiWorkspaceBridge struct {
	hub  *hub.Hub
	auto *autoserver.Module
}

func (b *litchiWorkspaceBridge) ListProjects(ctx context.Context) ([]circuit.ProjectSummary, error) {
	if b == nil || b.hub == nil || b.hub.Store() == nil {
		return nil, nil
	}
	projects, err := b.hub.Store().ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]circuit.ProjectSummary, 0, len(projects))
	for _, p := range projects {
		slug := strings.TrimSpace(p.Slug)
		if slug == "" {
			slug = p.ID
		}
		repos := p.EffectiveRepos()
		repoURLs := make([]string, 0, len(repos))
		primaryURL := strings.TrimSpace(p.RepoURL)
		defaultBranch := strings.TrimSpace(p.DefaultBranch)
		for _, r := range repos {
			if u := strings.TrimSpace(r.URL); u != "" {
				repoURLs = append(repoURLs, u)
				if primaryURL == "" || r.Primary {
					primaryURL = u
				}
			}
			if defaultBranch == "" && strings.TrimSpace(r.DefaultBranch) != "" {
				defaultBranch = strings.TrimSpace(r.DefaultBranch)
			}
		}
		out = append(out, circuit.ProjectSummary{
			ID:            p.ID,
			Slug:          slug,
			Name:          p.Name,
			RepoURL:       primaryURL,
			DefaultBranch: defaultBranch,
			RepoURLs:      repoURLs,
		})
	}
	return out, nil
}

func (b *litchiWorkspaceBridge) LaunchWorkspace(ctx context.Context, in circuit.WorkspaceLaunchInput) (*circuit.WorkspaceLaunchResult, error) {
	if b == nil || b.hub == nil {
		return nil, errors.New("workspace bridge is not initialized")
	}
	if b.auto != nil {
		out, err := b.auto.LaunchWorkspace(ctx, autoserver.WorkspaceLaunchRequest{
			ThreadID:              in.ThreadID,
			ProjectSlug:           in.ProjectSlug,
			Title:                 in.Title,
			Prompt:                in.Prompt,
			CLIAdapter:            in.CLIAdapter,
			RunMode:               in.RunMode,
			RepoURL:               in.RepoURL,
			Branch:                in.Branch,
			PRURL:                 in.PRURL,
			FetchRef:              in.FetchRef,
			HeadRepoURL:           in.HeadRepoURL,
			HeadSHA:               in.HeadSHA,
			ExistingEnvironmentID: in.ExistingEnvironmentID,
			ExistingRunID:         in.ExistingRunID,
			ReuseWorkspace:        in.ReuseWorkspace,
		})
		if err != nil {
			return nil, err
		}
		return &circuit.WorkspaceLaunchResult{
			ProjectID:     out.ProjectID,
			ProjectSlug:   out.ProjectSlug,
			EnvironmentID: out.EnvironmentID,
			RunID:         out.RunID,
			Reused:        out.Reused,
			Mode:          out.Mode,
		}, nil
	}

	// Fallback when --autonomous=false: pure Layer 1 environment_only launches still work.
	if !strings.EqualFold(strings.TrimSpace(in.RunMode), "environment_only") {
		return nil, errors.New("autonomous runner is disabled (--autonomous=false); cannot launch agent_run workspace")
	}
	if in.ReuseWorkspace && strings.TrimSpace(in.ExistingEnvironmentID) != "" {
		env, err := b.hub.GetEnvironment(ctx, strings.TrimSpace(in.ExistingEnvironmentID))
		if err == nil && env != nil && env.State != l1proto.EnvStateDestroyed && env.State != l1proto.EnvStateError {
			if env.State == l1proto.EnvStateHibernated {
				_, _ = b.hub.ResumeEnvironment(ctx, env.ID, hub.ResumeEnvironmentRequest{WaitReady: false})
			}
			b.hub.TouchEnvironmentActivity(env.ID)
			projSlug := strings.TrimSpace(in.ProjectSlug)
			if env.ProjectID != "" {
				if p, pErr := b.hub.Store().GetProject(ctx, env.ProjectID); pErr == nil && p != nil && p.Slug != "" {
					projSlug = p.Slug
				}
			}
			return &circuit.WorkspaceLaunchResult{
				ProjectID:     env.ProjectID,
				ProjectSlug:   projSlug,
				EnvironmentID: env.ID,
				Reused:        true,
				Mode:          "reused_environment",
			}, nil
		}
	}

	repoURL := strings.TrimSpace(in.RepoURL)
	branch := strings.TrimSpace(in.Branch)
	fetchRef := strings.TrimSpace(in.FetchRef)
	headRepoURL := strings.TrimSpace(in.HeadRepoURL)
	proj, err := b.resolveLayer1BridgeProject(ctx, in.ProjectSlug, repoURL)
	if err != nil {
		return nil, err
	}
	var projID, projSlug string
	if proj != nil {
		projID = proj.ID
		projSlug = firstNonEmptyStr(proj.Slug, proj.ID)
	}

	branchOverrides := buildLayer1RepoOverrides(proj, repoURL, branch)
	refOverrides := buildLayer1RepoOverrides(proj, repoURL, fetchRef)
	headRepoOverrides := buildLayer1RepoOverrides(proj, repoURL, headRepoURL)

	var repos []l1store.EnvironmentRepo
	if (proj == nil || len(proj.EffectiveRepos()) == 0) && repoURL != "" {
		repos = []l1store.EnvironmentRepo{{
			Name:          "workspace",
			URL:           repoURL,
			Branch:        firstNonEmptyStr(branch, "main"),
			DefaultBranch: "main",
			Ref:           fetchRef,
			HeadRepoURL:   headRepoURL,
			Path:          "/workspace",
			Primary:       true,
		}}
	}

	title := firstNonEmptyStr(strings.TrimSpace(in.Title), "brain-workspace")
	envResp, _, err := b.hub.CreateEnvironment(ctx, hub.CreateEnvironmentRequest{
		Name:                 title,
		ProjectID:            projID,
		ProjectSlug:          projSlug,
		Repos:                repos,
		BranchOverrides:      branchOverrides,
		RefOverrides:         refOverrides,
		HeadRepoURLOverrides: headRepoOverrides,
		Persistent:           true,
		WaitReady:            false,
	})
	if err != nil {
		return nil, err
	}
	return &circuit.WorkspaceLaunchResult{
		ProjectID:     firstNonEmptyStr(projID, envResp.ProjectID),
		ProjectSlug:   projSlug,
		EnvironmentID: envResp.ID,
		Reused:        false,
		Mode:          "new_environment",
	}, nil
}

func (b *litchiWorkspaceBridge) InspectWorkspaces(
	ctx context.Context,
	links []circuit.WorkspaceLinkRef,
) (map[string]circuit.WorkspaceLiveStatus, error) {
	out := make(map[string]circuit.WorkspaceLiveStatus, len(links))
	if b == nil || b.hub == nil || b.hub.Store() == nil || len(links) == 0 {
		return out, nil
	}

	for _, link := range links {
		tid := strings.TrimSpace(link.ThreadID)
		if tid == "" {
			continue
		}
		if b.auto != nil {
			ins := b.auto.InspectWorkspaceLink(
				ctx,
				link.ProjectID,
				link.ProjectSlug,
				link.EnvironmentID,
				link.RunID,
				tid,
			)
			out[tid] = circuit.WorkspaceLiveStatus{
				ThreadID:             firstNonEmptyStr(ins.ThreadID, tid),
				ProjectID:            ins.ProjectID,
				ProjectSlug:          ins.ProjectSlug,
				EnvironmentID:        ins.EnvironmentID,
				EnvironmentName:      ins.EnvironmentName,
				EnvironmentState:     ins.EnvironmentState,
				Branch:               ins.Branch,
				RunID:                ins.RunID,
				RunTitle:             ins.RunTitle,
				RunState:             ins.RunState,
				CLIAdapter:           ins.CLIAdapter,
				TakeoverActive:       ins.TakeoverActive,
				PendingHumanQuestion: ins.PendingHumanQuestion,
				PRURL:                ins.PRURL,
				Phase:                ins.Phase,
				IsActive:             ins.IsActive,
				IsWorking:            ins.IsWorking,
				ActivitySummary:      ins.ActivitySummary,
				StartedAt:            ins.StartedAt,
				UpdatedAt:            ins.UpdatedAt,
				FinishedAt:           ins.FinishedAt,
			}
			continue
		}

		out[tid] = b.inspectLayer1EnvironmentOnly(ctx, link)
	}
	return out, nil
}

func (b *litchiWorkspaceBridge) DestroyWorkspace(ctx context.Context, environmentID string) error {
	envID := strings.TrimSpace(environmentID)
	if envID == "" {
		return nil
	}
	if b == nil || b.hub == nil {
		return errors.New("workspace bridge is not initialized")
	}
	err := b.hub.DestroyEnvironment(ctx, envID, true)
	if err == nil || errors.Is(err, l1store.ErrNotFound) || strings.Contains(strings.ToLower(err.Error()), "environment not found") {
		return nil
	}
	return err
}

func (b *litchiWorkspaceBridge) inspectLayer1EnvironmentOnly(
	ctx context.Context,
	link circuit.WorkspaceLinkRef,
) circuit.WorkspaceLiveStatus {
	tid := strings.TrimSpace(link.ThreadID)
	projID := strings.TrimSpace(link.ProjectID)
	projSlug := strings.TrimSpace(link.ProjectSlug)
	if strings.EqualFold(projSlug, "auto") {
		projSlug = ""
	}
	envID := strings.TrimSpace(link.EnvironmentID)

	st := circuit.WorkspaceLiveStatus{
		ThreadID:      tid,
		ProjectID:     projID,
		ProjectSlug:   projSlug,
		EnvironmentID: envID,
		Phase:         "inactive",
	}

	var env *l1store.Environment
	envState := ""
	if envID != "" {
		e, err := b.hub.Store().GetEnvironment(ctx, envID)
		if err == nil && e != nil {
			env = e
			envState = string(e.State)
		} else if errors.Is(err, l1store.ErrNotFound) {
			envState = "missing"
		}
	}
	if env != nil {
		st.EnvironmentName = strings.TrimSpace(env.Name)
		st.Branch = autoserver.ExtractEnvironmentPrimaryBranch(env.Repos)
		if projID == "" && strings.TrimSpace(env.ProjectID) != "" {
			projID = strings.TrimSpace(env.ProjectID)
		}
		if env.StartedAt != nil && !env.StartedAt.IsZero() {
			st.StartedAt = env.StartedAt.UTC().Format(time.RFC3339)
		} else if !env.CreatedAt.IsZero() {
			st.StartedAt = env.CreatedAt.UTC().Format(time.RFC3339)
		}
		updated := env.UpdatedAt
		if env.LastActivityAt != nil && env.LastActivityAt.After(updated) {
			updated = *env.LastActivityAt
		}
		if !updated.IsZero() {
			st.UpdatedAt = updated.UTC().Format(time.RFC3339)
		}
	}
	if projID != "" {
		if p, err := b.hub.Store().GetProject(ctx, projID); err == nil && p != nil {
			projSlug = firstNonEmptyStr(p.Slug, p.ID)
		}
	} else if projSlug != "" {
		if p, err := b.hub.Store().GetProjectByIDOrSlug(ctx, projSlug); err == nil && p != nil {
			projID = p.ID
			projSlug = firstNonEmptyStr(p.Slug, p.ID)
		}
	}

	st.ProjectID = projID
	st.ProjectSlug = projSlug
	st.EnvironmentState = envState

	phase, isActive, isWorking := autoserver.DeriveWorkspacePhase(envState, false, "", false)
	st.Phase = phase
	st.IsActive = isActive
	st.IsWorking = isWorking

	switch {
	case env != nil && (env.State == l1proto.EnvStateCreating || env.State == l1proto.EnvStateResuming):
		st.ActivitySummary = "Provisioning VM & preparing repository..."
	case env != nil && env.State == l1proto.EnvStateError && strings.TrimSpace(env.ErrorMessage) != "":
		msg := strings.Join(strings.Fields(strings.TrimSpace(env.ErrorMessage)), " ")
		if utf8.RuneCountInString(msg) > 160 {
			r := []rune(msg)
			msg = strings.TrimSpace(string(r[:159])) + "…"
		}
		st.ActivitySummary = msg
	}
	return st
}

func (b *litchiWorkspaceBridge) resolveLayer1BridgeProject(ctx context.Context, slugOrID, repoURL string) (*l1store.Project, error) {
	key := strings.TrimSpace(slugOrID)
	repoURL = strings.TrimSpace(repoURL)
	if key != "" && !strings.EqualFold(key, "auto") {
		p, err := b.hub.Store().GetProjectByIDOrSlug(ctx, key)
		if err != nil {
			return nil, err
		}
		if repoURL == "" || len(p.EffectiveRepos()) == 0 || layer1ProjectContainsRepoURL(*p, repoURL) {
			return p, nil
		}
	}
	projects, err := b.hub.Store().ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	if repoURL != "" {
		for i := range projects {
			if len(projects[i].EffectiveRepos()) > 0 && layer1ProjectContainsRepoURL(projects[i], repoURL) {
				cp := projects[i]
				return &cp, nil
			}
		}
		return nil, nil
	}
	if len(projects) == 1 {
		cp := projects[0]
		return &cp, nil
	}
	if len(projects) > 1 {
		return nil, errors.New("multiple projects registered; specify a project_slug or repo_url")
	}
	return nil, nil
}

func layer1RepoURLMatches(candURL, targetURL string) bool {
	candURL = strings.TrimSpace(candURL)
	targetURL = strings.TrimSpace(targetURL)
	if candURL == "" || targetURL == "" {
		return false
	}
	if tFull := parseGitHubFullName(targetURL); tFull != "" {
		if cFull := parseGitHubFullName(candURL); cFull != "" {
			return strings.EqualFold(cFull, tFull)
		}
	}
	normCand := strings.TrimSuffix(strings.TrimRight(candURL, "/"), ".git")
	normTarget := strings.TrimSuffix(strings.TrimRight(targetURL, "/"), ".git")
	return normCand != "" && strings.EqualFold(normCand, normTarget)
}

func layer1ProjectContainsRepoURL(proj l1store.Project, repoURL string) bool {
	eff := proj.EffectiveRepos()
	if len(eff) == 0 || strings.TrimSpace(repoURL) == "" {
		return false
	}
	for _, r := range eff {
		if layer1RepoURLMatches(r.URL, repoURL) {
			return true
		}
	}
	return false
}

func buildLayer1RepoOverrides(proj *l1store.Project, repoURL, val string) map[string]string {
	val = strings.TrimSpace(val)
	if val == "" {
		return nil
	}
	overrides := map[string]string{}
	if proj != nil {
		eff := proj.EffectiveRepos()
		targetName := ""
		if strings.TrimSpace(repoURL) != "" {
			for _, r := range eff {
				if layer1RepoURLMatches(r.URL, repoURL) {
					targetName = strings.TrimSpace(r.Name)
					break
				}
			}
		}
		if targetName == "" {
			for _, r := range eff {
				if r.Primary && strings.TrimSpace(r.Name) != "" {
					targetName = strings.TrimSpace(r.Name)
					break
				}
			}
		}
		if targetName == "" && len(eff) > 0 {
			targetName = strings.TrimSpace(eff[0].Name)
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

func parseGitHubFullName(repoURL string) string {
	raw := strings.TrimSpace(repoURL)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "git@") {
		if idx := strings.Index(raw, ":"); idx >= 0 {
			pathPart := strings.TrimSuffix(strings.TrimPrefix(raw[idx+1:], "/"), ".git")
			parts := strings.Split(pathPart, "/")
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				return parts[0] + "/" + parts[1]
			}
		}
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	pathPart := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(pathPart, "/")
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return parts[0] + "/" + parts[1]
	}
	return ""
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
