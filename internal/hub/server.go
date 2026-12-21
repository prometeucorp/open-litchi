package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/prometeucorp/open-litchi/internal/hub/webui"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	maxJSONBodyBytes = 4 * 1024 * 1024 // 4 MiB
	nodeCallTimeout  = 30 * time.Second
)

// Config configures the Layer 1 Open Litchi Environment Hub control plane.
// Layer 1 has ZERO dependencies on Layer 2 autonomous orchestration.
type Config struct {
	Store             *store.Store
	DataDir           string
	ListenAddr        string
	NodeToken         string
	AllowUnauthNodes  bool
	AuthToken         string
	MasterKey         string
	PublicURL         string
	PreviewDomain     string        // Optional wildcard Review App domain (e.g. "preview.litchi.dev")
	PreviewScheme     string        // "http" | "https" (inferred from PublicURL if empty)
	AutonomousEnabled bool          // Enables/disables L2 route reservation vs 501 disabled stubs
	BrainEnabled      bool          // Enables/disables L3 Brain Core route reservation vs 501 disabled stubs
	IdleSweepInterval time.Duration // 0 => 60s default; <0 disables idle sweeper
}

// IdleVetoFunc lets attached plugins (such as Layer 2 active autonomous runs or
// browser takeover sessions) veto idle hibernation for an environment.
type IdleVetoFunc func(ctx context.Context, env store.Environment) (veto bool, reason string)

// EnvPrepareInput carries mutable runtime injection fields evaluated before
// calling node.env.create or node.env.resume.
type EnvPrepareInput struct {
	Env          *store.Environment
	Project      *store.Project
	Action       string // "create" | "resume"
	ExtraEnv     map[string]string
	RuntimeFiles []protocol.RuntimeFile
}

// EnvPrepareHook allows Layer 2 plugins to augment runtime env vars or tmpfs
// runtime files right before VM creation or resume without Layer 1 importing L2.
type EnvPrepareHook func(ctx context.Context, in *EnvPrepareInput) error

// EnvLifecycleHook receives Layer 1 environment lifecycle transitions.
type EnvLifecycleHook struct {
	BeforeHibernate func(ctx context.Context, env *store.Environment, reason string)
	AfterResume     func(ctx context.Context, env *store.Environment)
	BeforeDestroy   func(ctx context.Context, env *store.Environment)
	OnStateChange   func(ctx context.Context, env *store.Environment, prev, next protocol.EnvState, reason string)
}

// APIErrorBody is the canonical JSON error envelope for Open Litchi v2 endpoints.
type APIErrorBody struct {
	Error string           `json:"error"`
	Code  string           `json:"code,omitempty"`
	State string           `json:"state,omitempty"`
	Lease *store.LeaseInfo `json:"lease,omitempty"`
}

// Hub is the standalone Layer 1 Environment Hub control plane managing nodes,
// multi-repo projects, Golden Snapshots, Vault secrets, first-class environments,
// concurrency leases, Zero-NAT SSH/TCP tunneling, and Review App HTTP previews.
type Hub struct {
	cfg           Config
	store         *store.Store
	broker        *EnvBroker
	nodeHub       *NodeHub
	vault         *Vault
	sshProv       *SSHProvisioner
	discovery     discoveryHooks
	previewDomain string
	previewScheme string
	previewAuth   *previewAuthManager
	mux           *http.ServeMux

	capMu           sync.RWMutex
	llmProxyEnabled bool
	customCaps      map[string]any

	hooksMu        sync.RWMutex
	idleVetoes     []IdleVetoFunc
	prepareHooks   []EnvPrepareHook
	lifecycleHooks []EnvLifecycleHook
	closeHooks     []func()

	activityMu    sync.RWMutex
	lastActivity  map[string]time.Time
	activeStreams map[string]int

	envOpMu    sync.Mutex
	envOpLocks map[string]*sync.Mutex

	watchMu                 sync.Mutex
	snapshotWatchers        map[string]chan protocol.SnapshotStatusNotification
	envWatchers             map[string]chan protocol.EnvStateNotification
	pendingBaseImageUpdates map[string]pendingBaseImageUpdate

	gitIdentityMu   sync.Mutex
	ghIdentityCache map[string]cachedGitHubIdentity

	ctx     context.Context
	cancel  context.CancelFunc
	closeMu sync.Mutex
	closed  bool
	wg      sync.WaitGroup
}

