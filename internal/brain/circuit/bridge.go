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

// WorkspaceBridge decouples Layer 3 Brain circuits from Layer 1/Layer 2 workspace
// and autonomous run execution. It is wired inside cmd/litchi-server/brain_enabled.go.
type WorkspaceBridge interface {
	ListProjects(ctx context.Context) ([]ProjectSummary, error)
	LaunchWorkspace(ctx context.Context, in WorkspaceLaunchInput) (*WorkspaceLaunchResult, error)
}
