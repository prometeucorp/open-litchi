package controlplane

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/prometeucorp/open-litchi/internal/controlplane/webui"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// Config configures the Open Litchi Control Plane server.
type Config struct {
	Store               *store.Store
	DataDir             string
	ListenAddr          string
	NodeToken           string
	AllowUnauthNodes    bool
	AuthToken           string
	MasterKey           string
	PublicURL           string
	GitHubWebhookSecret string
	GitHubAPIBase       string
	AnthropicUpstream   string
	OpenAIUpstream      string
	GeminiUpstream      string
	EnableLLMProxy      bool
	CronInterval        time.Duration // 0 => 30s default; <0 disables cron ticker
	IdleSweepInterval   time.Duration // 0 => 60s default; <0 disables idle sweeper
}

// Server implements the Open Litchi Control Plane HTTP/WebSocket API, node
// tunnel hub, scheduler, vault, LLM proxy, automations, notifications, proxies,
// and embedded Web UI.
type Server struct {
	cfg       Config
	store     *store.Store
	broker    *Broker
	hub       *NodeHub
	vault     *Vault
	notifier  *Notifier
	llmProxy  *LLMProxy
	sshProv   *SSHProvisioner
	discovery discoveryHooks
	mux       *http.ServeMux

	activityMu   sync.RWMutex
	lastActivity map[string]time.Time

	ctx     context.Context
	cancel  context.CancelFunc
	closeMu sync.Mutex
	closed  bool
	wg      sync.WaitGroup
}

func New(cfg Config) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	broker := NewBroker()
	hub := NewNodeHub(cfg.Store, broker, cfg.NodeToken)
	hub.SetAllowUnauthNodes(cfg.AllowUnauthNodes)

	vault, err := NewVault(cfg.Store, cfg.DataDir, cfg.MasterKey)
	if err != nil {
		log.Printf("[controlplane] failed to initialize vault (%v); falling back to ephemeral key", err)
		vault, _ = NewVault(cfg.Store, "", "")
	}

	s := &Server{
		cfg:          cfg,
		store:        cfg.Store,
		broker:       broker,
		hub:          hub,
		vault:        vault,
		discovery:    defaultDiscoveryHooks(),
		mux:          http.NewServeMux(),
		lastActivity: make(map[string]time.Time),
		ctx:          ctx,
		cancel:       cancel,
	}
	s.notifier = NewNotifier(s)
	s.llmProxy = NewLLMProxy(s, cfg.AnthropicUpstream, cfg.OpenAIUpstream, cfg.GeminiUpstream)
	s.sshProv = NewSSHProvisioner(s)

	hub.onLLMProxyConn = s.llmProxy.HandleStream
	hub.onStateNotify = func(sess *store.Session, state protocol.SessionState, reason string) {
		switch state {
		case protocol.StateNeedsHuman, protocol.StateReadyForReview, protocol.StateFailed:
			s.notifier.NotifyAsync(string(state), sess, reason)
		}
	}

	s.registerRoutes()

	cronInterval := cfg.CronInterval
	if cronInterval == 0 {
		cronInterval = 30 * time.Second
	}
	if cronInterval > 0 {
		s.spawnBackground(func() {
			s.runCronLoop(cronInterval)
		})
	}

	idleInterval := cfg.IdleSweepInterval
	if idleInterval == 0 {
		idleInterval = 60 * time.Second
	}
	if idleInterval > 0 {
		s.spawnBackground(func() {
			s.runIdleHibernationSweeper(idleInterval)
		})
	}

	return s
}

