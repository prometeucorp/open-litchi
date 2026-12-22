package vmrunner

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	abp "github.com/prometeucorp/open-litchi/internal/autonomous/blueprint"
	aprotocol "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/autonomous/vmrunner/adapters"
	"github.com/prometeucorp/open-litchi/internal/vmagent"
)

const (
	DefaultInternalAddr  = "127.0.0.1:9101"
	maxHTTPBodyBytes     = 16 * 1024 * 1024 // 16 MiB (supports screenshot artifacts)
	maxStoppedRunHistory = 256

	EnvCallerGitIdentityMarker      = "LITCHI_CALLER_GIT_IDENTITY"
	EnvRunExplicitGitIdentityMarker = "LITCHI_RUN_EXPLICIT_GIT_IDENTITY"
)

// Config configures the optional Layer 2 Autonomous Agent Runner attached to an
// L1 vmagent.Daemon.
type Config struct {
	InternalAddr    string
	InternalToken   string
	LLMProxyAddr    string
	MCPPath         string
	ClaudeBin       string
	CodexBin        string
	OpenCodeBin     string
	AgyBin          string
	DisplayStartBin string
}

// Runner implements the Layer 2 Autonomous Agent Runner inside the VM:
//   - Loopback :9101 internal HTTP API for litchi-mcp
//   - Loopback :9102 zero-host-exposure LLM Proxy yamux relay (with per-provider selection)
//   - Lazy-start Xvfb/Openbox/x11vnc/Chromium display stack (never booted on L1 setup/resume)
//   - Coding CLI adapters (Claude Code, Codex, OpenCode, Antigravity) & guided agy login
//
// Invariant: vm.agent.stop stops ONLY the active CLI adapter, agy login flow, and
// pending human requests — NEVER Layer 1 blueprint services.
type Runner struct {
	daemon        *vmagent.Daemon
	cfg           Config
	internalToken string

	mu               sync.Mutex
	internalURL      string
	httpServer       *http.Server
	runID            string
	cliAdapter       string
	lastPrompt       string
	lastInstructions string
	runEnv           map[string]string
	claudeAuth       *aprotocol.ClaudeAuthBundle
	llmProxy         *aprotocol.LLMProxyRuntimeConfig
	llmRelay         *llmProxyRelay
	relayOwnedEnv    map[string]struct{}
	adapter          adapters.Adapter
	browserCfg       *persistentBrowserConfig
	takeoverActive   bool
	pendingHuman     map[string]chan string
	lastHumanReqID   string
	agyLoginActive   bool
	agyLoginCancel   context.CancelFunc
	agyLoginDone     chan struct{}
	stoppedRuns      map[string]struct{}
	stoppedOrder     []string
	agentGen         uint64
	shutdownOnce     sync.Once
}

// Attach binds Layer 2 autonomous agent execution, the :9101 internal MCP HTTP
// API, and the :9102 LLM proxy relay onto an existing Layer 1 vmagent.Daemon.
func Attach(d *vmagent.Daemon, cfg Config) (*Runner, error) {
	if d == nil {
		return nil, errors.New("vmrunner.Attach: daemon must not be nil")
	}
	if strings.TrimSpace(cfg.InternalAddr) == "" {
		cfg.InternalAddr = DefaultInternalAddr
	}
	if strings.TrimSpace(cfg.LLMProxyAddr) == "" {
		cfg.LLMProxyAddr = DefaultLLMProxyAddr
	}
	if strings.TrimSpace(cfg.DisplayStartBin) == "" {
		cfg.DisplayStartBin = DefaultDisplayStartBin
	}
	token := strings.TrimSpace(cfg.InternalToken)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("LITCHI_INTERNAL_TOKEN"))
	}
	if token == "" {
		token = uuid.NewString()
	}

	r := &Runner{
		daemon:        d,
		cfg:           cfg,
		internalToken: token,
		runEnv:        make(map[string]string),
		pendingHuman:  make(map[string]chan string),
		stoppedRuns:   make(map[string]struct{}),
	}

	httpLn, err := net.Listen("tcp", cfg.InternalAddr)
	if err != nil {
		return nil, fmt.Errorf("listen internal http %q: %w", cfg.InternalAddr, err)
	}
	r.internalURL = "http://" + httpLn.Addr().String()
	r.httpServer = &http.Server{
		Handler:           r.internalHTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // Required: /internal/human-request long-polls until operator replies.
	}

	go func() {
		_ = r.httpServer.Serve(httpLn)
	}()

	d.RegisterRPCHandler(aprotocol.RPCVMLLMProxyConfigure, r.rpcLLMProxyConfigure)
	d.RegisterRPCHandler(aprotocol.RPCVMAgentStart, r.rpcAgentStart)
	d.RegisterRPCHandler(aprotocol.RPCVMAgentSendMessage, r.rpcAgentSendMessage)
	d.RegisterRPCHandler(aprotocol.RPCVMAgentHumanReply, r.rpcAgentHumanReply)
	d.RegisterRPCHandler(aprotocol.RPCVMAgentTakeover, r.rpcAgentTakeover)
	d.RegisterRPCHandler(aprotocol.RPCVMAgentStop, r.rpcAgentStop)

	d.RegisterBeforeStopHook(r.shutdown)
	d.SetAutonomousEnabled(true)

	return r, nil
}

