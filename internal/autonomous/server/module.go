package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	autostore "github.com/prometeucorp/open-litchi/internal/autonomous/store"
	"github.com/prometeucorp/open-litchi/internal/hub"
	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// Config configures the optional Layer 2 Autonomous Server plugin attached to a Layer 1 Hub.
type Config struct {
	ArtifactDir         string
	GitHubWebhookSecret string
	GitHubAPIBase       string
	AnthropicUpstream   string
	OpenAIUpstream      string
	GeminiUpstream      string
	EnableLLMProxy      bool
	CronInterval        time.Duration // 0 => 30s default; <0 disables cron ticker
}

type priorLeaseOwner struct {
	ownerType string
	ownerID   string
}

type runRuntimeOpts struct {
	timeoutSec    int
	extraEnv      map[string]string
	forceLLMProxy bool
}

type provisioningRunCtrl struct {
	ctx        context.Context
	cancel     context.CancelFunc
	stopped    bool
	queueOpen  bool
	followups  []string
	replayDone chan struct{}
	closeOnce  sync.Once
}

func (c *provisioningRunCtrl) markDone() {
	c.closeOnce.Do(func() {
		close(c.replayDone)
	})
}

// Module implements Layer 2 Autonomous Runner orchestration (AgentRuns, VNC
// takeover, LLMProxy budget tracking, Automations, GitHub webhooks, and
// Notifications) strictly on top of a Layer 1 *hub.Hub via its IoC extension surface.
type Module struct {
	hub      *hub.Hub
	cfg      Config
	store    *autostore.Store
	broker   *RunBroker
	llmProxy *LLMProxy
	notifier *Notifier

	priorMu     sync.Mutex
	priorLeases map[string]priorLeaseOwner
	runOpts     map[string]runRuntimeOpts

	followupMu       sync.Mutex
	provisioningRuns map[string]*provisioningRunCtrl
}