// New constructs and initializes the Layer 1 Environment Hub.
func New(cfg Config) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	broker := NewEnvBroker()
	nh := NewNodeHub(cfg.Store, broker, cfg.NodeToken)
	nh.SetAllowUnauthNodes(cfg.AllowUnauthNodes)

	vault, err := NewVault(cfg.Store, cfg.DataDir, cfg.MasterKey)
	if err != nil {
		log.Printf("[hub] failed to initialize vault (%v); falling back to ephemeral key", err)
		vault, _ = NewVault(cfg.Store, "", "")
	}

	previewDomain := normalizePreviewDomain(cfg.PreviewDomain)
	previewScheme := normalizePreviewScheme(cfg.PreviewScheme, cfg.PublicURL)

	h := &Hub{
		cfg:                     cfg,
		store:                   cfg.Store,
		broker:                  broker,
		nodeHub:                 nh,
		vault:                   vault,
		discovery:               defaultDiscoveryHooks(),
		previewDomain:           previewDomain,
		previewScheme:           previewScheme,
		previewAuth:             newPreviewAuthManager(cfg.AuthToken, previewScheme),
		mux:                     http.NewServeMux(),
		customCaps:              make(map[string]any),
		lastActivity:            make(map[string]time.Time),
		activeStreams:           make(map[string]int),
		envOpLocks:              make(map[string]*sync.Mutex),
		snapshotWatchers:        make(map[string]chan protocol.SnapshotStatusNotification),
		envWatchers:             make(map[string]chan protocol.EnvStateNotification),
		pendingBaseImageUpdates: make(map[string]pendingBaseImageUpdate),
		ghIdentityCache:         make(map[string]cachedGitHubIdentity),
		ctx:                     ctx,
		cancel:                  cancel,
	}
	h.sshProv = NewSSHProvisioner(h)

	nh.enrichEnv = func(c context.Context, env *store.Environment) *EnvironmentResponse {
		resp := h.buildEnvironmentResponse(c, env, nil)
		return &resp
	}
	nh.enrichPreview = func(env *store.Environment, prev store.EnvironmentPreview) PreviewResponse {
		return h.buildPreviewResponse(env, prev, "")
	}
	nh.onEnvStateChange = func(c context.Context, env *store.Environment, prevState, nextState protocol.EnvState, reason string) {
		h.notifyEnvProvisionWatcher(env.ID, protocol.EnvStateNotification{
			EnvID:            env.ID,
			State:            nextState,
			Reason:           reason,
			InstanceName:     env.VMInstanceName,
			SSHHostPublicKey: env.SSHHostPublicKey,
		})
		h.fireStateChangeHooks(c, env, prevState, nextState, reason)
	}
	nh.onSnapshotStatus = h.handleSnapshotStatusNotification
	nh.onNodeRegistered = h.handleNodeRegistered

	h.registerRoutes()

	idleInterval := cfg.IdleSweepInterval
	if idleInterval == 0 {
		idleInterval = 60 * time.Second
	}
	if idleInterval > 0 {
		h.SpawnBackground(func() {
			h.runIdleHibernationSweeper(idleInterval)
		})
	}

	return h
}

