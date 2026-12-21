package hub

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sanitize"
	"github.com/prometeucorp/open-litchi/internal/store"
)

const (
	envCreateTimeout            = 15 * time.Minute
	envResumeTimeout            = 6 * time.Minute
	envServicesWait             = 5 * time.Second
	maxEphemeralRuntimeFiles    = 16
	maxEphemeralRuntimeFileSize = 64 * 1024 // 64 KiB
)

// PreviewResponse enriches store.EnvironmentPreview with computed wildcard and fallback URLs.
type PreviewResponse struct {
	store.EnvironmentPreview
	URL         string `json:"url"`
	FallbackURL string `json:"fallback_url"`
}

// EnvironmentServiceView describes a blueprint service running inside an environment.
type EnvironmentServiceView struct {
	Name               string `json:"name"`
	Workdir            string `json:"workdir,omitempty"`
	Port               int    `json:"port,omitempty"`
	Preview            bool   `json:"preview"`
	PreserveHost       bool   `json:"preserve_host,omitempty"`
	Status             string `json:"status"`
	Ready              bool   `json:"ready"`
	ReadyURL           string `json:"ready_url,omitempty"`
	LogPath            string `json:"log_path,omitempty"`
	PreviewURL         string `json:"preview_url,omitempty"`
	FallbackPreviewURL string `json:"fallback_preview_url,omitempty"`
}

// EnvironmentResponse enriches store.Environment with computed SSH, workspace,
// live stream count, and preview URL metadata.
type EnvironmentResponse struct {
	store.Environment
	SSHHost        string            `json:"ssh_host,omitempty"`
	WorkspaceRoot  string            `json:"workspace_root"`
	ProjectRoot    string            `json:"project_root"`
	WorkspaceEntry string            `json:"workspace_entry"`
	Previews       []PreviewResponse `json:"previews,omitempty"`
}

// EnvironmentDetailResponse is returned by GET /api/v1/environments/{id}.
type EnvironmentDetailResponse struct {
	Environment EnvironmentResponse      `json:"environment"`
	Services    []EnvironmentServiceView `json:"services"`
	Previews    []PreviewResponse        `json:"previews"`
}

// EnvironmentConnectionInfo is returned by GET /api/v1/environments/{id}/connection.
type EnvironmentConnectionInfo struct {
	EnvironmentID    string                  `json:"environment_id"`
	SSHAvailable     bool                    `json:"ssh_available"`
	SSHHost          string                  `json:"ssh_host"`
	SSHPort          int                     `json:"ssh_port"`
	SSHUser          string                  `json:"ssh_user"`
	SSHHostAlias     string                  `json:"ssh_host_alias"`
	SSHHostPublicKey string                  `json:"ssh_host_public_key,omitempty"`
	SSHProxyCommand  string                  `json:"ssh_proxy_command"`
	SSHCommand       string                  `json:"ssh_command"`
	OpenSSHCommand   string                  `json:"openssh_command"`
	SSHConfigBlock   string                  `json:"ssh_config_block"`
	WorkspaceRoot    string                  `json:"workspace_root"`
	ProjectRoot      string                  `json:"project_root"`
	WorkspaceEntry   string                  `json:"workspace_entry"`
	Repos            []store.EnvironmentRepo `json:"repos"`
	CLICreateCommand string                  `json:"cli_create_command,omitempty"`
	VSCodeURI        string                  `json:"vscode_uri"`
	CursorURI        string                  `json:"cursor_uri"`
	Previews         []PreviewResponse       `json:"previews"`
}

// CreateEnvironmentRequest is the pure Layer 1 environment creation contract.
type CreateEnvironmentRequest struct {
	Name                  string                  `json:"name"`
	Slug                  string                  `json:"slug"`
	ProjectID             string                  `json:"project_id"`
	ProjectSlug           string                  `json:"project_slug"`
	NodeID                string                  `json:"node_id"`
	Provider              string                  `json:"provider"`
	Region                string                  `json:"region"`
	ExternalID            string                  `json:"external_id"`
	Repos                 []store.EnvironmentRepo `json:"repos"`
	BranchOverrides       map[string]string       `json:"branch_overrides"`
	RefOverrides          map[string]string       `json:"ref_overrides,omitempty"`
	HeadRepoURLOverrides  map[string]string       `json:"head_repo_url_overrides,omitempty"`
	RuntimeType           string                  `json:"runtime_type"`
	VCPU                  int                     `json:"vcpu"`
	MemoryMB              int                     `json:"memory_mb"`
	DiskGB                int                     `json:"disk_gb"`
	BlueprintYAML         string                  `json:"blueprint_yaml"`
	Env                   map[string]string       `json:"env"`
	SSHPublicKeys         []string                `json:"ssh_public_keys"`
	SSHEnabled            *bool                   `json:"ssh_enabled"`
	EphemeralRuntimeFiles []protocol.RuntimeFile  `json:"ephemeral_runtime_files"`
	Persistent            bool                    `json:"persistent"`
	PublicPreviews        bool                    `json:"public_previews"`
	IdleTimeoutSec        *int                    `json:"idle_timeout_sec"`
	WaitReady             bool                    `json:"wait_ready"`
	AutoResume            bool                    `json:"auto_resume"`
	LeaseOwnerType        string                  `json:"lease_owner_type"`
	LeaseOwnerID          string                  `json:"lease_owner_id"`
	LeaseMode             string                  `json:"lease_mode"`
	LeaseTTLSec           int                     `json:"lease_ttl_sec"`
	RequireAutonomous     bool                    `json:"-"`
}

type UpdateEnvironmentRequest struct {
	Name           *string `json:"name"`
	Persistent     *bool   `json:"persistent"`
	PublicPreviews *bool   `json:"public_previews"`
	IdleTimeoutSec *int    `json:"idle_timeout_sec"`
}

type ResumeEnvironmentRequest struct {
	SSHPublicKeys         []string               `json:"ssh_public_keys"`
	EphemeralRuntimeFiles []protocol.RuntimeFile `json:"ephemeral_runtime_files"`
	Env                   map[string]string      `json:"env"`
	WaitReady             bool                   `json:"wait_ready"`
}

type envForceRequest struct {
	Force bool `json:"force"`
}

type EnvGitPushRequest struct {
	Repo          string `json:"repo"`
	RemoteBranch  string `json:"remote_branch"`
	CommitMessage string `json:"commit_message"`
}

type createPreviewRequest struct {
	Name     string `json:"name"`
	VMPort   int    `json:"vm_port"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	ReadyURL string `json:"ready_url"`
}

type previewAuthURLResponse struct {
	URL       string     `json:"url"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type sshKeysRequest struct {
	SSHPublicKeys  []string `json:"ssh_public_keys"`
	AuthorizedKeys []string `json:"authorized_keys"`
	Replace        bool     `json:"replace"`
}

type acquireLeaseRequest struct {
	Mode      string `json:"mode"`
	OwnerType string `json:"owner_type"`
	OwnerID   string `json:"owner_id"`
	TTLSec    int    `json:"ttl_sec"`
	Force     bool   `json:"force"`
}

// --- HTTP Handlers ---

func (h *Hub) handleListEnvironments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.EnvironmentFilter{
		ProjectID:        strings.TrimSpace(q.Get("project_id")),
		NodeID:           strings.TrimSpace(q.Get("node_id")),
		State:            protocol.EnvState(strings.TrimSpace(q.Get("state"))),
		ExternalID:       strings.TrimSpace(q.Get("external_id")),
		IncludeDestroyed: isQueryTrue(r, "include_destroyed"),
	}

	if filter.ProjectID != "" {
		if proj, err := h.store.GetProjectByIDOrSlug(r.Context(), filter.ProjectID); err == nil && proj != nil {
			filter.ProjectID = proj.ID
		}
	}

	envs, err := h.store.ListEnvironments(r.Context(), filter)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]EnvironmentResponse, 0, len(envs))
	for i := range envs {
		out = append(out, h.buildEnvironmentResponse(r.Context(), &envs[i], r))
	}
	WriteJSON(w, http.StatusOK, out)
}

func (h *Hub) handleCreateEnvironment(w http.ResponseWriter, r *http.Request) {
	var req CreateEnvironmentRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, reused, err := h.CreateEnvironment(r.Context(), req)
	if err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	// Enrich preview URLs with request base URL when PublicURL is not configured.
	if env, gErr := h.store.GetEnvironment(r.Context(), resp.ID); gErr == nil {
		enriched := h.buildEnvironmentResponse(r.Context(), env, r)
		resp = &enriched
	}
	status := http.StatusCreated
	if reused {
		status = http.StatusOK
	} else if !req.WaitReady && resp.State == protocol.EnvStateCreating {
		status = http.StatusAccepted
	}
	WriteJSON(w, status, resp)
}

func (h *Hub) handleGetEnvironment(w http.ResponseWriter, r *http.Request) {
	idOrKey := strings.TrimSpace(r.PathValue("id"))
	var (
		env *store.Environment
		err error
	)
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("by")), "external_id") {
		env, err = h.store.GetEnvironmentByExternalID(r.Context(), idOrKey)
	} else {
		env, err = h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrKey)
	}
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	envResp := h.buildEnvironmentResponse(r.Context(), env, r)
	services := h.resolveEnvironmentServices(r.Context(), env, r)
	previews := envResp.Previews
	if previews == nil {
		previews = []PreviewResponse{}
	}

	WriteJSON(w, http.StatusOK, EnvironmentDetailResponse{
		Environment: envResp,
		Services:    services,
		Previews:    previews,
	})
}