// Attach wires the Layer 2 Autonomous Server onto h.
func Attach(h *hub.Hub, cfg Config) (*Module, error) {
	if h == nil {
		return nil, errors.New("autonomous server: hub is required")
	}

	artifactDir := strings.TrimSpace(cfg.ArtifactDir)
	if artifactDir == "" {
		if dataDir := strings.TrimSpace(h.Config().DataDir); dataDir != "" {
			artifactDir = filepath.Join(dataDir, "artifacts")
		}
	}
	as, err := autostore.New(h.Store(), artifactDir)
	if err != nil {
		return nil, err
	}

	m := &Module{
		hub:              h,
		cfg:              cfg,
		store:            as,
		broker:           NewRunBroker(),
		priorLeases:      make(map[string]priorLeaseOwner),
		runOpts:          make(map[string]runRuntimeOpts),
		provisioningRuns: make(map[string]*provisioningRunCtrl),
	}
	m.notifier = NewNotifier(m)
	m.llmProxy = NewLLMProxy(m, cfg.AnthropicUpstream, cfg.OpenAIUpstream, cfg.GeminiUpstream)

	// 1. Register Layer 2 routes (strictly v2 paths — zero legacy /api/v1/sessions shims).
	m.registerRoutes()

	// 2. Register Node -> Server L2 RPC handlers & StreamLLMProxy handler on NodeHub.
	nh := h.NodeHub()
	nh.RegisterRPCHandler(autoproto.RPCServerRunState, m.handleRunStateRPC)
	nh.RegisterRPCHandler(autoproto.RPCServerRunEvent, m.handleRunEventRPC)
	nh.RegisterRPCHandler(autoproto.RPCServerRunArtifact, m.handleRunArtifactRPC)
	nh.RegisterStreamHandler(autoproto.StreamLLMProxy, m.llmProxy.HandleStream)

	// 3. Register L1 Idle Hibernation Veto: never hibernate an environment while an
	//    active run or human takeover session is blocking hibernation.
	h.RegisterIdleVeto(func(ctx context.Context, env l1store.Environment) (bool, string) {
		blocking, err := m.store.HasBlockingRunForHibernation(ctx, env.ID)
		if err != nil {
			log.Printf("[autonomous] idle veto check failed for env %s: %v", env.ID, err)
			return false, ""
		}
		if blocking {
			return true, "active_autonomous_run"
		}
		return false, ""
	})

	// 4. Note: Pure-L1 CreateEnvironment/ResumeEnvironment intentionally do NOT
	//    inject 127.0.0.1:9102 LLM proxy env vars here because the VM-side :9102
	//    llmProxyRelay is started on-demand by Layer 2 `node.run.start` ->
	//    `vm.llmproxy.configure` (and `-tags coreonly` nodes have no vmrunner).
	//    Layer 2 run starts and hibernate-resumes configure `:9102` and runtime
	//    base URLs (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`, `GOOGLE_GEMINI_BASE_URL`)
	//    atomically via `RPCNodeRunStart`.

	// 5. Register L1 EnvLifecycleHook so active runs are stopped, LLM tokens revoked,
	//    and run state marked cancelled cleanly before hibernate or destroy.
	h.RegisterEnvLifecycleHook(hub.EnvLifecycleHook{
		BeforeHibernate: func(ctx context.Context, env *l1store.Environment, reason string) {
			m.cleanupRunsOnEnvTeardown(ctx, env, "environment_hibernated:"+reason)
		},
		BeforeDestroy: func(ctx context.Context, env *l1store.Environment) {
			m.cleanupRunsOnEnvTeardown(ctx, env, "environment_destroyed")
		},
	})

	// 6. Advertise Layer 2 capabilities on GET /api/v1/server/info.
	llmProxyCap := cfg.EnableLLMProxy || cfg.AnthropicUpstream != "" || cfg.OpenAIUpstream != "" || cfg.GeminiUpstream != ""
	h.SetAutonomousCapabilities(true, llmProxyCap)

	// 7. Start Cron automation scheduler loop.
	cronInterval := cfg.CronInterval
	if cronInterval == 0 {
		cronInterval = 30 * time.Second
	}
	if cronInterval > 0 {
		h.SpawnBackground(func() {
			m.runCronLoop(cronInterval)
		})
	}

	return m, nil
}