func (s *Server) registerRoutes() {
	// Unauthenticated / dedicated-auth endpoints.
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /install/node.sh", s.handleInstallNodeScript)
	s.mux.HandleFunc("POST /api/v1/nodes/enroll", s.handleEnrollNode)
	s.mux.HandleFunc("GET /ws/node", s.hub.HandleNodeWS)
	s.mux.HandleFunc("POST /api/v1/webhooks/github", s.handleGitHubWebhook)
	s.mux.HandleFunc("POST /api/v1/webhooks/{automation_id}", s.handleAutomationWebhook)
	s.mux.Handle("/llm-proxy/", s.llmProxy)

	// Operator REST API (protected by optional AuthToken).
	s.mux.Handle("GET /api/v1/server/info", s.requireAuth(http.HandlerFunc(s.handleServerInfo)))
	s.mux.Handle("GET /api/v1/nodes", s.requireAuth(http.HandlerFunc(s.handleListNodes)))
	s.mux.Handle("GET /api/v1/nodes/enrollments", s.requireAuth(http.HandlerFunc(s.handleListNodeEnrollments)))
	s.mux.Handle("POST /api/v1/nodes/enrollments", s.requireAuth(http.HandlerFunc(s.handleCreateNodeEnrollment)))
	s.mux.Handle("POST /api/v1/nodes/provision-ssh", s.requireAuth(http.HandlerFunc(s.handleStartSSHProvision)))
	s.mux.Handle("GET /api/v1/nodes/provision-ssh/{job_id}", s.requireAuth(http.HandlerFunc(s.handleGetSSHProvisionJob)))
	s.mux.Handle("GET /api/v1/nodes/provision-ssh/{job_id}/stream", s.requireStreamAuth(http.HandlerFunc(s.handleStreamSSHProvisionJob)))
	s.mux.Handle("DELETE /api/v1/nodes/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteNode)))
	s.mux.Handle("POST /api/v1/nodes/{id}/update", s.requireAuth(http.HandlerFunc(s.handleNodeSelfUpdate)))
	s.mux.Handle("POST /api/v1/nodes/{id}/update-base-image", s.requireAuth(http.HandlerFunc(s.handleNodeUpdateBaseImage)))

	s.mux.Handle("GET /api/v1/projects", s.requireAuth(http.HandlerFunc(s.handleListProjects)))
	s.mux.Handle("POST /api/v1/projects", s.requireAuth(http.HandlerFunc(s.handleCreateProject)))
	s.mux.Handle("PATCH /api/v1/projects/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateProject)))
	s.mux.Handle("PUT /api/v1/projects/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateProject)))
	s.mux.Handle("GET /api/v1/projects/{id}/snapshots", s.requireAuth(http.HandlerFunc(s.handleListProjectSnapshots)))
	s.mux.Handle("POST /api/v1/projects/{id}/snapshots/build", s.requireAuth(http.HandlerFunc(s.handleBuildProjectSnapshot)))
	s.mux.Handle("DELETE /api/v1/snapshots/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteSnapshot)))

	s.mux.Handle("GET /api/v1/sessions", s.requireAuth(http.HandlerFunc(s.handleListSessions)))
	s.mux.Handle("POST /api/v1/sessions", s.requireAuth(http.HandlerFunc(s.handleCreateSession)))
	s.mux.Handle("GET /api/v1/sessions/{id}", s.requireAuth(http.HandlerFunc(s.handleGetSession)))
	s.mux.Handle("DELETE /api/v1/sessions/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteSession)))
	s.mux.Handle("POST /api/v1/sessions/{id}/messages", s.requireAuth(http.HandlerFunc(s.handleSessionMessage)))
	s.mux.Handle("POST /api/v1/sessions/{id}/takeover", s.requireAuth(http.HandlerFunc(s.handleSessionTakeover)))
	s.mux.Handle("POST /api/v1/sessions/{id}/stop", s.requireAuth(http.HandlerFunc(s.handleSessionStop)))
	s.mux.Handle("POST /api/v1/sessions/{id}/hibernate", s.requireAuth(http.HandlerFunc(s.handleSessionHibernate)))
	s.mux.Handle("POST /api/v1/sessions/{id}/resume", s.requireAuth(http.HandlerFunc(s.handleSessionResume)))
	s.mux.Handle("POST /api/v1/sessions/{id}/pr", s.requireAuth(http.HandlerFunc(s.handleSessionCreatePR)))
	s.mux.Handle("GET /api/v1/sessions/{id}/events", s.requireAuth(http.HandlerFunc(s.handleListSessionEvents)))
	s.mux.Handle("GET /api/v1/sessions/{id}/diff", s.requireAuth(http.HandlerFunc(s.handleSessionDiff)))
	s.mux.Handle("GET /api/v1/artifacts/{id}", s.requireAuth(http.HandlerFunc(s.handleGetArtifact)))

	s.mux.Handle("GET /api/v1/secrets", s.requireAuth(http.HandlerFunc(s.handleListSecrets)))
	s.mux.Handle("POST /api/v1/secrets", s.requireAuth(http.HandlerFunc(s.handleUpsertSecret)))
	s.mux.Handle("DELETE /api/v1/secrets/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteSecret)))

	s.mux.Handle("GET /api/v1/notifications", s.requireAuth(http.HandlerFunc(s.handleListNotifications)))
	s.mux.Handle("POST /api/v1/notifications", s.requireAuth(http.HandlerFunc(s.handleCreateNotification)))
	s.mux.Handle("DELETE /api/v1/notifications/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteNotification)))
	s.mux.Handle("POST /api/v1/notifications/{id}/test", s.requireAuth(http.HandlerFunc(s.handleTestNotification)))

	s.mux.Handle("GET /api/v1/automations", s.requireAuth(http.HandlerFunc(s.handleListAutomations)))
	s.mux.Handle("POST /api/v1/automations", s.requireAuth(http.HandlerFunc(s.handleCreateAutomation)))
	s.mux.Handle("PATCH /api/v1/automations/{id}", s.requireAuth(http.HandlerFunc(s.handleUpdateAutomation)))
	s.mux.Handle("DELETE /api/v1/automations/{id}", s.requireAuth(http.HandlerFunc(s.handleDeleteAutomation)))
	s.mux.Handle("POST /api/v1/automations/{id}/trigger", s.requireAuth(http.HandlerFunc(s.handleTriggerAutomation)))

	s.mux.Handle("/api/", s.requireAuth(http.HandlerFunc(s.handleAPINotFound)))

	// Operator WebSocket streams & proxies (protected by optional AuthToken).
	s.mux.Handle("GET /ws/sessions/{id}/events", s.requireAuth(http.HandlerFunc(s.handleSessionEventsWS)))
	s.mux.Handle("GET /ws/sessions/{id}/terminal", s.requireAuth(http.HandlerFunc(s.handleTerminalWS)))
	s.mux.Handle("GET /ws/sessions/{id}/vnc", s.requireAuth(http.HandlerFunc(s.handleVNCWS)))

	// Session HTTP preview reverse proxy (protected by optional AuthToken).
	s.mux.Handle("/preview/{session_id}/{port}/{path...}", s.requireAuth(http.HandlerFunc(s.handlePreviewProxy)))
	s.mux.Handle("/preview/{session_id}/{port}", s.requireAuth(http.HandlerFunc(s.handlePreviewRedirect)))

	// Embedded Web UI SPA fallback.
	s.mux.Handle("/", webui.Handler())
}

// Handler returns the root http.Handler for serving or wrapping in httptest.NewServer.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// Hub returns the underlying NodeHub.
func (s *Server) Hub() *NodeHub {
	return s.hub
}

// Broker returns the underlying session event Broker.
func (s *Server) Broker() *Broker {
	return s.broker
}

// Vault returns the underlying encrypted secrets Vault.
func (s *Server) Vault() *Vault {
	return s.vault
}

// LLMProxy returns the underlying LLM API Proxy.
func (s *Server) LLMProxy() *LLMProxy {
	return s.llmProxy
}

// Close terminates active node tunnels and background tasks cleanly.
func (s *Server) Close() error {
	s.closeMu.Lock()
	s.closed = true
	s.closeMu.Unlock()
	s.cancel()
	s.hub.Close()
	s.wg.Wait()
	return nil
}

func (s *Server) spawnBackground(fn func()) {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.wg.Add(1)
	s.closeMu.Unlock()

	go func() {
		defer s.wg.Done()
		fn()
	}()
}

func (s *Server) touchSessionActivity(sessionID string) {
	if sessionID == "" {
		return
	}
	now := time.Now().UTC()
	s.activityMu.Lock()
	if s.lastActivity == nil {
		s.lastActivity = make(map[string]time.Time)
	}
	s.lastActivity[sessionID] = now
	s.activityMu.Unlock()
}

func (s *Server) lastSessionActivity(sessionID string) time.Time {
	s.activityMu.RLock()
	t := s.lastActivity[sessionID]
	s.activityMu.RUnlock()
	return t
}

func (s *Server) clearSessionActivity(sessionID string) {
	s.activityMu.Lock()
	delete(s.lastActivity, sessionID)
	s.activityMu.Unlock()
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	if s.cfg.AuthToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isOperatorAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
	})
}

// requireStreamAuth authorizes SSE endpoints where browser EventSource cannot
// attach custom Authorization headers (accepting Bearer, cookie, or ?token=).
func (s *Server) requireStreamAuth(next http.Handler) http.Handler {
	if s.cfg.AuthToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isOperatorAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		if tok := r.URL.Query().Get("token"); tok != "" && constantTimeEqual(tok, s.cfg.AuthToken) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
	})
}

func (s *Server) isOperatorAuthorized(r *http.Request) bool {
	if s.cfg.AuthToken == "" {
		return true
	}
	if tok, ok := parseBearerToken(r.Header.Get("Authorization")); ok {
		if constantTimeEqual(tok, s.cfg.AuthToken) {
			return true
		}
	}
	if cookie, err := r.Cookie("litchi_token"); err == nil && cookie.Value != "" {
		if constantTimeEqual(cookie.Value, s.cfg.AuthToken) {
			return true
		}
		if decoded, uErr := url.QueryUnescape(cookie.Value); uErr == nil && constantTimeEqual(decoded, s.cfg.AuthToken) {
			return true
		}
	}
	return false
}