// InternalURL returns the bound loopback HTTP base URL (e.g. "http://127.0.0.1:9101").
func (r *Runner) InternalURL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.internalURL
}

// InternalToken returns the bearer token expected by the internal HTTP API.
func (r *Runner) InternalToken() string {
	return r.internalToken
}

// LLMProxyAddr returns the bound loopback address of the LLM proxy relay if started.
func (r *Runner) LLMProxyAddr() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.llmRelay == nil {
		return ""
	}
	return r.llmRelay.Addr()
}

func (r *Runner) shutdown() {
	r.shutdownOnce.Do(func() {
		r.mu.Lock()
		r.agentGen++
		httpSrv := r.httpServer
		relay := r.llmRelay
		r.llmRelay = nil
		adapter := r.adapter
		r.adapter = nil
		r.mu.Unlock()

		if relay != nil {
			_ = relay.Close()
		}
		r.cancelAgyLogin()
		r.cancelAllPendingHuman()

		if httpSrv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = httpSrv.Shutdown(shutCtx)
			cancel()
		}
		if adapter != nil {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = adapter.Stop(stopCtx)
			cancel()
		}
	})
}

func (r *Runner) getRunID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runID
}

func (r *Runner) markRunStoppedLocked(runID string) {
	id := strings.TrimSpace(runID)
	if id == "" {
		return
	}
	if r.stoppedRuns == nil {
		r.stoppedRuns = make(map[string]struct{})
	}
	if _, exists := r.stoppedRuns[id]; exists {
		return
	}
	if len(r.stoppedOrder) >= maxStoppedRunHistory {
		evict := r.stoppedOrder[0]
		r.stoppedOrder = r.stoppedOrder[1:]
		delete(r.stoppedRuns, evict)
	}
	r.stoppedRuns[id] = struct{}{}
	r.stoppedOrder = append(r.stoppedOrder, id)
}

func (r *Runner) isRunStoppedLocked(runID string) bool {
	id := strings.TrimSpace(runID)
	if id == "" || r.stoppedRuns == nil {
		return false
	}
	_, ok := r.stoppedRuns[id]
	return ok
}

func (r *Runner) emitEvent(eventType aprotocol.EventType, payload any) {
	var raw json.RawMessage
	if payload == nil {
		raw = json.RawMessage("{}")
	} else if b, ok := payload.(json.RawMessage); ok {
		raw = b
	} else {
		b, err := json.Marshal(payload)
		if err != nil {
			raw = json.RawMessage("{}")
		} else {
			raw = b
		}
	}

	r.daemon.NotifyUpstream(aprotocol.RPCServerRunEvent, aprotocol.RunEventNotification{
		RunID:     r.getRunID(),
		EnvID:     r.daemon.EnvID(),
		Type:      eventType,
		Payload:   raw,
		Timestamp: time.Now().UTC(),
	})
}

func (r *Runner) emitState(state aprotocol.RunState, reason, pendingHumanReqID string, takeover *bool) {
	r.daemon.NotifyUpstream(aprotocol.RPCServerRunState, aprotocol.RunStateNotification{
		RunID:                 r.getRunID(),
		EnvID:                 r.daemon.EnvID(),
		State:                 state,
		Reason:                reason,
		PendingHumanRequestID: pendingHumanReqID,
		TakeoverActive:        takeover,
	})
}