func (h *Hub) registerRoutes() {
	// Unauthenticated / dedicated-auth endpoints.
	h.mux.HandleFunc("GET /api/v1/health", h.handleHealth)
	h.mux.HandleFunc("GET /install/node.sh", h.handleInstallNodeScript)
	h.mux.HandleFunc("POST /api/v1/nodes/enroll", h.handleEnrollNode)
	h.mux.HandleFunc("GET /ws/node", h.nodeHub.HandleNodeWS)
	// Preview authorize handles its own auth so unauthenticated HTML navigations
	// redirect 302 to /?return_to=... while non-navigation calls return 401 JSON.
	h.mux.HandleFunc("GET /api/v1/previews/authorize", h.handlePreviewAuthorize)

	// Operator REST API — Server & Fleet/Nodes.
	h.mux.Handle("GET /api/v1/server/info", h.RequireAuth(http.HandlerFunc(h.handleServerInfo)))
	h.mux.Handle("GET /api/v1/nodes", h.RequireAuth(http.HandlerFunc(h.handleListNodes)))
	h.mux.Handle("GET /api/v1/nodes/enrollments", h.RequireAuth(http.HandlerFunc(h.handleListNodeEnrollments)))
	h.mux.Handle("POST /api/v1/nodes/enrollments", h.RequireAuth(http.HandlerFunc(h.handleCreateNodeEnrollment)))
	h.mux.Handle("POST /api/v1/nodes/provision-ssh", h.RequireAuth(http.HandlerFunc(h.handleStartSSHProvision)))
	h.mux.Handle("GET /api/v1/nodes/provision-ssh/{job_id}", h.RequireAuth(http.HandlerFunc(h.handleGetSSHProvisionJob)))
	h.mux.Handle("GET /api/v1/nodes/provision-ssh/{job_id}/stream", h.RequireStreamAuth(http.HandlerFunc(h.handleStreamSSHProvisionJob)))
	h.mux.Handle("DELETE /api/v1/nodes/{id}", h.RequireAuth(http.HandlerFunc(h.handleDeleteNode)))
	h.mux.Handle("POST /api/v1/nodes/{id}/update", h.RequireAuth(http.HandlerFunc(h.handleNodeSelfUpdate)))
	h.mux.Handle("POST /api/v1/nodes/{id}/update-base-image", h.RequireAuth(http.HandlerFunc(h.handleNodeUpdateBaseImage)))

	// Projects & Golden Snapshots.
	h.mux.Handle("GET /api/v1/projects", h.RequireAuth(http.HandlerFunc(h.handleListProjects)))
	h.mux.Handle("POST /api/v1/projects", h.RequireAuth(http.HandlerFunc(h.handleCreateProject)))
	h.mux.Handle("GET /api/v1/projects/{id}", h.RequireAuth(http.HandlerFunc(h.handleGetProject)))
	h.mux.Handle("PATCH /api/v1/projects/{id}", h.RequireAuth(http.HandlerFunc(h.handleUpdateProject)))
	h.mux.Handle("PUT /api/v1/projects/{id}", h.RequireAuth(http.HandlerFunc(h.handleUpdateProject)))
	h.mux.Handle("DELETE /api/v1/projects/{id}", h.RequireAuth(http.HandlerFunc(h.handleDeleteProject)))
	h.mux.Handle("GET /api/v1/projects/{id}/snapshots", h.RequireAuth(http.HandlerFunc(h.handleListProjectSnapshots)))
	h.mux.Handle("POST /api/v1/projects/{id}/snapshots/build", h.RequireAuth(http.HandlerFunc(h.handleBuildProjectSnapshot)))
	h.mux.Handle("DELETE /api/v1/snapshots/{id}", h.RequireAuth(http.HandlerFunc(h.handleDeleteSnapshot)))

	// First-class Environments (Layer 1).
	h.mux.Handle("GET /api/v1/environments", h.RequireAuth(http.HandlerFunc(h.handleListEnvironments)))
	h.mux.Handle("POST /api/v1/environments", h.RequireAuth(http.HandlerFunc(h.handleCreateEnvironment)))
	h.mux.Handle("GET /api/v1/environments/{id}", h.RequireAuth(http.HandlerFunc(h.handleGetEnvironment)))
	h.mux.Handle("PATCH /api/v1/environments/{id}", h.RequireAuth(http.HandlerFunc(h.handleUpdateEnvironment)))
	h.mux.Handle("DELETE /api/v1/environments/{id}", h.RequireAuth(http.HandlerFunc(h.handleDeleteEnvironment)))
	h.mux.Handle("POST /api/v1/environments/{id}/hibernate", h.RequireAuth(http.HandlerFunc(h.handleHibernateEnvironment)))
	h.mux.Handle("POST /api/v1/environments/{id}/resume", h.RequireAuth(http.HandlerFunc(h.handleResumeEnvironment)))
	h.mux.Handle("POST /api/v1/environments/{id}/stop", h.RequireAuth(http.HandlerFunc(h.handleStopEnvironment)))
	h.mux.Handle("GET /api/v1/environments/{id}/connection", h.RequireAuth(http.HandlerFunc(h.handleGetEnvironmentConnection)))
	h.mux.Handle("GET /api/v1/environments/{id}/previews", h.RequireAuth(http.HandlerFunc(h.handleListEnvironmentPreviews)))
	h.mux.Handle("POST /api/v1/environments/{id}/previews", h.RequireAuth(http.HandlerFunc(h.handleCreateEnvironmentPreview)))
	h.mux.Handle("DELETE /api/v1/environments/{id}/previews/{preview_id}", h.RequireAuth(http.HandlerFunc(h.handleDeleteEnvironmentPreview)))
	h.mux.Handle("POST /api/v1/environments/{id}/previews/{preview_id}/auth-url", h.RequireAuth(http.HandlerFunc(h.handleMintPreviewAuthURL)))
	h.mux.Handle("GET /api/v1/environments/{id}/services", h.RequireAuth(http.HandlerFunc(h.handleListEnvironmentServices)))
	h.mux.Handle("POST /api/v1/environments/{id}/services/{name}/restart", h.RequireAuth(http.HandlerFunc(h.handleRestartEnvironmentService)))
	h.mux.Handle("GET /api/v1/environments/{id}/diff", h.RequireAuth(http.HandlerFunc(h.handleEnvironmentDiff)))
	h.mux.Handle("POST /api/v1/environments/{id}/push", h.RequireAuth(http.HandlerFunc(h.handleEnvironmentPush)))
	h.mux.Handle("POST /api/v1/environments/{id}/ssh-keys", h.RequireAuth(http.HandlerFunc(h.handleEnvironmentSSHKeys)))
	h.mux.Handle("POST /api/v1/environments/{id}/lease", h.RequireAuth(http.HandlerFunc(h.handleAcquireEnvironmentLease)))
	h.mux.Handle("DELETE /api/v1/environments/{id}/lease", h.RequireAuth(http.HandlerFunc(h.handleReleaseEnvironmentLease)))
	h.mux.Handle("GET /api/v1/environments/{id}/events", h.RequireAuth(http.HandlerFunc(h.handleListEnvironmentEvents)))

	// Vault Secrets & Git Identity Settings (Layer 1).
	h.mux.Handle("GET /api/v1/secrets", h.RequireAuth(http.HandlerFunc(h.handleListSecrets)))
	h.mux.Handle("POST /api/v1/secrets", h.RequireAuth(http.HandlerFunc(h.handleUpsertSecret)))
	h.mux.Handle("DELETE /api/v1/secrets/{id}", h.RequireAuth(http.HandlerFunc(h.handleDeleteSecret)))
	h.mux.Handle("GET /api/v1/settings/git-identity", h.RequireAuth(http.HandlerFunc(h.handleGetGitIdentity)))
	h.mux.Handle("PUT /api/v1/settings/git-identity", h.RequireAuth(http.HandlerFunc(h.handlePutGitIdentity)))

	// Layer 1 WebSocket streams.
	h.mux.Handle("GET /ws/v1/environments/{id}/events", h.RequireAuth(http.HandlerFunc(h.handleEnvironmentEventsWS)))
	h.mux.Handle("GET /ws/v1/environments/{id}/terminal", h.RequireAuth(http.HandlerFunc(h.handleTerminalWS)))
	// Raw TCP tunnel enforces Bearer-only auth (never cookie or ?token=) + default same-origin check.
	h.mux.Handle("GET /ws/v1/environments/{id}/tcp", h.RequireBearerOnlyAuth(http.HandlerFunc(h.handleEnvTCPWS)))

	// Path-based Review App HTTP proxy fallback (handles public_previews opt-in internally).
	h.mux.HandleFunc("/preview/{env_id}/{port}/{path...}", h.handlePathPreviewProxy)
	h.mux.HandleFunc("/preview/{env_id}/{port}", h.handlePathPreviewRedirect)

	// When Autonomous Mode is disabled, mount explicit 501 stubs so callers get
	// a clear machine-readable error instead of generic 404s.
	if !h.cfg.AutonomousEnabled {
		disabled := h.RequireAuth(http.HandlerFunc(h.handleAutonomousDisabled))
		h.mux.Handle("/api/v1/runs", disabled)
		h.mux.Handle("/api/v1/runs/", disabled)
		h.mux.Handle("/api/v1/automations", disabled)
		h.mux.Handle("/api/v1/automations/", disabled)
		h.mux.Handle("/api/v1/notifications", disabled)
		h.mux.Handle("/api/v1/notifications/", disabled)
		h.mux.Handle("/ws/v1/runs/", disabled)
	}

	if !h.cfg.BrainEnabled {
		brainDisabled := h.RequireAuth(http.HandlerFunc(h.handleBrainDisabled))
		h.mux.Handle("/api/v1/brain", brainDisabled)
		h.mux.Handle("/api/v1/brain/", brainDisabled)
		h.mux.Handle("/ws/v1/brain/", brainDisabled)
	}

	h.mux.Handle("/api/", h.RequireAuth(http.HandlerFunc(h.handleAPINotFound)))

	// Embedded Web UI SPA fallback.
	h.mux.Handle("/", webui.Handler())
}

