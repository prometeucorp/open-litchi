package nodeplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	autoproto "github.com/prometeucorp/open-litchi/internal/autonomous/protocol"
	"github.com/prometeucorp/open-litchi/internal/node"
	"github.com/prometeucorp/open-litchi/internal/protocol"
)

const defaultRunTimeout = time.Hour

// Config configures the Layer 2 Autonomous Node Plugin attached to a Layer 1 node.Daemon.
type Config struct {
	ClaudeAuthMode   string
	AnthropicKeyFile string
	ClaudeHome       string
	DefaultTimeout   time.Duration
}

// Plugin implements Layer 2 autonomous run orchestration on top of a pure L1 node.Daemon
// via its IoC extension registries (zero L1 -> L2 imports).
type Plugin struct {
	daemon  *node.Daemon
	authCfg AuthConfig
	defDur  time.Duration
	logger  *log.Logger

	mu       sync.Mutex
	runs     map[string]*activeRun // runID -> activeRun
	runByEnv map[string]string     // envID -> active runID
}

type activeRun struct {
	runID string
	envID string

	stateForwardMu sync.Mutex

	mu          sync.Mutex
	timeoutDur  time.Duration
	watchdog    *time.Timer
	watchdogGen uint64
	closed      bool
}

func (r *activeRun) getTimeoutDur(fallback time.Duration) time.Duration {
	r.mu.Lock()
	d := r.timeoutDur
	r.mu.Unlock()
	if d <= 0 {
		return fallback
	}
	return d
}

func (r *activeRun) stopWatchdog() {
	r.mu.Lock()
	r.watchdogGen++
	if r.watchdog != nil {
		r.watchdog.Stop()
		r.watchdog = nil
	}
	r.mu.Unlock()
}

func (r *activeRun) setWatchdog(d time.Duration, fn func()) {
	if d <= 0 {
		d = defaultRunTimeout
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.watchdogGen++
	gen := r.watchdogGen
	if r.watchdog != nil {
		r.watchdog.Stop()
	}
	r.watchdog = time.AfterFunc(d, func() {
		r.mu.Lock()
		active := !r.closed && r.watchdogGen == gen
		r.mu.Unlock()
		if !active {
			return
		}
		fn()
	})
}

func (r *activeRun) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.watchdogGen++
	wd := r.watchdog
	r.watchdog = nil
	r.mu.Unlock()
	if wd != nil {
		wd.Stop()
	}
}

// Attach wires Layer 2 autonomous run RPCs, VM forwarders, LLMProxy stream
// splicing, per-run turn watchdogs, and L1 lifecycle hooks onto daemon.
func Attach(d *node.Daemon, cfg Config) (*Plugin, error) {
	if d == nil {
		return nil, errors.New("nodeplugin: daemon is required")
	}
	if err := ValidateAuthMode(cfg.ClaudeAuthMode); err != nil {
		return nil, err
	}
	defDur := cfg.DefaultTimeout
	if defDur <= 0 {
		defDur = defaultRunTimeout
	}

	p := &Plugin{
		daemon: d,
		authCfg: AuthConfig{
			Mode:             cfg.ClaudeAuthMode,
			AnthropicKeyFile: cfg.AnthropicKeyFile,
			ClaudeHome:       cfg.ClaudeHome,
		},
		defDur:   defDur,
		logger:   log.New(os.Stderr, "[litchi-nodeplugin] ", log.LstdFlags),
		runs:     make(map[string]*activeRun),
		runByEnv: make(map[string]string),
	}

	// Register Server -> Node L2 RPCs
	d.RegisterServerRPCHandler(autoproto.RPCNodeRunStart, p.handleRunStart)
	d.RegisterServerRPCHandler(autoproto.RPCNodeRunSendMessage, p.proxyRunToVM(autoproto.RPCVMAgentSendMessage))
	d.RegisterServerRPCHandler(autoproto.RPCNodeRunHumanReply, p.proxyRunToVM(autoproto.RPCVMAgentHumanReply))
	d.RegisterServerRPCHandler(autoproto.RPCNodeRunTakeover, p.proxyRunToVM(autoproto.RPCVMAgentTakeover))
	d.RegisterServerRPCHandler(autoproto.RPCNodeRunStop, p.handleRunStop)

	// Register VM -> Server L2 forwarders
	d.RegisterVMForwarder(autoproto.RPCServerRunState, p.forwardRunState)
	d.RegisterVMForwarder(autoproto.RPCServerRunEvent, p.forwardRunEvent)
	d.RegisterVMForwarder(autoproto.RPCServerRunArtifact, p.forwardRunArtifact)

	// Register VM -> Server L2 StreamLLMProxy splice
	d.RegisterVMStreamHandler(autoproto.StreamLLMProxy, p.handleLLMProxyStream)

	// Register L1 lifecycle hooks so agents stop cleanly before hibernate/stop/destroy
	d.RegisterEnvBeforeHibernateHook(p.beforeEnvTeardown)
	d.RegisterEnvBeforeStopHook(p.beforeEnvTeardown)
	d.RegisterEnvBeforeDestroyHook(p.beforeEnvTeardown)

	d.SetAutonomousSupported(true)
	return p, nil
}

