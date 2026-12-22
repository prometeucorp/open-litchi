package protocol

import (
	"encoding/json"
	"time"

	l1 "github.com/prometeucorp/open-litchi/internal/protocol"
)

// RunState represents the lifecycle state of a Layer 2 Autonomous AgentRun.
type RunState string

const (
	RunStateQueued         RunState = "queued"
	RunStateProvisioning   RunState = "provisioning"
	RunStateRunning        RunState = "running"
	RunStateNeedsHuman     RunState = "needs_human"
	RunStateVerifying      RunState = "verifying"
	RunStateReadyForReview RunState = "ready_for_review"
	RunStateCompleted      RunState = "completed"
	RunStateFailed         RunState = "failed"
	RunStateCancelled      RunState = "cancelled"
)

// IsValid reports whether s is a canonical Layer 2 AgentRun state.
func (s RunState) IsValid() bool {
	switch s {
	case RunStateQueued, RunStateProvisioning, RunStateRunning, RunStateNeedsHuman,
		RunStateVerifying, RunStateReadyForReview, RunStateCompleted, RunStateFailed, RunStateCancelled:
		return true
	default:
		return false
	}
}

// IsActive reports whether the run holds an active execution slot on its environment.
func (s RunState) IsActive() bool {
	switch s {
	case RunStateQueued, RunStateProvisioning, RunStateRunning, RunStateNeedsHuman, RunStateVerifying:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether the run has permanently finished.
func (s RunState) IsTerminal() bool {
	switch s {
	case RunStateCompleted, RunStateFailed, RunStateCancelled:
		return true
	default:
		return false
	}
}

// EventType represents a structured timeline event emitted during an AgentRun.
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

// StreamLLMProxy tunnels HTTP traffic from VM loopback (127.0.0.1:9102)
// through Node -> Control Plane /llm-proxy/* over yamux with zero host
// network exposure to the VM.
const StreamLLMProxy l1.StreamKind = "llm_proxy"

// Canonical Layer 2 JSON-RPC method names across Server <-> Node <-> VM.
const (
	// Server -> Node (L2 nodeplugin)
	RPCNodeRunStart       = "node.run.start"
	RPCNodeRunSendMessage = "node.run.send_message"
	RPCNodeRunHumanReply  = "node.run.human_reply"
	RPCNodeRunTakeover    = "node.run.takeover"
	RPCNodeRunStop        = "node.run.stop"

	// Node -> Server (L2 autonomous/server)
	RPCServerRunState    = "server.run.state"
	RPCServerRunEvent    = "server.run.event"
	RPCServerRunArtifact = "server.run.artifact"

	// Node -> VM (L2 vmrunner)
	RPCVMLLMProxyConfigure = "vm.llmproxy.configure"
	RPCVMAgentStart        = "vm.agent.start"
	RPCVMAgentSendMessage  = "vm.agent.send_message"
	RPCVMAgentHumanReply   = "vm.agent.human_reply"
	RPCVMAgentTakeover     = "vm.agent.takeover"
	RPCVMAgentStop         = "vm.agent.stop"
)

// LLMProxyProviders selects which upstream LLM providers are routed through
// the ephemeral Control Plane LLM Proxy so e.g. Claude subscription OAuth can
// coexist with a proxied OpenAI API key in the same VM.
type LLMProxyProviders struct {
	Anthropic bool `json:"anthropic,omitempty"`
	OpenAI    bool `json:"openai,omitempty"`
	Gemini    bool `json:"gemini,omitempty"`
}

// Any reports whether at least one provider is enabled.
func (p LLMProxyProviders) Any() bool {
	return p.Anthropic || p.OpenAI || p.Gemini
}

// LLMProxyRuntimeConfig configures the ephemeral per-environment/per-run LLM API proxy inside the VM.
type LLMProxyRuntimeConfig struct {
	Enabled                  bool              `json:"enabled"`
	Token                    string            `json:"token,omitempty"`
	Providers                LLMProxyProviders `json:"providers,omitempty"`
	ProviderBaseURLAnthropic string            `json:"provider_base_url_anthropic,omitempty"`
	ProviderBaseURLOpenAI    string            `json:"provider_base_url_openai,omitempty"`
	ProviderBaseURLGemini    string            `json:"provider_base_url_gemini,omitempty"`
}

// ClaudeAuthBundle carries optional node-host fallback Claude auth injected at
// runtime into an ephemeral VM. Never written to base images or Golden Snapshots.
type ClaudeAuthBundle struct {
	Mode            string `json:"mode"` // "api_key" | "oauth_copy" | "none"
	APIKey          string `json:"api_key,omitempty"`
	CredentialsJSON string `json:"credentials_json,omitempty"`
	ClaudeJSON      string `json:"claude_json,omitempty"`
}

// --- Server <-> Node L2 Run RPC Payloads ---

type RunStartParams struct {
	RunID      string                 `json:"run_id"`
	EnvID      string                 `json:"env_id"`
	CLIAdapter string                 `json:"cli_adapter"` // "claude-code" | "codex" | "opencode" | "antigravity"
	Prompt     string                 `json:"prompt"`
	TimeoutSec int                    `json:"timeout_sec,omitempty"`
	Env        map[string]string      `json:"env,omitempty"`
	LLMProxy   *LLMProxyRuntimeConfig `json:"llm_proxy,omitempty"`
	ClaudeAuth *ClaudeAuthBundle      `json:"claude_auth,omitempty"`
}

type RunMessageParams struct {
	RunID      string `json:"run_id"`
	EnvID      string `json:"env_id"`
	CLIAdapter string `json:"cli_adapter,omitempty"`
	Message    string `json:"message"`
}

type RunHumanReplyParams struct {
	RunID     string `json:"run_id"`
	EnvID     string `json:"env_id"`
	RequestID string `json:"request_id"`
	Reply     string `json:"reply"`
}

type RunTakeoverParams struct {
	RunID  string `json:"run_id"`
	EnvID  string `json:"env_id"`
	Active bool   `json:"active"`
}

type RunActionParams struct {
	RunID string `json:"run_id"`
	EnvID string `json:"env_id"`
	Force bool   `json:"force,omitempty"`
}

type RunStateNotification struct {
	RunID                 string   `json:"run_id"`
	EnvID                 string   `json:"env_id"`
	State                 RunState `json:"state"`
	Reason                string   `json:"reason,omitempty"`
	PendingHumanRequestID string   `json:"pending_human_request_id,omitempty"`
	TakeoverActive        *bool    `json:"takeover_active,omitempty"`
}

type RunEventNotification struct {
	RunID     string          `json:"run_id"`
	EnvID     string          `json:"env_id"`
	Type      EventType       `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp time.Time       `json:"timestamp"`
}

type ArtifactUploadParams struct {
	RunID    string `json:"run_id"`
	EnvID    string `json:"env_id,omitempty"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // "screenshot" | "log" | "report"
	MimeType string `json:"mime_type"`
	DataB64  string `json:"data_b64"`
}

type ArtifactUploadResult struct {
	ArtifactID string `json:"artifact_id"`
	URL        string `json:"url"`
}

// --- Node <-> VM L2 Agent RPC Payloads ---

type VMLLMProxyConfigureParams struct {
	RunID    string                 `json:"run_id,omitempty"`
	EnvID    string                 `json:"env_id"`
	LLMProxy *LLMProxyRuntimeConfig `json:"llm_proxy"`
}

type VMAgentStartParams struct {
	RunID      string                 `json:"run_id"`
	EnvID      string                 `json:"env_id"`
	CLIAdapter string                 `json:"cli_adapter"`
	Prompt     string                 `json:"prompt"`
	Env        map[string]string      `json:"env,omitempty"`
	LLMProxy   *LLMProxyRuntimeConfig `json:"llm_proxy,omitempty"`
	ClaudeAuth *ClaudeAuthBundle      `json:"claude_auth,omitempty"`
}