// Handler returns the root http.Handler. Wildcard Review App subdomain traffic
// (`<slug>-<port>.<preview_domain>`) is dispatched before the main API/SPA mux.
func (h *Hub) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.previewDomain != "" {
			if slug, port, ok := parseWildcardPreviewHost(r.Host, h.previewDomain); ok {
				h.handleWildcardPreviewRequest(w, r, slug, port)
				return
			}
		}
		h.mux.ServeHTTP(w, r)
	})
}

// --- IoC Extension Surface for Layer 2 Plugins ---

// RegisterRoute registers an unauthenticated or custom-auth route on the hub's HTTP mux.
func (h *Hub) RegisterRoute(pattern string, handler http.Handler) {
	h.mux.Handle(pattern, handler)
}

// RegisterProtectedRoute registers an operator-authenticated route on the hub's HTTP mux.
func (h *Hub) RegisterProtectedRoute(pattern string, handler http.Handler) {
	h.mux.Handle(pattern, h.RequireAuth(handler))
}

// RegisterCapability records an arbitrary capability value exposed on /api/v1/server/info.
// Known keys "autonomous_enabled" and "llm_proxy_enabled" also update typed ServerCapabilities fields.
func (h *Hub) RegisterCapability(key string, val any) {
	h.capMu.Lock()
	defer h.capMu.Unlock()
	switch key {
	case "autonomous_enabled":
		if b, ok := val.(bool); ok {
			h.cfg.AutonomousEnabled = b
		}
	case "brain_enabled":
		if b, ok := val.(bool); ok {
			h.cfg.BrainEnabled = b
		}
	case "llm_proxy_enabled":
		if b, ok := val.(bool); ok {
			h.llmProxyEnabled = b
		}
	default:
		h.customCaps[key] = val
	}
}

