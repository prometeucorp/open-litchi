//go:build !coreonly

package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	autoserver "github.com/prometeucorp/open-litchi/internal/autonomous/server"
	"github.com/prometeucorp/open-litchi/internal/brain/circuit"
	brainserver "github.com/prometeucorp/open-litchi/internal/brain/server"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
)

const brainCompiledIn = true

func attachBrainServer(h *hub.Hub, cfg serverConfig, autoMod any) error {
	if !cfg.Brain {
		return nil
	}
	brainDir := strings.TrimSpace(cfg.BrainDir)
	if brainDir == "" && strings.TrimSpace(cfg.DataDir) != "" {
		brainDir = filepath.Join(cfg.DataDir, "brain")
	}
	am, _ := autoMod.(*autoserver.Module)
	_, err := brainserver.Attach(h, brainserver.Config{
		BrainDir: brainDir,
		WorkspaceBridge: &litchiWorkspaceBridge{
			hub:  h,
			auto: am,
		},
	})
	return err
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

	var projID, projSlug string
	key := strings.TrimSpace(in.ProjectSlug)
	if key != "" && !strings.EqualFold(key, "auto") {
		proj, err := b.hub.Store().GetProjectByIDOrSlug(ctx, key)
		if err != nil {
			return nil, err
		}
		projID = proj.ID
		projSlug = firstNonEmptyStr(proj.Slug, proj.ID)
	} else if projects, err := b.hub.Store().ListProjects(ctx); err == nil && len(projects) > 0 {
		projID = projects[0].ID
		projSlug = firstNonEmptyStr(projects[0].Slug, projects[0].ID)
	}

	title := firstNonEmptyStr(strings.TrimSpace(in.Title), "brain-workspace")
	envResp, _, err := b.hub.CreateEnvironment(ctx, hub.CreateEnvironmentRequest{
		Name:        title,
		ProjectID:   projID,
		ProjectSlug: projSlug,
		Persistent:  true,
		WaitReady:   false,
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

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
