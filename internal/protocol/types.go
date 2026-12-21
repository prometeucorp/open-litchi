package protocol

import (
	"encoding/json"
	"time"
)

// EnvState represents the infrastructure lifecycle state of an L1 Environment.
type EnvState string

const (
	EnvStateCreating    EnvState = "creating"
	EnvStateRunning     EnvState = "running"
	EnvStateHibernating EnvState = "hibernating"
	EnvStateHibernated  EnvState = "hibernated"
	EnvStateResuming    EnvState = "resuming"
	EnvStateError       EnvState = "error"
	EnvStateDestroying  EnvState = "destroying"
	EnvStateDestroyed   EnvState = "destroyed"
)

// IsValid reports whether s is a canonical L1 environment state.
func (s EnvState) IsValid() bool {
	switch s {
	case EnvStateCreating, EnvStateRunning, EnvStateHibernating, EnvStateHibernated,
		EnvStateResuming, EnvStateError, EnvStateDestroying, EnvStateDestroyed:
		return true
	default:
		return false
	}
}

// IsActive reports whether the environment currently consumes or is actively
// transitioning node compute/runtime resources.
func (s EnvState) IsActive() bool {
	switch s {
	case EnvStateCreating, EnvStateRunning, EnvStateHibernating, EnvStateResuming:
		return true
	default:
		return false
	}
}

// EnvEventType represents an L1 infrastructure event emitted for an Environment.
type EnvEventType string

const (
	EnvEventStateChange       EnvEventType = "state_change"
	EnvEventLog               EnvEventType = "log"
	EnvEventService           EnvEventType = "service"
	EnvEventPreviewRegistered EnvEventType = "preview_registered"
	EnvEventLeaseChange       EnvEventType = "lease_change"
	EnvEventError             EnvEventType = "error"
)

// StreamKind discriminates multiplexed yamux streams between Server<->Node and Node<->VM.
type StreamKind string

const (
	StreamRPC     StreamKind = "rpc"
	StreamPTY     StreamKind = "pty"
	StreamTCPDial StreamKind = "tcp_dial"
)

// Reserved VM loopback ports and security policy helpers shared by Control Plane and VM Agent.
const (
	PortSSH           = 22
	PortVNC           = 5900
	PortMCPInternal   = 9101
	PortLLMProxyRelay = 9102
	PortChromiumCDP   = 9222
)

// IsBlockedTCPDialPort reports whether port must be rejected on external
// /ws/v1/environments/{id}/tcp and vmagent handleTCPDialStream requests.
func IsBlockedTCPDialPort(port int) bool {
	switch port {
	case PortMCPInternal, PortLLMProxyRelay, PortChromiumCDP:
		return true
	default:
		return false
	}
}

// IsBlockedPreviewPort reports whether port must be rejected on the HTTP Review
// App Preview Proxy (both wildcard subdomain and path fallback).
func IsBlockedPreviewPort(port int) bool {
	if IsBlockedTCPDialPort(port) {
		return true
	}
	return port == PortSSH || port == PortVNC
}

// Canonical Layer 1 JSON-RPC method names across Server <-> Node <-> VM.
const (
	// Node -> Server (L1)
	RPCServerNodeRegister   = "server.node.register"
	RPCServerNodeHeartbeat  = "server.node.heartbeat"
	RPCServerEnvState       = "server.env.state"
	RPCServerEnvLog         = "server.env.log"
	RPCServerEnvPreview     = "server.env.preview"
	RPCServerSnapshotStatus = "server.snapshot.status"

	// Server -> Node (L1)
	RPCNodeEnvCreate         = "node.env.create"
	RPCNodeEnvStop           = "node.env.stop"
	RPCNodeEnvHibernate      = "node.env.hibernate"
	RPCNodeEnvResume         = "node.env.resume"
	RPCNodeEnvDestroy        = "node.env.destroy"
	RPCNodeEnvGitDiff        = "node.env.git.diff"
	RPCNodeEnvGitPush        = "node.env.git.push"
	RPCNodeEnvServices       = "node.env.services"
	RPCNodeEnvServiceRestart = "node.env.service.restart"
	RPCNodeEnvSSHKeys        = "node.env.ssh.keys"
	RPCNodeEnvPTYResize      = "node.env.pty_resize"
	RPCNodeSnapshotBuild     = "node.snapshot.build"
	RPCNodeSnapshotDelete    = "node.snapshot.delete"
	RPCNodeSelfUpdate        = "node.self_update"
	RPCNodeUpdateBaseImage   = "node.update_base_image"

	// Node -> VM (L1)
	RPCVMHealth             = "vm.health"
	RPCVMSetup              = "vm.setup"
	RPCVMResume             = "vm.resume"
	RPCVMSnapshotBuildSteps = "vm.snapshot.build_steps"
	RPCVMGitDiff            = "vm.git.diff"
	RPCVMGitPush            = "vm.git.push"
	RPCVMPTYResize          = "vm.pty.resize"
	RPCVMServicesStatus     = "vm.services.status"
	RPCVMServicesRestart    = "vm.services.restart"
	RPCVMSSHKeys            = "vm.ssh.keys"
)