// emitStateSync sends a run state transition synchronously via RPC Call so upstream
// commits the transition before subsequent agent actions can emit newer states.
func (r *Runner) emitStateSync(ctx context.Context, state aprotocol.RunState, reason, pendingHumanReqID string, takeover *bool) {
	notif := aprotocol.RunStateNotification{
		RunID:                 r.getRunID(),
		EnvID:                 r.daemon.EnvID(),
		State:                 state,
		Reason:                reason,
		PendingHumanRequestID: pendingHumanReqID,
		TakeoverActive:        takeover,
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := r.daemon.CallUpstream(callCtx, aprotocol.RPCServerRunState, notif, nil); err != nil {
		r.daemon.NotifyUpstream(aprotocol.RPCServerRunState, notif)
	}
}

func (r *Runner) ensureLLMProxyRelay() (*llmProxyRelay, error) {
	r.mu.Lock()
	existing := r.llmRelay
	r.mu.Unlock()
	if existing != nil {
		return existing, nil
	}

	relay, err := startLLMProxyRelay(r.daemon.Context(), r.daemon, r.cfg.LLMProxyAddr)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.llmRelay != nil {
		existing = r.llmRelay
		r.mu.Unlock()
		_ = relay.Close()
		return existing, nil
	}
	r.llmRelay = relay
	r.mu.Unlock()
	return relay, nil
}

func (r *Runner) configureLLMProxy(cfg *aprotocol.LLMProxyRuntimeConfig) (string, bool, error) {
	var relay *llmProxyRelay
	if cfg != nil && cfg.Enabled {
		var err error
		relay, err = r.ensureLLMProxyRelay()
		if err != nil {
			return "", false, err
		}
	}

	r.mu.Lock()
	if cfg != nil {
		cp := *cfg
		r.llmProxy = &cp
	} else {
		r.llmProxy = nil
	}
	set, unset, owned := buildLLMProxyEnvDelta(r.llmProxy, relay, r.relayOwnedEnv)
	r.relayOwnedEnv = owned
	r.mu.Unlock()

	if err := r.daemon.UpdateRuntimeEnv(set, unset); err != nil {
		return "", false, fmt.Errorf("update runtime env for llm proxy: %w", err)
	}

	addr := ""
	enabled := false
	if relay != nil && cfg != nil && cfg.Enabled {
		addr = relay.Addr()
		enabled = true
	}
	return addr, enabled, nil
}

func (r *Runner) rpcLLMProxyConfigure(_ context.Context, raw json.RawMessage) (any, error) {
	var params aprotocol.VMLLMProxyConfigureParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.llmproxy.configure params: %w", err)
		}
	}
	if params.EnvID != "" && r.daemon.EnvID() == "" {
		r.daemon.SetEnvID(params.EnvID)
	}
	if params.RunID != "" {
		r.mu.Lock()
		if r.runID == "" && !r.isRunStoppedLocked(params.RunID) {
			r.runID = params.RunID
		}
		r.mu.Unlock()
	}

	addr, enabled, err := r.configureLLMProxy(params.LLMProxy)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":      true,
		"enabled": enabled,
		"addr":    addr,
	}, nil
}

func (r *Runner) snapshotAgentRuntimeLocked() (runID, envID, internalURL string, envCopy map[string]string, authCopy *aprotocol.ClaudeAuthBundle) {
	runID = r.runID
	envID = r.daemon.EnvID()
	internalURL = r.internalURL

	envCopy = r.daemon.EnvSnapshot()
	preserveCallerGitIdentity := strings.TrimSpace(envCopy[EnvCallerGitIdentityMarker]) == "1" &&
		strings.TrimSpace(r.runEnv[EnvRunExplicitGitIdentityMarker]) != "1"
	for k, v := range r.runEnv {
		if preserveCallerGitIdentity {
			switch k {
			case "GIT_AUTHOR_NAME",
				"GIT_AUTHOR_EMAIL",
				"GIT_COMMITTER_NAME",
				"GIT_COMMITTER_EMAIL",
				EnvCallerGitIdentityMarker:
				continue
			case "GIT_CONFIG_GLOBAL":
				if strings.TrimSpace(envCopy["GIT_CONFIG_GLOBAL"]) != "" {
					continue
				}
			}
		}
		envCopy[k] = v
	}
	if r.claudeAuth != nil {
		cp := *r.claudeAuth
		authCopy = &cp
	}
	if r.llmProxy != nil && r.llmProxy.Enabled && r.llmRelay != nil {
		p := effectiveLLMProxyProviders(r.llmProxy)
		if p.Anthropic {
			envCopy["ANTHROPIC_BASE_URL"] = r.llmRelay.AnthropicBaseURL()
			if r.llmProxy.Token != "" {
				envCopy["ANTHROPIC_API_KEY"] = r.llmProxy.Token
			}
			// Never let raw host API key override the ephemeral LLM proxy token when Anthropic is proxied.
			if authCopy != nil {
				authCopy.APIKey = ""
			}
		}
		if p.OpenAI {
			envCopy["OPENAI_BASE_URL"] = r.llmRelay.OpenAIBaseURL()
			if r.llmProxy.Token != "" {
				envCopy["OPENAI_API_KEY"] = r.llmProxy.Token
			}
		}
		if p.Gemini {
			envCopy["GOOGLE_GEMINI_BASE_URL"] = r.llmRelay.GeminiBaseURL()
			if r.llmProxy.Token != "" {
				envCopy["GEMINI_API_KEY"] = r.llmProxy.Token
			}
		}
	}
	return runID, envID, internalURL, envCopy, authCopy
}

