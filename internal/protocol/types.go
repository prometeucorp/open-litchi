package protocol

import (
	"encoding/json"
	"time"
)

type SessionState string

const (
	StateQueued         SessionState = "queued"
	StateProvisioning   SessionState = "provisioning"
	StateRunning        SessionState = "running"
	StateNeedsHuman     SessionState = "needs_human"
	StateVerifying      SessionState = "verifying"
	StateReadyForReview SessionState = "ready_for_review"
	StateHibernated     SessionState = "hibernated"
	StateCompleted      SessionState = "completed"
	StateFailed         SessionState = "failed"
	StateDestroyed      SessionState = "destroyed"
)

type EventType string

const (
	EventStateChange       EventType = "state_change"
	EventPlan              EventType = "plan"
	EventAssistantMessage  EventType = "assistant_message"
	EventUserMessage       EventType = "user_message"
	EventToolCall          EventType = "tool_call"
	EventToolResult        EventType = "tool_result"
	EventProgress          EventType = "progress"
	EventHumanRequest      EventType = "human_request"
	EventHumanReply        EventType = "human_reply"
	EventTakeoverChange    EventType = "takeover_change"
	EventArtifact          EventType = "artifact"
	EventPreviewRegistered EventType = "preview_registered"
	EventLog               EventType = "log"
	EventError             EventType = "error"
)

type StreamKind string

const (
	StreamRPC     StreamKind = "rpc"
	StreamPTY     StreamKind = "pty"
	StreamTCPDial StreamKind = "tcp_dial"
)

// StreamHeader is written as a single JSON line terminated by '\n' at the start
// of every yamux stream between server<->node and node<->vm-agent.
type StreamHeader struct {
	Kind      StreamKind `json:"kind"`
	SessionID string     `json:"session_id,omitempty"`
	Target    string     `json:"target,omitempty"` // host:port inside VM (restricted to 127.0.0.1:*)
	Cols      uint16     `json:"cols,omitempty"`
	Rows      uint16     `json:"rows,omitempty"`
	Command   []string   `json:"command,omitempty"`
}