func (h *Hub) handleUpdateEnvironment(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req UpdateEnvironmentRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	nextName := env.Name
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" {
			WriteJSONError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		nextName = n
	}
	nextPersistent := env.Persistent
	if req.Persistent != nil {
		nextPersistent = *req.Persistent
	}
	nextPublicPreviews := env.PublicPreviews
	if req.PublicPreviews != nil {
		nextPublicPreviews = *req.PublicPreviews
	}
	nextIdleTimeout := env.IdleTimeoutSec
	if req.IdleTimeoutSec != nil {
		if *req.IdleTimeoutSec < 0 {
			WriteJSONError(w, http.StatusBadRequest, "idle_timeout_sec must be >= 0")
			return
		}
		nextIdleTimeout = *req.IdleTimeoutSec
	}

	now := time.Now().UTC()
	if err := h.store.WithWriteLock(func() error {
		_, e := h.store.DB().ExecContext(r.Context(), `
			UPDATE environments
			SET name = ?, persistent = ?, public_previews = ?, idle_timeout_sec = ?, updated_at = ?
			WHERE id = ?
		`, nextName, boolInt(nextPersistent), boolInt(nextPublicPreviews), nextIdleTimeout, now, env.ID)
		return e
	}); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	updated, err := h.store.GetEnvironment(r.Context(), env.ID)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := h.buildEnvironmentResponse(r.Context(), updated, r)
	h.broker.PublishEnvironment(&resp)
	WriteJSON(w, http.StatusOK, resp)
}

func (h *Hub) handleDeleteEnvironment(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	force := isQueryTrue(r, "force")

	if err := h.DestroyEnvironment(r.Context(), idOrSlug, force); err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Hub) handleHibernateEnvironment(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	var body envForceRequest
	if err := DecodeJSONOptional(r, &body); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	force := body.Force || isQueryTrue(r, "force")

	resp, err := h.HibernateEnvironment(r.Context(), idOrSlug, "manual", force)
	if err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	if env, gErr := h.store.GetEnvironment(r.Context(), resp.ID); gErr == nil {
		enriched := h.buildEnvironmentResponse(r.Context(), env, r)
		resp = &enriched
	}
	WriteJSON(w, http.StatusOK, resp)
}

func (h *Hub) handleStopEnvironment(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	var body envForceRequest
	if err := DecodeJSONOptional(r, &body); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	force := body.Force || isQueryTrue(r, "force")

	resp, err := h.StopEnvironment(r.Context(), idOrSlug, force)
	if err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	if env, gErr := h.store.GetEnvironment(r.Context(), resp.ID); gErr == nil {
		enriched := h.buildEnvironmentResponse(r.Context(), env, r)
		resp = &enriched
	}
	WriteJSON(w, http.StatusOK, resp)
}

func (h *Hub) handleResumeEnvironment(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	var req ResumeEnvironmentRequest
	if err := DecodeJSONOptional(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := h.ResumeEnvironment(r.Context(), idOrSlug, req)
	if err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	if env, gErr := h.store.GetEnvironment(r.Context(), resp.ID); gErr == nil {
		enriched := h.buildEnvironmentResponse(r.Context(), env, r)
		resp = &enriched
	}
	WriteJSON(w, http.StatusOK, resp)
}

func (h *Hub) handleGetEnvironmentConnection(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var proj *store.Project
	if env.ProjectID != "" {
		if p, pErr := h.store.GetProject(r.Context(), env.ProjectID); pErr == nil {
			proj = p
		}
	}

	workspaceRoot, projectRoot, workspaceEntry := computeEnvironmentRoots(env)
	slug := env.Slug
	if slug == "" {
		slug = env.ID
	}
	sshUser := env.SSHUser
	if sshUser == "" {
		sshUser = "litchi"
	}
	sshPort := env.SSHPort
	if sshPort <= 0 {
		sshPort = protocol.PortSSH
	}
	sshHost := slug + ".litchi.internal"
	sshAlias := "litchi-" + slug
	proxyCmd := fmt.Sprintf("litchi env ssh-proxy --env %s", env.ID)
	sshCmd := fmt.Sprintf("litchi ssh %s", env.ID)
	openSSHCmd := fmt.Sprintf(`ssh -o ProxyCommand=%q %s@%s`, proxyCmd, sshUser, sshHost)
	sshConfigBlock := fmt.Sprintf(
		"Host %s\n  HostName %s\n  User %s\n  Port %d\n  ProxyCommand %s\n  StrictHostKeyChecking accept-new\n",
		sshAlias, sshHost, sshUser, sshPort, proxyCmd,
	)

	projectRef := slug
	if proj != nil && strings.TrimSpace(proj.Slug) != "" {
		projectRef = proj.Slug
	} else if proj != nil && strings.TrimSpace(proj.ID) != "" {
		projectRef = proj.ID
	}
	cliCreateCmd := fmt.Sprintf("litchi env create --project %s --json", projectRef)

	previews := h.listEnrichedPreviews(r.Context(), env, requestBaseURL(r))

	WriteJSON(w, http.StatusOK, EnvironmentConnectionInfo{
		EnvironmentID:    env.ID,
		SSHAvailable:     env.SSHEnabled && env.State == protocol.EnvStateRunning,
		SSHHost:          sshHost,
		SSHPort:          sshPort,
		SSHUser:          sshUser,
		SSHHostAlias:     sshAlias,
		SSHHostPublicKey: env.SSHHostPublicKey,
		SSHProxyCommand:  proxyCmd,
		SSHCommand:       sshCmd,
		OpenSSHCommand:   openSSHCmd,
		SSHConfigBlock:   sshConfigBlock,
		WorkspaceRoot:    workspaceRoot,
		ProjectRoot:      projectRoot,
		WorkspaceEntry:   workspaceEntry,
		Repos:            env.Repos,
		CLICreateCommand: cliCreateCmd,
		VSCodeURI:        fmt.Sprintf("vscode://vscode-remote/ssh-remote+%s%s", sshAlias, projectRoot),
		CursorURI:        fmt.Sprintf("cursor://vscode-remote/ssh-remote+%s%s", sshAlias, projectRoot),
		Previews:         previews,
	})
}

func (h *Hub) handleListEnvironmentPreviews(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, h.listEnrichedPreviews(r.Context(), env, requestBaseURL(r)))
}

func (h *Hub) handleCreateEnvironmentPreview(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req createPreviewRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	port := req.VMPort
	if port <= 0 {
		port = req.Port
	}
	if port < 1 || port > 65535 {
		WriteJSONError(w, http.StatusBadRequest, "vm_port must be between 1 and 65535")
		return
	}
	if protocol.IsBlockedPreviewPort(port) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("preview port %d is blocked", port))
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = fmt.Sprintf("port-%d", port)
	}
	proto := strings.TrimSpace(req.Protocol)
	if proto == "" {
		proto = "http"
	}

	saved, err := h.store.UpsertEnvironmentPreview(r.Context(), store.EnvironmentPreview{
		ID:            uuid.NewString(),
		EnvironmentID: env.ID,
		Name:          name,
		VMPort:        port,
		Protocol:      proto,
		ReadyURL:      strings.TrimSpace(req.ReadyURL),
		Healthy:       true,
	})
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	view := h.buildPreviewResponse(env, *saved, requestBaseURL(r))
	h.broker.PublishPreview(env.ID, &view)
	WriteJSON(w, http.StatusCreated, view)
}

func (h *Hub) handleDeleteEnvironmentPreview(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	previewID := strings.TrimSpace(r.PathValue("preview_id"))

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := h.store.DeleteEnvironmentPreview(r.Context(), env.ID, previewID); errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "preview not found")
		return
	} else if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Hub) handleMintPreviewAuthURL(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	previewID := strings.TrimSpace(r.PathValue("preview_id"))

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if env.State == protocol.EnvStateDestroyed {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}

	prev, err := h.store.GetEnvironmentPreview(r.Context(), previewID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && prev.EnvironmentID != env.ID) {
		WriteJSONError(w, http.StatusNotFound, "preview not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if protocol.IsBlockedPreviewPort(prev.VMPort) {
		WriteJSONError(w, http.StatusForbidden, fmt.Sprintf("preview port %d is blocked", prev.VMPort))
		return
	}

	// Wildcard domain configured: mint a 60s single-use auth callback URL when auth is enabled.
	if h.previewDomain != "" && env.Slug != "" {
		if h.cfg.AuthToken != "" && !env.PublicPreviews {
			ticket, exp, err := h.previewAuth.mintTicket(env.ID, prev.VMPort, time.Now().UTC())
			if err != nil {
				WriteJSONError(w, http.StatusInternalServerError, "failed to mint preview auth ticket")
				return
			}
			q := url.Values{}
			q.Set("ticket", ticket)
			q.Set("next", "/")
			WriteJSON(w, http.StatusOK, previewAuthURLResponse{
				URL:       h.wildcardOrigin(env.Slug, prev.VMPort) + "/_litchi_auth?" + q.Encode(),
				ExpiresAt: &exp,
			})
			return
		}
		WriteJSON(w, http.StatusOK, previewAuthURLResponse{
			URL: h.wildcardOrigin(env.Slug, prev.VMPort) + "/",
		})
		return
	}

	// Fallback path proxy URL when no wildcard PreviewDomain is configured.
	base := h.controlPlaneBaseURL(r)
	fallbackURL := prev.Path
	if base != "" {
		fallbackURL = strings.TrimRight(base, "/") + prev.Path
	}
	WriteJSON(w, http.StatusOK, previewAuthURLResponse{
		URL: fallbackURL,
	})
}

func (h *Hub) handleListEnvironmentServices(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, h.resolveEnvironmentServices(r.Context(), env, r))
}