func (r *Runner) decodeAgentSpec() abp.AgentSpec {
	bp := r.daemon.Blueprint()
	if bp == nil {
		return abp.DefaultAgentSpec()
	}
	spec, err := abp.DecodeAgent(*bp)
	if err != nil {
		return abp.DefaultAgentSpec()
	}
	return spec
}

func (r *Runner) newAgyStartConfig(runID, envID, internalURL, prompt, instructions string, envCopy map[string]string, authCopy *aprotocol.ClaudeAuthBundle) adapters.StartConfig {
	return adapters.StartConfig{
		RunID:             runID,
		EnvID:             envID,
		SessionID:         runID,
		Workspace:         r.daemon.Workspace(),
		Prompt:            prompt,
		ClaudeBin:         r.cfg.ClaudeBin,
		CodexBin:          r.cfg.CodexBin,
		OpenCodeBin:       r.cfg.OpenCodeBin,
		AgyBin:            r.cfg.AgyBin,
		MCPPath:           r.cfg.MCPPath,
		InternalURL:       internalURL,
		InternalToken:     r.internalToken,
		Env:               envCopy,
		Auth:              authCopy,
		EnvironmentPrompt: r.buildEnvironmentPrompt(instructions),
	}
}

func (r *Runner) startAgyAdapter(ctx context.Context, gen uint64, startCfg adapters.StartConfig) (adapters.Adapter, error) {
	adapter := adapters.NewAgyAdapter()
	cb := adapters.Callbacks{
		OnEvent: func(eventType aprotocol.EventType, payload any) {
			r.emitEvent(eventType, payload)
		},
		OnState: func(state aprotocol.RunState, reason string) {
			r.emitState(state, reason, "", nil)
		},
		OnAuthRequired: func(reason string) {
			r.handleAgyAuthRequired(gen, adapter, reason)
		},
	}
	if err := adapter.Start(ctx, startCfg, cb); err != nil {
		return nil, err
	}
	return adapter, nil
}