// SetAutonomousCapabilities updates the typed autonomous & LLM proxy capability flags.
func (h *Hub) SetAutonomousCapabilities(autonomousEnabled, llmProxyEnabled bool) {
	h.capMu.Lock()
	h.cfg.AutonomousEnabled = autonomousEnabled
	h.llmProxyEnabled = llmProxyEnabled
	h.capMu.Unlock()
}

// SetBrainEnabled updates the typed Layer 3 Brain Core capability flag.
func (h *Hub) SetBrainEnabled(brainEnabled bool) {
	h.capMu.Lock()
	h.cfg.BrainEnabled = brainEnabled
	h.capMu.Unlock()
}

// RegisterCloseHook registers a teardown callback invoked when Hub.Close() runs.
func (h *Hub) RegisterCloseHook(fn func()) {
	if fn == nil {
		return
	}
	h.hooksMu.Lock()
	h.closeHooks = append(h.closeHooks, fn)
	h.hooksMu.Unlock()
}

// RegisterIdleVeto registers a callback that can veto idle hibernation for an environment.
func (h *Hub) RegisterIdleVeto(fn IdleVetoFunc) {
	if fn == nil {
		return
	}
	h.hooksMu.Lock()
	h.idleVetoes = append(h.idleVetoes, fn)
	h.hooksMu.Unlock()
}