// Close disarms all active run watchdogs (used for clean shutdown/tests).
func (p *Plugin) Close() {
	p.mu.Lock()
	list := make([]*activeRun, 0, len(p.runs))
	for id, r := range p.runs {
		list = append(list, r)
		delete(p.runs, id)
	}
	p.runByEnv = make(map[string]string)
	p.mu.Unlock()

	for _, r := range list {
		r.close()
	}
}

func (p *Plugin) handleRunStart(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params autoproto.RunStartParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid run start params: %w", err)
	}
	if strings.TrimSpace(params.RunID) == "" {
		return nil, errors.New("run_id is required")
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}
	if strings.TrimSpace(params.CLIAdapter) == "" {
		params.CLIAdapter = "claude-code"
	}

	vmRPC, ok := p.daemon.GetEnvRPC(params.EnvID)
	if !ok {
		return nil, fmt.Errorf("environment %s is not active on this node", params.EnvID)
	}

	authBundle, err := ResolveRunClaudeAuth(p.authCfg, params.Env, params.LLMProxy, params.ClaudeAuth)
	if err != nil {
		return nil, fmt.Errorf("resolve claude auth for run %s: %w", params.RunID, err)
	}

	// Configure per-provider LLM proxy relay inside VM before launching agent.
	if params.LLMProxy != nil && params.LLMProxy.Enabled {
		cfgCtx, cfgCancel := context.WithTimeout(ctx, 15*time.Second)
		err := vmRPC.Call(cfgCtx, autoproto.RPCVMLLMProxyConfigure, autoproto.VMLLMProxyConfigureParams{
			RunID:    params.RunID,
			EnvID:    params.EnvID,
			LLMProxy: params.LLMProxy,
		}, nil)
		cfgCancel()
		if err != nil {
			return nil, fmt.Errorf("vm.llmproxy.configure for env %s: %w", params.EnvID, err)
		}
	}

	timeoutDur := time.Duration(params.TimeoutSec) * time.Second
	if timeoutDur <= 0 {
		timeoutDur = p.defDur
	}

	run := &activeRun{
		runID:      params.RunID,
		envID:      params.EnvID,
		timeoutDur: timeoutDur,
	}

	p.mu.Lock()
	if prevID, exists := p.runByEnv[params.EnvID]; exists && prevID != params.RunID {
		if prev := p.runs[prevID]; prev != nil {
			prev.close()
			delete(p.runs, prevID)
		}
	}
	p.runs[params.RunID] = run
	p.runByEnv[params.EnvID] = params.RunID
	p.mu.Unlock()

	// Arm per-run turn watchdog BEFORE invoking vm.agent.start so a fast turn
	// that transitions to ready_for_review cannot race a late setWatchdog.
	run.setWatchdog(timeoutDur, func() {
		p.handleRunTimeout(params.RunID, params.EnvID, timeoutDur)
	})

	startCtx, startCancel := context.WithTimeout(ctx, 30*time.Second)
	err = vmRPC.Call(startCtx, autoproto.RPCVMAgentStart, autoproto.VMAgentStartParams{
		RunID:      params.RunID,
		EnvID:      params.EnvID,
		CLIAdapter: params.CLIAdapter,
		Prompt:     params.Prompt,
		Env:        params.Env,
		LLMProxy:   params.LLMProxy,
		ClaudeAuth: authBundle,
	}, nil)
	startCancel()
	if err != nil {
		p.removeRun(params.RunID)
		run.close()
		return nil, fmt.Errorf("vm.agent.start for env %s: %w", params.EnvID, err)
	}

	p.logger.Printf("started autonomous run %s on env %s (adapter=%s auth_mode=%s timeout=%s)",
		params.RunID, params.EnvID, params.CLIAdapter, authBundle.Mode, timeoutDur)
	return map[string]any{"ok": true, "run_id": params.RunID, "env_id": params.EnvID}, nil
}