func (m *Module) registerRoutes() {
	h := m.hub

	// Unauthenticated / signature-verified endpoints.
	h.RegisterRoute("POST /api/v1/webhooks/github", http.HandlerFunc(m.handleGitHubWebhook))
	h.RegisterRoute("POST /api/v1/webhooks/{automation_id}", http.HandlerFunc(m.handleAutomationWebhook))
	h.RegisterRoute("/llm-proxy/", m.llmProxy)

	// Operator-authenticated Layer 2 AgentRun REST API.
	h.RegisterProtectedRoute("GET /api/v1/runs", http.HandlerFunc(m.handleListRuns))
	h.RegisterProtectedRoute("POST /api/v1/runs", http.HandlerFunc(m.handleCreateRun))
	h.RegisterProtectedRoute("GET /api/v1/runs/{id}", http.HandlerFunc(m.handleGetRun))
	h.RegisterProtectedRoute("DELETE /api/v1/runs/{id}", http.HandlerFunc(m.handleDeleteRun))
	h.RegisterProtectedRoute("POST /api/v1/runs/{id}/messages", http.HandlerFunc(m.handleRunMessage))
	h.RegisterProtectedRoute("POST /api/v1/runs/{id}/takeover", http.HandlerFunc(m.handleRunTakeover))
	h.RegisterProtectedRoute("POST /api/v1/runs/{id}/stop", http.HandlerFunc(m.handleRunStop))
	h.RegisterProtectedRoute("POST /api/v1/runs/{id}/pr", http.HandlerFunc(m.handleRunCreatePR))
	h.RegisterProtectedRoute("GET /api/v1/runs/{id}/events", http.HandlerFunc(m.handleListRunEvents))
	h.RegisterProtectedRoute("GET /api/v1/runs/{id}/diff", http.HandlerFunc(m.handleRunDiff))
	h.RegisterProtectedRoute("GET /api/v1/artifacts/{id}", http.HandlerFunc(m.handleGetArtifact))

	// Layer 2 WebSocket streams.
	h.RegisterProtectedRoute("GET /ws/v1/runs/{id}/events", http.HandlerFunc(m.handleRunEventsWS))
	h.RegisterProtectedRoute("GET /ws/v1/runs/{id}/vnc", http.HandlerFunc(m.handleRunVNCWS))

	// Automations REST API.
	h.RegisterProtectedRoute("GET /api/v1/automations", http.HandlerFunc(m.handleListAutomations))
	h.RegisterProtectedRoute("POST /api/v1/automations", http.HandlerFunc(m.handleCreateAutomation))
	h.RegisterProtectedRoute("PATCH /api/v1/automations/{id}", http.HandlerFunc(m.handleUpdateAutomation))
	h.RegisterProtectedRoute("DELETE /api/v1/automations/{id}", http.HandlerFunc(m.handleDeleteAutomation))
	h.RegisterProtectedRoute("POST /api/v1/automations/{id}/trigger", http.HandlerFunc(m.handleTriggerAutomation))

	// Notifications REST API.
	h.RegisterProtectedRoute("GET /api/v1/notifications", http.HandlerFunc(m.handleListNotifications))
	h.RegisterProtectedRoute("POST /api/v1/notifications", http.HandlerFunc(m.handleCreateNotification))
	h.RegisterProtectedRoute("DELETE /api/v1/notifications/{id}", http.HandlerFunc(m.handleDeleteNotification))
	h.RegisterProtectedRoute("POST /api/v1/notifications/{id}/test", http.HandlerFunc(m.handleTestNotification))
}

func (m *Module) cleanupRunsOnEnvTeardown(ctx context.Context, env *l1store.Environment, reason string) {
	if env == nil {
		return
	}
	m.llmProxy.RevokeEnv(env.ID)

	run, err := m.store.GetActiveRunByEnvironment(ctx, env.ID)
	if err != nil || run == nil {
		return
	}

	doneCh := m.cancelProvisioningRun(run.ID)
	waitProvisioningRunDone(doneCh)

	if env.NodeID != "" && m.hub.NodeHub().IsNodeOnline(env.NodeID) {
		stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = m.hub.NodeHub().CallNode(stopCtx, env.NodeID, autoproto.RPCNodeRunStop, autoproto.RunActionParams{
			RunID: run.ID,
			EnvID: env.ID,
			Force: true,
		}, nil)
		cancel()
	}

	m.llmProxy.RevokeRun(run.ID)
	_ = m.store.UpdateRunTakeover(ctx, run.ID, false)
	_ = m.store.UpdateRunState(ctx, run.ID, autoproto.RunStateCancelled, "")
	m.releaseRunLease(ctx, run.ID, env.ID, true)

	payload, _ := json.Marshal(map[string]any{
		"state":  autoproto.RunStateCancelled,
		"reason": reason,
	})
	if ev, aErr := m.store.AppendRunEvent(ctx, run.ID, autoproto.EventStateChange, payload); aErr == nil {
		m.broker.PublishEvent(run.ID, ev)
	}
	if updated, gErr := m.store.GetRun(ctx, run.ID); gErr == nil {
		m.broker.PublishRun(updated)
	}
}

func (m *Module) Store() *autostore.Store { return m.store }
func (m *Module) Broker() *RunBroker      { return m.broker }
func (m *Module) LLMProxy() *LLMProxy     { return m.llmProxy }
func (m *Module) Notifier() *Notifier     { return m.notifier }
