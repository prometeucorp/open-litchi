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
	l1proto "github.com/prometeucorp/open-litchi/internal/protocol"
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

type envRunInitRecord struct {
	runID      string
	bootSeq    int64
	cliAdapter string
}

func canonicalCLIAdapter(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "claude", "claude-code":
		return "claude-code"
	case "agy", "antigravity":
		return "antigravity"
	case "codex":
		return "codex"
	case "opencode":
		return "opencode"
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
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

	envInitMu          sync.Mutex
	envInitializedRuns map[string]envRunInitRecord
	envStartingRuns    map[string]envRunInitRecord
	envNeedsReinit     map[string]bool

	vncMu          sync.Mutex
	activeVNCConns map[string]int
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
		hub:                h,
		cfg:                cfg,
		store:              as,
		broker:             NewRunBroker(),
		priorLeases:        make(map[string]priorLeaseOwner),
		runOpts:            make(map[string]runRuntimeOpts),
		provisioningRuns:   make(map[string]*provisioningRunCtrl),
		envInitializedRuns: make(map[string]envRunInitRecord),
		envStartingRuns:    make(map[string]envRunInitRecord),
		envNeedsReinit:     make(map[string]bool),
		activeVNCConns:     make(map[string]int),
	}
	m.notifier = NewNotifier(m)
	m.llmProxy = NewLLMProxy(m, cfg.AnthropicUpstream, cfg.OpenAIUpstream, cfg.GeminiUpstream)

	// Self-heal any stale takeover_active=1 rows persisted before daemon restart (0 VNC WebSockets exist on Attach).
	startupCtx := h.Context()
	if startupCtx == nil {
		startupCtx = context.Background()
	}
	if clearedCount, cErr := as.ClearAllRunTakeovers(startupCtx); cErr != nil {
		log.Printf("[autonomous] failed to clear stale run takeovers on startup: %v", cErr)
	} else if clearedCount > 0 {
		log.Printf("[autonomous] cleared %d stale run takeover flag(s) on startup", clearedCount)
	}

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

	// 5. Register L1 EnvPrepareHook & EnvLifecycleHook so Layer-2 per-boot
	//    RPCNodeRunStart tracking is invalidated across create/hibernate/resume/destroy/error
	//    and active runs are stopped, LLM tokens revoked, and run state marked cancelled
	//    cleanly before hibernate or destroy.
	h.RegisterEnvPrepareHook(func(_ context.Context, in *hub.EnvPrepareInput) error {
		if in != nil && in.Env != nil {
			if strings.EqualFold(strings.TrimSpace(in.Action), "resume") {
				m.clearEnvRunInitialized(in.Env.ID)
			} else {
				m.resetEnvRunInitialized(in.Env.ID)
			}
		}
		return nil
	})
	h.RegisterEnvLifecycleHook(hub.EnvLifecycleHook{
		BeforeHibernate: func(ctx context.Context, env *l1store.Environment, reason string) {
			if env != nil {
				m.clearEnvRunInitialized(env.ID)
				m.clearAndPublishEnvironmentTakeovers(ctx, env.ID, "environment_hibernating")
			}
			m.cleanupRunsOnEnvTeardown(ctx, env, "environment_hibernated:"+reason)
		},
		AfterResume: func(ctx context.Context, env *l1store.Environment) {
			if env != nil {
				curSeq, _, _, _ := m.inspectEnvBootHistory(ctx, env)
				m.clearEnvRunInitializedBeforeSeq(env.ID, curSeq)
				m.clearAndPublishEnvironmentTakeovers(ctx, env.ID, "environment_resumed")
			}
		},
		BeforeDestroy: func(ctx context.Context, env *l1store.Environment) {
			if env != nil {
				m.resetEnvRunInitialized(env.ID)
				m.clearAndPublishEnvironmentTakeovers(ctx, env.ID, "environment_destroying")
			}
			m.cleanupRunsOnEnvTeardown(ctx, env, "environment_destroyed")
		},
		OnStateChange: func(ctx context.Context, env *l1store.Environment, prev, next l1proto.EnvState, _ string) {
			if env == nil {
				return
			}
			if next != l1proto.EnvStateRunning {
				m.clearAndPublishEnvironmentTakeovers(ctx, env.ID, "environment_state_"+string(next))
			}
			if next == l1proto.EnvStateCreating || next == l1proto.EnvStateDestroyed {
				m.resetEnvRunInitialized(env.ID)
				return
			}
			if next != l1proto.EnvStateRunning {
				m.clearEnvRunInitialized(env.ID)
				return
			}
			if prev != l1proto.EnvStateRunning && prev != l1proto.EnvStateCreating {
				curSeq, _, _, _ := m.inspectEnvBootHistory(ctx, env)
				m.clearEnvRunInitializedBeforeSeq(env.ID, curSeq)
			}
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

func (m *Module) clearAndPublishEnvironmentTakeovers(ctx context.Context, envID, reason string) {
	envID = strings.TrimSpace(envID)
	if m == nil || m.store == nil || envID == "" {
		return
	}
	if ctx == nil || ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	cleared, err := m.store.ClearEnvironmentRunTakeovers(ctx, envID)
	if err != nil {
		log.Printf("[autonomous] clear environment takeovers for %s failed: %v", envID, err)
		return
	}
	for _, r := range cleared {
		if r == nil {
			continue
		}
		evPayload, _ := json.Marshal(map[string]any{
			"active": false,
			"reason": reason,
		})
		if ev, aErr := m.store.AppendRunEvent(ctx, r.ID, autoproto.EventTakeoverChange, evPayload); aErr == nil {
			m.broker.PublishEvent(r.ID, ev)
		}
		m.broker.PublishRun(r)
	}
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

func (m *Module) markEnvRunInitialized(envID, runID string, bootSeq int64, cliAdapter string) {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	if envID == "" || runID == "" {
		return
	}
	m.envInitMu.Lock()
	m.envInitializedRuns[envID] = envRunInitRecord{
		runID:      runID,
		bootSeq:    bootSeq,
		cliAdapter: canonicalCLIAdapter(cliAdapter),
	}
	delete(m.envNeedsReinit, envID)
	m.envInitMu.Unlock()
}

func (m *Module) observeEnvAdapterInitLog(envID, runID, gotAdapter string) {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	got := strings.TrimSpace(gotAdapter)
	if envID == "" || got == "" {
		return
	}
	got = canonicalCLIAdapter(got)
	m.envInitMu.Lock()
	if rec, ok := m.envInitializedRuns[envID]; ok {
		if (runID == "" || rec.runID == runID) && canonicalCLIAdapter(rec.cliAdapter) != got {
			delete(m.envInitializedRuns, envID)
			m.envNeedsReinit[envID] = true
		}
	}
	m.envInitMu.Unlock()
}

func (m *Module) clearEnvRunInitialized(envID string) {
	envID = strings.TrimSpace(envID)
	if envID == "" {
		return
	}
	m.envInitMu.Lock()
	delete(m.envInitializedRuns, envID)
	m.envNeedsReinit[envID] = true
	m.envInitMu.Unlock()
}

func (m *Module) clearEnvRunInitializedBeforeSeq(envID string, curSeq int64) {
	envID = strings.TrimSpace(envID)
	if envID == "" {
		return
	}
	m.envInitMu.Lock()
	defer m.envInitMu.Unlock()
	if rec, ok := m.envInitializedRuns[envID]; ok {
		if curSeq > 0 && rec.bootSeq >= curSeq {
			return
		}
		delete(m.envInitializedRuns, envID)
	}
	m.envNeedsReinit[envID] = true
}

func (m *Module) resetEnvRunInitialized(envID string) {
	envID = strings.TrimSpace(envID)
	if envID == "" {
		return
	}
	m.envInitMu.Lock()
	delete(m.envInitializedRuns, envID)
	delete(m.envStartingRuns, envID)
	delete(m.envNeedsReinit, envID)
	m.envInitMu.Unlock()
}

func (m *Module) beginEnvRunStart(envID, runID string, bootSeq int64, cliAdapter string) {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	if envID == "" || runID == "" {
		return
	}
	m.envInitMu.Lock()
	m.envStartingRuns[envID] = envRunInitRecord{
		runID:      runID,
		bootSeq:    bootSeq,
		cliAdapter: canonicalCLIAdapter(cliAdapter),
	}
	m.envInitMu.Unlock()
}

func (m *Module) clearEnvRunStarting(envID, runID string) {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	if envID == "" {
		return
	}
	m.envInitMu.Lock()
	if rec, ok := m.envStartingRuns[envID]; ok && (runID == "" || rec.runID == runID) {
		delete(m.envStartingRuns, envID)
	}
	m.envInitMu.Unlock()
}

func (m *Module) startingRunInit(envID, runID string) (int64, string) {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	if envID == "" || runID == "" {
		return 0, ""
	}
	m.envInitMu.Lock()
	rec, ok := m.envStartingRuns[envID]
	m.envInitMu.Unlock()
	if !ok || rec.runID != runID {
		return 0, ""
	}
	return rec.bootSeq, rec.cliAdapter
}

func (m *Module) isEnvRunInitialized(envID, runID string, curBootSeq int64, wantAdapter string) bool {
	envID = strings.TrimSpace(envID)
	runID = strings.TrimSpace(runID)
	if envID == "" || runID == "" {
		return false
	}
	m.envInitMu.Lock()
	rec, ok := m.envInitializedRuns[envID]
	needsReinit := m.envNeedsReinit[envID]
	m.envInitMu.Unlock()
	if !ok || needsReinit || rec.runID != runID {
		return false
	}
	if curBootSeq > 0 && rec.bootSeq != curBootSeq {
		return false
	}
	return canonicalCLIAdapter(rec.cliAdapter) == canonicalCLIAdapter(wantAdapter)
}

func (m *Module) isEnvFlaggedForReinit(envID string) bool {
	envID = strings.TrimSpace(envID)
	if envID == "" {
		return false
	}
	m.envInitMu.Lock()
	flagged := m.envNeedsReinit[envID]
	m.envInitMu.Unlock()
	return flagged
}

func (m *Module) Store() *autostore.Store { return m.store }
func (m *Module) Broker() *RunBroker      { return m.broker }
func (m *Module) LLMProxy() *LLMProxy     { return m.llmProxy }
func (m *Module) Notifier() *Notifier     { return m.notifier }