func (p *Plugin) proxyRunToVM(vmMethod string) protocol.RPCHandler {
	return func(ctx context.Context, rawParams json.RawMessage) (any, error) {
		var carrier struct {
			RunID string `json:"run_id"`
			EnvID string `json:"env_id"`
		}
		if err := json.Unmarshal(rawParams, &carrier); err != nil {
			return nil, fmt.Errorf("invalid rpc params: %w", err)
		}
		envID := strings.TrimSpace(carrier.EnvID)
		if envID == "" && strings.TrimSpace(carrier.RunID) != "" {
			if r := p.getRun(carrier.RunID); r != nil {
				envID = r.envID
			}
		}
		if envID == "" {
			return nil, errors.New("env_id is required")
		}
		vmRPC, ok := p.daemon.GetEnvRPC(envID)
		if !ok {
			return nil, fmt.Errorf("environment %s is not active on this node", envID)
		}

		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()

		var rawOut json.RawMessage
		if err := vmRPC.Call(callCtx, vmMethod, rawParams, &rawOut); err != nil {
			return nil, err
		}
		if len(rawOut) == 0 {
			return nil, nil
		}
		return rawOut, nil
	}
}

func (p *Plugin) handleRunStop(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params autoproto.RunActionParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid run stop params: %w", err)
	}
	targetRunID := strings.TrimSpace(params.RunID)
	envID := strings.TrimSpace(params.EnvID)
	if envID == "" && targetRunID != "" {
		if r := p.getRun(targetRunID); r != nil {
			envID = r.envID
		}
	}
	if envID == "" {
		return nil, errors.New("env_id is required")
	}

	if targetRunID != "" {
		var staleRun *activeRun
		mismatch := false
		p.mu.Lock()
		activeID := p.runByEnv[envID]
		if activeID != "" && activeID != targetRunID {
			mismatch = true
			staleRun = p.runs[targetRunID]
			delete(p.runs, targetRunID)
		} else {
			staleRun = p.runs[targetRunID]
			delete(p.runs, targetRunID)
			if p.runByEnv[envID] == targetRunID {
				delete(p.runByEnv, envID)
			}
		}
		p.mu.Unlock()
		if staleRun != nil {
			staleRun.close()
		}
		if mismatch {
			// Forward RunID-scoped stop to VM so vmrunner marks targetRunID stopped
			// without touching activeID's watchdog or adapter!
			if vmRPC, ok := p.daemon.GetEnvRPC(envID); ok {
				stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_ = vmRPC.Call(stopCtx, autoproto.RPCVMAgentStop, params, nil)
				cancel()
			}
			return map[string]any{"ok": true, "ignored": "run_id_mismatch"}, nil
		}
	} else if r := p.removeRunByEnv(envID); r != nil {
		r.close()
	}

	// Stop ONLY the agent process inside the VM — NEVER stop or destroy the L1 environment.
	if vmRPC, ok := p.daemon.GetEnvRPC(envID); ok {
		stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := vmRPC.Call(stopCtx, autoproto.RPCVMAgentStop, params, nil)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("vm.agent.stop for env %s: %w", envID, err)
		}
	}

	return map[string]any{"ok": true}, nil
}

func (p *Plugin) beforeEnvTeardown(ctx context.Context, envID string, force bool) {
	run := p.removeRunByEnv(envID)
	if run != nil {
		run.close()
	}
	vmRPC, ok := p.daemon.GetEnvRPC(envID)
	if !ok {
		return
	}
	timeout := 5 * time.Second
	if force {
		timeout = 3 * time.Second
	}
	stopCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_ = vmRPC.Call(stopCtx, autoproto.RPCVMAgentStop, autoproto.RunActionParams{
		EnvID: envID,
		Force: force,
	}, nil)
}

func (p *Plugin) forwardRunState(ctx context.Context, envID string, raw json.RawMessage) (any, error) {
	var notif autoproto.RunStateNotification
	if err := json.Unmarshal(raw, &notif); err == nil {
		notif.EnvID = envID
		run := p.lookupRun(notif.RunID, envID)
		if run != nil {
			run.stateForwardMu.Lock()
			if notif.RunID == "" {
				notif.RunID = run.runID
			}
			switch notif.State {
			case autoproto.RunStateReadyForReview, autoproto.RunStateNeedsHuman:
				run.stopWatchdog()
			case autoproto.RunStateCompleted, autoproto.RunStateFailed, autoproto.RunStateCancelled:
				p.removeRun(run.runID)
				run.close()
			case autoproto.RunStateRunning, autoproto.RunStateVerifying:
				timeoutDur := run.getTimeoutDur(p.defDur)
				rID := run.runID
				eID := envID
				run.setWatchdog(timeoutDur, func() {
					p.handleRunTimeout(rID, eID, timeoutDur)
				})
			}
			run.stateForwardMu.Unlock()
		}
		if b, mErr := json.Marshal(notif); mErr == nil {
			raw = b
		}
	}
	return p.daemon.ForwardToServer(ctx, autoproto.RPCServerRunState, raw)
}