// RegisterEnvPrepareHook registers a hook called before node.env.create and node.env.resume.
func (h *Hub) RegisterEnvPrepareHook(fn EnvPrepareHook) {
	if fn == nil {
		return
	}
	h.hooksMu.Lock()
	h.prepareHooks = append(h.prepareHooks, fn)
	h.hooksMu.Unlock()
}

// RegisterEnvLifecycleHook registers callbacks invoked on hibernate, resume, destroy, and state transitions.
func (h *Hub) RegisterEnvLifecycleHook(hook EnvLifecycleHook) {
	h.hooksMu.Lock()
	h.lifecycleHooks = append(h.lifecycleHooks, hook)
	h.hooksMu.Unlock()
}

// --- Core Accessors ---

func (h *Hub) Store() *store.Store      { return h.store }
func (h *Hub) Vault() *Vault            { return h.vault }
func (h *Hub) NodeHub() *NodeHub        { return h.nodeHub }
func (h *Hub) Broker() *EnvBroker       { return h.broker }
func (h *Hub) Config() Config           { return h.cfg }
func (h *Hub) Context() context.Context { return h.ctx }

// Close terminates active node tunnels and background tasks cleanly.
func (h *Hub) Close() error {
	h.closeMu.Lock()
	h.closed = true
	h.closeMu.Unlock()
	h.cancel()

	h.hooksMu.RLock()
	closeFns := make([]func(), len(h.closeHooks))
	copy(closeFns, h.closeHooks)
	h.hooksMu.RUnlock()
	for _, fn := range closeFns {
		fn()
	}

	h.nodeHub.Close()
	h.wg.Wait()
	return nil
}

// SpawnBackground runs fn in a tracked goroutine tied to Hub.Close().
func (h *Hub) SpawnBackground(fn func()) {
	h.closeMu.Lock()
	if h.closed {
		h.closeMu.Unlock()
		return
	}
	h.wg.Add(1)
	h.closeMu.Unlock()

	go func() {
		defer h.wg.Done()
		fn()
	}()
}

// --- Activity, Active Streams & Per-Environment Operation Locks ---

func (h *Hub) TouchEnvironmentActivity(envID string) {
	if envID == "" {
		return
	}
	now := time.Now().UTC()
	h.activityMu.Lock()
	h.lastActivity[envID] = now
	h.activityMu.Unlock()
}