func (h *Hub) handleRestartEnvironmentService(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	svcName := strings.TrimSpace(r.PathValue("name"))
	if svcName == "" {
		WriteJSONError(w, http.StatusBadRequest, "service name is required")
		return
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if env.NodeID == "" {
		WriteJSONError(w, http.StatusServiceUnavailable, "environment has no assigned node")
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), nodeCallTimeout)
	defer cancel()

	var res protocol.EnvServicesResult
	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvServiceRestart, protocol.EnvServiceRestartParams{
		EnvID: env.ID,
		Name:  svcName,
	}, &res); err != nil {
		WriteNodeRPCError(w, err)
		return
	}
	h.TouchEnvironmentActivity(env.ID)

	for _, svc := range res.Services {
		if svc.Name == svcName {
			view := h.buildServiceView(env, svc, requestBaseURL(r))
			h.broker.PublishService(env.ID, &view)
			break
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "services": res.Services})
}

func (h *Hub) handleEnvironmentDiff(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	repoName := strings.TrimSpace(r.URL.Query().Get("repo"))

	res, err := h.EnvGitDiff(r.Context(), idOrSlug, repoName)
	if err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
}

func (h *Hub) handleEnvironmentPush(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	var req EnvGitPushRequest
	if err := DecodeJSONOptional(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := h.EnvGitPush(r.Context(), idOrSlug, req)
	if err != nil {
		writeEnvironmentOpError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
}

func (h *Hub) handleEnvironmentSSHKeys(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	var req sshKeysRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	keys := cleanSSHPublicKeys(append(req.SSHPublicKeys, req.AuthorizedKeys...))
	if len(keys) == 0 {
		WriteJSONError(w, http.StatusBadRequest, "at least one ssh public key is required")
		return
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if env.NodeID == "" {
		WriteJSONError(w, http.StatusServiceUnavailable, "environment has no assigned node")
		return
	}

	res, err := h.syncEnvironmentSSHKeys(r.Context(), env, keys, req.Replace)
	if err != nil {
		WriteNodeRPCError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
}

func (h *Hub) syncEnvironmentSSHKeys(ctx context.Context, env *store.Environment, keys []string, replace bool) (*protocol.EnvSSHKeysResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	var res protocol.EnvSSHKeysResult
	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvSSHKeys, protocol.EnvSSHKeysParams{
		EnvID:          env.ID,
		AuthorizedKeys: keys,
		Replace:        replace,
	}, &res); err != nil {
		return nil, err
	}

	fp := sshKeyFingerprint(keys[0])
	_ = h.store.UpdateEnvironmentSSH(ctx, env.ID, fp, res.SSHHostPublicKey)
	h.TouchEnvironmentActivity(env.ID)
	return &res, nil
}

func (h *Hub) handleAcquireEnvironmentLease(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req acquireLeaseRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = store.LeaseModeShared
	}
	if mode != store.LeaseModeShared && mode != store.LeaseModeExclusive {
		WriteJSONError(w, http.StatusBadRequest, "mode must be 'shared' or 'exclusive'")
		return
	}
	ownerType := strings.TrimSpace(req.OwnerType)
	if ownerType == "" {
		ownerType = store.LeaseOwnerSSH
	}
	ownerID := strings.TrimSpace(req.OwnerID)
	if ownerID == "" {
		ownerID = uuid.NewString()
	}
	var ttl time.Duration
	if req.TTLSec > 0 {
		ttl = time.Duration(req.TTLSec) * time.Second
	}

	lease, err := h.store.AcquireEnvironmentLease(r.Context(), env.ID, mode, ownerType, ownerID, ttl, req.Force)
	if err != nil {
		var conflict *store.LeaseConflictError
		if errors.As(err, &conflict) {
			cur := conflict.Current
			cur.ActiveSSHConnections = h.ActiveStreamCount(env.ID)
			WriteAPIError(w, http.StatusConflict, APIErrorBody{
				Error: err.Error(),
				Code:  "environment_leased",
				Lease: &cur,
			})
			return
		}
		if errors.Is(err, store.ErrConflict) {
			WriteJSONError(w, http.StatusConflict, err.Error())
			return
		}
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	lease.ActiveSSHConnections = h.ActiveStreamCount(env.ID)

	if updated, gErr := h.store.GetEnvironment(r.Context(), env.ID); gErr == nil {
		resp := h.buildEnvironmentResponse(r.Context(), updated, r)
		h.broker.PublishEnvironment(&resp)
	}
	WriteJSON(w, http.StatusOK, lease)
}

func (h *Hub) handleReleaseEnvironmentLease(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	q := r.URL.Query()
	ownerID := strings.TrimSpace(q.Get("owner_id"))
	restoreOwnerType := strings.TrimSpace(q.Get("restore_owner_type"))
	restoreOwnerID := strings.TrimSpace(q.Get("restore_owner_id"))

	if err := h.store.ReleaseEnvironmentLease(r.Context(), env.ID, ownerID, restoreOwnerType, restoreOwnerID); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if updated, gErr := h.store.GetEnvironment(r.Context(), env.ID); gErr == nil {
		resp := h.buildEnvironmentResponse(r.Context(), updated, r)
		h.broker.PublishEnvironment(&resp)
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Hub) handleListEnvironmentEvents(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	env, err := h.store.GetEnvironmentByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	events, err := h.store.ListEnvironmentEvents(r.Context(), env.ID, afterSeq)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, events)
}

// --- Exported Layer 1 Environment Orchestration API (also used by Layer 2) ---

type envOpError struct {
	status int
	body   APIErrorBody
}

func (e *envOpError) Error() string { return e.body.Error }

// GetEnvironment looks up a Layer 1 environment by ID or slug.
func (h *Hub) GetEnvironment(ctx context.Context, idOrSlug string) (*store.Environment, error) {
	return h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
}

// CreateEnvironment creates (or idempotently reuses by external_id) a Layer 1
// isolated sandbox environment with ZERO autonomous prompt or adapter fields.
func (h *Hub) CreateEnvironment(ctx context.Context, req CreateEnvironmentRequest) (*EnvironmentResponse, bool, error) {
	if err := validateEphemeralRuntimeFiles(req.EphemeralRuntimeFiles); err != nil {
		return nil, false, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: err.Error()}}
	}

	// Idempotent external_id lookup (e.g. external worktree or CI job binding).
	extID := strings.TrimSpace(req.ExternalID)
	if extID != "" {
		existing, err := h.store.GetEnvironmentByExternalID(ctx, extID)
		if err == nil && existing != nil {
			if existing.State == protocol.EnvStateHibernated && req.AutoResume {
				resumed, rErr := h.ResumeEnvironment(ctx, existing.ID, ResumeEnvironmentRequest{
					SSHPublicKeys:         req.SSHPublicKeys,
					EphemeralRuntimeFiles: req.EphemeralRuntimeFiles,
					Env:                   req.Env,
					WaitReady:             true,
				})
				if rErr != nil {
					return nil, true, rErr
				}
				return resumed, true, nil
			}
			// Idempotent retry against an already-running environment: append any newly
			// supplied client SSH public keys so fresh ephemeral keypairs authenticate immediately.
			if existing.State == protocol.EnvStateRunning && existing.NodeID != "" {
				if keys := cleanSSHPublicKeys(req.SSHPublicKeys); len(keys) > 0 {
					if _, sErr := h.syncEnvironmentSSHKeys(ctx, existing, keys, false); sErr != nil {
						log.Printf("[hub] idempotent ssh key sync for running env %s failed: %v", existing.ID, sErr)
					} else if reloaded, gErr := h.store.GetEnvironment(ctx, existing.ID); gErr == nil && reloaded != nil {
						existing = reloaded
					}
				}
			}
			resp := h.buildEnvironmentResponse(ctx, existing, nil)
			return &resp, true, nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, false, err
		}
	}

	// Resolve optional Project by project_id or project_slug.
	var proj *store.Project
	projLookup := strings.TrimSpace(req.ProjectID)
	if projLookup == "" {
		projLookup = strings.TrimSpace(req.ProjectSlug)
	}
	if projLookup != "" {
		p, err := h.store.GetProjectByIDOrSlug(ctx, projLookup)
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "project not found"}}
		}
		if err != nil {
			return nil, false, err
		}
		proj = p
	}

	blueprintYAML := req.BlueprintYAML
	if strings.TrimSpace(blueprintYAML) == "" && proj != nil {
		blueprintYAML = proj.BlueprintYAML
	}
	bp, err := blueprint.Parse([]byte(blueprintYAML))
	if err != nil {
		return nil, false, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: fmt.Sprintf("invalid blueprint_yaml: %v", err)}}
	}

	// Resolve repositories + apply branch_overrides / ref_overrides / head_repo_url_overrides (supporting exact name and "*"/"")
	envRepos := resolveEnvironmentRepos(req.Repos, proj, bp, req.BranchOverrides, req.RefOverrides, req.HeadRepoURLOverrides)

	runtimeType := strings.ToLower(strings.TrimSpace(req.RuntimeType))
	if runtimeType == "" {
		runtimeType = strings.ToLower(strings.TrimSpace(bp.Runtime.Type))
	}
	if runtimeType == "" {
		runtimeType = "vm"
	}
	if runtimeType != "vm" && runtimeType != "container" && runtimeType != "microvm" {
		return nil, false, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: "invalid runtime_type (expected vm, container, or microvm)"}}
	}

	vcpu := req.VCPU
	if vcpu <= 0 {
		vcpu = bp.Runtime.VCPU
	}
	if vcpu <= 0 {
		vcpu = 2
	}
	memoryMB := req.MemoryMB
	if memoryMB <= 0 {
		memoryMB = bp.MemoryMB()
	}
	diskGB := req.DiskGB
	if diskGB <= 0 {
		diskGB = bp.DiskGB()
	}

	idleTimeout := 1800
	if req.IdleTimeoutSec != nil {
		if *req.IdleTimeoutSec < 0 {
			return nil, false, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: "idle_timeout_sec must be >= 0"}}
		}
		idleTimeout = *req.IdleTimeoutSec
	} else if d := bp.IdleTimeoutDuration(); d > 0 {
		idleTimeout = int(d.Seconds())
	} else if proj != nil && proj.DefaultIdleTimeoutSec > 0 {
		idleTimeout = proj.DefaultIdleTimeoutSec
	}

	projectID := ""
	bpHash := ""
	if proj != nil {
		projectID = proj.ID
		bpHash = proj.BlueprintHash
	}

	decision, err := h.SelectNode(ctx, ScheduleRequest{
		PreferredNodeID:   strings.TrimSpace(req.NodeID),
		ProjectID:         projectID,
		BlueprintHash:     bpHash,
		Provider:          strings.TrimSpace(req.Provider),
		Region:            strings.TrimSpace(req.Region),
		NodeTags:          bp.Runtime.NodeTags,
		RuntimeType:       runtimeType,
		MemoryMB:          memoryMB,
		RequireAutonomous: req.RequireAutonomous,
	})
	if err != nil {
		return nil, false, &envOpError{status: http.StatusServiceUnavailable, body: APIErrorBody{Error: err.Error()}}
	}

	envID := "env_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	name := strings.TrimSpace(req.Name)
	if name == "" {
		if proj != nil && strings.TrimSpace(proj.Name) != "" {
			name = proj.Name + "-" + envID[4:10]
		} else {
			name = envID
		}
	}

	explicitSlug := strings.TrimSpace(req.Slug)
	slug := explicitSlug
	if slug != "" {
		if err := store.ValidateEnvSlug(slug); err != nil {
			return nil, false, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: err.Error()}}
		}
	} else {
		base := store.SanitizeSlug(name, 46)
		if base == "" {
			base = "env"
		}
		slug = base
	}

	sshEnabled := true
	if req.SSHEnabled != nil {
		sshEnabled = *req.SSHEnabled
	}
	sshKeys := cleanSSHPublicKeys(req.SSHPublicKeys)
	sshFP := ""
	if len(sshKeys) > 0 {
		sshFP = sshKeyFingerprint(sshKeys[0])
	}

	envRecord := store.Environment{
		ID:                   envID,
		ProjectID:            projectID,
		NodeID:               decision.NodeID,
		SnapshotID:           decision.SnapshotID,
		ExternalID:           extID,
		Name:                 name,
		Slug:                 slug,
		Provider:             decision.Provider,
		RuntimeType:          runtimeType,
		VCPU:                 vcpu,
		MemoryMB:             memoryMB,
		DiskGB:               diskGB,
		Repos:                envRepos,
		BlueprintYAML:        blueprintYAML,
		State:                protocol.EnvStateCreating,
		Persistent:           req.Persistent,
		IdleTimeoutSec:       idleTimeout,
		PublicPreviews:       req.PublicPreviews,
		SSHEnabled:           sshEnabled,
		SSHUser:              "litchi",
		SSHPort:              protocol.PortSSH,
		SSHPubKeyFingerprint: sshFP,
		Lease:                store.LeaseInfo{Mode: store.LeaseModeNone},
	}

	err = h.store.CreateEnvironment(ctx, envRecord)
	if errors.Is(err, store.ErrDuplicateSlug) && explicitSlug == "" {
		suffix := "-" + envID[len(envID)-6:]
		base := store.SanitizeSlug(slug, 57-len(suffix))
		if base == "" {
			base = "env"
		}
		envRecord.Slug = base + suffix
		err = h.store.CreateEnvironment(ctx, envRecord)
	}
	if errors.Is(err, store.ErrDuplicateExternalID) && extID != "" {
		if existing, gErr := h.store.GetEnvironmentByExternalID(ctx, extID); gErr == nil && existing != nil {
			resp := h.buildEnvironmentResponse(ctx, existing, nil)
			return &resp, true, nil
		}
	}
	if errors.Is(err, store.ErrDuplicateSlug) {
		return nil, false, &envOpError{status: http.StatusConflict, body: APIErrorBody{Error: "environment slug already in use"}}
	}
	if errors.Is(err, store.ErrSlugInvalid) {
		return nil, false, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: err.Error()}}
	}
	if err != nil {
		return nil, false, err
	}

	// Acquire optional initial lease (e.g. shared client/SSH lease or exclusive run lease).
	if strings.TrimSpace(req.LeaseOwnerType) != "" || strings.TrimSpace(req.LeaseMode) != "" {
		leaseMode := strings.ToLower(strings.TrimSpace(req.LeaseMode))
		if leaseMode == "" {
			leaseMode = store.LeaseModeShared
		}
		ownerType := strings.TrimSpace(req.LeaseOwnerType)
		if ownerType == "" {
			ownerType = store.LeaseOwnerSSH
		}
		ownerID := strings.TrimSpace(req.LeaseOwnerID)
		if ownerID == "" {
			ownerID = extID
		}
		if ownerID == "" {
			ownerID = envID
		}
		var ttl time.Duration
		if req.LeaseTTLSec > 0 {
			ttl = time.Duration(req.LeaseTTLSec) * time.Second
		}
		_, _ = h.store.AcquireEnvironmentLease(ctx, envID, leaseMode, ownerType, ownerID, ttl, true)
	}

	// Pre-register blueprint preview services so preview URLs are immediately discoverable.
	for _, svc := range bp.Services {
		if !svc.Preview || svc.Port <= 0 || protocol.IsBlockedPreviewPort(svc.Port) {
			continue
		}
		_, _ = h.store.UpsertEnvironmentPreview(ctx, store.EnvironmentPreview{
			ID:            uuid.NewString(),
			EnvironmentID: envID,
			Name:          svc.Name,
			VMPort:        svc.Port,
			Protocol:      "http",
			ReadyURL:      svc.ReadyURL,
			Healthy:       false,
		})
	}

	// Prepare runtime env + optional Layer 2 hooks + transient ephemeral files.
	runtimeEnv, err := h.vault.EnvSecrets(ctx, projectID)
	if err != nil {
		runtimeEnv = map[string]string{}
	}
	for k, v := range req.Env {
		if strings.TrimSpace(k) != "" {
			runtimeEnv[k] = v
		}
	}

	storedEnv, err := h.store.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, false, err
	}

	prep := &EnvPrepareInput{
		Env:      storedEnv,
		Project:  proj,
		Action:   "create",
		ExtraEnv: map[string]string{},
	}
	if err := h.runPrepareHooks(ctx, prep); err != nil {
		_ = h.store.UpdateEnvironmentState(ctx, envID, protocol.EnvStateError, err.Error(), "", "")
		return nil, false, err
	}
	for k, v := range prep.ExtraEnv {
		runtimeEnv[k] = v
	}
	h.injectEnvironmentGitIdentity(ctx, projectID, runtimeEnv, &prep.RuntimeFiles, req.EphemeralRuntimeFiles)

	gitToken := h.vault.LookupGitToken(ctx, projectID)
	protoRepos := toProtocolRepos(envRepos)
	primaryURL, primaryDefaultBranch, primaryBranch := primaryRepoSummary(envRepos)
	protectBranches := collectProtectBranches(envRepos)

	createParams := protocol.EnvCreateParams{
		EnvID:                 envID,
		ProjectID:             projectID,
		Name:                  storedEnv.Name,
		Slug:                  storedEnv.Slug,
		Repos:                 protoRepos,
		RepoURL:               primaryURL,
		DefaultBranch:         primaryDefaultBranch,
		BranchName:            primaryBranch,
		RuntimeType:           runtimeType,
		Region:                decision.Region,
		VCPU:                  vcpu,
		MemoryMB:              memoryMB,
		DiskGB:                diskGB,
		BlueprintYAML:         blueprintYAML,
		Env:                   runtimeEnv,
		RuntimeFiles:          prep.RuntimeFiles,
		EphemeralRuntimeFiles: req.EphemeralRuntimeFiles,
		SSHAuthorizedKeys:     sshKeys,
		SSHEnabled:            sshEnabled,
		SnapshotSourceName:    decision.SnapshotSourceName,
		Persistent:            req.Persistent,
		GitToken:              gitToken,
		ProtectBranches:       protectBranches,
	}

	if req.WaitReady {
		if err := h.provisionEnvironment(ctx, decision.NodeID, createParams); err != nil {
			return nil, false, &envOpError{status: http.StatusBadGateway, body: APIErrorBody{Error: err.Error()}}
		}
		finalEnv, err := h.store.GetEnvironment(ctx, envID)
		if err != nil {
			return nil, false, err
		}
		resp := h.buildEnvironmentResponse(ctx, finalEnv, nil)
		return &resp, false, nil
	}

	// Publish initial creating state and provision asynchronously.
	initialResp := h.buildEnvironmentResponse(ctx, storedEnv, nil)
	h.broker.PublishEnvironment(&initialResp)

	h.SpawnBackground(func() {
		bgCtx, cancel := context.WithTimeout(h.ctx, envCreateTimeout)
		defer cancel()
		_ = h.provisionEnvironment(bgCtx, decision.NodeID, createParams)
	})

	return &initialResp, false, nil
}