func (r *Runner) rpcAgentStart(ctx context.Context, raw json.RawMessage) (any, error) {
	var params aprotocol.VMAgentStartParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.start params: %w", err)
	}
	targetRunID := strings.TrimSpace(params.RunID)
	if targetRunID != "" {
		r.mu.Lock()
		stopped := r.isRunStoppedLocked(targetRunID)
		r.mu.Unlock()
		if stopped {
			return nil, fmt.Errorf("run %s was already stopped", targetRunID)
		}
	}

	if params.EnvID != "" && r.daemon.EnvID() == "" {
		r.daemon.SetEnvID(params.EnvID)
	}

	// Configure per-run LLMProxy relay and runtime env if provided.
	if params.LLMProxy != nil {
		if _, _, err := r.configureLLMProxy(params.LLMProxy); err != nil {
			return nil, err
		}
	}

	// Write runtime-only Claude OAuth credentials into tmpfs/home if supplied.
	if params.ClaudeAuth != nil && params.ClaudeAuth.Mode == "oauth_copy" {
		if err := r.writeRuntimeClaudeAuth(params.ClaudeAuth); err != nil {
			return nil, fmt.Errorf("write runtime claude auth: %w", err)
		}
	}

	agentSpec := r.decodeAgentSpec()
	cliAdapter := strings.TrimSpace(params.CLIAdapter)
	if cliAdapter == "" {
		r.mu.Lock()
		cliAdapter = r.cliAdapter
		r.mu.Unlock()
	}
	if cliAdapter == "" {
		cliAdapter = agentSpec.DefaultCLI
	}

	// Lazy-start Xvfb/Openbox/x11vnc/Chromium ONLY when an autonomous run starts
	// with browser enabled (never during L1 vm.setup/vm.resume).
	if agentSpec.BrowserEnabled() {
		r.ensurePersistentBrowserAndOpenURL(ctx, r.daemon.FirstReadyServiceURL())
	}

	if targetRunID != "" {
		r.mu.Lock()
		stopped := r.isRunStoppedLocked(targetRunID)
		r.mu.Unlock()
		if stopped {
			return nil, fmt.Errorf("run %s was stopped during startup", targetRunID)
		}
	}

	r.cancelAgyLogin()

	r.mu.Lock()
	if targetRunID != "" && r.isRunStoppedLocked(targetRunID) {
		r.mu.Unlock()
		return nil, fmt.Errorf("run %s was stopped during startup", targetRunID)
	}
	r.agentGen++
	gen := r.agentGen
	if targetRunID != "" {
		r.runID = targetRunID
	}
	r.cliAdapter = cliAdapter
	r.lastPrompt = params.Prompt
	r.lastInstructions = agentSpec.Instructions
	if len(params.Env) > 0 {
		if r.runEnv == nil {
			r.runEnv = make(map[string]string, len(params.Env))
		} else {
			for _, gitKey := range []string{
				"GIT_AUTHOR_NAME",
				"GIT_AUTHOR_EMAIL",
				"GIT_COMMITTER_NAME",
				"GIT_COMMITTER_EMAIL",
				EnvRunExplicitGitIdentityMarker,
			} {
				delete(r.runEnv, gitKey)
			}
		}
		for k, v := range params.Env {
			r.runEnv[k] = v
		}
	}
	if params.ClaudeAuth != nil {
		cp := *params.ClaudeAuth
		r.claudeAuth = &cp
	}
	prevAdapter := r.adapter
	r.adapter = nil
	runID, envID, internalURL, envCopy, authCopy := r.snapshotAgentRuntimeLocked()
	r.mu.Unlock()

	if prevAdapter != nil {
		_ = prevAdapter.Stop(ctx)
	}

	if isAgyCLIAdapter(cliAdapter) {
		agyEnvMap, agyEnvList := buildAgyLoginEnv(envCopy)
		startCfg := r.newAgyStartConfig(runID, envID, internalURL, params.Prompt, agentSpec.Instructions, envCopy, authCopy)

		if !agyHasDirectAuth(agyEnvMap) {
			if statusErr := r.checkAgyLoginStatus(ctx, agyEnvList); statusErr != nil {
				spec := agyLoginFlowSpec{
					gen:        gen,
					startCfg:   startCfg,
					agyEnvList: agyEnvList,
				}
				if err := r.startAgyLoginFlow(ctx, spec); err != nil {
					if !errors.Is(err, context.Canceled) {
						r.emitEvent(aprotocol.EventError, map[string]any{"message": err.Error()})
						r.emitState(aprotocol.RunStateFailed, err.Error(), "", nil)
					}
					return nil, err
				}
				return map[string]any{"ok": true}, nil
			}
		}

		r.emitStateSync(ctx, aprotocol.RunStateRunning, "agent starting", "", nil)
		adapter, err := r.startAgyAdapter(ctx, gen, startCfg)
		if err != nil {
			r.emitEvent(aprotocol.EventError, map[string]any{"message": err.Error()})
			r.emitState(aprotocol.RunStateFailed, err.Error(), "", nil)
			return nil, err
		}

		adapterDone := false
		select {
		case <-adapter.Done():
			adapterDone = true
		default:
		}

		r.mu.Lock()
		superseded := r.agentGen != gen || (targetRunID != "" && r.isRunStoppedLocked(targetRunID))
		if !superseded && !r.agyLoginActive && !adapterDone {
			r.adapter = adapter
		}
		r.mu.Unlock()

		if superseded {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = adapter.Stop(stopCtx)
			cancel()
		}
		return map[string]any{"ok": true}, nil
	}

	var adapter adapters.Adapter
	switch strings.ToLower(strings.TrimSpace(cliAdapter)) {
	case "", "claude-code", "claude":
		adapter = adapters.NewClaudeAdapter()
	case "codex":
		adapter = adapters.NewCodexAdapter()
	case "opencode":
		adapter = adapters.NewOpenCodeAdapter()
	default:
		return nil, fmt.Errorf("unsupported cli_adapter %q", cliAdapter)
	}

	r.emitStateSync(ctx, aprotocol.RunStateRunning, "agent starting", "", nil)

	startCfg := adapters.StartConfig{
		RunID:             runID,
		EnvID:             envID,
		SessionID:         runID,
		Workspace:         r.daemon.Workspace(),
		Prompt:            params.Prompt,
		ClaudeBin:         r.cfg.ClaudeBin,
		CodexBin:          r.cfg.CodexBin,
		OpenCodeBin:       r.cfg.OpenCodeBin,
		AgyBin:            r.cfg.AgyBin,
		MCPPath:           r.cfg.MCPPath,
		InternalURL:       internalURL,
		InternalToken:     r.internalToken,
		Env:               envCopy,
		Auth:              authCopy,
		EnvironmentPrompt: r.buildEnvironmentPrompt(agentSpec.Instructions),
	}
	cb := adapters.Callbacks{
		OnEvent: func(eventType aprotocol.EventType, payload any) {
			r.emitEvent(eventType, payload)
		},
		OnState: func(state aprotocol.RunState, reason string) {
			r.emitState(state, reason, "", nil)
		},
	}

	if err := adapter.Start(ctx, startCfg, cb); err != nil {
		r.emitEvent(aprotocol.EventError, map[string]any{"message": err.Error()})
		r.emitState(aprotocol.RunStateFailed, err.Error(), "", nil)
		return nil, err
	}

	r.mu.Lock()
	superseded := r.agentGen != gen || (targetRunID != "" && r.isRunStoppedLocked(targetRunID))
	if !superseded {
		r.adapter = adapter
	}
	r.mu.Unlock()

	if superseded {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = adapter.Stop(stopCtx)
		cancel()
		return nil, fmt.Errorf("run %s was stopped during startup", targetRunID)
	}

	return map[string]any{"ok": true}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (r *Runner) rpcAgentSendMessage(ctx context.Context, raw json.RawMessage) (any, error) {
	var params aprotocol.RunMessageParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.send_message params: %w", err)
	}
	targetRunID := strings.TrimSpace(params.RunID)
	paramAdapter := strings.TrimSpace(params.CLIAdapter)

	r.mu.Lock()
	if targetRunID != "" && (r.isRunStoppedLocked(targetRunID) || (r.runID != "" && r.runID != targetRunID)) {
		r.mu.Unlock()
		return nil, fmt.Errorf("run %s is not active on this environment", targetRunID)
	}
	cancelStaleAgyLogin := false
	if r.agyLoginActive {
		if paramAdapter != "" && !isAgyCLIAdapter(paramAdapter) {
			cancelStaleAgyLogin = true
		} else {
			r.mu.Unlock()
			return nil, errors.New("google antigravity login is in progress; reply to the pending login request with the authorization code, 'retry', or 'cancel'")
		}
	}
	r.mu.Unlock()

	if cancelStaleAgyLogin {
		r.cancelAgyLogin()
	}

	r.mu.Lock()
	if targetRunID != "" && (r.isRunStoppedLocked(targetRunID) || (r.runID != "" && r.runID != targetRunID)) {
		r.mu.Unlock()
		return nil, fmt.Errorf("run %s is not active on this environment", targetRunID)
	}
	adapter := r.adapter
	cliAdapter := firstNonEmpty(paramAdapter, r.cliAdapter)
	runID := r.runID
	r.lastPrompt = params.Message
	r.mu.Unlock()

	adapterExited := false
	if adapter != nil {
		select {
		case <-adapter.Done():
			adapterExited = true
		default:
		}
	}
	if adapter == nil || adapterExited {
		if runID == "" {
			runID = params.RunID
		}
		startRaw, err := json.Marshal(aprotocol.VMAgentStartParams{
			RunID:      runID,
			EnvID:      params.EnvID,
			CLIAdapter: cliAdapter,
			Prompt:     params.Message,
		})
		if err != nil {
			return nil, err
		}
		return r.rpcAgentStart(ctx, startRaw)
	}

	r.emitStateSync(ctx, aprotocol.RunStateRunning, "processing follow-up message", "", nil)
	if err := adapter.SendMessage(ctx, params.Message); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (r *Runner) rpcAgentHumanReply(ctx context.Context, raw json.RawMessage) (any, error) {
	var params aprotocol.RunHumanReplyParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.human_reply params: %w", err)
	}

	r.mu.Lock()
	reqID := strings.TrimSpace(params.RequestID)
	if reqID == "" {
		reqID = r.lastHumanReqID
	}
	ch, ok := r.pendingHuman[reqID]
	if !ok && len(r.pendingHuman) == 1 {
		for id, pendingCh := range r.pendingHuman {
			reqID = id
			ch = pendingCh
			ok = true
			break
		}
	}
	if ok {
		delete(r.pendingHuman, reqID)
		if r.lastHumanReqID == reqID {
			r.lastHumanReqID = ""
		}
	}
	r.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("no pending human request matching %q", params.RequestID)
	}

	// Commit running state upstream BEFORE unblocking the agent so a fast
	// completion (ready_for_review) can never race ahead of "human replied".
	r.emitStateSync(ctx, aprotocol.RunStateRunning, "human replied", "", nil)

	ch <- params.Reply
	close(ch)

	return map[string]any{"ok": true, "request_id": reqID}, nil
}