func (h *Hub) lastEnvironmentActivity(envID string) time.Time {
	h.activityMu.RLock()
	t := h.lastActivity[envID]
	h.activityMu.RUnlock()
	return t
}

func (h *Hub) clearEnvironmentActivity(envID string) {
	h.activityMu.Lock()
	delete(h.lastActivity, envID)
	h.activityMu.Unlock()
}

func (h *Hub) incActiveStream(envID string) {
	if envID == "" {
		return
	}
	h.activityMu.Lock()
	h.activeStreams[envID]++
	h.lastActivity[envID] = time.Now().UTC()
	h.activityMu.Unlock()
}

func (h *Hub) decActiveStream(envID string) {
	if envID == "" {
		return
	}
	h.activityMu.Lock()
	if h.activeStreams[envID] > 1 {
		h.activeStreams[envID]--
	} else {
		delete(h.activeStreams, envID)
	}
	h.lastActivity[envID] = time.Now().UTC()
	h.activityMu.Unlock()
}

// ActiveStreamCount returns the live count of open SSH/TCP/PTY streams on envID.
func (h *Hub) ActiveStreamCount(envID string) int {
	h.activityMu.RLock()
	n := h.activeStreams[envID]
	h.activityMu.RUnlock()
	return n
}

func (h *Hub) lockEnv(envID string) func() {
	h.envOpMu.Lock()
	mu, ok := h.envOpLocks[envID]
	if !ok {
		mu = &sync.Mutex{}
		h.envOpLocks[envID] = mu
	}
	h.envOpMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// --- Hook Invocation Helpers ---

func (h *Hub) runPrepareHooks(ctx context.Context, in *EnvPrepareInput) error {
	h.hooksMu.RLock()
	hooks := append([]EnvPrepareHook(nil), h.prepareHooks...)
	h.hooksMu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, in); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) checkIdleVetoes(ctx context.Context, env store.Environment) (bool, string) {
	h.hooksMu.RLock()
	vetoes := append([]IdleVetoFunc(nil), h.idleVetoes...)
	h.hooksMu.RUnlock()
	for _, fn := range vetoes {
		if veto, reason := fn(ctx, env); veto {
			return true, reason
		}
	}
	return false, ""
}

func (h *Hub) fireBeforeHibernateHooks(ctx context.Context, env *store.Environment, reason string) {
	h.hooksMu.RLock()
	hooks := append([]EnvLifecycleHook(nil), h.lifecycleHooks...)
	h.hooksMu.RUnlock()
	for _, hk := range hooks {
		if hk.BeforeHibernate != nil {
			hk.BeforeHibernate(ctx, env, reason)
		}
	}
}

func (h *Hub) fireAfterResumeHooks(ctx context.Context, env *store.Environment) {
	h.hooksMu.RLock()
	hooks := append([]EnvLifecycleHook(nil), h.lifecycleHooks...)
	h.hooksMu.RUnlock()
	for _, hk := range hooks {
		if hk.AfterResume != nil {
			hk.AfterResume(ctx, env)
		}
	}
}

func (h *Hub) fireBeforeDestroyHooks(ctx context.Context, env *store.Environment) {
	h.hooksMu.RLock()
	hooks := append([]EnvLifecycleHook(nil), h.lifecycleHooks...)
	h.hooksMu.RUnlock()
	for _, hk := range hooks {
		if hk.BeforeDestroy != nil {
			hk.BeforeDestroy(ctx, env)
		}
	}
}

func (h *Hub) fireStateChangeHooks(ctx context.Context, env *store.Environment, prev, next protocol.EnvState, reason string) {
	h.hooksMu.RLock()
	hooks := append([]EnvLifecycleHook(nil), h.lifecycleHooks...)
	h.hooksMu.RUnlock()
	for _, hk := range hooks {
		if hk.OnStateChange != nil {
			hk.OnStateChange(ctx, env, prev, next, reason)
		}
	}
}