func (h *Hub) registerEnvProvisionWatcher(envID string) (<-chan protocol.EnvStateNotification, func()) {
	ch := make(chan protocol.EnvStateNotification, 1)
	h.watchMu.Lock()
	if h.envWatchers == nil {
		h.envWatchers = make(map[string]chan protocol.EnvStateNotification)
	}
	h.envWatchers[envID] = ch
	h.watchMu.Unlock()
	return ch, func() {
		h.watchMu.Lock()
		if cur, ok := h.envWatchers[envID]; ok && cur == ch {
			delete(h.envWatchers, envID)
		}
		h.watchMu.Unlock()
	}
}

func (h *Hub) notifyEnvProvisionWatcher(envID string, notif protocol.EnvStateNotification) {
	if notif.State != protocol.EnvStateRunning && notif.State != protocol.EnvStateError {
		return
	}
	h.watchMu.Lock()
	ch := h.envWatchers[envID]
	h.watchMu.Unlock()
	if ch != nil {
		select {
		case ch <- notif:
		default:
		}
	}
}

func (h *Hub) provisionEnvironment(ctx context.Context, nodeID string, params protocol.EnvCreateParams) error {
	unlock := h.lockEnv(params.EnvID)
	defer unlock()

	callCtx, cancel := context.WithTimeout(ctx, envCreateTimeout)
	defer cancel()

	watchCh, cleanupWatch := h.registerEnvProvisionWatcher(params.EnvID)
	defer cleanupWatch()

	var res protocol.EnvCreateResult
	err := h.nodeHub.CallNode(callCtx, nodeID, protocol.RPCNodeEnvCreate, params, &res)

	bgCtx, bgCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bgCancel()

	if err != nil {
		if isTransportDisconnectErr(err) && callCtx.Err() == nil {
			log.Printf("[hub] environment %s lost RPC channel to node %s (%v); awaiting async state completion", params.EnvID, nodeID, err)
			select {
			case notif := <-watchCh:
				if notif.State == protocol.EnvStateRunning {
					h.TouchEnvironmentActivity(params.EnvID)
					return nil
				}
				if notif.Reason != "" {
					return errors.New(notif.Reason)
				}
				return errors.New("environment provisioning failed on node")
			case <-callCtx.Done():
				if cur, gErr := h.store.GetEnvironment(bgCtx, params.EnvID); gErr == nil && cur != nil {
					if cur.State == protocol.EnvStateRunning {
						return nil
					}
					if cur.State == protocol.EnvStateError && cur.ErrorMessage != "" {
						return errors.New(cur.ErrorMessage)
					}
				}
				err = callCtx.Err()
			}
		}

		// If an async server.env.state notification already moved the env to running, honor it.
		if cur, gErr := h.store.GetEnvironment(bgCtx, params.EnvID); gErr == nil && cur != nil && cur.State == protocol.EnvStateRunning {
			return nil
		}

		redacted := sanitize.RedactTokens(err.Error(), collectRedactionTokens(params.GitToken, params.Env, params.RuntimeFiles, params.EphemeralRuntimeFiles)...)
		log.Printf("[hub] environment %s provisioning failed on node %s: %s", params.EnvID, nodeID, redacted)
		_ = h.store.UpdateEnvironmentState(bgCtx, params.EnvID, protocol.EnvStateError, redacted, "", "")
		errPayload, _ := json.Marshal(map[string]any{
			"state": protocol.EnvStateError,
			"error": redacted,
		})
		if ev, aErr := h.store.AppendEnvironmentEvent(bgCtx, params.EnvID, protocol.EnvEventError, errPayload); aErr == nil {
			h.broker.PublishEvent(params.EnvID, ev)
		}
		if updated, gErr := h.store.GetEnvironment(bgCtx, params.EnvID); gErr == nil {
			resp := h.buildEnvironmentResponse(bgCtx, updated, nil)
			h.broker.PublishEnvironment(&resp)
			h.fireStateChangeHooks(bgCtx, updated, protocol.EnvStateCreating, protocol.EnvStateError, redacted)
		}
		return errors.New(redacted)
	}

	if len(res.ProviderMeta) > 0 || res.InstanceName != "" {
		_ = h.store.UpdateEnvironmentDriverState(bgCtx, params.EnvID, res.InstanceName, res.ProviderMeta)
	}
	if uErr := h.store.UpdateEnvironmentState(bgCtx, params.EnvID, protocol.EnvStateRunning, "", res.InstanceName, res.SSHHostPublicKey); uErr != nil {
		return uErr
	}
	h.TouchEnvironmentActivity(params.EnvID)

	// Upsert any preview services reported ready during VM setup.
	if env, gErr := h.store.GetEnvironment(bgCtx, params.EnvID); gErr == nil {
		for _, svc := range res.Services {
			if svc.Preview && svc.Port > 0 && !protocol.IsBlockedPreviewPort(svc.Port) {
				if saved, pErr := h.store.UpsertEnvironmentPreview(bgCtx, store.EnvironmentPreview{
					ID:            uuid.NewString(),
					EnvironmentID: env.ID,
					Name:          svc.Name,
					VMPort:        svc.Port,
					Protocol:      "http",
					ReadyURL:      svc.ReadyURL,
					Healthy:       svc.Ready,
				}); pErr == nil {
					pv := h.buildPreviewResponse(env, *saved, "")
					h.broker.PublishPreview(env.ID, &pv)
				}
			}
			sv := h.buildServiceView(env, svc, "")
			h.broker.PublishService(env.ID, &sv)
		}

		statePayload, _ := json.Marshal(map[string]any{
			"state":         protocol.EnvStateRunning,
			"instance_name": res.InstanceName,
		})
		if ev, aErr := h.store.AppendEnvironmentEvent(bgCtx, env.ID, protocol.EnvEventStateChange, statePayload); aErr == nil {
			h.broker.PublishEvent(env.ID, ev)
		}

		resp := h.buildEnvironmentResponse(bgCtx, env, nil)
		h.broker.PublishEnvironment(&resp)
		h.fireStateChangeHooks(bgCtx, env, protocol.EnvStateCreating, protocol.EnvStateRunning, "ready")
	}
	return nil
}