// PTYControlMessage is sent over the WebSocket terminal channel as a text frame
// (binary frames carry raw PTY bytes).
type PTYControlMessage struct {
	Type string `json:"type"` // "resize"
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

type NodeCapabilities struct {
	Driver                   string   `json:"driver"` // "incus" | "mock"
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
	SupportedTypes           []string `json:"supported_types"` // ["vm", "container"]
	ActiveSessions           int      `json:"active_sessions"`
	ManagedInstance          []string `json:"managed_instances,omitempty"`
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

// ClaudeAuthBundle carries runtime-only auth injected into the ephemeral VM.
// Never written to base images or Golden Snapshots.
type ClaudeAuthBundle struct {
	Mode            string `json:"mode"` // "api_key" | "oauth_copy" | "none"
	APIKey          string `json:"api_key,omitempty"`
	CredentialsJSON string `json:"credentials_json,omitempty"`
	ClaudeJSON      string `json:"claude_json,omitempty"`
}

type SessionStartParams struct {
	SessionID          string                 `json:"session_id"`
	ProjectID          string                 `json:"project_id,omitempty"`
	RepoURL            string                 `json:"repo_url,omitempty"`
	DefaultBranch      string                 `json:"default_branch,omitempty"`
	BranchName         string                 `json:"branch_name,omitempty"`
	Prompt             string                 `json:"prompt"`
	CLIAdapter         string                 `json:"cli_adapter"`  // "claude-code" | "codex" | "opencode" | "antigravity"
	RuntimeType        string                 `json:"runtime_type"` // "vm" | "container"
	VCPU               int                    `json:"vcpu"`
	MemoryMB           int                    `json:"memory_mb"`
	DiskGB             int                    `json:"disk_gb"`
	TimeoutSec         int                    `json:"timeout_sec"`
	BlueprintYAML      string                 `json:"blueprint_yaml,omitempty"`
	Env                map[string]string      `json:"env,omitempty"`
	SnapshotSourceName string                 `json:"snapshot_source_name,omitempty"`
	Persistent         bool                   `json:"persistent,omitempty"`
	BudgetUSD          float64                `json:"budget_usd,omitempty"`
	LLMProxy           *LLMProxyRuntimeConfig `json:"llm_proxy,omitempty"`
	GitToken           string                 `json:"git_token,omitempty"`
	ProtectBranches    []string               `json:"protect_branches,omitempty"`
}

type SessionStartResult struct {
	InstanceName string `json:"instance_name"`
}

type SessionMessageParams struct {
	SessionID string `json:"session_id"`
	Message   string `json:"message"`
}

type SessionHumanReplyParams struct {
	SessionID string `json:"session_id"`
	RequestID string `json:"request_id"`
	Reply     string `json:"reply"`
}

type SessionTakeoverParams struct {
	SessionID string `json:"session_id"`
	Active    bool   `json:"active"`
}

type SessionActionParams struct {
	SessionID string `json:"session_id"`
	Force     bool   `json:"force,omitempty"`
}

type SessionDiffResult struct {
	Diff         string   `json:"diff"`
	ChangedFiles []string `json:"changed_files"`
	Branch       string   `json:"branch"`
}

type SessionStateNotification struct {
	SessionID               string       `json:"session_id"`
	State                   SessionState `json:"state"`
	Reason                  string       `json:"reason,omitempty"`
	PendingHumanRequestID   string       `json:"pending_human_request_id,omitempty"`
	TakeoverActive          *bool        `json:"takeover_active,omitempty"`
	InstanceName            string       `json:"instance_name,omitempty"`
}

type SessionEventNotification struct {
	SessionID string          `json:"session_id"`
	Type      EventType       `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp time.Time       `json:"timestamp"`
}

type ArtifactUploadParams struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // "screenshot" | "log" | "report"
	MimeType  string `json:"mime_type"`
	DataB64   string `json:"data_b64"`
}

type ArtifactUploadResult struct {
	ArtifactID string `json:"artifact_id"`
	URL        string `json:"url"`
}

type PreviewRegisterParams struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	Port      int    `json:"port"`
}

type PreviewRegisterResult struct {
	PreviewID string `json:"preview_id"`
	Path      string `json:"path"`
}

// VM-level RPC payloads (Node <-> VM Agent over vsock yamux)

type VMHealthResult struct {
	OK        bool   `json:"ok"`
	SessionID string `json:"session_id,omitempty"`
	Workspace string `json:"workspace"`
}

type VMSetupParams struct {
	SessionID       string                 `json:"session_id"`
	RepoURL         string                 `json:"repo_url,omitempty"`
	DefaultBranch   string                 `json:"default_branch,omitempty"`
	BranchName      string                 `json:"branch_name,omitempty"`
	BlueprintYAML   string                 `json:"blueprint_yaml,omitempty"`
	Env             map[string]string      `json:"env,omitempty"`
	ClaudeAuth      *ClaudeAuthBundle      `json:"claude_auth,omitempty"`
	LLMProxy        *LLMProxyRuntimeConfig `json:"llm_proxy,omitempty"`
	GitToken        string                 `json:"git_token,omitempty"`
	ProtectBranches []string               `json:"protect_branches,omitempty"`
	Persistent      bool                   `json:"persistent,omitempty"`
}

type VMAgentStartParams struct {
	SessionID  string `json:"session_id"`
	CLIAdapter string `json:"cli_adapter"`
	Prompt     string `json:"prompt"`
}

type PTYResizeParams struct {
	SessionID string `json:"session_id"`
	PTYID     string `json:"pty_id"`
	Cols      uint16 `json:"cols"`
	Rows      uint16 `json:"rows"`
}
