package cli

import (
	"encoding/json"
	"fmt"
	"time"
)

// ServerCapabilities mirrors GET /api/v1/server/info capabilities block.
type ServerCapabilities struct {
	AutonomousEnabled     bool     `json:"autonomous_enabled"`
	SSHTunnelEnabled      bool     `json:"ssh_tunnel_enabled"`
	LLMProxyEnabled       bool     `json:"llm_proxy_enabled"`
	PreviewWildcardDomain string   `json:"preview_wildcard_domain,omitempty"`
	PreviewScheme         string   `json:"preview_scheme,omitempty"`
	SupportedDrivers      []string `json:"supported_drivers,omitempty"`
}

// ServerInfo represents the response from GET /api/v1/server/info.
type ServerInfo struct {
	Version           string              `json:"version"`
	Commit            string              `json:"commit,omitempty"`
	BuildDate         string              `json:"build_date,omitempty"`
	PublicURL         string              `json:"public_url,omitempty"`
	AutonomousEnabled bool                `json:"autonomous_enabled"`
	Capabilities      *ServerCapabilities `json:"capabilities,omitempty"`
}

// IsAutonomousEnabled returns the resolved autonomous capability flag.
func (s *ServerInfo) IsAutonomousEnabled() bool {
	if s == nil {
		return false
	}
	if s.Capabilities != nil {
		return s.Capabilities.AutonomousEnabled
	}
	return s.AutonomousEnabled
}