// --- Authentication Middlewares ---

// RequireAuth protects operator REST and standard WebSocket endpoints using
// Authorization: Bearer <token> or the litchi_token browser cookie.
func (h *Hub) RequireAuth(next http.Handler) http.Handler {
	if h.cfg.AuthToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.IsOperatorAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
	})
}

// RequireBearerOnlyAuth strictly requires Authorization: Bearer <token> when
// AuthToken is configured. It rejects cookie-based and ?token= query auth to
// prevent cross-site WebSocket hijacking (CSWSH) on raw TCP tunnel endpoints.
func (h *Hub) RequireBearerOnlyAuth(next http.Handler) http.Handler {
	if h.cfg.AuthToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok, ok := ParseBearerToken(r.Header.Get("Authorization")); ok && ConstantTimeEqual(tok, h.cfg.AuthToken) {
			next.ServeHTTP(w, r)
			return
		}
		WriteJSONError(w, http.StatusUnauthorized, "bearer authorization required")
	})
}

// RequireStreamAuth authorizes SSE endpoints where browser EventSource cannot
// attach custom Authorization headers (accepting Bearer, cookie, or ?token=).
func (h *Hub) RequireStreamAuth(next http.Handler) http.Handler {
	if h.cfg.AuthToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.IsOperatorAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		if tok := r.URL.Query().Get("token"); tok != "" && ConstantTimeEqual(tok, h.cfg.AuthToken) {
			next.ServeHTTP(w, r)
			return
		}
		WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
	})
}

// IsOperatorAuthorized reports whether r carries a valid operator Bearer token
// or litchi_token cookie (or returns true when no AuthToken is configured).
func (h *Hub) IsOperatorAuthorized(r *http.Request) bool {
	if h.cfg.AuthToken == "" {
		return true
	}
	if tok, ok := ParseBearerToken(r.Header.Get("Authorization")); ok {
		if ConstantTimeEqual(tok, h.cfg.AuthToken) {
			return true
		}
	}
	if cookie, err := r.Cookie("litchi_token"); err == nil && cookie.Value != "" {
		if ConstantTimeEqual(cookie.Value, h.cfg.AuthToken) {
			return true
		}
		if decoded, uErr := url.QueryUnescape(cookie.Value); uErr == nil && ConstantTimeEqual(decoded, h.cfg.AuthToken) {
			return true
		}
	}
	return false
}

// --- Built-in Utility Handlers ---

func (h *Hub) handleHealth(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"status":  "ok",
		"version": version.Version,
		"commit":  version.Commit,
	})
}

func (h *Hub) handleAPINotFound(w http.ResponseWriter, r *http.Request) {
	WriteJSONError(w, http.StatusNotFound, "api endpoint not found")
}

func (h *Hub) handleAutonomousDisabled(w http.ResponseWriter, r *http.Request) {
	WriteAPIError(w, http.StatusNotImplemented, APIErrorBody{
		Error: "autonomous mode is disabled",
		Code:  "autonomous_disabled",
	})
}

func (h *Hub) handleBrainDisabled(w http.ResponseWriter, r *http.Request) {
	WriteAPIError(w, http.StatusNotImplemented, APIErrorBody{
		Error: "brain mode is disabled",
		Code:  "brain_disabled",
	})
}

// --- Shared JSON & Error Helpers (exported for Layer 2 reuse) ---

func DecodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty request body")
	}
	lr := io.LimitReader(r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(lr)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func DecodeJSONOptional(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	lr := io.LimitReader(r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(lr)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func WriteJSONError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, APIErrorBody{Error: msg})
}

func WriteAPIError(w http.ResponseWriter, status int, body APIErrorBody) {
	WriteJSON(w, status, body)
}

func WriteNodeRPCError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNodeOffline) || errors.Is(err, ErrNoOnlineNodes) {
		WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	WriteJSONError(w, http.StatusBadGateway, err.Error())
}