// HibernateEnvironment hibernates an environment to 0 RAM while preserving root disk.
func (h *Hub) HibernateEnvironment(ctx context.Context, idOrSlug, reason string, force bool) (*EnvironmentResponse, error) {
	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "environment not found"}}
	}
	if err != nil {
		return nil, err
	}

	unlock := h.lockEnv(env.ID)
	defer unlock()

	// Re-read under lock for fresh state and lease info.
	env, err = h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	if lease := h.checkExclusiveLeaseBlock(env, force); lease != nil {
		return nil, &envOpError{
			status: http.StatusConflict,
			body: APIErrorBody{
				Error: fmt.Sprintf("environment is exclusively leased by %s (%s); pass ?force=true to hibernate anyway", lease.OwnerType, lease.OwnerID),
				Code:  "environment_leased",
				Lease: lease,
			},
		}
	}
	if env.NodeID == "" {
		return nil, &envOpError{status: http.StatusServiceUnavailable, body: APIErrorBody{Error: "environment has no assigned node"}}
	}

	prevState := env.State
	h.fireBeforeHibernateHooks(ctx, env, reason)

	_ = h.store.UpdateEnvironmentState(ctx, env.ID, protocol.EnvStateHibernating, "", "", "")

	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvHibernate, protocol.EnvHibernateParams{
		EnvID:        env.ID,
		InstanceName: env.VMInstanceName,
		ProviderMeta: env.DriverState,
	}, nil); err != nil {
		_ = h.store.UpdateEnvironmentState(ctx, env.ID, prevState, "", "", "")
		return nil, err
	}

	h.clearEnvironmentActivity(env.ID)
	if err := h.store.UpdateEnvironmentState(ctx, env.ID, protocol.EnvStateHibernated, "", "", ""); err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(map[string]any{
		"state":  protocol.EnvStateHibernated,
		"reason": reason,
	})
	if ev, aErr := h.store.AppendEnvironmentEvent(ctx, env.ID, protocol.EnvEventStateChange, payload); aErr == nil {
		h.broker.PublishEvent(env.ID, ev)
	}

	updated, err := h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	resp := h.buildEnvironmentResponse(ctx, updated, nil)
	h.broker.PublishEnvironment(&resp)
	h.fireStateChangeHooks(ctx, updated, prevState, protocol.EnvStateHibernated, reason)
	return &resp, nil
}

// StopEnvironment stops a running environment and transitions it directly to
// canonical EnvStateHibernated (no separate "stopped" state enum).
func (h *Hub) StopEnvironment(ctx context.Context, idOrSlug string, force bool) (*EnvironmentResponse, error) {
	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "environment not found"}}
	}
	if err != nil {
		return nil, err
	}

	unlock := h.lockEnv(env.ID)
	defer unlock()

	env, err = h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	if lease := h.checkExclusiveLeaseBlock(env, force); lease != nil {
		return nil, &envOpError{
			status: http.StatusConflict,
			body: APIErrorBody{
				Error: fmt.Sprintf("environment is exclusively leased by %s (%s); pass force=true to stop anyway", lease.OwnerType, lease.OwnerID),
				Code:  "environment_leased",
				Lease: lease,
			},
		}
	}
	if env.NodeID == "" {
		return nil, &envOpError{status: http.StatusServiceUnavailable, body: APIErrorBody{Error: "environment has no assigned node"}}
	}

	prevState := env.State
	h.fireBeforeHibernateHooks(ctx, env, "stopped")

	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvStop, protocol.EnvActionParams{
		EnvID:        env.ID,
		InstanceName: env.VMInstanceName,
		ProviderMeta: env.DriverState,
		Force:        force,
	}, nil); err != nil {
		return nil, err
	}

	h.clearEnvironmentActivity(env.ID)
	if err := h.store.UpdateEnvironmentState(ctx, env.ID, protocol.EnvStateHibernated, "", "", ""); err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(map[string]any{
		"state":  protocol.EnvStateHibernated,
		"reason": "stopped",
	})
	if ev, aErr := h.store.AppendEnvironmentEvent(ctx, env.ID, protocol.EnvEventStateChange, payload); aErr == nil {
		h.broker.PublishEvent(env.ID, ev)
	}

	updated, err := h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	resp := h.buildEnvironmentResponse(ctx, updated, nil)
	h.broker.PublishEnvironment(&resp)
	h.fireStateChangeHooks(ctx, updated, prevState, protocol.EnvStateHibernated, "stopped")
	return &resp, nil
}

