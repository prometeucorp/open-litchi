package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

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

				if candidate != nil {
					if candidate.State == autoproto.RunStateProvisioning &&
						env.State != l1proto.EnvStateRunning &&
						env.State != l1proto.EnvStateHibernated {
						evPayload, _ := json.Marshal(map[string]any{"message": prompt})
						if ev, aErr := m.store.AppendRunEvent(ctx, candidate.ID, autoproto.EventUserMessage, evPayload); aErr == nil {
							m.broker.PublishEvent(candidate.ID, ev)
						}
						m.hub.TouchEnvironmentActivity(env.ID)
						return &WorkspaceLaunchOutcome{
							ProjectID:     projID,
							ProjectSlug:   projSlug,
							EnvironmentID: env.ID,
							RunID:         candidate.ID,
							Reused:        true,
							Mode:          "followup_message",
						}, nil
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

				attachedRun, err := m.LaunchRun(ctx, CreateRunRequest{
					EnvironmentID:     env.ID,
					ForceAcquireLease: true,
					Title:             title,
					Prompt:            prompt,
					CLIAdapter:        cliAdapter,
					TriggerType:       "brain_thread",
					TriggerRef:        threadRef,
				})
				if err != nil {
					return nil, err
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

	proj, err := m.resolveBridgeProject(ctx, req.ProjectSlug)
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

	if runMode == "environment_only" {
		envResp, _, err := m.hub.CreateEnvironment(ctx, hub.CreateEnvironmentRequest{
			Name:        title,
			ProjectID:   projID,
			ProjectSlug: projSlug,
			Persistent:  true,
			WaitReady:   false,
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

	newRun, err := m.LaunchRun(ctx, CreateRunRequest{
		ProjectID:   projID,
		ProjectSlug: projSlug,
		Persistent:  true,
		Title:       title,
		Prompt:      prompt,
		CLIAdapter:  cliAdapter,
		TriggerType: "brain_thread",
		TriggerRef:  threadRef,
	})
	if err != nil {
		return nil, err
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

func (m *Module) resolveBridgeProject(ctx context.Context, slugOrID string) (*l1store.Project, error) {
	key := strings.TrimSpace(slugOrID)
	if key != "" && !strings.EqualFold(key, "auto") {
		proj, err := m.hub.Store().GetProjectByIDOrSlug(ctx, key)
		if err != nil {
			return nil, err
		}
		return proj, nil
	}
	projects, err := m.hub.Store().ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	if len(projects) > 0 {
		p := projects[0]
		return &p, nil
	}
	return nil, nil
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
