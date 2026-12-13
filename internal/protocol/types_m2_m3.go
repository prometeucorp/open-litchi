package protocol

const (
	// StreamLLMProxy tunnels HTTP traffic from VM loopback (127.0.0.1:9102)
	// through Node -> Control Plane /llm-proxy/* over yamux with zero host
	// network exposure to the VM.
	StreamLLMProxy StreamKind = "llm_proxy"
)

// LLMProxyRuntimeConfig configures the ephemeral per-session LLM API proxy inside the VM.
type LLMProxyRuntimeConfig struct {
	Enabled                  bool   `json:"enabled"`
	Token                    string `json:"token,omitempty"`
	ProviderBaseURLAnthropic string `json:"provider_base_url_anthropic,omitempty"`
	ProviderBaseURLOpenAI    string `json:"provider_base_url_openai,omitempty"`
	ProviderBaseURLGemini    string `json:"provider_base_url_gemini,omitempty"`
}

// SnapshotBuildParams asks a node to build a Golden Snapshot from a project's blueprint.
// General runtime secrets (Vault env, API keys, OAuth credentials) MUST NEVER be included
// in SnapshotBuildParams. GitToken is an optional, transient, memory-only credential used
// strictly via ephemeral GIT_ASKPASS for git clone/fetch and stripped before build.commands.
type SnapshotBuildParams struct {
	SnapshotID    string `json:"snapshot_id"`
	ProjectID     string `json:"project_id"`
	RepoURL       string `json:"repo_url"`
	DefaultBranch string `json:"default_branch,omitempty"`
	BlueprintYAML string `json:"blueprint_yaml,omitempty"`
	RuntimeType   string `json:"runtime_type"` // "vm" | "container"
	VCPU          int    `json:"vcpu"`
	MemoryMB      int    `json:"memory_mb"`
	DiskGB        int    `json:"disk_gb"`
	GitToken      string `json:"git_token,omitempty"`
}

type SnapshotBuildResult struct {
	IncusSourceName string `json:"incus_source_name"`
	BaseCommitSHA   string `json:"base_commit_sha,omitempty"`
	SizeBytes       int64  `json:"size_bytes,omitempty"`
}

type SnapshotDeleteParams struct {
	IncusSourceName string `json:"incus_source_name"`
}

// VMSnapshotBuildStepsParams runs blueprint build.packages and build.commands
// inside a template instance without runtime secrets. GitToken is transient,
// memory-only, used strictly via ephemeral GIT_ASKPASS for git clone/fetch,
// and never exposed to build.commands or written to disk.
type VMSnapshotBuildStepsParams struct {
	RepoURL       string `json:"repo_url,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	BlueprintYAML string `json:"blueprint_yaml,omitempty"`
	GitToken      string `json:"git_token,omitempty"`
}

type VMSnapshotBuildStepsResult struct {
	BaseCommitSHA string `json:"base_commit_sha,omitempty"`
}

type SessionHibernateParams struct {
	SessionID    string `json:"session_id"`
	InstanceName string `json:"instance_name,omitempty"`
}

type SessionResumeParams struct {
	SessionID       string                 `json:"session_id"`
	InstanceName    string                 `json:"instance_name,omitempty"`
	CLIAdapter      string                 `json:"cli_adapter,omitempty"`
	BlueprintYAML   string                 `json:"blueprint_yaml,omitempty"`
	RuntimeEnv      map[string]string      `json:"runtime_env,omitempty"`
	LLMProxyToken   string                 `json:"llm_proxy_token,omitempty"`
	LLMProxy        *LLMProxyRuntimeConfig `json:"llm_proxy,omitempty"`
	ClaudeAuth      *ClaudeAuthBundle      `json:"claude_auth,omitempty"`
	GitToken        string                 `json:"git_token,omitempty"`
	ProtectBranches []string               `json:"protect_branches,omitempty"`
}

type SessionPushParams struct {
	SessionID       string   `json:"session_id"`
	RemoteBranch    string   `json:"remote_branch,omitempty"`
	CommitMessage   string   `json:"commit_message,omitempty"`
	GitToken        string   `json:"git_token,omitempty"`
	ProtectBranches []string `json:"protect_branches,omitempty"`
}

type SessionPushResult struct {
	Branch    string `json:"branch"`
	CommitSHA string `json:"commit_sha"`
	Pushed    bool   `json:"pushed"`
}