// StreamHeader is written as a single JSON line terminated by '\n' at the start
// of every yamux stream between server<->node and node<->vm-agent.
type StreamHeader struct {
	Kind    StreamKind `json:"kind"`
	EnvID   string     `json:"env_id,omitempty"`
	Target  string     `json:"target,omitempty"` // host:port inside VM (restricted to 127.0.0.1:*)
	Cols    uint16     `json:"cols,omitempty"`
	Rows    uint16     `json:"rows,omitempty"`
	Command []string   `json:"command,omitempty"`
}

// PTYControlMessage is sent over the WebSocket terminal channel as a text frame
// (binary frames carry raw PTY bytes).
type PTYControlMessage struct {
	Type string `json:"type"` // "resize"
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// NodeCapabilities advertises compute capacity, driver features, base image
// state, and active environments for a self-hosted or cloud node.
type NodeCapabilities struct {
	Driver                   string   `json:"driver"`                         // "incus" | "mock" | "fly" | "sprites"
	Provider                 string   `json:"provider,omitempty"`             // canonical provider name (defaults to Driver)
	ProviderKind             string   `json:"provider_kind,omitempty"`        // "self_hosted" | "cloud"
	Region                   string   `json:"region,omitempty"`               // primary region for cloud nodes
	Regions                  []string `json:"regions,omitempty"`              // available regions when multi-region
	ElasticCapacity          bool     `json:"elastic_capacity,omitempty"`     // true for elastic cloud backends
	SupportsSnapshots        bool     `json:"supports_snapshots,omitempty"`   // true when Driver implements Snapshotter
	SupportsHibernate        bool     `json:"supports_hibernate,omitempty"`   // true when Hibernate/Resume is supported
	AutonomousSupported      bool     `json:"autonomous_supported,omitempty"` // true when L2 nodeplugin is attached
	OS                       string   `json:"os"`
	Arch                     string   `json:"arch,omitempty"`
	Version                  string   `json:"version,omitempty"`
	BaseImageReady           bool     `json:"base_image_ready,omitempty"`
	BaseImageName            string   `json:"base_image_name,omitempty"`
	BaseImageVersion         string   `json:"base_image_version,omitempty"`
	BaseImageUpdating        bool     `json:"base_image_updating,omitempty"`
	BaseImagePhase           string   `json:"base_image_phase,omitempty"` // "" | "downloading" | "verifying" | "importing" | "building" | "error"
	BaseImageProgressPct     int      `json:"base_image_progress_pct,omitempty"`
	BaseImageDownloadedBytes int64    `json:"base_image_downloaded_bytes,omitempty"`
	BaseImageTotalBytes      int64    `json:"base_image_total_bytes,omitempty"`
	BaseImageError           string   `json:"base_image_error,omitempty"`
	CPUCores                 int      `json:"cpu_cores"`
	MemoryTotalMB            int64    `json:"memory_total_mb"`
	MemoryFreeMB             int64    `json:"memory_free_mb"`
	DiskFreeGB               int64    `json:"disk_free_gb"`
	SupportedTypes           []string `json:"supported_types"` // ["vm", "container", "microvm"]
	ActiveEnvironments       int      `json:"active_environments"`
	ManagedInstances         []string `json:"managed_instances,omitempty"`
}

type NodeRegisterParams struct {
	NodeID       string           `json:"node_id"`
	Name         string           `json:"name"`
	Tags         []string         `json:"tags"`
	Capabilities NodeCapabilities `json:"capabilities"`
}

type NodeRegisterResult struct {
	Accepted bool   `json:"accepted"`
	NodeID   string `json:"node_id"`
}

type NodeHeartbeatParams struct {
	NodeID       string           `json:"node_id"`
	Capabilities NodeCapabilities `json:"capabilities"`
	Timestamp    time.Time        `json:"timestamp"`
}

// RepoSpec describes a repository to clone and check out inside a sandbox workspace.
type RepoSpec struct {
	Name            string   `json:"name"`
	URL             string   `json:"url"`
	HeadRepoURL     string   `json:"head_repo_url,omitempty"`    // Optional fork repository clone URL for PR head fetch
	Branch          string   `json:"branch,omitempty"`           // Resolved checkout branch
	DefaultBranch   string   `json:"default_branch,omitempty"`   // Upstream default branch
	Ref             string   `json:"ref,omitempty"`              // Optional commit SHA/tag/ref
	Path            string   `json:"path,omitempty"`             // Absolute or workspace-relative path (default /workspace/<name>)
	Primary         bool     `json:"primary,omitempty"`          // Marks the primary repo for default project root
	Depth           int      `json:"depth,omitempty"`            // Optional shallow clone depth (0 = full clone)
	ProtectBranches []string `json:"protect_branches,omitempty"` // Extra protected branches for git pre-push guardrail
}

// RuntimeFile carries a transient runtime-only file written strictly under
// /run/litchi/runtime/<Path> tmpfs (mode 0600) with an optional allowlisted
// relative symlink under /home/litchi/. Never written to base images, SQLite,
// Vault, or Golden Snapshots.
type RuntimeFile struct {
	Path        string `json:"path"`                   // Clean relative path under /run/litchi/runtime/ (e.g. "claude/credentials.json")
	Content     string `json:"content"`                // Raw file contents
	Mode        string `json:"mode,omitempty"`         // Octal mode: "0600" (default) or "0400"
	HomeSymlink string `json:"home_symlink,omitempty"` // Optional allowlisted relative path under /home/litchi/ (e.g. ".claude/.credentials.json")
}

// --- Environment Lifecycle RPCs (Server <-> Node) ---

type EnvCreateParams struct {
	EnvID                 string            `json:"env_id"`
	ProjectID             string            `json:"project_id,omitempty"`
	Name                  string            `json:"name,omitempty"`
	Slug                  string            `json:"slug,omitempty"`
	Repos                 []RepoSpec        `json:"repos,omitempty"`
	RepoURL               string            `json:"repo_url,omitempty"`
	DefaultBranch         string            `json:"default_branch,omitempty"`
	BranchName            string            `json:"branch_name,omitempty"`
	RuntimeType           string            `json:"runtime_type"` // "vm" | "container" | "microvm"
	Region                string            `json:"region,omitempty"`
	VCPU                  int               `json:"vcpu"`
	MemoryMB              int               `json:"memory_mb"`
	DiskGB                int               `json:"disk_gb"`
	BlueprintYAML         string            `json:"blueprint_yaml,omitempty"`
	Env                   map[string]string `json:"env,omitempty"`
	RuntimeFiles          []RuntimeFile     `json:"runtime_files,omitempty"`
	EphemeralRuntimeFiles []RuntimeFile     `json:"ephemeral_runtime_files,omitempty"`
	SSHAuthorizedKeys     []string          `json:"ssh_authorized_keys,omitempty"`
	SSHEnabled            bool              `json:"ssh_enabled"`
	SnapshotSourceName    string            `json:"snapshot_source_name,omitempty"`
	Persistent            bool              `json:"persistent,omitempty"`
	GitToken              string            `json:"git_token,omitempty"`
	ProtectBranches       []string          `json:"protect_branches,omitempty"`
	ProviderOpts          map[string]string `json:"provider_opts,omitempty"`
}

type EnvCreateResult struct {
	InstanceName     string            `json:"instance_name"`
	InstanceID       string            `json:"instance_id,omitempty"`
	Region           string            `json:"region,omitempty"`
	ProviderMeta     map[string]string `json:"provider_meta,omitempty"`
	SSHHostPublicKey string            `json:"ssh_host_public_key,omitempty"`
	Services         []VMServiceStatus `json:"services,omitempty"`
}

type EnvActionParams struct {
	EnvID        string            `json:"env_id"`
	InstanceName string            `json:"instance_name,omitempty"`
	ProviderMeta map[string]string `json:"provider_meta,omitempty"`
	Force        bool              `json:"force,omitempty"`
}

type EnvHibernateParams struct {
	EnvID        string            `json:"env_id"`
	InstanceName string            `json:"instance_name,omitempty"`
	ProviderMeta map[string]string `json:"provider_meta,omitempty"`
}

type EnvResumeParams struct {
	EnvID                 string            `json:"env_id"`
	InstanceName          string            `json:"instance_name,omitempty"`
	ProviderMeta          map[string]string `json:"provider_meta,omitempty"`
	BlueprintYAML         string            `json:"blueprint_yaml,omitempty"`
	RuntimeEnv            map[string]string `json:"runtime_env,omitempty"`
	RuntimeFiles          []RuntimeFile     `json:"runtime_files,omitempty"`
	EphemeralRuntimeFiles []RuntimeFile     `json:"ephemeral_runtime_files,omitempty"`
	SSHAuthorizedKeys     []string          `json:"ssh_authorized_keys,omitempty"`
	SSHEnabled            bool              `json:"ssh_enabled"`
	GitToken              string            `json:"git_token,omitempty"`
	ProtectBranches       []string          `json:"protect_branches,omitempty"`
}

type EnvResumeResult struct {
	OK               bool              `json:"ok"`
	InstanceName     string            `json:"instance_name,omitempty"`
	SSHHostPublicKey string            `json:"ssh_host_public_key,omitempty"`
	Services         []VMServiceStatus `json:"services,omitempty"`
}

type EnvSSHKeysParams struct {
	EnvID          string   `json:"env_id"`
	AuthorizedKeys []string `json:"authorized_keys"`
	Replace        bool     `json:"replace,omitempty"`
}

type EnvSSHKeysResult struct {
	OK               bool   `json:"ok"`
	SSHHostPublicKey string `json:"ssh_host_public_key,omitempty"`
	Count            int    `json:"count"`
}

type EnvServiceRestartParams struct {
	EnvID string `json:"env_id"`
	Name  string `json:"name"`
}

type EnvServicesResult struct {
	Services []VMServiceStatus `json:"services"`
}

type EnvGitDiffParams struct {
	EnvID string `json:"env_id"`
	Repo  string `json:"repo,omitempty"`
}

type RepoGitDiff struct {
	Name         string   `json:"name"`
	Path         string   `json:"path"`
	Branch       string   `json:"branch"`
	Diff         string   `json:"diff"`
	ChangedFiles []string `json:"changed_files"`
}

type EnvGitDiffResult struct {
	Diff         string        `json:"diff"`
	ChangedFiles []string      `json:"changed_files"`
	Branch       string        `json:"branch"`
	Repo         string        `json:"repo,omitempty"`
	Repos        []RepoGitDiff `json:"repos,omitempty"`
}

type EnvGitPushParams struct {
	EnvID           string   `json:"env_id"`
	Repo            string   `json:"repo,omitempty"`
	RemoteBranch    string   `json:"remote_branch,omitempty"`
	CommitMessage   string   `json:"commit_message,omitempty"`
	GitToken        string   `json:"git_token,omitempty"`
	ProtectBranches []string `json:"protect_branches,omitempty"`
}

type EnvGitPushResult struct {
	Repo      string `json:"repo,omitempty"`
	Branch    string `json:"branch"`
	CommitSHA string `json:"commit_sha"`
	Pushed    bool   `json:"pushed"`
}

type EnvStateNotification struct {
	EnvID            string   `json:"env_id"`
	State            EnvState `json:"state"`
	Reason           string   `json:"reason,omitempty"`
	InstanceName     string   `json:"instance_name,omitempty"`
	SSHHostPublicKey string   `json:"ssh_host_public_key,omitempty"`
}

type EnvLogNotification struct {
	EnvID     string          `json:"env_id"`
	Type      EnvEventType    `json:"type,omitempty"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp time.Time       `json:"timestamp"`
}

type EnvPreviewRegisterParams struct {
	EnvID    string `json:"env_id"`
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol,omitempty"`
	ReadyURL string `json:"ready_url,omitempty"`
}

type EnvPreviewRegisterResult struct {
	PreviewID   string `json:"preview_id"`
	Path        string `json:"path"`
	URL         string `json:"url,omitempty"`
	FallbackURL string `json:"fallback_url,omitempty"`
}

// --- Golden Snapshot RPCs (Server <-> Node <-> VM) ---

// SnapshotBuildParams asks a node to build a Golden Snapshot from a project's blueprint.
// General runtime secrets (Vault env, API keys, OAuth credentials, SSH keys) MUST NEVER
// be included in SnapshotBuildParams. GitToken is an optional, transient, memory-only
// credential used strictly via ephemeral GIT_ASKPASS for git clone/fetch and stripped
// before build.commands.
type SnapshotBuildParams struct {
	SnapshotID    string     `json:"snapshot_id"`
	ProjectID     string     `json:"project_id"`
	Repos         []RepoSpec `json:"repos,omitempty"`
	RepoURL       string     `json:"repo_url,omitempty"`
	DefaultBranch string     `json:"default_branch,omitempty"`
	BlueprintYAML string     `json:"blueprint_yaml,omitempty"`
	RuntimeType   string     `json:"runtime_type"` // "vm" | "container" | "microvm"
	Region        string     `json:"region,omitempty"`
	VCPU          int        `json:"vcpu"`
	MemoryMB      int        `json:"memory_mb"`
	DiskGB        int        `json:"disk_gb"`
	GitToken      string     `json:"git_token,omitempty"`
}

type SnapshotBuildResult struct {
	DriverSnapshotRef string            `json:"driver_snapshot_ref"`
	IncusSourceName   string            `json:"incus_source_name,omitempty"` // Legacy alias populated by Incus driver
	BaseCommitSHA     string            `json:"base_commit_sha,omitempty"`
	RepoCommits       map[string]string `json:"repo_commits,omitempty"`
	SizeBytes         int64             `json:"size_bytes,omitempty"`
}

type SnapshotDeleteParams struct {
	DriverSnapshotRef string `json:"driver_snapshot_ref"`
	IncusSourceName   string `json:"incus_source_name,omitempty"` // Legacy alias fallback
}

// VMSnapshotBuildStepsParams runs blueprint build.packages and build.commands
// inside a template instance with zero runtime secrets.
type VMSnapshotBuildStepsParams struct {
	Repos         []RepoSpec `json:"repos,omitempty"`
	RepoURL       string     `json:"repo_url,omitempty"`
	DefaultBranch string     `json:"default_branch,omitempty"`
	BlueprintYAML string     `json:"blueprint_yaml,omitempty"`
	GitToken      string     `json:"git_token,omitempty"`
}

type VMSnapshotBuildStepsResult struct {
	BaseCommitSHA string            `json:"base_commit_sha,omitempty"`
	RepoCommits   map[string]string `json:"repo_commits,omitempty"`
}

// --- VM-Level L1 RPC Payloads (Node <-> VM Agent over yamux) ---

type VMHealthResult struct {
	OK                bool   `json:"ok"`
	EnvID             string `json:"env_id,omitempty"`
	Workspace         string `json:"workspace"`
	AutonomousEnabled bool   `json:"autonomous_enabled,omitempty"`
	SSHReady          bool   `json:"ssh_ready,omitempty"`
	SSHHostPublicKey  string `json:"ssh_host_public_key,omitempty"`
}

// UnmarshalJSON accepts legacy v0.2.0 VM agents that reported "session_id"
// instead of "env_id" so already-running VMs reconcile seamlessly on upgrade.
func (r *VMHealthResult) UnmarshalJSON(data []byte) error {
	type alias VMHealthResult
	var aux struct {
		alias
		LegacySessionID string `json:"session_id,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = VMHealthResult(aux.alias)
	if r.EnvID == "" && aux.LegacySessionID != "" {
		r.EnvID = aux.LegacySessionID
	}
	return nil
}

type VMServiceStatus struct {
	Name         string `json:"name"`
	Workdir      string `json:"workdir,omitempty"`
	Port         int    `json:"port,omitempty"`
	Preview      bool   `json:"preview,omitempty"`
	PreserveHost bool   `json:"preserve_host,omitempty"`
	URL          string `json:"url,omitempty"`
	ReadyURL     string `json:"ready_url,omitempty"`
	LogPath      string `json:"log_path,omitempty"`
	Status       string `json:"status"` // "starting" | "healthy" | "unhealthy" | "stopped"
	Ready        bool   `json:"ready"`
}

type VMSetupParams struct {
	EnvID                 string            `json:"env_id"`
	Repos                 []RepoSpec        `json:"repos,omitempty"`
	RepoURL               string            `json:"repo_url,omitempty"`
	DefaultBranch         string            `json:"default_branch,omitempty"`
	BranchName            string            `json:"branch_name,omitempty"`
	BlueprintYAML         string            `json:"blueprint_yaml,omitempty"`
	Env                   map[string]string `json:"env,omitempty"`
	RuntimeFiles          []RuntimeFile     `json:"runtime_files,omitempty"`
	EphemeralRuntimeFiles []RuntimeFile     `json:"ephemeral_runtime_files,omitempty"`
	SSHAuthorizedKeys     []string          `json:"ssh_authorized_keys,omitempty"`
	SSHEnabled            bool              `json:"ssh_enabled"`
	GitToken              string            `json:"git_token,omitempty"`
	ProtectBranches       []string          `json:"protect_branches,omitempty"`
	Persistent            bool              `json:"persistent,omitempty"`
}

type VMSetupResult struct {
	OK               bool              `json:"ok"`
	SSHHostPublicKey string            `json:"ssh_host_public_key,omitempty"`
	Services         []VMServiceStatus `json:"services,omitempty"`
}

type VMResumeParams struct {
	EnvID                 string            `json:"env_id"`
	BlueprintYAML         string            `json:"blueprint_yaml,omitempty"`
	RuntimeEnv            map[string]string `json:"runtime_env,omitempty"`
	RuntimeFiles          []RuntimeFile     `json:"runtime_files,omitempty"`
	EphemeralRuntimeFiles []RuntimeFile     `json:"ephemeral_runtime_files,omitempty"`
	SSHAuthorizedKeys     []string          `json:"ssh_authorized_keys,omitempty"`
	SSHEnabled            bool              `json:"ssh_enabled"`
	GitToken              string            `json:"git_token,omitempty"`
	ProtectBranches       []string          `json:"protect_branches,omitempty"`
}

type VMResumeResult struct {
	OK               bool              `json:"ok"`
	SSHHostPublicKey string            `json:"ssh_host_public_key,omitempty"`
	Services         []VMServiceStatus `json:"services,omitempty"`
}

type SnapshotStatusNotification struct {
	SnapshotID        string            `json:"snapshot_id"`
	ProjectID         string            `json:"project_id,omitempty"`
	Status            string            `json:"status"` // "building" | "ready" | "failed"
	DriverSnapshotRef string            `json:"driver_snapshot_ref,omitempty"`
	IncusSourceName   string            `json:"incus_source_name,omitempty"`
	BaseCommitSHA     string            `json:"base_commit_sha,omitempty"`
	RepoCommits       map[string]string `json:"repo_commits,omitempty"`
	SizeBytes         int64             `json:"size_bytes,omitempty"`
	ErrorMessage      string            `json:"error_message,omitempty"`
}

type PTYResizeParams struct {
	EnvID string `json:"env_id"`
	PTYID string `json:"pty_id,omitempty"`
	Cols  uint16 `json:"cols"`
	Rows  uint16 `json:"rows"`
}
