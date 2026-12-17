package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
)

func TestLaunchWorkspaceOneToOneReuseAndFollowUp(t *testing.T) {
	s := newTestStack(t, nil, nil)
	fn := s.connectNode("node-bridge-1")

	// Register a project so project_slug="auto" and explicit slug resolution work.
	resp := s.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"name":           "Payments API",
		"slug":           "payments-api",
		"repo_url":       "https://github.com/acme/payments-api.git",
		"default_branch": "main",
		"blueprint_yaml": "version: 2\nagent:\n  default_cli: claude-code\n",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status=%d", resp.StatusCode)
	}
	var proj struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	decodeJSON(t, resp, &proj)

	ctx := context.Background()

	// 1. Initial LaunchWorkspace creates 1 environment + 1 agent_run with TriggerType="brain_thread".
	first, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_payments_bug",
		ProjectSlug:    "auto",
		Title:          "Fix webhook retry race",
		Prompt:         "Investigate duplicate charge in webhook handler",
		CLIAdapter:     "claude",
		RunMode:        "agent_run",
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("first LaunchWorkspace: %v", err)
	}
	if first.Reused || first.Mode != "new_run" || first.EnvironmentID == "" || first.RunID == "" {
		t.Fatalf("unexpected first launch outcome: %+v", first)
	}
	if first.ProjectSlug != "payments-api" {
		t.Fatalf("expected resolved slug payments-api, got %q", first.ProjectSlug)
	}

	// Wait for async node.run.start so the run transitions to running.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run, rErr := s.mod.GetRun(ctx, first.RunID)
		if rErr == nil && run != nil && run.State == autoproto.RunStateRunning {
			if run.TriggerType != "brain_thread" || run.TriggerRef != "th_payments_bug" {
				t.Fatalf("unexpected trigger metadata: type=%q ref=%q", run.TriggerType, run.TriggerRef)
			}
			if run.CLIAdapter != "claude-code" {
				t.Fatalf("expected normalized cli_adapter=claude-code, got %q", run.CLIAdapter)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	fn.mu.Lock()
	initialEnvCreates := len(fn.envCreates)
	fn.mu.Unlock()
	if initialEnvCreates != 1 {
		t.Fatalf("expected 1 environment created, got %d", initialEnvCreates)
	}

	// 2. Second LaunchWorkspace with ReuseWorkspace=true sends a follow-up message to the active run (0 new VMs!).
	second, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_payments_bug",
		ProjectSlug:           "payments-api",
		Title:                 "Follow-up context",
		Prompt:                "Also check idempotency key TTL in Redis",
		CLIAdapter:            "claude",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("second LaunchWorkspace (follow-up): %v", err)
	}
	if !second.Reused || second.Mode != "followup_message" || second.EnvironmentID != first.EnvironmentID || second.RunID != first.RunID {
		t.Fatalf("expected followup_message on same env/run, got %+v", second)
	}

	fn.mu.Lock()
	afterFollowupEnvCreates := len(fn.envCreates)
	followupMsgs := len(fn.runMsgs)
	fn.mu.Unlock()
	if afterFollowupEnvCreates != 1 {
		t.Fatalf("expected 0 duplicate VMs on follow-up, envCreates=%d", afterFollowupEnvCreates)
	}
	if followupMsgs != 1 {
		t.Fatalf("expected 1 RPCNodeRunSendMessage call, got %d", followupMsgs)
	}

	// 3. Mark first run completed, then send another task: attaches a new run to the SAME environment (0 new VMs!).
	if err := s.mod.Store().UpdateRunState(ctx, first.RunID, autoproto.RunStateCompleted, ""); err != nil {
		t.Fatalf("mark first run completed: %v", err)
	}
	s.mod.releaseRunLease(ctx, first.RunID, first.EnvironmentID, true)

	third, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_payments_bug",
		ProjectSlug:           "payments-api",
		Title:                 "Add regression test",
		Prompt:                "Add unit test covering idempotency TTL expiration",
		CLIAdapter:            "codex",
		RunMode:               "agent_run",
		ExistingEnvironmentID: first.EnvironmentID,
		ExistingRunID:         first.RunID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("third LaunchWorkspace (attached run): %v", err)
	}
	if !third.Reused || third.Mode != "attached_run" || third.EnvironmentID != first.EnvironmentID || third.RunID == "" || third.RunID == first.RunID {
		t.Fatalf("expected attached_run on same env with new RunID, got %+v", third)
	}

	fn.mu.Lock()
	afterAttachEnvCreates := len(fn.envCreates)
	fn.mu.Unlock()
	if afterAttachEnvCreates != 1 {
		t.Fatalf("expected 0 duplicate VMs on attached run, envCreates=%d", afterAttachEnvCreates)
	}

	// 4. Pure environment_only launch and 1:1 reuse.
	envOnly1, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:       "th_env_only",
		ProjectSlug:    "payments-api",
		Title:          "Manual Debug VM",
		RunMode:        "environment_only",
		ReuseWorkspace: true,
	})
	if err != nil {
		t.Fatalf("envOnly1 LaunchWorkspace: %v", err)
	}
	if envOnly1.Reused || envOnly1.Mode != "new_environment" || envOnly1.EnvironmentID == "" || envOnly1.RunID != "" {
		t.Fatalf("unexpected envOnly1 outcome: %+v", envOnly1)
	}

	// Wait briefly for async env creation to mark running.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if env, gErr := s.hub.GetEnvironment(ctx, envOnly1.EnvironmentID); gErr == nil && env != nil && env.State == "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	envOnly2, err := s.mod.LaunchWorkspace(ctx, WorkspaceLaunchRequest{
		ThreadID:              "th_env_only",
		ProjectSlug:           "payments-api",
		Title:                 "Manual Debug VM Reuse",
		RunMode:               "environment_only",
		ExistingEnvironmentID: envOnly1.EnvironmentID,
		ReuseWorkspace:        true,
	})
	if err != nil {
		t.Fatalf("envOnly2 LaunchWorkspace: %v", err)
	}
	if !envOnly2.Reused || envOnly2.Mode != "reused_environment" || envOnly2.EnvironmentID != envOnly1.EnvironmentID {
		t.Fatalf("unexpected envOnly2 outcome: %+v", envOnly2)
	}
}
