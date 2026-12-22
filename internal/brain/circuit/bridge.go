package circuit

import "context"

// ProjectSummary provides Layer 3 Brain circuits and planner agents with
// lightweight metadata about registered Layer 1 Open Litchi projects without
// coupling to Layer 2 packages.
type ProjectSummary struct {
	ID            string   `json:"id"`
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	RepoURL       string   `json:"repo_url,omitempty"`
	DefaultBranch string   `json:"default_branch,omitempty"`
	RepoURLs      []string `json:"repo_urls,omitempty"`
}

// WorkspaceLaunchInput configures a 1:1 development workspace launch or follow-up.
type WorkspaceLaunchInput struct {
	ThreadID              string `json:"thread_id"`
	ProjectSlug           string `json:"project_slug"`
	Title                 string `json:"title"`
	Prompt                string `json:"prompt"`
	CLIAdapter            string `json:"cli_adapter"`
	RunMode               string `json:"run_mode"` // "agent_run" | "environment_only"
	RepoURL               string `json:"repo_url,omitempty"`
	Branch                string `json:"branch,omitempty"`
	PRURL                 string `json:"pr_url,omitempty"`
	FetchRef              string `json:"fetch_ref,omitempty"`
	HeadRepoURL           string `json:"head_repo_url,omitempty"`
	HeadSHA               string `json:"head_sha,omitempty"`
	ExistingEnvironmentID string `json:"existing_environment_id,omitempty"`
	ExistingRunID         string `json:"existing_run_id,omitempty"`
	ReuseWorkspace        bool   `json:"reuse_workspace"`
}

// WorkspaceLaunchResult reports the Environment and optional AgentRun created
// or reused for a Slack thread.
type WorkspaceLaunchResult struct {
	ProjectID     string `json:"project_id"`
	ProjectSlug   string `json:"project_slug"`
	EnvironmentID string `json:"environment_id"`
	RunID         string `json:"run_id,omitempty"`
	Reused        bool   `json:"reused"`
	Mode          string `json:"mode"` // "followup_message" | "attached_run" | "new_run" | "reused_environment" | "new_environment"
}

// WorkspaceLinkRef identifies a stored 1:1 Brain thread-to-workspace binding
// for live inspection via WorkspaceBridge.InspectWorkspaces.
type WorkspaceLinkRef struct {
	ThreadID      string `json:"thread_id"`
	ProjectID     string `json:"project_id,omitempty"`
	ProjectSlug   string `json:"project_slug,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	RunID         string `json:"run_id,omitempty"`
}

// WorkspaceLiveStatus reports the real-time Environment + AgentRun lifecycle
// state and latest human-readable activity summary for a linked Brain thread.
//
// Phase values:
// "provisioning" | "running" | "needs_human" | "ready_for_review" | "completed" | "failed" | "environment_ready" | "hibernated" | "inactive"
type WorkspaceLiveStatus struct {
	ThreadID             string `json:"thread_id"`
	ProjectID            string `json:"project_id,omitempty"`
	ProjectSlug          string `json:"project_slug"`
	EnvironmentID        string `json:"environment_id"`
	EnvironmentName      string `json:"environment_name,omitempty"`
	EnvironmentState     string `json:"environment_state,omitempty"` // creating|running|hibernating|hibernated|resuming|error|destroying|destroyed|missing
	Branch               string `json:"branch,omitempty"`
	RunID                string `json:"run_id,omitempty"`
	RunTitle             string `json:"run_title,omitempty"`
	RunState             string `json:"run_state,omitempty"` // queued|provisioning|running|needs_human|verifying|ready_for_review|completed|failed|cancelled
	CLIAdapter           string `json:"cli_adapter,omitempty"`
	TakeoverActive       bool   `json:"takeover_active,omitempty"`
	PendingHumanQuestion string `json:"pending_human_question,omitempty"`
	PRURL                string `json:"pr_url,omitempty"`
	Phase                string `json:"phase"`
	IsActive             bool   `json:"is_active"`  // true when Phase is provisioning | running | needs_human | ready_for_review | environment_ready
	IsWorking            bool   `json:"is_working"` // true when Phase is provisioning | running | needs_human
	ActivitySummary      string `json:"activity_summary,omitempty"`
	StartedAt            string `json:"started_at,omitempty"`
	UpdatedAt            string `json:"updated_at,omitempty"`
	FinishedAt           string `json:"finished_at,omitempty"`
}

// WorkspaceBridge decouples Layer 3 Brain circuits from Layer 1/Layer 2 workspace
// and autonomous run execution. It is wired inside cmd/litchi-server/brain_enabled.go.
type WorkspaceBridge interface {
	ListProjects(ctx context.Context) ([]ProjectSummary, error)
	LaunchWorkspace(ctx context.Context, in WorkspaceLaunchInput) (*WorkspaceLaunchResult, error)
	InspectWorkspaces(ctx context.Context, links []WorkspaceLinkRef) (map[string]WorkspaceLiveStatus, error)
	DestroyWorkspace(ctx context.Context, environmentID string) error
}