// ResumeEnvironment wakes a hibernated environment, re-injects Vault secrets,
// Layer 2 prepare-hook runtime config, and transient ephemeral_runtime_files,
// and transitions it back to running.
func (h *Hub) ResumeEnvironment(ctx context.Context, idOrSlug string, req ResumeEnvironmentRequest) (*EnvironmentResponse, error) {
	if err := validateEphemeralRuntimeFiles(req.EphemeralRuntimeFiles); err != nil {
		return nil, &envOpError{status: http.StatusBadRequest, body: APIErrorBody{Error: err.Error()}}
	}

	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "environment not found"}}
	}
	if err != nil {
		return nil, err
	}

	unlock := h.lockEnv(env.ID)
	defer unlock()

	env, err = h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	if env.State == protocol.EnvStateDestroyed {
		return nil, &envOpError{status: http.StatusConflict, body: APIErrorBody{Error: "cannot resume a destroyed environment", Code: "environment_destroyed", State: string(env.State)}}
	}
	if env.NodeID == "" {
		return nil, &envOpError{status: http.StatusServiceUnavailable, body: APIErrorBody{Error: "environment has no assigned node"}}
	}

	var proj *store.Project
	if env.ProjectID != "" {
		if p, pErr := h.store.GetProject(ctx, env.ProjectID); pErr == nil {
			proj = p
		}
	}

	runtimeEnv, err := h.vault.EnvSecrets(ctx, env.ProjectID)
	if err != nil {
		runtimeEnv = map[string]string{}
	}
	for k, v := range req.Env {
		if strings.TrimSpace(k) != "" {
			runtimeEnv[k] = v
		}
	}

	prep := &EnvPrepareInput{
		Env:      env,
		Project:  proj,
		Action:   "resume",
		ExtraEnv: map[string]string{},
	}
	if err := h.runPrepareHooks(ctx, prep); err != nil {
		return nil, err
	}
	for k, v := range prep.ExtraEnv {
		runtimeEnv[k] = v
	}
	h.injectEnvironmentGitIdentity(ctx, env.ProjectID, runtimeEnv, &prep.RuntimeFiles, req.EphemeralRuntimeFiles)

	blueprintYAML := env.BlueprintYAML
	if strings.TrimSpace(blueprintYAML) == "" && proj != nil {
		blueprintYAML = proj.BlueprintYAML
	}

	prevState := env.State
	_ = h.store.UpdateEnvironmentState(ctx, env.ID, protocol.EnvStateResuming, "", "", "")

	sshKeys := cleanSSHPublicKeys(req.SSHPublicKeys)
	gitToken := h.vault.LookupGitToken(ctx, env.ProjectID)
	callCtx, cancel := context.WithTimeout(ctx, envResumeTimeout)
	defer cancel()

	var res protocol.EnvResumeResult
	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvResume, protocol.EnvResumeParams{
		EnvID:                 env.ID,
		InstanceName:          env.VMInstanceName,
		ProviderMeta:          env.DriverState,
		BlueprintYAML:         blueprintYAML,
		RuntimeEnv:            runtimeEnv,
		RuntimeFiles:          prep.RuntimeFiles,
		EphemeralRuntimeFiles: req.EphemeralRuntimeFiles,
		SSHAuthorizedKeys:     sshKeys,
		SSHEnabled:            env.SSHEnabled,
		GitToken:              gitToken,
		ProtectBranches:       collectProtectBranches(env.Repos),
	}, &res); err != nil {
		_ = h.store.UpdateEnvironmentState(ctx, env.ID, prevState, "", "", "")
		redacted := sanitize.RedactTokens(err.Error(), collectRedactionTokens(gitToken, runtimeEnv, prep.RuntimeFiles, req.EphemeralRuntimeFiles)...)
		return nil, errors.New(redacted)
	}

	if err := h.store.UpdateEnvironmentState(ctx, env.ID, protocol.EnvStateRunning, "", res.InstanceName, res.SSHHostPublicKey); err != nil {
		return nil, err
	}
	if len(sshKeys) > 0 {
		_ = h.store.UpdateEnvironmentSSH(ctx, env.ID, sshKeyFingerprint(sshKeys[0]), res.SSHHostPublicKey)
	}
	h.TouchEnvironmentActivity(env.ID)

	payload, _ := json.Marshal(map[string]any{
		"state":  protocol.EnvStateRunning,
		"reason": "resumed",
	})
	if ev, aErr := h.store.AppendEnvironmentEvent(ctx, env.ID, protocol.EnvEventStateChange, payload); aErr == nil {
		h.broker.PublishEvent(env.ID, ev)
	}

	updated, err := h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	h.fireAfterResumeHooks(ctx, updated)
	resp := h.buildEnvironmentResponse(ctx, updated, nil)
	h.broker.PublishEnvironment(&resp)
	h.fireStateChangeHooks(ctx, updated, prevState, protocol.EnvStateRunning, "resumed")
	return &resp, nil
}

// DestroyEnvironment tears down an environment on its node (best-effort) and
// marks it destroyed in SQLite, enforcing exclusive lease protection unless force=true.
func (h *Hub) DestroyEnvironment(ctx context.Context, idOrSlug string, force bool) error {
	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		return &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "environment not found"}}
	}
	if err != nil {
		return err
	}

	unlock := h.lockEnv(env.ID)
	defer unlock()

	env, err = h.store.GetEnvironment(ctx, env.ID)
	if err != nil {
		return err
	}
	if lease := h.checkExclusiveLeaseBlock(env, force); lease != nil {
		return &envOpError{
			status: http.StatusConflict,
			body: APIErrorBody{
				Error: fmt.Sprintf("environment is exclusively leased by %s (%s); pass ?force=true to destroy anyway", lease.OwnerType, lease.OwnerID),
				Code:  "environment_leased",
				Lease: lease,
			},
		}
	}

	prevState := env.State
	h.fireBeforeDestroyHooks(ctx, env)

	if env.NodeID != "" && h.nodeHub.IsNodeOnline(env.NodeID) {
		destroyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if dErr := h.nodeHub.CallNode(destroyCtx, env.NodeID, protocol.RPCNodeEnvDestroy, protocol.EnvActionParams{
			EnvID:        env.ID,
			InstanceName: env.VMInstanceName,
			ProviderMeta: env.DriverState,
			Force:        true,
		}, nil); dErr != nil {
			log.Printf("[hub] best-effort destroy for env %s on node %s failed: %v", env.ID, env.NodeID, dErr)
		}
		cancel()
	}

	h.clearEnvironmentActivity(env.ID)
	if err := h.store.UpdateEnvironmentState(ctx, env.ID, protocol.EnvStateDestroyed, "", "", ""); err != nil {
		return err
	}

	payload, _ := json.Marshal(map[string]any{
		"state":  protocol.EnvStateDestroyed,
		"reason": "destroyed",
	})
	if ev, aErr := h.store.AppendEnvironmentEvent(ctx, env.ID, protocol.EnvEventStateChange, payload); aErr == nil {
		h.broker.PublishEvent(env.ID, ev)
	}
	if updated, gErr := h.store.GetEnvironment(ctx, env.ID); gErr == nil {
		resp := h.buildEnvironmentResponse(ctx, updated, nil)
		h.broker.PublishEnvironment(&resp)
		h.fireStateChangeHooks(ctx, updated, prevState, protocol.EnvStateDestroyed, "destroyed")
	}
	return nil
}

// EnvGitDiff fetches the live git diff inside an environment (all repos or one named repo).
func (h *Hub) EnvGitDiff(ctx context.Context, idOrSlug, repo string) (*protocol.EnvGitDiffResult, error) {
	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "environment not found"}}
	}
	if err != nil {
		return nil, err
	}
	if env.NodeID == "" {
		return nil, &envOpError{status: http.StatusServiceUnavailable, body: APIErrorBody{Error: "environment has no assigned node"}}
	}

	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	var res protocol.EnvGitDiffResult
	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvGitDiff, protocol.EnvGitDiffParams{
		EnvID: env.ID,
		Repo:  strings.TrimSpace(repo),
	}, &res); err != nil {
		return nil, err
	}
	if res.ChangedFiles == nil {
		res.ChangedFiles = []string{}
	}
	return &res, nil
}