func (p *Plugin) forwardRunEvent(ctx context.Context, envID string, raw json.RawMessage) (any, error) {
	var notif autoproto.RunEventNotification
	if err := json.Unmarshal(raw, &notif); err == nil {
		notif.EnvID = envID
		if notif.RunID == "" {
			if r := p.getRunByEnv(envID); r != nil {
				notif.RunID = r.runID
			}
		}
		if b, mErr := json.Marshal(notif); mErr == nil {
			raw = b
		}
	}
	return p.daemon.ForwardToServer(ctx, autoproto.RPCServerRunEvent, raw)
}

func (p *Plugin) forwardRunArtifact(ctx context.Context, envID string, raw json.RawMessage) (any, error) {
	var params autoproto.ArtifactUploadParams
	if err := json.Unmarshal(raw, &params); err == nil {
		params.EnvID = envID
		if params.RunID == "" {
			if r := p.getRunByEnv(envID); r != nil {
				params.RunID = r.runID
			}
		}
		if b, mErr := json.Marshal(params); mErr == nil {
			raw = b
		}
	}
	return p.daemon.ForwardToServer(ctx, autoproto.RPCServerRunArtifact, raw)
}

func (p *Plugin) handleLLMProxyStream(envID string, hdr protocol.StreamHeader, vmStream io.ReadWriteCloser) {
	// Confine stream strictly to the originating environment so a VM cannot
	// spoof another environment's ID.
	if hdr.EnvID != "" && envID != "" && hdr.EnvID != envID {
		p.logger.Printf("vm llm_proxy stream rejected: env mismatch (%q != %q)", hdr.EnvID, envID)
		_ = vmStream.Close()
		return
	}
	hdr.EnvID = envID

	srvStream, err := p.daemon.OpenServerStream(hdr)
	if err != nil {
		p.logger.Printf("open server llm_proxy stream for env %s failed: %v", envID, err)
		_ = vmStream.Close()
		return
	}
	node.Splice(vmStream, srvStream)
}

func (p *Plugin) handleRunTimeout(runID, envID string, timeout time.Duration) {
	run := p.removeRun(runID)
	if run == nil {
		return
	}
	run.close()

	p.logger.Printf("autonomous run %s on env %s exceeded turn timeout %s; stopping agent", runID, envID, timeout)

	// Stop ONLY the runaway agent process — keep the L1 environment intact for inspection.
	if vmRPC, ok := p.daemon.GetEnvRPC(envID); ok {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = vmRPC.Call(stopCtx, autoproto.RPCVMAgentStop, autoproto.RunActionParams{
			RunID: runID,
			EnvID: envID,
			Force: true,
		}, nil)
		cancel()
	}

	reason := fmt.Sprintf("agent run timeout exceeded (%s)", timeout)
	rawPayload, _ := json.Marshal(map[string]any{"message": reason})
	_ = p.daemon.NotifyServer(autoproto.RPCServerRunEvent, autoproto.RunEventNotification{
		RunID:     runID,
		EnvID:     envID,
		Type:      autoproto.EventError,
		Payload:   rawPayload,
		Timestamp: time.Now().UTC(),
	})

	stateBytes, _ := json.Marshal(autoproto.RunStateNotification{
		RunID:  runID,
		EnvID:  envID,
		State:  autoproto.RunStateFailed,
		Reason: reason,
	})
	notifyCtx, cancel := context.WithTimeout(p.daemon.RunContext(), 10*time.Second)
	defer cancel()
	_, _ = p.daemon.ForwardToServer(notifyCtx, autoproto.RPCServerRunState, stateBytes)
}

func (p *Plugin) getRun(runID string) *activeRun {
	p.mu.Lock()
	r := p.runs[runID]
	p.mu.Unlock()
	return r
}

func (p *Plugin) getRunByEnv(envID string) *activeRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id, ok := p.runByEnv[envID]; ok {
		return p.runs[id]
	}
	return nil
}

func (p *Plugin) lookupRun(runID, envID string) *activeRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	if runID != "" {
		if r, ok := p.runs[runID]; ok {
			return r
		}
	}
	if id, ok := p.runByEnv[envID]; ok {
		return p.runs[id]
	}
	return nil
}

func (p *Plugin) removeRun(runID string) *activeRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.runs[runID]
	delete(p.runs, runID)
	if r != nil && p.runByEnv[r.envID] == runID {
		delete(p.runByEnv, r.envID)
	}
	return r
}

func (p *Plugin) removeRunByEnv(envID string) *activeRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.runByEnv[envID]
	if !ok {
		return nil
	}
	delete(p.runByEnv, envID)
	r := p.runs[id]
	delete(p.runs, id)
	return r
}