func (r *Runner) rpcAgentTakeover(_ context.Context, raw json.RawMessage) (any, error) {
	var params aprotocol.RunTakeoverParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.takeover params: %w", err)
	}

	r.mu.Lock()
	r.takeoverActive = params.Active
	r.mu.Unlock()

	return map[string]any{"ok": true, "active": params.Active}, nil
}

// rpcAgentStop stops ONLY the autonomous CLI adapter, guided agy login flow,
// and pending human input requests. Layer 1 blueprint services are NEVER stopped.
func (r *Runner) rpcAgentStop(ctx context.Context, raw json.RawMessage) (any, error) {
	var params aprotocol.RunActionParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.agent.stop params: %w", err)
		}
	}
	targetRunID := strings.TrimSpace(params.RunID)

	r.mu.Lock()
	if targetRunID != "" {
		r.markRunStoppedLocked(targetRunID)
		if r.runID != "" && r.runID != targetRunID {
			r.mu.Unlock()
			return map[string]any{"ok": true, "ignored": "run_id_mismatch"}, nil
		}
	}
	r.agentGen++
	adapter := r.adapter
	r.adapter = nil
	r.mu.Unlock()

	r.cancelAgyLogin()
	r.cancelAllPendingHuman()

	if adapter != nil {
		_ = adapter.Stop(ctx)
	}
	return map[string]any{"ok": true}, nil
}