// EnvGitPush commits (if message provided) and pushes an environment's branch via the node tunnel.
func (h *Hub) EnvGitPush(ctx context.Context, idOrSlug string, req EnvGitPushRequest) (*protocol.EnvGitPushResult, error) {
	env, err := h.store.GetEnvironmentByIDOrSlug(ctx, idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &envOpError{status: http.StatusNotFound, body: APIErrorBody{Error: "environment not found"}}
	}
	if err != nil {
		return nil, err
	}
	if env.NodeID == "" {
		return nil, &envOpError{status: http.StatusServiceUnavailable, body: APIErrorBody{Error: "environment has no assigned node"}}
	}

	gitToken := h.vault.LookupGitToken(ctx, env.ProjectID)
	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	var res protocol.EnvGitPushResult
	if err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvGitPush, protocol.EnvGitPushParams{
		EnvID:           env.ID,
		Repo:            strings.TrimSpace(req.Repo),
		RemoteBranch:    strings.TrimSpace(req.RemoteBranch),
		CommitMessage:   strings.TrimSpace(req.CommitMessage),
		GitToken:        gitToken,
		ProtectBranches: collectProtectBranches(env.Repos),
	}, &res); err != nil {
		return nil, errors.New(sanitize.RedactToken(err.Error(), gitToken))
	}
	h.TouchEnvironmentActivity(env.ID)
	return &res, nil
}

// --- Internal Helpers ---

func (h *Hub) checkExclusiveLeaseBlock(env *store.Environment, force bool) *store.LeaseInfo {
	if force || env == nil {
		return nil
	}
	if env.Lease.Mode != store.LeaseModeExclusive {
		return nil
	}
	if env.Lease.ExpiresAt != nil && !time.Now().UTC().Before(env.Lease.ExpiresAt.UTC()) {
		return nil
	}
	lease := env.Lease
	lease.ActiveSSHConnections = h.ActiveStreamCount(env.ID)
	return &lease
}

func (h *Hub) buildEnvironmentResponse(ctx context.Context, env *store.Environment, r *http.Request) EnvironmentResponse {
	cp := *env
	cp.Lease.ActiveSSHConnections = h.ActiveStreamCount(env.ID)

	workspaceRoot, projectRoot, workspaceEntry := computeEnvironmentRoots(&cp)
	sshHost := ""
	if cp.Slug != "" {
		sshHost = cp.Slug + ".litchi.internal"
	} else {
		sshHost = cp.ID + ".litchi.internal"
	}

	baseURL := ""
	if r != nil {
		baseURL = requestBaseURL(r)
	}
	previews := h.listEnrichedPreviews(ctx, &cp, baseURL)

	return EnvironmentResponse{
		Environment:    cp,
		SSHHost:        sshHost,
		WorkspaceRoot:  workspaceRoot,
		ProjectRoot:    projectRoot,
		WorkspaceEntry: workspaceEntry,
		Previews:       previews,
	}
}

func (h *Hub) listEnrichedPreviews(ctx context.Context, env *store.Environment, reqBaseURL string) []PreviewResponse {
	raw, err := h.store.ListEnvironmentPreviews(ctx, env.ID)
	if err != nil || len(raw) == 0 {
		return []PreviewResponse{}
	}
	out := make([]PreviewResponse, 0, len(raw))
	for _, p := range raw {
		out = append(out, h.buildPreviewResponse(env, p, reqBaseURL))
	}
	return out
}

func (h *Hub) buildPreviewResponse(env *store.Environment, p store.EnvironmentPreview, reqBaseURL string) PreviewResponse {
	base := strings.TrimRight(strings.TrimSpace(h.cfg.PublicURL), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(reqBaseURL), "/")
	}
	fallback := p.Path
	if base != "" {
		fallback = base + p.Path
	}
	primaryURL := fallback
	if h.previewDomain != "" && env != nil && env.Slug != "" {
		primaryURL = h.wildcardOrigin(env.Slug, p.VMPort) + "/"
	}
	return PreviewResponse{
		EnvironmentPreview: p,
		URL:                primaryURL,
		FallbackURL:        fallback,
	}
}

func (h *Hub) resolveEnvironmentServices(ctx context.Context, env *store.Environment, r *http.Request) []EnvironmentServiceView {
	baseURL := ""
	if r != nil {
		baseURL = requestBaseURL(r)
	}
	if env.State == protocol.EnvStateRunning && env.NodeID != "" && h.nodeHub.IsNodeOnline(env.NodeID) {
		callCtx, cancel := context.WithTimeout(ctx, envServicesWait)
		var res protocol.EnvServicesResult
		err := h.nodeHub.CallNode(callCtx, env.NodeID, protocol.RPCNodeEnvServices, protocol.EnvActionParams{
			EnvID: env.ID,
		}, &res)
		cancel()
		if err == nil && res.Services != nil {
			out := make([]EnvironmentServiceView, 0, len(res.Services))
			for _, svc := range res.Services {
				out = append(out, h.buildServiceView(env, svc, baseURL))
			}
			return out
		}
	}

	// Fallback to blueprint-declared services when node is offline or env is hibernated/creating.
	bp, err := blueprint.Parse([]byte(env.BlueprintYAML))
	if err != nil || len(bp.Services) == 0 {
		return []EnvironmentServiceView{}
	}
	fallbackStatus := "stopped"
	if env.State == protocol.EnvStateCreating || env.State == protocol.EnvStateResuming {
		fallbackStatus = "starting"
	}
	out := make([]EnvironmentServiceView, 0, len(bp.Services))
	for _, svc := range bp.Services {
		out = append(out, h.buildServiceView(env, protocol.VMServiceStatus{
			Name:         svc.Name,
			Workdir:      svc.Workdir,
			Port:         svc.Port,
			Preview:      svc.Preview,
			PreserveHost: svc.PreserveHost,
			ReadyURL:     svc.ReadyURL,
			Status:       fallbackStatus,
			Ready:        false,
		}, baseURL))
	}
	return out
}

func (h *Hub) buildServiceView(env *store.Environment, svc protocol.VMServiceStatus, reqBaseURL string) EnvironmentServiceView {
	view := EnvironmentServiceView{
		Name:         svc.Name,
		Workdir:      svc.Workdir,
		Port:         svc.Port,
		Preview:      svc.Preview,
		PreserveHost: svc.PreserveHost,
		Status:       svc.Status,
		Ready:        svc.Ready,
		ReadyURL:     svc.ReadyURL,
		LogPath:      svc.LogPath,
	}
	if svc.Preview && svc.Port > 0 && env != nil {
		pathSuffix := fmt.Sprintf("/preview/%s/%d/", env.ID, svc.Port)
		base := strings.TrimRight(strings.TrimSpace(h.cfg.PublicURL), "/")
		if base == "" {
			base = strings.TrimRight(strings.TrimSpace(reqBaseURL), "/")
		}
		fallback := pathSuffix
		if base != "" {
			fallback = base + pathSuffix
		}
		view.FallbackPreviewURL = fallback
		if h.previewDomain != "" && env.Slug != "" {
			view.PreviewURL = h.wildcardOrigin(env.Slug, svc.Port) + "/"
		} else {
			view.PreviewURL = fallback
		}
	}
	return view
}

func computeEnvironmentRoots(env *store.Environment) (workspaceRoot, projectRoot, workspaceEntry string) {
	workspaceRoot = "/workspace"
	projectRoot = workspaceRoot
	workspaceEntry = blueprint.WorkspaceEntryPrimary

	if env != nil && strings.TrimSpace(env.BlueprintYAML) != "" {
		if bp, err := blueprint.Parse([]byte(env.BlueprintYAML)); err == nil {
			if wsRoot := strings.TrimSpace(bp.Workspace.Root); wsRoot != "" {
				workspaceRoot = wsRoot
				projectRoot = workspaceRoot
			}
			workspaceEntry = bp.EffectiveWorkspaceEntry()
		}
	}

	if workspaceEntry == blueprint.WorkspaceEntryWorkspace {
		return workspaceRoot, workspaceRoot, workspaceEntry
	}

	if env != nil && len(env.Repos) > 0 {
		primary := env.Repos[0]
		for _, r := range env.Repos {
			if r.Primary {
				primary = r
				break
			}
		}
		if p := strings.TrimSpace(primary.Path); p != "" {
			if strings.HasPrefix(p, "/") {
				projectRoot = p
			} else if p != "." {
				projectRoot = strings.TrimRight(workspaceRoot, "/") + "/" + strings.TrimPrefix(p, "/")
			}
		} else if len(env.Repos) > 1 && primary.Name != "" {
			projectRoot = strings.TrimRight(workspaceRoot, "/") + "/" + primary.Name
		}
	}

	return workspaceRoot, projectRoot, workspaceEntry
}