// EnvironmentLease represents the L1 concurrency lease on an environment.
type EnvironmentLease struct {
	Mode                 string     `json:"mode"`
	OwnerType            string     `json:"owner_type"`
	OwnerID              string     `json:"owner_id"`
	ActiveSSHConnections int        `json:"active_ssh_connections"`
	AcquiredAt           *time.Time `json:"acquired_at,omitempty"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
}

// EnvironmentRepo describes a repository checked out inside an environment.
type EnvironmentRepo struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Branch  string `json:"branch,omitempty"`
	Ref     string `json:"ref,omitempty"`
	Path    string `json:"path,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

// Environment represents a first-class L1 Open Litchi v2 environment.
type Environment struct {
	ID                   string            `json:"id"`
	ProjectID            string            `json:"project_id,omitempty"`
	NodeID               string            `json:"node_id,omitempty"`
	SnapshotID           string            `json:"snapshot_id,omitempty"`
	ExternalID           string            `json:"external_id,omitempty"`
	Name                 string            `json:"name,omitempty"`
	Slug                 string            `json:"slug,omitempty"`
	Provider             string            `json:"provider,omitempty"`
	RuntimeType          string            `json:"runtime_type,omitempty"`
	VCPU                 int               `json:"vcpu,omitempty"`
	MemoryMB             int               `json:"memory_mb,omitempty"`
	DiskGB               int               `json:"disk_gb,omitempty"`
	VMInstanceName       string            `json:"vm_instance_name,omitempty"`
	Repos                []EnvironmentRepo `json:"repos,omitempty"`
	State                string            `json:"state"`
	ErrorMessage         string            `json:"error_message,omitempty"`
	Persistent           bool              `json:"persistent,omitempty"`
	PublicPreviews       bool              `json:"public_previews,omitempty"`
	IdleTimeoutSec       int               `json:"idle_timeout_sec,omitempty"`
	SSHEnabled           bool              `json:"ssh_enabled,omitempty"`
	SSHUser              string            `json:"ssh_user,omitempty"`
	SSHPort              int               `json:"ssh_port,omitempty"`
	SSHHost              string            `json:"ssh_host,omitempty"`
	SSHHostPublicKey     string            `json:"ssh_host_public_key,omitempty"`
	SSHPubkeyFingerprint string            `json:"ssh_pubkey_fingerprint,omitempty"`
	WorkspaceRoot        string            `json:"workspace_root,omitempty"`
	ProjectRoot          string            `json:"project_root,omitempty"`
	WorkspaceEntry       string            `json:"workspace_entry,omitempty"`
	Lease                *EnvironmentLease `json:"lease,omitempty"`
	CreatedAt            *time.Time        `json:"created_at,omitempty"`
	UpdatedAt            *time.Time        `json:"updated_at,omitempty"`
}

// ServiceStatus describes a blueprint service running inside an environment.
type ServiceStatus struct {
	Name     string `json:"name"`
	Port     int    `json:"port,omitempty"`
	Status   string `json:"status,omitempty"`
	State    string `json:"state,omitempty"`
	Ready    bool   `json:"ready,omitempty"`
	Healthy  bool   `json:"healthy,omitempty"`
	Preview  bool   `json:"preview,omitempty"`
	ReadyURL string `json:"ready_url,omitempty"`
	Workdir  string `json:"workdir,omitempty"`
}

// EffectiveStatus returns the canonical service status ("starting|healthy|unhealthy|stopped"),
// falling back to State for compatibility.
func (s ServiceStatus) EffectiveStatus() string {
	return firstNonEmpty(s.Status, s.State)
}

// Preview describes a Review App preview endpoint registered on an environment.
type Preview struct {
	ID            string `json:"id"`
	EnvironmentID string `json:"environment_id,omitempty"`
	Name          string `json:"name"`
	VMPort        int    `json:"vm_port"`
	Port          int    `json:"port,omitempty"` // fallback alias if server emits port
	Protocol      string `json:"protocol,omitempty"`
	URL           string `json:"url"`
	FallbackURL   string `json:"fallback_url,omitempty"`
	Path          string `json:"path,omitempty"`
	ReadyURL      string `json:"ready_url,omitempty"`
	Healthy       bool   `json:"healthy,omitempty"`
	Active        bool   `json:"active,omitempty"`
	AuthURL       string `json:"auth_url,omitempty"`
}

// EffectiveFallbackURL returns FallbackURL, or derives it from serverBaseURL + Path if available.
func (p Preview) EffectiveFallbackURL(serverBaseURL string) string {
	if p.FallbackURL != "" {
		return p.FallbackURL
	}
	if p.Path != "" && serverBaseURL != "" {
		return serverBaseURL + p.Path
	}
	return p.Path
}

// EffectivePort returns the preview's VM port regardless of field alias.
func (p Preview) EffectivePort() int {
	if p.VMPort > 0 {
		return p.VMPort
	}
	return p.Port
}

// EnvironmentDetail represents GET /api/v1/environments/{id}.
type EnvironmentDetail struct {
	Environment Environment     `json:"environment"`
	Services    []ServiceStatus `json:"services,omitempty"`
	Previews    []Preview       `json:"previews,omitempty"`
}

// EnvironmentConnectionInfo represents GET /api/v1/environments/{id}/connection.
type EnvironmentConnectionInfo struct {
	EnvironmentID    string            `json:"environment_id,omitempty"`
	SSHAvailable     bool              `json:"ssh_available"`
	SSHUser          string            `json:"ssh_user,omitempty"`
	SSHPort          int               `json:"ssh_port,omitempty"`
	SSHHost          string            `json:"ssh_host,omitempty"`
	SSHHostAlias     string            `json:"ssh_host_alias,omitempty"`
	SSHHostPublicKey string            `json:"ssh_host_public_key,omitempty"`
	SSHProxyCommand  string            `json:"ssh_proxy_command,omitempty"`
	SSHCommand       string            `json:"ssh_command,omitempty"`
	OpenSSHCommand   string            `json:"openssh_command,omitempty"`
	SSHConfigBlock   string            `json:"ssh_config_block,omitempty"`
	WorkspaceRoot    string            `json:"workspace_root,omitempty"`
	ProjectRoot      string            `json:"project_root,omitempty"`
	WorkspaceEntry   string            `json:"workspace_entry,omitempty"`
	Repos            []EnvironmentRepo `json:"repos,omitempty"`
	CLICreateCommand string            `json:"cli_create_command,omitempty"`
	VSCodeURI        string            `json:"vscode_uri,omitempty"`
	CursorURI        string            `json:"cursor_uri,omitempty"`
	Previews         []Preview         `json:"previews,omitempty"`
}

// EphemeralRuntimeFile carries a transient runtime-only credential file
// materialized into VM tmpfs (/run/litchi/runtime/) and never persisted.
type EphemeralRuntimeFile struct {
	Path        string `json:"path"`
	Content     string `json:"content"`
	HomeSymlink string `json:"home_symlink,omitempty"`
	Mode        string `json:"mode,omitempty"`
}

// CreateEnvironmentRequest is the request payload for POST /api/v1/environments.
type CreateEnvironmentRequest struct {
	Name                  string                 `json:"name,omitempty"`
	Slug                  string                 `json:"slug,omitempty"`
	ProjectID             string                 `json:"project_id,omitempty"`
	ProjectSlug           string                 `json:"project_slug,omitempty"`
	NodeID                string                 `json:"node_id,omitempty"`
	ExternalID            string                 `json:"external_id,omitempty"`
	BranchOverrides       map[string]string      `json:"branch_overrides,omitempty"`
	SSHPublicKeys         []string               `json:"ssh_public_keys,omitempty"`
	Env                   map[string]string      `json:"env,omitempty"`
	EphemeralRuntimeFiles []EphemeralRuntimeFile `json:"ephemeral_runtime_files,omitempty"`
	PublicPreviews        bool                   `json:"public_previews"`
	Persistent            bool                   `json:"persistent,omitempty"`
	WaitReady             bool                   `json:"wait_ready,omitempty"`
	AutoResume            bool                   `json:"auto_resume,omitempty"`
	LeaseOwnerType        string                 `json:"lease_owner_type,omitempty"`
	LeaseOwnerID          string                 `json:"lease_owner_id,omitempty"`
	LeaseMode             string                 `json:"lease_mode,omitempty"`
}

// ResumeEnvironmentRequest is the request payload for POST /api/v1/environments/{id}/resume.
type ResumeEnvironmentRequest struct {
	SSHPublicKeys         []string               `json:"ssh_public_keys,omitempty"`
	Env                   map[string]string      `json:"env,omitempty"`
	EphemeralRuntimeFiles []EphemeralRuntimeFile `json:"ephemeral_runtime_files,omitempty"`
	WaitReady             bool                   `json:"wait_ready,omitempty"`
}

// AddSSHKeysRequest is the payload for POST /api/v1/environments/{id}/ssh-keys.
type AddSSHKeysRequest struct {
	SSHPublicKeys []string `json:"ssh_public_keys"`
}

// PreviewAuthURLResponse represents POST /api/v1/environments/{id}/previews/{pid}/auth-url.
type PreviewAuthURLResponse struct {
	URL       string     `json:"url,omitempty"`
	AuthURL   string     `json:"auth_url,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// EffectiveURL returns the signed URL from either url or auth_url fields.
func (r PreviewAuthURLResponse) EffectiveURL() string {
	if r.URL != "" {
		return r.URL
	}
	return r.AuthURL
}

// EnvEventRecord mirrors a stored environment_event nested inside a broker envelope.
type EnvEventRecord struct {
	Seq     int64           `json:"seq,omitempty"`
	Type    string          `json:"type,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// EnvEventEnvelope represents a message received from /ws/v1/environments/{id}/events.
// Supports both broker-style envelopes (`kind` + nested `event`/`environment`)
// and flat event payloads (`type` + top-level fields).
type EnvEventEnvelope struct {
	Kind        string          `json:"kind,omitempty"`
	Type        string          `json:"type,omitempty"`
	Seq         int64           `json:"seq,omitempty"`
	Environment *Environment    `json:"environment,omitempty"`
	Event       *EnvEventRecord `json:"event,omitempty"`
	State       string          `json:"state,omitempty"`
	Message     string          `json:"message,omitempty"`
	Error       string          `json:"error,omitempty"`
	Service     *ServiceStatus  `json:"service,omitempty"`
	Preview     *Preview        `json:"preview,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// APIError captures structured HTTP errors returned by the Open Litchi v2 API.
type APIError struct {
	StatusCode int               `json:"-"`
	Message    string            `json:"error"`
	Code       string            `json:"code,omitempty"`
	State      string            `json:"state,omitempty"`
	Lease      *EnvironmentLease `json:"lease,omitempty"`
	RawBody    string            `json:"-"`
}

func (e *APIError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := e.Message
	if msg == "" {
		msg = e.RawBody
	}
	if e.Code != "" {
		return fmt.Sprintf("server returned %d (%s): %s", e.StatusCode, e.Code, msg)
	}
	if msg != "" {
		return fmt.Sprintf("server returned %d: %s", e.StatusCode, msg)
	}
	return fmt.Sprintf("server returned HTTP %d", e.StatusCode)
}

// IsNotFound reports whether err is a 404 API error.
func IsNotFound(err error) bool {
	apiErr, ok := AsAPIError(err)
	return ok && apiErr.StatusCode == 404
}

// IsHibernated reports whether err indicates a 409 hibernated environment.
func IsHibernated(err error) bool {
	apiErr, ok := AsAPIError(err)
	if !ok || apiErr.StatusCode != 409 {
		return false
	}
	return apiErr.Code == "environment_hibernated" || apiErr.State == "hibernated"
}

// IsLeased reports whether err indicates a 409 lease conflict.
func IsLeased(err error) bool {
	apiErr, ok := AsAPIError(err)
	return ok && apiErr.StatusCode == 409 && apiErr.Code == "environment_leased"
}

// AsAPIError extracts an *APIError from err if present.
func AsAPIError(err error) (*APIError, bool) {
	if err == nil {
		return nil, false
	}
	type unwrapper interface{ Unwrap() error }
	for cur := err; cur != nil; {
		if ae, ok := cur.(*APIError); ok {
			return ae, true
		}
		u, ok := cur.(unwrapper)
		if !ok {
			return nil, false
		}
		cur = u.Unwrap()
	}
	return nil, false
}