func (r *Runner) cancelAllPendingHuman() {
	r.mu.Lock()
	pending := r.pendingHuman
	r.pendingHuman = make(map[string]chan string)
	r.lastHumanReqID = ""
	r.mu.Unlock()

	for _, ch := range pending {
		close(ch)
	}
}

// Internal Loopback HTTP API (:9101, used by litchi-mcp and autonomous agent scripts)

func (r *Runner) internalHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/progress", r.httpProgress)
	mux.HandleFunc("POST /internal/artifact", r.httpArtifact)
	mux.HandleFunc("POST /internal/preview", r.httpPreview)
	mux.HandleFunc("POST /internal/human-request", r.httpHumanRequest)
	mux.HandleFunc("GET /internal/takeover-state", r.httpTakeoverState)

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.internalToken != "" {
			auth := req.Header.Get("Authorization")
			want := "Bearer " + r.internalToken
			if subtle.ConstantTimeCompare([]byte(auth), []byte(want)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		mux.ServeHTTP(w, req)
	})
}

func (r *Runner) httpProgress(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Phase   string `json:"phase"`
		Summary string `json:"summary"`
	}
	if err := decodeJSONBody(req, &body, 1<<20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	r.emitEvent(aprotocol.EventProgress, map[string]any{
		"phase":   body.Phase,
		"summary": body.Summary,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (r *Runner) httpArtifact(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		MimeType string `json:"mime_type"`
		DataB64  string `json:"data_b64"`
	}
	if err := decodeJSONBody(req, &body, maxHTTPBodyBytes); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeJSONError(w, http.StatusBadRequest, "name is required")
		return
	}

	var res aprotocol.ArtifactUploadResult
	err := r.daemon.CallUpstream(req.Context(), aprotocol.RPCServerRunArtifact, aprotocol.ArtifactUploadParams{
		RunID:    r.getRunID(),
		EnvID:    r.daemon.EnvID(),
		Name:     body.Name,
		Kind:     body.Kind,
		MimeType: body.MimeType,
		DataB64:  body.DataB64,
	}, &res)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (r *Runner) httpPreview(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Port     int    `json:"port"`
		ReadyURL string `json:"ready_url,omitempty"`
	}
	if err := decodeJSONBody(req, &body, 1<<20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Port < 1 || body.Port > 65535 {
		writeJSONError(w, http.StatusBadRequest, "invalid port")
		return
	}

	res, err := r.daemon.RegisterPreview(req.Context(), body.Name, body.Port, body.ReadyURL)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (r *Runner) httpHumanRequest(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Question             string `json:"question"`
		Reason               string `json:"reason"`
		NeedsBrowserTakeover bool   `json:"needs_browser_takeover"`
	}
	if err := decodeJSONBody(req, &body, 1<<20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	requestID := uuid.NewString()
	replyCh := make(chan string, 1)

	r.mu.Lock()
	r.pendingHuman[requestID] = replyCh
	r.lastHumanReqID = requestID
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.pendingHuman, requestID)
		if r.lastHumanReqID == requestID {
			r.lastHumanReqID = ""
		}
		r.mu.Unlock()
	}()

	r.emitEvent(aprotocol.EventHumanRequest, map[string]any{
		"request_id":             requestID,
		"question":               body.Question,
		"reason":                 body.Reason,
		"needs_browser_takeover": body.NeedsBrowserTakeover,
	})

	stateReason := body.Question
	if stateReason == "" {
		stateReason = body.Reason
	}
	r.emitState(aprotocol.RunStateNeedsHuman, stateReason, requestID, nil)

	select {
	case reply, ok := <-replyCh:
		if !ok {
			writeJSONError(w, http.StatusServiceUnavailable, "run stopped while waiting for human input")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"request_id": requestID,
			"reply":      reply,
		})
	case <-req.Context().Done():
		writeJSONError(w, http.StatusRequestTimeout, "human request canceled")
	case <-r.daemon.Context().Done():
		writeJSONError(w, http.StatusServiceUnavailable, "daemon shutting down")
	}
}