func resolveEnvironmentRepos(
	reqRepos []store.EnvironmentRepo,
	proj *store.Project,
	bp blueprint.Blueprint,
	branchOverrides map[string]string,
	refOverrides map[string]string,
	headRepoURLOverrides map[string]string,
) []store.EnvironmentRepo {
	var out []store.EnvironmentRepo

	switch {
	case len(reqRepos) > 0:
		out = make([]store.EnvironmentRepo, len(reqRepos))
		copy(out, reqRepos)
	case proj != nil && len(proj.EffectiveRepos()) > 0:
		eff := proj.EffectiveRepos()
		out = make([]store.EnvironmentRepo, 0, len(eff))
		for _, r := range eff {
			out = append(out, store.EnvironmentRepo{
				Name:            r.Name,
				URL:             r.URL,
				Branch:          r.DefaultBranch,
				DefaultBranch:   r.DefaultBranch,
				Ref:             r.Ref,
				Path:            r.Path,
				Primary:         r.Primary,
				Depth:           r.Depth,
				ProtectBranches: append([]string(nil), r.ProtectBranches...),
			})
		}
	case len(bp.Repos) > 0:
		ordered := bp.OrderedRepos()
		out = make([]store.EnvironmentRepo, 0, len(ordered))
		for _, r := range ordered {
			rel := r.EffectivePath()
			absPath := "/workspace/" + rel
			if clean, err := blueprint.ValidateWorkspaceRelPath(rel, true); err == nil {
				if clean == "." {
					absPath = "/workspace"
				} else {
					absPath = "/workspace/" + clean
				}
			}
			out = append(out, store.EnvironmentRepo{
				Name:            r.Name,
				URL:             r.URL,
				Branch:          r.Branch,
				DefaultBranch:   r.Branch,
				Ref:             r.Ref,
				Path:            absPath,
				Primary:         r.Primary,
				Depth:           r.Depth,
				ProtectBranches: append([]string(nil), r.ProtectBranches...),
			})
		}
	default:
		return []store.EnvironmentRepo{}
	}

	hasPrimary := false
	for i := range out {
		if out[i].Primary {
			hasPrimary = true
		}
	}
	if !hasPrimary && len(out) > 0 {
		out[0].Primary = true
	}

	wildcardBranch := strings.TrimSpace(branchOverrides["*"])
	if wildcardBranch == "" {
		wildcardBranch = strings.TrimSpace(branchOverrides[""])
	}
	wildcardRef := strings.TrimSpace(refOverrides["*"])
	if wildcardRef == "" {
		wildcardRef = strings.TrimSpace(refOverrides[""])
	}
	wildcardHeadRepoURL := strings.TrimSpace(headRepoURLOverrides["*"])
	if wildcardHeadRepoURL == "" {
		wildcardHeadRepoURL = strings.TrimSpace(headRepoURLOverrides[""])
	}

	for i := range out {
		if out[i].Name == "" {
			out[i].Name = inferRepoNameFromURL(out[i].URL, i)
		}
		out[i].DefaultBranch = strings.TrimSpace(out[i].DefaultBranch)
		if out[i].DefaultBranch == "" {
			out[i].DefaultBranch = "main"
		}
		if out[i].Path == "" {
			if len(out) == 1 && out[i].Name == "workspace" {
				out[i].Path = "/workspace"
			} else {
				out[i].Path = "/workspace/" + out[i].Name
			}
		}

		// Apply branch_overrides: exact repo name wins, then inferred URL basename or
		// project slug (so single-repo projects whose synthesized name is "workspace"
		// also match `{"capim-backend": "feat/pr"}`), else "*" / "" on primary or single repo.
		if ov := lookupRepoBranchOverride(out[i], i, proj, len(out), branchOverrides, wildcardBranch); ov != "" {
			out[i].Branch = ov
		} else if strings.TrimSpace(out[i].Branch) == "" {
			out[i].Branch = out[i].DefaultBranch
		}

		if ov := lookupRepoBranchOverride(out[i], i, proj, len(out), refOverrides, wildcardRef); ov != "" {
			out[i].Ref = ov
		} else {
			out[i].Ref = strings.TrimSpace(out[i].Ref)
		}

		if ov := lookupRepoBranchOverride(out[i], i, proj, len(out), headRepoURLOverrides, wildcardHeadRepoURL); ov != "" {
			out[i].HeadRepoURL = ov
		} else {
			out[i].HeadRepoURL = strings.TrimSpace(out[i].HeadRepoURL)
		}
	}

	return out
}

func lookupRepoBranchOverride(
	repo store.EnvironmentRepo,
	idx int,
	proj *store.Project,
	totalRepos int,
	branchOverrides map[string]string,
	wildcardBranch string,
) string {
	if len(branchOverrides) == 0 {
		return ""
	}
	if ov := strings.TrimSpace(branchOverrides[repo.Name]); ov != "" {
		return ov
	}
	if inferred := inferRepoNameFromURL(repo.URL, idx); inferred != "" {
		if ov := strings.TrimSpace(branchOverrides[inferred]); ov != "" {
			return ov
		}
	}
	if proj != nil && (repo.Primary || totalRepos == 1) {
		if slug := strings.TrimSpace(proj.Slug); slug != "" {
			if ov := strings.TrimSpace(branchOverrides[slug]); ov != "" {
				return ov
			}
		}
	}
	if wildcardBranch != "" && (repo.Primary || totalRepos == 1) {
		return wildcardBranch
	}
	return ""
}

func toProtocolRepos(repos []store.EnvironmentRepo) []protocol.RepoSpec {
	if len(repos) == 0 {
		return nil
	}
	out := make([]protocol.RepoSpec, 0, len(repos))
	for _, r := range repos {
		out = append(out, protocol.RepoSpec{
			Name:            r.Name,
			URL:             r.URL,
			HeadRepoURL:     r.HeadRepoURL,
			Branch:          r.Branch,
			DefaultBranch:   r.DefaultBranch,
			Ref:             r.Ref,
			Path:            r.Path,
			Primary:         r.Primary,
			Depth:           r.Depth,
			ProtectBranches: append([]string(nil), r.ProtectBranches...),
		})
	}
	return out
}

func primaryRepoSummary(repos []store.EnvironmentRepo) (repoURL, defaultBranch, branch string) {
	if len(repos) == 0 {
		return "", "", ""
	}
	primary := repos[0]
	for _, r := range repos {
		if r.Primary {
			primary = r
			break
		}
	}
	defaultBranch = strings.TrimSpace(primary.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	branch = strings.TrimSpace(primary.Branch)
	if branch == "" {
		branch = defaultBranch
	}
	return primary.URL, defaultBranch, branch
}

func collectProtectBranches(repos []store.EnvironmentRepo) []string {
	seen := map[string]struct{}{"main": {}, "master": {}}
	out := []string{"main", "master"}
	add := func(b string) {
		b = strings.TrimSpace(b)
		if b == "" {
			return
		}
		if _, dup := seen[b]; dup {
			return
		}
		seen[b] = struct{}{}
		out = append(out, b)
	}
	for _, r := range repos {
		add(r.DefaultBranch)
		for _, pb := range r.ProtectBranches {
			add(pb)
		}
	}
	return out
}

func cleanSSHPublicKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	seen := make(map[string]struct{})
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || strings.ContainsAny(k, "\r\n\x00") {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

func sshKeyFingerprint(pubKey string) string {
	fields := strings.Fields(strings.TrimSpace(pubKey))
	var raw []byte
	if len(fields) >= 2 {
		if decoded, err := base64.StdEncoding.DecodeString(fields[1]); err == nil && len(decoded) > 0 {
			raw = decoded
		}
	}
	if len(raw) == 0 {
		raw = []byte(strings.TrimSpace(pubKey))
	}
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

func validateEphemeralRuntimeFiles(files []protocol.RuntimeFile) error {
	if len(files) > maxEphemeralRuntimeFiles {
		return fmt.Errorf("ephemeral_runtime_files exceeds maximum count of %d", maxEphemeralRuntimeFiles)
	}
	for i, f := range files {
		p := strings.TrimSpace(f.Path)
		if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.ContainsAny(p, "\\\r\n\x00") {
			return fmt.Errorf("ephemeral_runtime_files[%d].path must be a safe relative path", i)
		}
		if len(f.Content) > maxEphemeralRuntimeFileSize {
			return fmt.Errorf("ephemeral_runtime_files[%d].content exceeds maximum size of %d bytes", i, maxEphemeralRuntimeFileSize)
		}
		if hs := strings.TrimSpace(f.HomeSymlink); hs != "" {
			if strings.HasPrefix(hs, "/") || strings.Contains(hs, "..") || strings.ContainsAny(hs, "\\\r\n\x00") {
				return fmt.Errorf("ephemeral_runtime_files[%d].home_symlink must be a safe relative path", i)
			}
		}
	}
	return nil
}

func collectRedactionTokens(gitToken string, env map[string]string, runtimeFiles, ephemeral []protocol.RuntimeFile) []string {
	tokens := make([]string, 0, 1+len(env)+len(runtimeFiles)+len(ephemeral))
	if gitToken != "" {
		tokens = append(tokens, gitToken)
	}
	for k, v := range env {
		if IsGitIdentityEnvKey(k) {
			continue
		}
		if len(v) >= 8 {
			tokens = append(tokens, v)
		}
	}
	appendRuntimeFileRedactionTokens := func(files []protocol.RuntimeFile) {
		for _, f := range files {
			relPath := strings.TrimPrefix(strings.TrimSpace(f.Path), "./")
			if relPath == RuntimeGitConfigRelPath || relPath == RuntimeGitSigningPubKeyRelPath {
				continue
			}
			if len(f.Content) >= 8 {
				tokens = append(tokens, f.Content)
				if trimmed := strings.TrimSpace(f.Content); len(trimmed) >= 8 && trimmed != f.Content {
					tokens = append(tokens, trimmed)
				}
			}
			if relPath == RuntimeGitSigningKeyRelPath {
				for _, line := range strings.Split(f.Content, "\n") {
					line = strings.TrimSpace(line)
					if len(line) >= 16 && !strings.HasPrefix(line, "-----") {
						tokens = append(tokens, line)
					}
				}
			}
		}
	}
	appendRuntimeFileRedactionTokens(runtimeFiles)
	appendRuntimeFileRedactionTokens(ephemeral)
	return tokens
}

func writeEnvironmentOpError(w http.ResponseWriter, err error) {
	var opErr *envOpError
	if errors.As(err, &opErr) {
		WriteAPIError(w, opErr.status, opErr.body)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "environment not found")
		return
	}
	WriteNodeRPCError(w, err)
}

func parseAfterSeq(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("after_seq"))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid after_seq %q", raw)
	}
	return v, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