func (r *Runner) httpTakeoverState(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	active := r.takeoverActive
	r.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"active": active})
}

func (r *Runner) buildEnvironmentPrompt(instructions string) string {
	services := r.daemon.ServiceStates()
	instructions = strings.TrimSpace(instructions)
	workspace := r.daemon.Workspace()

	if len(services) == 0 && instructions == "" {
		return ""
	}
	if workspace == "" {
		workspace = vmagent.DefaultWorkspace
	}

	var b strings.Builder
	b.WriteString("## Pre-Configured & Running Local Environment\n\n")
	fmt.Fprintf(&b, "This VM already has the project workspace (`%s`), dependencies, and backing services provisioned and running. Always test and browse against the local URLs below (NEVER external/production URLs unless explicitly requested). Do NOT reinstall dependencies, rebuild Docker images, or restart services unless your task modifies them or a service stopped.\n", workspace)

	if len(services) > 0 {
		b.WriteString("\n### Running Services\n")
		for _, svc := range services {
			statusLabel := "STARTING"
			if svc.Ready {
				statusLabel = "READY"
			}
			var target string
			switch {
			case svc.Port > 0:
				target = fmt.Sprintf("http://127.0.0.1:%d", svc.Port)
			case svc.URL != "":
				target = svc.URL
			default:
				target = "background worker"
			}
			fmt.Fprintf(&b, "- %s: %s [status: %s]", svc.Name, target, statusLabel)
			if svc.LogPath != "" {
				fmt.Fprintf(&b, " (logs: %s)", svc.LogPath)
			}
			if svc.ReadyURL != "" {
				fmt.Fprintf(&b, " (healthcheck: %s)", svc.ReadyURL)
			}
			b.WriteByte('\n')
		}
	}

	if instructions != "" {
		b.WriteString("\n### Project Environment Notes\n")
		b.WriteString(instructions)
		b.WriteByte('\n')
	}

	return strings.TrimSpace(b.String())
}

// writeRuntimeClaudeAuth writes runtime-only OAuth credentials into RAM-only
// tmpfs (<runDir>/runtime/claude/) and symlinks them into HomeDir so credentials
// never persist across hibernation or into Golden Snapshots.
func (r *Runner) writeRuntimeClaudeAuth(auth *aprotocol.ClaudeAuthBundle) error {
	if auth == nil || auth.Mode != "oauth_copy" {
		return nil
	}
	home := r.daemon.HomeDir()
	if home == "" {
		return errors.New("resolve home dir: empty")
	}
	runtimeDir := filepath.Join(r.daemon.RunDir(), "runtime", "claude")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return err
	}

	writeLinked := func(tmpName, homeRel, content string) error {
		dst := filepath.Join(runtimeDir, tmpName)
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			return err
		}
		linkPath := filepath.Join(home, homeRel)
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
			return err
		}
		if info, err := os.Lstat(linkPath); err == nil {
			if info.IsDir() {
				return fmt.Errorf("cannot overwrite directory %q", linkPath)
			}
			_ = os.Remove(linkPath)
		}
		return os.Symlink(dst, linkPath)
	}

	if strings.TrimSpace(auth.CredentialsJSON) != "" {
		if err := writeLinked("credentials.json", filepath.Join(".claude", ".credentials.json"), auth.CredentialsJSON); err != nil {
			return err
		}
	}
	if strings.TrimSpace(auth.ClaudeJSON) != "" {
		if err := writeLinked("claude.json", ".claude.json", auth.ClaudeJSON); err != nil {
			return err
		}
	}
	return nil
}

func decodeJSONBody(r *http.Request, dst any, maxBytes int64) error {
	defer r.Body.Close()
	lr := io.LimitReader(r.Body, maxBytes+1)
	b, err := io.ReadAll(lr)
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if int64(len(b)) > maxBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxBytes)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
