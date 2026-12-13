package vmagent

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
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/google/uuid"
	"github.com/hashicorp/yamux"

	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/vmagent/adapters"
)

const (
	DefaultSockPath     = "/run/litchi/vm-agent.sock"
	DefaultInternalAddr = "127.0.0.1:9101"
	DefaultWorkspace    = "/workspace"

	maxHTTPBodyBytes  = 16 * 1024 * 1024 // 16 MiB (supports screenshot artifacts)
	maxQueuedNotifs   = 256
	maxDiffOutputSize = 4 * 1024 * 1024 // 4 MiB

	serviceLogTailBytes     = 2048 // 2 KiB
	serviceHTTPPollInterval = 1 * time.Second
	serviceHTTPProbeTimeout = 3 * time.Second
	serviceTCPPollInterval  = 500 * time.Millisecond
	serviceTCPProbeTimeout  = 1 * time.Second
)

// Config configures the VM Agent daemon.
type Config struct {
	SockPath      string
	InternalAddr  string
	InternalToken string
	LLMProxyAddr  string
	Workspace     string
	MCPPath       string
	ClaudeBin     string
	CodexBin      string
	OpenCodeBin   string
	AgyBin        string
}

type queuedNotification struct {
	method string
	params any
}

type runningService struct {
	name    string
	cmd     *exec.Cmd
	done    chan struct{}
	logPath string

	exitMu  sync.Mutex
	exitErr error
}

func (rs *runningService) getExitErr() error {
	rs.exitMu.Lock()
	defer rs.exitMu.Unlock()
	return rs.exitErr
}

type serviceStatus struct {
	Name     string
	Port     int
	Preview  bool
	URL      string
	ReadyURL string
	LogPath  string
	Ready    bool
}

// Daemon runs inside a sandbox VM (or local mock sandbox), serving yamux streams
// over a Unix socket and an internal loopback HTTP API for litchi-mcp.
type Daemon struct {
	cfg           Config
	internalToken string

	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{}

	mu              sync.Mutex
	internalURL     string
	sessionID       string
	cliAdapter      string
	defaultBranch   string
	branchName      string
	protectBranches []string
	gitToken        string
	persistent      bool
	env             map[string]string
	claudeAuth      *protocol.ClaudeAuthBundle
	llmProxy        *protocol.LLMProxyRuntimeConfig
	llmRelay        *llmProxyRelay
	adapter         adapters.Adapter
	blueprint       *blueprint.Blueprint
	services        []*runningService
	serviceStates   []serviceStatus
	browserCfg      *persistentBrowserConfig
	takeoverActive  bool
	pendingHuman    map[string]chan string
	lastHumanReqID  string
	agyLoginActive  bool
	agyLoginCancel  context.CancelFunc
	agyLoginDone    chan struct{}
	agentGen        uint64
	lastPrompt      string
	ptys            map[string]*os.File
	activeBridgeWG  sync.WaitGroup
	httpServer      *http.Server
	unixListener    net.Listener

	rpcMu        sync.Mutex
	yamuxSess    *yamux.Session
	rpcConn      *protocol.RPCConn
	queuedNotifs []queuedNotification
}

// New constructs a new VM Agent Daemon with sane defaults.
func New(cfg Config) *Daemon {
	if cfg.SockPath == "" {
		cfg.SockPath = DefaultSockPath
	}
	if cfg.InternalAddr == "" {
		cfg.InternalAddr = DefaultInternalAddr
	}
	if cfg.LLMProxyAddr == "" {
		cfg.LLMProxyAddr = DefaultLLMProxyAddr
	}
	if cfg.Workspace == "" {
		cfg.Workspace = DefaultWorkspace
	}
	token := cfg.InternalToken
	if token == "" {
		token = os.Getenv("LITCHI_INTERNAL_TOKEN")
	}
	if token == "" {
		token = uuid.NewString()
	}

	return &Daemon{
		cfg:           cfg,
		internalToken: token,
		ready:         make(chan struct{}),
		env:           make(map[string]string),
		pendingHuman:  make(map[string]chan string),
		ptys:          make(map[string]*os.File),
	}
}

// Ready returns a channel closed once both the internal HTTP server and Unix socket listener are bound.
func (d *Daemon) Ready() <-chan struct{} {
	return d.ready
}

// InternalURL returns the bound loopback HTTP base URL (e.g. "http://127.0.0.1:9101").
func (d *Daemon) InternalURL() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.internalURL
}

// InternalToken returns the bearer token expected by the internal HTTP API.
func (d *Daemon) InternalToken() string {
	return d.internalToken
}

// LLMProxyAddr returns the bound loopback address of the LLM proxy relay if started.
func (d *Daemon) LLMProxyAddr() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.llmRelay == nil {
		return ""
	}
	return d.llmRelay.Addr()
}

// Run starts the loopback HTTP server and Unix socket yamux listener, blocking until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	d.ctx, d.cancel = context.WithCancel(ctx)
	defer d.cancel()

	if err := os.MkdirAll(d.cfg.Workspace, 0o755); err != nil {
		return fmt.Errorf("ensure workspace %q: %w", d.cfg.Workspace, err)
	}

	// 1. Start internal loopback HTTP server.
	httpLn, err := net.Listen("tcp", d.cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("listen internal http %q: %w", d.cfg.InternalAddr, err)
	}
	d.mu.Lock()
	d.internalURL = "http://" + httpLn.Addr().String()
	httpSrv := &http.Server{
		Handler:           d.internalHTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // Required: /internal/human-request long-polls until operator replies.
	}
	d.httpServer = httpSrv
	d.mu.Unlock()

	httpErrCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			httpErrCh <- err
		}
		close(httpErrCh)
	}()

	// 2. Start Unix socket listener for bridge connections.
	if err := os.MkdirAll(filepath.Dir(d.cfg.SockPath), 0o755); err != nil {
		_ = httpSrv.Close()
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	_ = os.Remove(d.cfg.SockPath)

	unixLn, err := net.Listen("unix", d.cfg.SockPath)
	if err != nil {
		_ = httpSrv.Close()
		return fmt.Errorf("listen unix %q: %w", d.cfg.SockPath, err)
	}
	_ = os.Chmod(d.cfg.SockPath, 0o660)

	d.mu.Lock()
	d.unixListener = unixLn
	d.mu.Unlock()

	close(d.ready)

	acceptErrCh := make(chan error, 1)
	go func() {
		for {
			conn, err := unixLn.Accept()
			if err != nil {
				if d.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					close(acceptErrCh)
					return
				}
				acceptErrCh <- err
				close(acceptErrCh)
				return
			}
			d.activeBridgeWG.Add(1)
			go func(c net.Conn) {
				defer d.activeBridgeWG.Done()
				d.handleBridgeConn(d.ctx, c)
			}(conn)
		}
	}()

	var runErr error
	select {
	case <-d.ctx.Done():
	case err := <-httpErrCh:
		if err != nil {
			runErr = err
		}
	case err := <-acceptErrCh:
		if err != nil {
			runErr = err
		}
	}

	d.shutdown()
	return runErr
}

func (d *Daemon) shutdown() {
	d.cancel()

	d.mu.Lock()
	d.agentGen++
	unixLn := d.unixListener
	httpSrv := d.httpServer
	relay := d.llmRelay
	d.llmRelay = nil
	d.mu.Unlock()

	if relay != nil {
		_ = relay.Close()
	}
	if unixLn != nil {
		_ = unixLn.Close()
	}
	_ = os.Remove(d.cfg.SockPath)

	d.cancelAgyLogin()
	d.cancelAllPendingHuman()

	if httpSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	d.stopAgentAndServices(stopCtx)
	cancel()

	d.closeAllPTYs()

	d.rpcMu.Lock()
	if d.rpcConn != nil {
		_ = d.rpcConn.Close()
		d.rpcConn = nil
	}
	d.yamuxSess = nil
	d.rpcMu.Unlock()

	d.activeBridgeWG.Wait()
}

func (d *Daemon) handleBridgeConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	sess, err := yamux.Server(conn, protocol.YamuxConfig())
	if err != nil {
		return
	}

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = sess.Close()
		case <-stopWatch:
		}
	}()

	var streamWG sync.WaitGroup
	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			break
		}
		streamWG.Add(1)
		go func(s *yamux.Stream) {
			defer streamWG.Done()
			d.handleStream(ctx, sess, s)
		}(stream)
	}

	close(stopWatch)
	_ = sess.Close()
	streamWG.Wait()
}

func (d *Daemon) handleStream(ctx context.Context, sess *yamux.Session, stream *yamux.Stream) {
	hdr, err := protocol.ReadStreamHeader(stream)
	if err != nil {
		_ = stream.Close()
		return
	}

	switch hdr.Kind {
	case protocol.StreamRPC:
		d.handleRPCStream(sess, stream)
	case protocol.StreamPTY:
		d.handlePTYStream(ctx, stream, hdr)
	case protocol.StreamTCPDial:
		d.handleTCPDialStream(ctx, stream, hdr)
	default:
		_ = stream.Close()
	}
}

func (d *Daemon) handleRPCStream(sess *yamux.Session, stream *yamux.Stream) {
	rpc := protocol.NewRPCConn(stream)
	d.registerRPCHandlers(rpc)
	d.attachRPCConn(sess, rpc)
	defer d.detachRPCConn(sess, rpc)

	_ = rpc.Serve()
}

func (d *Daemon) attachRPCConn(sess *yamux.Session, rpc *protocol.RPCConn) {
	d.rpcMu.Lock()
	old := d.rpcConn
	d.rpcConn = rpc
	d.yamuxSess = sess
	queued := d.queuedNotifs
	d.queuedNotifs = nil
	d.rpcMu.Unlock()

	if old != nil && old != rpc {
		_ = old.Close()
	}

	if len(queued) > 0 {
		go func() {
			for _, item := range queued {
				if err := rpc.Notify(item.method, item.params); err != nil {
					d.enqueueNotification(item.method, item.params)
					return
				}
			}
		}()
	}
}

func (d *Daemon) detachRPCConn(sess *yamux.Session, rpc *protocol.RPCConn) {
	d.rpcMu.Lock()
	if d.rpcConn == rpc {
		d.rpcConn = nil
	}
	if d.yamuxSess == sess {
		d.yamuxSess = nil
	}
	d.rpcMu.Unlock()
	_ = rpc.Close()
}

func (d *Daemon) openUpstreamStream(ctx context.Context, hdr protocol.StreamHeader) (*yamux.Stream, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.rpcMu.Lock()
		sess := d.yamuxSess
		d.rpcMu.Unlock()

		if sess != nil {
			stream, err := sess.OpenStream()
			if err == nil {
				if wErr := protocol.WriteStreamHeader(stream, hdr); wErr != nil {
					_ = stream.Close()
					return nil, wErr
				}
				return stream, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, errors.New("no active upstream yamux bridge session")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (d *Daemon) enqueueNotification(method string, params any) {
	d.rpcMu.Lock()
	defer d.rpcMu.Unlock()
	if len(d.queuedNotifs) >= maxQueuedNotifs {
		d.queuedNotifs = d.queuedNotifs[1:]
	}
	d.queuedNotifs = append(d.queuedNotifs, queuedNotification{method: method, params: params})
}

func (d *Daemon) notifyUpstream(method string, params any) {
	d.rpcMu.Lock()
	rpc := d.rpcConn
	d.rpcMu.Unlock()

	if rpc == nil {
		d.enqueueNotification(method, params)
		return
	}
	if err := rpc.Notify(method, params); err != nil {
		d.enqueueNotification(method, params)
	}
}

func (d *Daemon) callUpstream(ctx context.Context, method string, params any, out any) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.rpcMu.Lock()
		rpc := d.rpcConn
		d.rpcMu.Unlock()

		if rpc != nil {
			return rpc.Call(ctx, method, params, out)
		}
		if time.Now().After(deadline) {
			return errors.New("no active upstream RPC bridge connection")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (d *Daemon) emitEvent(eventType protocol.EventType, payload any) {
	var raw json.RawMessage
	if payload == nil {
		raw = json.RawMessage("{}")
	} else if r, ok := payload.(json.RawMessage); ok {
		raw = r
	} else {
		b, err := json.Marshal(payload)
		if err != nil {
			raw = json.RawMessage("{}")
		} else {
			raw = b
		}
	}

	d.notifyUpstream("server.session.event", protocol.SessionEventNotification{
		SessionID: d.getSessionID(),
		Type:      eventType,
		Payload:   raw,
		Timestamp: time.Now().UTC(),
	})
}

func (d *Daemon) emitState(state protocol.SessionState, reason, pendingHumanReqID string, takeover *bool) {
	d.notifyUpstream("server.session.state", protocol.SessionStateNotification{
		SessionID:             d.getSessionID(),
		State:                 state,
		Reason:                reason,
		PendingHumanRequestID: pendingHumanReqID,
		TakeoverActive:        takeover,
	})
}

// emitStateSync sends a state transition synchronously via RPC Call so upstream
// commits the transition before subsequent agent actions can emit newer states.
// Falls back to buffered notification if the bridge is temporarily disconnected.
func (d *Daemon) emitStateSync(ctx context.Context, state protocol.SessionState, reason, pendingHumanReqID string, takeover *bool) {
	notif := protocol.SessionStateNotification{
		SessionID:             d.getSessionID(),
		State:                 state,
		Reason:                reason,
		PendingHumanRequestID: pendingHumanReqID,
		TakeoverActive:        takeover,
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := d.callUpstream(callCtx, "server.session.state", notif, nil); err != nil {
		d.notifyUpstream("server.session.state", notif)
	}
}

func (d *Daemon) getSessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessionID
}

func (d *Daemon) registerRPCHandlers(rpc *protocol.RPCConn) {
	rpc.Handle("vm.health", d.rpcHealth)
	rpc.Handle("vm.setup", d.rpcSetup)
	rpc.Handle("vm.resume", d.rpcResume)
	rpc.Handle("vm.snapshot.build_steps", d.rpcSnapshotBuildSteps)
	rpc.Handle("vm.agent.start", d.rpcAgentStart)
	rpc.Handle("vm.agent.send_message", d.rpcAgentSendMessage)
	rpc.Handle("vm.agent.human_reply", d.rpcAgentHumanReply)
	rpc.Handle("vm.agent.takeover", d.rpcAgentTakeover)
	rpc.Handle("vm.agent.stop", d.rpcAgentStop)
	rpc.Handle("vm.git.diff", d.rpcGitDiff)
	rpc.Handle("vm.git.push", d.rpcGitPush)
	rpc.Handle("vm.pty.resize", d.rpcPTYResize)
}

func (d *Daemon) rpcHealth(_ context.Context, _ json.RawMessage) (any, error) {
	return protocol.VMHealthResult{
		OK:        true,
		SessionID: d.getSessionID(),
		Workspace: d.cfg.Workspace,
	}, nil
}

func (d *Daemon) rpcSetup(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.VMSetupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.setup params: %w", err)
		}
	}

	d.mu.Lock()
	if params.SessionID != "" {
		d.sessionID = params.SessionID
	}
	if params.DefaultBranch != "" {
		d.defaultBranch = params.DefaultBranch
	}
	if params.BranchName != "" {
		d.branchName = params.BranchName
	}
	if len(params.ProtectBranches) > 0 {
		d.protectBranches = append([]string(nil), params.ProtectBranches...)
	}
	if params.GitToken != "" {
		d.gitToken = params.GitToken
	}
	d.persistent = params.Persistent
	d.env = make(map[string]string, len(params.Env))
	for k, v := range params.Env {
		d.env[k] = v
	}
	if params.ClaudeAuth != nil {
		authCopy := *params.ClaudeAuth
		d.claudeAuth = &authCopy
	}
	if params.LLMProxy != nil {
		lpCopy := *params.LLMProxy
		d.llmProxy = &lpCopy
	}
	protected := d.protectedBranchesLocked(nil)
	gitToken := d.gitToken
	d.mu.Unlock()

	if err := os.MkdirAll(d.cfg.Workspace, 0o755); err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}

	// Start zero-host-exposure LLM proxy loopback relay when enabled.
	if params.LLMProxy != nil && params.LLMProxy.Enabled {
		if err := d.ensureLLMProxyRelay(); err != nil {
			return nil, err
		}
	}

	// Write runtime-only OAuth credentials if supplied (never logged).
	if params.ClaudeAuth != nil && params.ClaudeAuth.Mode == "oauth_copy" {
		if err := writeRuntimeClaudeAuth(params.ClaudeAuth); err != nil {
			return nil, fmt.Errorf("write runtime claude auth: %w", err)
		}
	}

	// Clone repo and checkout working branch if RepoURL is specified, or checkout
	// the working branch on a pre-cloned Golden Snapshot workspace.
	if strings.TrimSpace(params.RepoURL) != "" {
		if err := d.setupGitRepo(ctx, params.RepoURL, params.DefaultBranch, params.BranchName, gitToken); err != nil {
			return nil, err
		}
	} else if strings.TrimSpace(params.BranchName) != "" {
		if _, err := os.Stat(filepath.Join(d.cfg.Workspace, ".git")); err == nil {
			if out, err := d.runGit(ctx, "checkout", "-B", params.BranchName); err != nil {
				return nil, fmt.Errorf("git checkout -B %q failed: %w (%s)", params.BranchName, err, strings.TrimSpace(out))
			}
		}
	}

	// Install git pre-push guardrail hook whenever workspace is a git repository.
	if err := InstallPrePushHook(d.cfg.Workspace, protected); err != nil {
		return nil, fmt.Errorf("install git pre-push hook: %w", err)
	}

	// Parse blueprint from inline override or workspace litchi.yaml.
	bp, err := d.loadBlueprint(params.BlueprintYAML)
	if err != nil {
		return nil, err
	}
	bpCopy := bp
	d.mu.Lock()
	d.blueprint = &bpCopy
	d.mu.Unlock()

	// Run blueprint start commands sequentially.
	for _, cmdStr := range bp.Start.Commands {
		if strings.TrimSpace(cmdStr) == "" {
			continue
		}
		d.emitEvent(protocol.EventLog, map[string]any{
			"source":  "vm.setup",
			"command": cmdStr,
		})
		out, err := d.runShellCommand(ctx, cmdStr)
		if len(out) > 0 {
			d.emitEvent(protocol.EventLog, map[string]any{
				"source": "vm.setup",
				"text":   adapters.SanitizeString(string(out)),
			})
		}
		if err != nil {
			return nil, fmt.Errorf("start command %q failed: %w (%s)", cmdStr, err, strings.TrimSpace(string(out)))
		}
	}

	// Start blueprint services and block until every service passes its readiness gate.
	if err := d.startAndWaitServices(ctx, bp); err != nil {
		return nil, err
	}

	d.ensurePersistentBrowserAndOpenURL(ctx, d.firstReadyServiceURL())

	return map[string]any{"ok": true}, nil
}

func (d *Daemon) rpcResume(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.SessionResumeParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.resume params: %w", err)
		}
	}

	d.mu.Lock()
	if params.SessionID != "" {
		d.sessionID = params.SessionID
	}
	if params.CLIAdapter != "" {
		d.cliAdapter = params.CLIAdapter
	}
	if len(params.RuntimeEnv) > 0 {
		if d.env == nil {
			d.env = make(map[string]string, len(params.RuntimeEnv))
		}
		for k, v := range params.RuntimeEnv {
			d.env[k] = v
		}
	}
	if params.ClaudeAuth != nil {
		authCopy := *params.ClaudeAuth
		d.claudeAuth = &authCopy
	}
	if params.GitToken != "" {
		d.gitToken = params.GitToken
	}
	if len(params.ProtectBranches) > 0 {
		d.protectBranches = append([]string(nil), params.ProtectBranches...)
	}
	if params.LLMProxy != nil {
		lpCopy := *params.LLMProxy
		if lpCopy.Token == "" && params.LLMProxyToken != "" {
			lpCopy.Token = params.LLMProxyToken
		}
		d.llmProxy = &lpCopy
	} else if params.LLMProxyToken != "" {
		if d.llmProxy == nil {
			d.llmProxy = &protocol.LLMProxyRuntimeConfig{Enabled: true, Token: params.LLMProxyToken}
		} else {
			d.llmProxy.Enabled = true
			d.llmProxy.Token = params.LLMProxyToken
		}
	}
	llmEnabled := d.llmProxy != nil && d.llmProxy.Enabled
	protected := d.protectedBranchesLocked(nil)
	d.mu.Unlock()

	if llmEnabled {
		if err := d.ensureLLMProxyRelay(); err != nil {
			return nil, err
		}
	}
	if params.ClaudeAuth != nil && params.ClaudeAuth.Mode == "oauth_copy" {
		if err := writeRuntimeClaudeAuth(params.ClaudeAuth); err != nil {
			return nil, fmt.Errorf("write runtime claude auth: %w", err)
		}
	}
	if err := InstallPrePushHook(d.cfg.Workspace, protected); err != nil {
		return nil, fmt.Errorf("install git pre-push hook: %w", err)
	}

	// Auto-heal environment on resume: reload blueprint, run resume.commands,
	// and restart services waiting for full readiness before returning.
	bp, err := d.loadBlueprintForResume(params.BlueprintYAML)
	if err != nil {
		return nil, err
	}
	bpCopy := bp
	d.mu.Lock()
	d.blueprint = &bpCopy
	d.mu.Unlock()

	for _, cmdStr := range bp.Resume.Commands {
		if strings.TrimSpace(cmdStr) == "" {
			continue
		}
		d.emitEvent(protocol.EventLog, map[string]any{
			"source":  "vm.resume",
			"command": cmdStr,
		})
		out, err := d.runShellCommand(ctx, cmdStr)
		if len(out) > 0 {
			d.emitEvent(protocol.EventLog, map[string]any{
				"source": "vm.resume",
				"text":   adapters.SanitizeString(string(out)),
			})
		}
		if err != nil {
			return nil, fmt.Errorf("resume command %q failed: %w (%s)", cmdStr, err, strings.TrimSpace(string(out)))
		}
	}

	if err := d.startAndWaitServices(ctx, bp); err != nil {
		return nil, err
	}

	d.ensurePersistentBrowserAndOpenURL(ctx, d.firstReadyServiceURL())

	return map[string]any{"ok": true}, nil
}

// rpcSnapshotBuildSteps runs blueprint build.packages and build.commands inside
// a template instance with zero runtime secrets so Golden Snapshots remain clean.
// Optional params.GitToken is transient, memory-only, passed strictly to
// setupGitRepo for ephemeral GIT_ASKPASS clone/fetch, and never exposed to
// build.commands or persisted to disk.
func (d *Daemon) rpcSnapshotBuildSteps(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.VMSnapshotBuildStepsParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.snapshot.build_steps params: %w", err)
		}
	}

	if err := os.MkdirAll(d.cfg.Workspace, 0o755); err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}

	if strings.TrimSpace(params.RepoURL) != "" {
		if err := d.setupGitRepo(ctx, params.RepoURL, params.DefaultBranch, "", params.GitToken); err != nil {
			return nil, err
		}
	}

	bp, err := d.loadBlueprint(params.BlueprintYAML)
	if err != nil {
		return nil, err
	}

	// Install build.packages when apt-get is available inside Linux VMs.
	if len(bp.Build.Packages) > 0 {
		var pkgs []string
		for _, pkg := range bp.Build.Packages {
			pkg = strings.TrimSpace(pkg)
			if pkg == "" {
				continue
			}
			if !isSafePackageName(pkg) {
				return nil, fmt.Errorf("invalid package name %q in blueprint build.packages", pkg)
			}
			pkgs = append(pkgs, pkg)
		}
		if len(pkgs) > 0 {
			if aptPath, lookErr := exec.LookPath("apt-get"); lookErr == nil && aptPath != "" {
				var installCmd *exec.Cmd
				if os.Geteuid() == 0 {
					args := append([]string{"install", "-y", "--no-install-recommends"}, pkgs...)
					upd := exec.CommandContext(ctx, "apt-get", "update", "-qq")
					upd.Env = append(cleanSnapshotBuildEnv(os.Environ()), "DEBIAN_FRONTEND=noninteractive")
					_, _ = upd.CombinedOutput()
					installCmd = exec.CommandContext(ctx, "apt-get", args...)
				} else if sudoPath, sErr := exec.LookPath("sudo"); sErr == nil && sudoPath != "" {
					upd := exec.CommandContext(ctx, "sudo", "-n", "apt-get", "update", "-qq")
					upd.Env = append(cleanSnapshotBuildEnv(os.Environ()), "DEBIAN_FRONTEND=noninteractive")
					_, _ = upd.CombinedOutput()
					args := append([]string{"-n", "apt-get", "install", "-y", "--no-install-recommends"}, pkgs...)
					installCmd = exec.CommandContext(ctx, "sudo", args...)
				}
				if installCmd != nil {
					installCmd.Env = append(cleanSnapshotBuildEnv(os.Environ()), "DEBIAN_FRONTEND=noninteractive")
					if out, iErr := installCmd.CombinedOutput(); iErr != nil {
						return nil, fmt.Errorf("install build packages failed: %w (%s)", iErr, strings.TrimSpace(string(out)))
					}
				}
			}
		}
	}

	// Run build.commands with clean non-secret environment (never expose GitToken or Vault secrets).
	cleanEnv := cleanSnapshotBuildEnv(os.Environ())
	for _, cmdStr := range bp.Build.Commands {
		if strings.TrimSpace(cmdStr) == "" {
			continue
		}
		d.emitEvent(protocol.EventLog, map[string]any{
			"source":  "vm.snapshot.build_steps",
			"command": cmdStr,
		})
		cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
		cmd.Dir = d.cfg.Workspace
		cmd.Env = cleanEnv
		out, err := cmd.CombinedOutput()
		sanitizedOut := redactGitToken(string(out), params.GitToken)
		if len(sanitizedOut) > 0 {
			d.emitEvent(protocol.EventLog, map[string]any{
				"source": "vm.snapshot.build_steps",
				"text":   adapters.SanitizeString(sanitizedOut),
			})
		}
		if err != nil {
			return nil, fmt.Errorf("build command %q failed: %w (%s)", cmdStr, err, strings.TrimSpace(sanitizedOut))
		}
	}

	// Security hygiene: ensure zero runtime auth files or persisted git
	// credentials remain before snapshotting.
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		_ = os.Remove(filepath.Join(home, ".claude", ".credentials.json"))
		_ = os.Remove(filepath.Join(home, ".claude.json"))
		_ = os.RemoveAll(filepath.Join(home, ".gemini"))
		_ = os.RemoveAll(filepath.Join(home, ".config", "antigravity"))
		_ = os.RemoveAll(filepath.Join(home, ".config", "gcloud"))
	}
	if err := verifyCleanGitCredentials(d.cfg.Workspace, home, params.GitToken); err != nil {
		return nil, err
	}

	var baseSHA string
	if _, err := os.Stat(filepath.Join(d.cfg.Workspace, ".git")); err == nil {
		if out, err := d.runGit(ctx, "rev-parse", "HEAD"); err == nil {
			baseSHA = strings.TrimSpace(out)
		}
	}

	return protocol.VMSnapshotBuildStepsResult{
		BaseCommitSHA: baseSHA,
	}, nil
}

func cleanSnapshotBuildEnv(env []string) []string {
	return filterEnvKeys(env,
		"GIT_ASKPASS",
		"SSH_ASKPASS",
		"LITCHI_GIT_ASKPASS_TOKEN",
		"GITHUB_TOKEN",
		"GIT_TOKEN",
		"GH_TOKEN",
		"ANTHROPIC_API_KEY",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"GOOGLE_APPLICATION_CREDENTIALS_JSON",
		"AGY_ADC_AUTH",
		"LITCHI_INTERNAL_TOKEN",
	)
}

func (d *Daemon) ensureLLMProxyRelay() error {
	d.mu.Lock()
	existing := d.llmRelay
	d.mu.Unlock()
	if existing != nil {
		return nil
	}

	relay, err := startLLMProxyRelay(d.ctx, d, d.cfg.LLMProxyAddr)
	if err != nil {
		return err
	}

	d.mu.Lock()
	if d.llmRelay != nil {
		d.mu.Unlock()
		_ = relay.Close()
		return nil
	}
	d.llmRelay = relay
	d.mu.Unlock()
	return nil
}

func (d *Daemon) protectedBranchesLocked(extra []string) []string {
	var all []string
	if d.defaultBranch != "" {
		all = append(all, d.defaultBranch)
	}
	all = append(all, d.protectBranches...)
	all = append(all, extra...)
	return NormalizeProtectedBranches(all)
}

func isSafePackageName(pkg string) bool {
	if pkg == "" || strings.HasPrefix(pkg, "-") {
		return false
	}
	for _, r := range pkg {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '+' || r == '-' || r == '_' || r == ':' {
			continue
		}
		return false
	}
	return true
}

func (d *Daemon) snapshotAgentRuntimeLocked() (sessionID, internalURL string, envCopy map[string]string, authCopy *protocol.ClaudeAuthBundle) {
	sessionID = d.sessionID
	internalURL = d.internalURL
	envCopy = make(map[string]string, len(d.env))
	for k, v := range d.env {
		envCopy[k] = v
	}
	if d.claudeAuth != nil {
		cp := *d.claudeAuth
		authCopy = &cp
	}
	if d.llmProxy != nil && d.llmProxy.Enabled && d.llmRelay != nil {
		envCopy["ANTHROPIC_BASE_URL"] = d.llmRelay.AnthropicBaseURL()
		envCopy["OPENAI_BASE_URL"] = d.llmRelay.OpenAIBaseURL()
		envCopy["GOOGLE_GEMINI_BASE_URL"] = d.llmRelay.GeminiBaseURL()
		if d.llmProxy.Token != "" {
			envCopy["ANTHROPIC_API_KEY"] = d.llmProxy.Token
			envCopy["OPENAI_API_KEY"] = d.llmProxy.Token
			envCopy["GEMINI_API_KEY"] = d.llmProxy.Token
		}
		// Never let raw host API key override the ephemeral LLM proxy token.
		if authCopy != nil {
			authCopy.APIKey = ""
		}
	}
	return sessionID, internalURL, envCopy, authCopy
}

func (d *Daemon) newAgyStartConfig(sessionID, internalURL, prompt string, envCopy map[string]string, authCopy *protocol.ClaudeAuthBundle) adapters.StartConfig {
	return adapters.StartConfig{
		SessionID:         sessionID,
		Workspace:         d.cfg.Workspace,
		Prompt:            prompt,
		ClaudeBin:         d.cfg.ClaudeBin,
		CodexBin:          d.cfg.CodexBin,
		OpenCodeBin:       d.cfg.OpenCodeBin,
		AgyBin:            d.cfg.AgyBin,
		MCPPath:           d.cfg.MCPPath,
		InternalURL:       internalURL,
		InternalToken:     d.internalToken,
		Env:               envCopy,
		Auth:              authCopy,
		EnvironmentPrompt: d.buildEnvironmentPrompt(),
	}
}

func (d *Daemon) startAgyAdapter(ctx context.Context, gen uint64, startCfg adapters.StartConfig) (adapters.Adapter, error) {
	adapter := adapters.NewAgyAdapter()
	cb := adapters.Callbacks{
		OnEvent: func(eventType protocol.EventType, payload any) {
			d.emitEvent(eventType, payload)
		},
		OnState: func(state protocol.SessionState, reason string) {
			d.emitState(state, reason, "", nil)
		},
		OnAuthRequired: func(reason string) {
			d.handleAgyAuthRequired(gen, adapter, reason)
		},
	}
	if err := adapter.Start(ctx, startCfg, cb); err != nil {
		return nil, err
	}
	return adapter, nil
}

func (d *Daemon) rpcAgentStart(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.VMAgentStartParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.start params: %w", err)
	}

	d.cancelAgyLogin()

	d.mu.Lock()
	d.agentGen++
	gen := d.agentGen
	if params.SessionID != "" {
		d.sessionID = params.SessionID
	}
	if params.CLIAdapter != "" {
		d.cliAdapter = params.CLIAdapter
	}
	d.lastPrompt = params.Prompt
	prevAdapter := d.adapter
	d.adapter = nil
	sessionID, internalURL, envCopy, authCopy := d.snapshotAgentRuntimeLocked()
	d.mu.Unlock()

	if prevAdapter != nil {
		_ = prevAdapter.Stop(ctx)
	}

	if isAgyCLIAdapter(params.CLIAdapter) {
		agyEnvMap, agyEnvList := buildAgyLoginEnv(envCopy)
		startCfg := d.newAgyStartConfig(sessionID, internalURL, params.Prompt, envCopy, authCopy)

		if !agyHasDirectAuth(agyEnvMap) {
			if statusErr := d.checkAgyLoginStatus(ctx, agyEnvList); statusErr != nil {
				spec := agyLoginFlowSpec{
					gen:        gen,
					startCfg:   startCfg,
					agyEnvList: agyEnvList,
				}
				if err := d.startAgyLoginFlow(ctx, spec); err != nil {
					if !errors.Is(err, context.Canceled) {
						d.emitEvent(protocol.EventError, map[string]any{"message": err.Error()})
						d.emitState(protocol.StateFailed, err.Error(), "", nil)
					}
					return nil, err
				}
				return map[string]any{"ok": true}, nil
			}
		}

		d.emitStateSync(ctx, protocol.StateRunning, "agent starting", "", nil)
		adapter, err := d.startAgyAdapter(ctx, gen, startCfg)
		if err != nil {
			d.emitEvent(protocol.EventError, map[string]any{"message": err.Error()})
			d.emitState(protocol.StateFailed, err.Error(), "", nil)
			return nil, err
		}

		adapterDone := false
		select {
		case <-adapter.Done():
			adapterDone = true
		default:
		}

		d.mu.Lock()
		superseded := d.agentGen != gen
		if !superseded && !d.agyLoginActive && !adapterDone {
			d.adapter = adapter
		}
		d.mu.Unlock()

		if superseded {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = adapter.Stop(stopCtx)
			cancel()
		}
		return map[string]any{"ok": true}, nil
	}

	var adapter adapters.Adapter
	switch strings.ToLower(strings.TrimSpace(params.CLIAdapter)) {
	case "", "claude-code", "claude":
		adapter = adapters.NewClaudeAdapter()
	case "codex":
		adapter = adapters.NewCodexAdapter()
	case "opencode":
		adapter = adapters.NewOpenCodeAdapter()
	default:
		return nil, fmt.Errorf("unsupported cli_adapter %q", params.CLIAdapter)
	}

	d.emitStateSync(ctx, protocol.StateRunning, "agent starting", "", nil)

	envPrompt := d.buildEnvironmentPrompt()

	startCfg := adapters.StartConfig{
		SessionID:         sessionID,
		Workspace:         d.cfg.Workspace,
		Prompt:            params.Prompt,
		ClaudeBin:         d.cfg.ClaudeBin,
		CodexBin:          d.cfg.CodexBin,
		OpenCodeBin:       d.cfg.OpenCodeBin,
		AgyBin:            d.cfg.AgyBin,
		MCPPath:           d.cfg.MCPPath,
		InternalURL:       internalURL,
		InternalToken:     d.internalToken,
		Env:               envCopy,
		Auth:              authCopy,
		EnvironmentPrompt: envPrompt,
	}
	cb := adapters.Callbacks{
		OnEvent: func(eventType protocol.EventType, payload any) {
			d.emitEvent(eventType, payload)
		},
		OnState: func(state protocol.SessionState, reason string) {
			d.emitState(state, reason, "", nil)
		},
	}

	if err := adapter.Start(ctx, startCfg, cb); err != nil {
		d.emitEvent(protocol.EventError, map[string]any{"message": err.Error()})
		d.emitState(protocol.StateFailed, err.Error(), "", nil)
		return nil, err
	}

	d.mu.Lock()
	d.adapter = adapter
	d.mu.Unlock()

	return map[string]any{"ok": true}, nil
}

func (d *Daemon) rpcAgentSendMessage(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.SessionMessageParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.send_message params: %w", err)
	}

	d.mu.Lock()
	if d.agyLoginActive {
		d.mu.Unlock()
		return nil, errors.New("google antigravity login is in progress; reply to the pending login request with the authorization code, 'retry', or 'cancel'")
	}
	adapter := d.adapter
	cliAdapter := d.cliAdapter
	sessionID := d.sessionID
	d.lastPrompt = params.Message
	d.mu.Unlock()

	adapterExited := false
	if adapter != nil {
		select {
		case <-adapter.Done():
			adapterExited = true
		default:
		}
	}
	if adapter == nil || adapterExited {
		if sessionID == "" {
			sessionID = params.SessionID
		}
		startRaw, err := json.Marshal(protocol.VMAgentStartParams{
			SessionID:  sessionID,
			CLIAdapter: cliAdapter,
			Prompt:     params.Message,
		})
		if err != nil {
			return nil, err
		}
		return d.rpcAgentStart(ctx, startRaw)
	}

	d.emitStateSync(ctx, protocol.StateRunning, "processing follow-up message", "", nil)
	if err := adapter.SendMessage(ctx, params.Message); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (d *Daemon) rpcAgentHumanReply(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.SessionHumanReplyParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.human_reply params: %w", err)
	}

	d.mu.Lock()
	reqID := strings.TrimSpace(params.RequestID)
	if reqID == "" {
		reqID = d.lastHumanReqID
	}
	ch, ok := d.pendingHuman[reqID]
	if !ok && len(d.pendingHuman) == 1 {
		for id, pendingCh := range d.pendingHuman {
			reqID = id
			ch = pendingCh
			ok = true
			break
		}
	}
	if ok {
		delete(d.pendingHuman, reqID)
		if d.lastHumanReqID == reqID {
			d.lastHumanReqID = ""
		}
	}
	d.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("no pending human request matching %q", params.RequestID)
	}

	// Commit running state upstream BEFORE unblocking the agent so a fast
	// completion (ready_for_review) can never race ahead of "human replied".
	d.emitStateSync(ctx, protocol.StateRunning, "human replied", "", nil)

	ch <- params.Reply
	close(ch)

	return map[string]any{"ok": true, "request_id": reqID}, nil
}

func (d *Daemon) rpcAgentTakeover(_ context.Context, raw json.RawMessage) (any, error) {
	var params protocol.SessionTakeoverParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.agent.takeover params: %w", err)
	}

	d.mu.Lock()
	d.takeoverActive = params.Active
	d.mu.Unlock()

	return map[string]any{"ok": true, "active": params.Active}, nil
}

func (d *Daemon) rpcAgentStop(ctx context.Context, _ json.RawMessage) (any, error) {
	d.mu.Lock()
	d.agentGen++
	d.mu.Unlock()

	d.cancelAgyLogin()
	d.cancelAllPendingHuman()
	d.stopAgentAndServices(ctx)
	return map[string]any{"ok": true}, nil
}

func (d *Daemon) rpcGitDiff(ctx context.Context, _ json.RawMessage) (any, error) {
	res := protocol.SessionDiffResult{
		ChangedFiles: []string{},
	}

	if _, err := os.Stat(filepath.Join(d.cfg.Workspace, ".git")); err != nil {
		return res, nil
	}

	if branchOut, err := d.runGit(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		res.Branch = strings.TrimSpace(branchOut)
	}

	diffOut, err := d.runGit(ctx, "diff", "HEAD")
	if err != nil {
		diffOut, _ = d.runGit(ctx, "diff")
	}
	if len(diffOut) > maxDiffOutputSize {
		diffOut = diffOut[:maxDiffOutputSize] + "\n... [diff truncated]\n"
	}
	res.Diff = diffOut

	fileSet := make(map[string]struct{})
	namesOut, err := d.runGit(ctx, "diff", "--name-only", "HEAD")
	if err != nil {
		namesOut, _ = d.runGit(ctx, "diff", "--name-only")
	}
	for _, line := range strings.Split(namesOut, "\n") {
		if f := strings.TrimSpace(line); f != "" {
			fileSet[f] = struct{}{}
		}
	}
	if untrackedOut, err := d.runGit(ctx, "ls-files", "--others", "--exclude-standard"); err == nil {
		for _, line := range strings.Split(untrackedOut, "\n") {
			if f := strings.TrimSpace(line); f != "" {
				fileSet[f] = struct{}{}
			}
		}
	}

	files := make([]string, 0, len(fileSet))
	for f := range fileSet {
		files = append(files, f)
	}
	sort.Strings(files)
	res.ChangedFiles = files
	return res, nil
}

func (d *Daemon) rpcGitPush(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.SessionPushParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.git.push params: %w", err)
		}
	}

	d.mu.Lock()
	token := params.GitToken
	if token == "" {
		token = d.gitToken
	}
	remoteBranch := params.RemoteBranch
	if remoteBranch == "" {
		remoteBranch = d.branchName
	}
	protected := d.protectedBranchesLocked(params.ProtectBranches)
	d.mu.Unlock()

	out, err := SafeGitPush(ctx, d.cfg.Workspace, GitPushOptions{
		RemoteBranch:      remoteBranch,
		CommitMessage:     params.CommitMessage,
		GitToken:          token,
		ProtectedBranches: protected,
		BaseEnv:           d.mergedProcessEnv(),
	})
	if err != nil {
		return nil, err
	}
	return protocol.SessionPushResult{
		Branch:    out.Branch,
		CommitSHA: out.CommitSHA,
		Pushed:    out.Pushed,
	}, nil
}

func (d *Daemon) rpcPTYResize(_ context.Context, raw json.RawMessage) (any, error) {
	var params protocol.PTYResizeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid vm.pty.resize params: %w", err)
	}
	if params.Cols == 0 || params.Rows == 0 {
		return nil, errors.New("cols and rows must be > 0")
	}
	ws := &pty.Winsize{Cols: params.Cols, Rows: params.Rows}

	d.mu.Lock()
	var targets []*os.File
	if params.PTYID != "" {
		if f, ok := d.ptys[params.PTYID]; ok {
			targets = append(targets, f)
		}
	} else {
		for _, f := range d.ptys {
			targets = append(targets, f)
		}
	}
	d.mu.Unlock()

	for _, f := range targets {
		_ = pty.Setsize(f, ws)
	}
	return map[string]any{"ok": true, "resized": len(targets)}, nil
}

func (d *Daemon) handlePTYStream(ctx context.Context, stream *yamux.Stream, hdr protocol.StreamHeader) {
	defer stream.Close()

	command := hdr.Command
	if len(command) == 0 {
		shell := "/bin/bash"
		if _, err := os.Stat(shell); err != nil {
			shell = "/bin/sh"
		}
		command = []string{shell}
	}

	cols := hdr.Cols
	if cols == 0 {
		cols = 120
	}
	rows := hdr.Rows
	if rows == 0 {
		rows = 36
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = d.cfg.Workspace
	cmd.Env = append(d.mergedProcessEnv(), "TERM=xterm-256color")

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return
	}

	ptyID := uuid.NewString()
	d.mu.Lock()
	d.ptys[ptyID] = ptmx
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		delete(d.ptys, ptyID)
		d.mu.Unlock()
		_ = ptmx.Close()
	}()

	cmdDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(cmdDone)
	}()

	// Copy PTY output -> yamux stream; drains all output until PTY closes or hits EOF/EIO.
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		_, _ = io.Copy(stream, ptmx)
	}()

	// Copy yamux stream -> PTY input.
	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		_, _ = io.Copy(ptmx, stream)
	}()

	select {
	case <-outDone:
		// Process exited and all PTY output drained.
		_ = stream.Close()
	case <-inDone:
		// Client closed terminal stream; terminate the shell.
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		_ = ptmx.Close()
	case <-ctx.Done():
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		_ = ptmx.Close()
		_ = stream.Close()
	}

	select {
	case <-cmdDone:
	case <-time.After(2 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-cmdDone
	}

	_ = ptmx.Close()
	_ = stream.Close()
	<-outDone
	<-inDone
}

func (d *Daemon) handleTCPDialStream(ctx context.Context, stream *yamux.Stream, hdr protocol.StreamHeader) {
	defer stream.Close()

	target, err := validateLoopbackTarget(hdr.Target)
	if err != nil {
		return
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return
	}
	defer conn.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(conn, stream)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, conn)
		_ = stream.Close()
	}()

	wg.Wait()
}

// validateLoopbackTarget enforces strict 127.0.0.1:<port> confinement for StreamTCPDial.
func validateLoopbackTarget(target string) (string, error) {
	if !strings.HasPrefix(target, "127.0.0.1:") {
		return "", fmt.Errorf("target %q rejected: only 127.0.0.1:<port> is permitted", target)
	}
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return "", fmt.Errorf("invalid tcp dial target %q: %w", target, err)
	}
	if host != "127.0.0.1" {
		return "", fmt.Errorf("target host %q rejected: only 127.0.0.1 is permitted", host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid target port %q", portStr)
	}
	return fmt.Sprintf("127.0.0.1:%d", port), nil
}

// Internal Loopback HTTP API (used by litchi-mcp and agent scripts)

func (d *Daemon) internalHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/progress", d.httpProgress)
	mux.HandleFunc("POST /internal/artifact", d.httpArtifact)
	mux.HandleFunc("POST /internal/preview", d.httpPreview)
	mux.HandleFunc("POST /internal/human-request", d.httpHumanRequest)
	mux.HandleFunc("GET /internal/takeover-state", d.httpTakeoverState)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.internalToken != "" {
			auth := r.Header.Get("Authorization")
			want := "Bearer " + d.internalToken
			if subtle.ConstantTimeCompare([]byte(auth), []byte(want)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (d *Daemon) httpProgress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phase   string `json:"phase"`
		Summary string `json:"summary"`
	}
	if err := decodeJSONBody(r, &req, 1<<20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	d.emitEvent(protocol.EventProgress, map[string]any{
		"phase":   req.Phase,
		"summary": req.Summary,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (d *Daemon) httpArtifact(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		MimeType string `json:"mime_type"`
		DataB64  string `json:"data_b64"`
	}
	if err := decodeJSONBody(r, &req, maxHTTPBodyBytes); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeJSONError(w, http.StatusBadRequest, "name is required")
		return
	}

	var res protocol.ArtifactUploadResult
	err := d.callUpstream(r.Context(), "server.session.artifact", protocol.ArtifactUploadParams{
		SessionID: d.getSessionID(),
		Name:      req.Name,
		Kind:      req.Kind,
		MimeType:  req.MimeType,
		DataB64:   req.DataB64,
	}, &res)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Daemon) httpPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Port int    `json:"port"`
	}
	if err := decodeJSONBody(r, &req, 1<<20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Port < 1 || req.Port > 65535 {
		writeJSONError(w, http.StatusBadRequest, "invalid port")
		return
	}

	var res protocol.PreviewRegisterResult
	err := d.callUpstream(r.Context(), "server.session.preview", protocol.PreviewRegisterParams{
		SessionID: d.getSessionID(),
		Name:      req.Name,
		Port:      req.Port,
	}, &res)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Daemon) httpHumanRequest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Question             string `json:"question"`
		Reason               string `json:"reason"`
		NeedsBrowserTakeover bool   `json:"needs_browser_takeover"`
	}
	if err := decodeJSONBody(r, &req, 1<<20); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	requestID := uuid.NewString()
	replyCh := make(chan string, 1)

	d.mu.Lock()
	d.pendingHuman[requestID] = replyCh
	d.lastHumanReqID = requestID
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		delete(d.pendingHuman, requestID)
		if d.lastHumanReqID == requestID {
			d.lastHumanReqID = ""
		}
		d.mu.Unlock()
	}()

	d.emitEvent(protocol.EventHumanRequest, map[string]any{
		"request_id":             requestID,
		"question":               req.Question,
		"reason":                 req.Reason,
		"needs_browser_takeover": req.NeedsBrowserTakeover,
	})

	stateReason := req.Question
	if stateReason == "" {
		stateReason = req.Reason
	}
	d.emitState(protocol.StateNeedsHuman, stateReason, requestID, nil)

	select {
	case reply, ok := <-replyCh:
		if !ok {
			writeJSONError(w, http.StatusServiceUnavailable, "session stopped while waiting for human input")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"request_id": requestID,
			"reply":      reply,
		})
	case <-r.Context().Done():
		writeJSONError(w, http.StatusRequestTimeout, "human request canceled")
	case <-d.ctx.Done():
		writeJSONError(w, http.StatusServiceUnavailable, "daemon shutting down")
	}
}

func (d *Daemon) httpTakeoverState(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	active := d.takeoverActive
	d.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"active": active})
}

// Helpers for setup, services, git, and auth

func writeRuntimeClaudeAuth(auth *protocol.ClaudeAuthBundle) error {
	if auth == nil || auth.Mode != "oauth_copy" {
		return nil
	}
	home := os.Getenv("HOME")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolve home dir: %w", err)
		}
	}
	if strings.TrimSpace(auth.CredentialsJSON) != "" {
		claudeDir := filepath.Join(home, ".claude")
		if err := os.MkdirAll(claudeDir, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(auth.CredentialsJSON), 0o600); err != nil {
			return err
		}
	}
	if strings.TrimSpace(auth.ClaudeJSON) != "" {
		if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(auth.ClaudeJSON), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (d *Daemon) setupGitRepo(ctx context.Context, repoURL, defaultBranch, branchName, gitToken string) error {
	if err := os.MkdirAll(d.cfg.Workspace, 0o755); err != nil {
		return fmt.Errorf("ensure workspace %q: %w", d.cfg.Workspace, err)
	}

	baseEnv := os.Environ()
	hasValidRepo := false
	gitDir := filepath.Join(d.cfg.Workspace, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		insideOut, insideErr := runGitInDir(ctx, d.cfg.Workspace, baseEnv, "rev-parse", "--is-inside-work-tree")
		_, headErr := runGitInDir(ctx, d.cfg.Workspace, baseEnv, "rev-parse", "--verify", "HEAD")
		originOut, originErr := runGitInDir(ctx, d.cfg.Workspace, baseEnv, "remote", "get-url", "origin")
		if insideErr == nil && strings.TrimSpace(insideOut) == "true" &&
			headErr == nil &&
			originErr == nil && sameGitRepoURL(originOut, repoURL) {
			hasValidRepo = true
		}
	}

	if hasValidRepo {
		if out, err := runGitWithAuth(ctx, d.cfg.Workspace, baseEnv, gitToken, "fetch", "--all"); err != nil {
			return fmt.Errorf("git fetch failed: %w (%s)", err, strings.TrimSpace(out))
		}
	} else {
		// Ensure workspace is cleanly empty before cloning (handles pre-existing empty
		// /workspace, leftover files from a partial clone, or corrupt/stale .git).
		if err := clearDirContents(d.cfg.Workspace); err != nil {
			return fmt.Errorf("prepare workspace %q for clone: %w", d.cfg.Workspace, err)
		}
		defaultBranch = strings.TrimSpace(defaultBranch)
		if defaultBranch != "" {
			out, err := runGitWithAuth(ctx, "", baseEnv, gitToken, "clone", "--branch", defaultBranch, repoURL, d.cfg.Workspace)
			if err != nil {
				// Clean any partial clone artifacts before retrying without --branch
				// in case defaultBranch wasn't present on remote.
				_ = clearDirContents(d.cfg.Workspace)
				out2, err2 := runGitWithAuth(ctx, "", baseEnv, gitToken, "clone", repoURL, d.cfg.Workspace)
				if err2 != nil {
					msg1 := strings.TrimSpace(out)
					msg2 := strings.TrimSpace(out2)
					if msg1 == "" || msg1 == msg2 {
						return fmt.Errorf("git clone failed: %w (%s)", err2, msg2)
					}
					return fmt.Errorf("git clone failed: %w (%s / %s)", err2, msg1, msg2)
				}
			}
		} else {
			out, err := runGitWithAuth(ctx, "", baseEnv, gitToken, "clone", repoURL, d.cfg.Workspace)
			if err != nil {
				return fmt.Errorf("git clone failed: %w (%s)", err, strings.TrimSpace(out))
			}
		}
	}

	if strings.TrimSpace(branchName) != "" {
		if out, err := d.runGit(ctx, "checkout", "-B", branchName); err != nil {
			return fmt.Errorf("git checkout -B %q failed: %w (%s)", branchName, err, strings.TrimSpace(out))
		}
	}
	return nil
}

func clearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.MkdirAll(dir, 0o755)
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func sameGitRepoURL(a, b string) bool {
	return normalizeGitRepoURL(a) == normalizeGitRepoURL(b)
}

func normalizeGitRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return s
}

func (d *Daemon) loadBlueprint(inlineYAML string) (blueprint.Blueprint, error) {
	if strings.TrimSpace(inlineYAML) != "" {
		return blueprint.Parse([]byte(inlineYAML))
	}
	bpPath := filepath.Join(d.cfg.Workspace, "litchi.yaml")
	data, err := os.ReadFile(bpPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return blueprint.Default(), nil
		}
		return blueprint.Blueprint{}, fmt.Errorf("read %s: %w", bpPath, err)
	}
	return blueprint.Parse(data)
}

func (d *Daemon) loadBlueprintForResume(inlineYAML string) (blueprint.Blueprint, error) {
	if strings.TrimSpace(inlineYAML) != "" {
		return blueprint.Parse([]byte(inlineYAML))
	}
	bpPath := filepath.Join(d.cfg.Workspace, "litchi.yaml")
	data, err := os.ReadFile(bpPath)
	if err == nil {
		return blueprint.Parse(data)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return blueprint.Blueprint{}, fmt.Errorf("read %s: %w", bpPath, err)
	}
	d.mu.Lock()
	existing := d.blueprint
	d.mu.Unlock()
	if existing != nil {
		return *existing, nil
	}
	return blueprint.Default(), nil
}

func (d *Daemon) runShellCommand(ctx context.Context, command string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = d.cfg.Workspace
	cmd.Env = d.mergedProcessEnv()
	return cmd.CombinedOutput()
}

func (d *Daemon) runGit(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = d.cfg.Workspace
	cmd.Env = d.mergedProcessEnv()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func (d *Daemon) startAndWaitServices(ctx context.Context, bp blueprint.Blueprint) error {
	d.stopServices()

	for i, svc := range bp.Services {
		if strings.TrimSpace(svc.Command) == "" {
			continue
		}
		rs, err := d.startService(svc, i)
		if err != nil {
			d.stopServices()
			return fmt.Errorf("start service %q: %w", svc.Name, err)
		}

		if svc.Preview && svc.Port > 0 {
			pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var previewRes protocol.PreviewRegisterResult
			_ = d.callUpstream(pCtx, "server.session.preview", protocol.PreviewRegisterParams{
				SessionID: d.getSessionID(),
				Name:      rs.name,
				Port:      svc.Port,
			}, &previewRes)
			cancel()
		}

		if err := d.waitServiceReady(ctx, svc, rs); err != nil {
			d.stopServices()
			return err
		}

		readyURL := strings.TrimSpace(svc.ReadyURL)
		serviceURL := ""
		if svc.Port > 0 {
			serviceURL = fmt.Sprintf("http://127.0.0.1:%d", svc.Port)
		} else if readyURL != "" {
			serviceURL = readyURL
		}

		status := serviceStatus{
			Name:     rs.name,
			Port:     svc.Port,
			Preview:  svc.Preview,
			URL:      serviceURL,
			ReadyURL: readyURL,
			LogPath:  rs.logPath,
			Ready:    true,
		}
		d.mu.Lock()
		d.serviceStates = append(d.serviceStates, status)
		d.mu.Unlock()

		readyTarget := readyURL
		if readyTarget == "" {
			readyTarget = serviceURL
		}
		if readyTarget == "" {
			readyTarget = "running"
		}
		d.emitEvent(protocol.EventLog, map[string]any{
			"source":    "vm.services",
			"service":   status.Name,
			"port":      status.Port,
			"url":       status.URL,
			"ready_url": status.ReadyURL,
			"log_path":  status.LogPath,
			"status":    "ready",
			"text":      fmt.Sprintf("service %s is READY (%s)", status.Name, readyTarget),
		})
	}
	return nil
}

func (d *Daemon) startService(svc blueprint.ServiceSpec, idx int) (*runningService, error) {
	safeName := sanitizeServiceName(svc.Name, svc.Port, idx)
	displayName := strings.TrimSpace(svc.Name)
	if displayName == "" {
		displayName = safeName
	}
	logPath := filepath.Join("/tmp", fmt.Sprintf("litchi-service-%s.log", safeName))
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open service log %s: %w", logPath, err)
	}

	cmd := exec.Command("sh", "-c", svc.Command)
	cmd.Dir = d.cfg.Workspace
	cmd.Env = d.mergedProcessEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	_ = logFile.Close()

	rs := &runningService{
		name:    displayName,
		cmd:     cmd,
		done:    make(chan struct{}),
		logPath: logPath,
	}
	go func() {
		waitErr := cmd.Wait()
		rs.exitMu.Lock()
		rs.exitErr = waitErr
		rs.exitMu.Unlock()
		close(rs.done)
	}()

	d.mu.Lock()
	d.services = append(d.services, rs)
	d.mu.Unlock()
	return rs, nil
}

func (d *Daemon) waitServiceReady(ctx context.Context, svc blueprint.ServiceSpec, rs *runningService) error {
	readyURL := strings.TrimSpace(svc.ReadyURL)
	if readyURL == "" && svc.Port <= 0 {
		select {
		case <-rs.done:
			return formatServiceExitError(rs.name, rs)
		default:
			return nil
		}
	}

	timeout := svc.ReadyTimeoutDuration()
	waitCtx, waitCancel := context.WithTimeout(ctx, timeout)
	defer waitCancel()

	// Cancel in-flight readiness probes immediately if the service process exits.
	probeCtx, probeCancel := context.WithCancel(waitCtx)
	defer probeCancel()
	go func() {
		select {
		case <-rs.done:
			probeCancel()
		case <-probeCtx.Done():
		}
	}()

	var (
		pollInterval time.Duration
		probe        func(context.Context) (bool, string)
	)
	if readyURL != "" {
		pollInterval = serviceHTTPPollInterval
		transport := &http.Transport{DisableKeepAlives: true}
		defer transport.CloseIdleConnections()
		client := &http.Client{
			Timeout:   serviceHTTPProbeTimeout,
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		probe = func(pCtx context.Context) (bool, string) {
			reqCtx, reqCancel := context.WithTimeout(pCtx, serviceHTTPProbeTimeout)
			defer reqCancel()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, readyURL, nil)
			if err != nil {
				return false, err.Error()
			}
			resp, err := client.Do(req)
			if err != nil {
				return false, err.Error()
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return true, fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
	} else {
		pollInterval = serviceTCPPollInterval
		addr := fmt.Sprintf("127.0.0.1:%d", svc.Port)
		dialer := &net.Dialer{Timeout: serviceTCPProbeTimeout}
		probe = func(pCtx context.Context) (bool, string) {
			dialCtx, dialCancel := context.WithTimeout(pCtx, serviceTCPProbeTimeout)
			defer dialCancel()
			conn, err := dialer.DialContext(dialCtx, "tcp", addr)
			if err != nil {
				return false, err.Error()
			}
			_ = conn.Close()
			return true, "tcp connected"
		}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var lastReason string
	for {
		select {
		case <-rs.done:
			return formatServiceExitError(rs.name, rs)
		default:
		}

		if ok, detail := probe(probeCtx); ok {
			return nil
		} else {
			lastReason = detail
		}

		select {
		case <-rs.done:
			return formatServiceExitError(rs.name, rs)
		default:
		}

		select {
		case <-rs.done:
			return formatServiceExitError(rs.name, rs)
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return fmt.Errorf("service %q readiness canceled: %w", rs.name, ctx.Err())
			}
			tail := readLogTail(rs.logPath, serviceLogTailBytes)
			if tail != "" {
				return fmt.Errorf("service %q timed out waiting for readiness after %s (last check: %s); log tail (%s):\n%s",
					rs.name, timeout, lastReason, rs.logPath, tail)
			}
			return fmt.Errorf("service %q timed out waiting for readiness after %s (last check: %s; log: %s)",
				rs.name, timeout, lastReason, rs.logPath)
		case <-ticker.C:
		}
	}
}

func formatServiceExitError(name string, rs *runningService) error {
	exitDesc := "exited with status 0"
	if err := rs.getExitErr(); err != nil {
		exitDesc = err.Error()
	}
	tail := readLogTail(rs.logPath, serviceLogTailBytes)
	if tail != "" {
		return fmt.Errorf("service %q exited before becoming ready (%s); log tail (%s):\n%s",
			name, exitDesc, rs.logPath, tail)
	}
	return fmt.Errorf("service %q exited before becoming ready (%s; log: %s)",
		name, exitDesc, rs.logPath)
}

func readLogTail(path string, maxBytes int64) string {
	if path == "" || maxBytes <= 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	offset := int64(0)
	if size > maxBytes {
		offset = size - maxBytes
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func sanitizeServiceName(name string, port, idx int) string {
	raw := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	lastDash := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
			lastDash = false
		} else if b.Len() > 0 && !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	safe := strings.Trim(b.String(), "-")
	if safe != "" {
		return safe
	}
	if port > 0 {
		return fmt.Sprintf("port-%d", port)
	}
	return fmt.Sprintf("svc-%d", idx)
}

func (d *Daemon) firstReadyServiceURL() string {
	d.mu.Lock()
	defer d.mu.Unlock()

	resolveURL := func(svc serviceStatus) string {
		if u := strings.TrimSpace(svc.URL); u != "" {
			return u
		}
		if svc.Port > 0 {
			return fmt.Sprintf("http://127.0.0.1:%d", svc.Port)
		}
		if u := strings.TrimSpace(svc.ReadyURL); u != "" {
			return u
		}
		return ""
	}

	// Prefer services explicitly marked preview: true.
	for _, svc := range d.serviceStates {
		if !svc.Ready || !svc.Preview {
			continue
		}
		if u := resolveURL(svc); u != "" {
			return u
		}
	}
	for _, svc := range d.serviceStates {
		if !svc.Ready {
			continue
		}
		if u := resolveURL(svc); u != "" {
			return u
		}
	}
	return ""
}

func (d *Daemon) buildEnvironmentPrompt() string {
	d.mu.Lock()
	services := append([]serviceStatus(nil), d.serviceStates...)
	var instructions string
	if d.blueprint != nil {
		instructions = strings.TrimSpace(d.blueprint.Agent.Instructions)
	}
	workspace := d.cfg.Workspace
	d.mu.Unlock()

	if len(services) == 0 && instructions == "" {
		return ""
	}
	if workspace == "" {
		workspace = DefaultWorkspace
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

func (d *Daemon) stopServices() {
	d.mu.Lock()
	svcs := d.services
	d.services = nil
	d.serviceStates = nil
	d.mu.Unlock()

	for _, svc := range svcs {
		if svc.cmd != nil && svc.cmd.Process != nil {
			pid := svc.cmd.Process.Pid
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			_ = svc.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-svc.done:
			case <-time.After(2 * time.Second):
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				_ = svc.cmd.Process.Kill()
				<-svc.done
			}
		}
	}
}

func (d *Daemon) stopAgentAndServices(ctx context.Context) {
	d.mu.Lock()
	adapter := d.adapter
	d.adapter = nil
	d.mu.Unlock()

	if adapter != nil {
		_ = adapter.Stop(ctx)
	}
	d.stopServices()
}

func (d *Daemon) cancelAllPendingHuman() {
	d.mu.Lock()
	pending := d.pendingHuman
	d.pendingHuman = make(map[string]chan string)
	d.lastHumanReqID = ""
	d.mu.Unlock()

	for _, ch := range pending {
		close(ch)
	}
}

func (d *Daemon) closeAllPTYs() {
	d.mu.Lock()
	ptys := d.ptys
	d.ptys = make(map[string]*os.File)
	d.mu.Unlock()

	for _, f := range ptys {
		_ = f.Close()
	}
}

func (d *Daemon) mergedProcessEnv() []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	d.mu.Lock()
	for k, v := range d.env {
		envMap[k] = v
	}
	if d.llmProxy != nil && d.llmProxy.Enabled && d.llmRelay != nil {
		envMap["ANTHROPIC_BASE_URL"] = d.llmRelay.AnthropicBaseURL()
		envMap["OPENAI_BASE_URL"] = d.llmRelay.OpenAIBaseURL()
		envMap["GOOGLE_GEMINI_BASE_URL"] = d.llmRelay.GeminiBaseURL()
		if d.llmProxy.Token != "" {
			envMap["ANTHROPIC_API_KEY"] = d.llmProxy.Token
			envMap["OPENAI_API_KEY"] = d.llmProxy.Token
			envMap["GEMINI_API_KEY"] = d.llmProxy.Token
		}
	}
	if d.internalURL != "" {
		envMap["LITCHI_INTERNAL_URL"] = d.internalURL
	}
	if d.sessionID != "" {
		envMap["LITCHI_SESSION_ID"] = d.sessionID
	}
	d.mu.Unlock()

	if d.internalToken != "" {
		envMap["LITCHI_INTERNAL_TOKEN"] = d.internalToken
	}

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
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

// RunBridge connects stdin/stdout directly to the VM Agent daemon's Unix socket.
// It never writes diagnostic output to stdout because stdout carries raw yamux frames.
func RunBridge(ctx context.Context, sockPath string, stdin io.Reader, stdout io.Writer) error {
	if sockPath == "" {
		sockPath = DefaultSockPath
	}

	var conn net.Conn
	var err error
	deadline := time.Now().Add(15 * time.Second)
	dialer := net.Dialer{Timeout: 2 * time.Second}

	for {
		conn, err = dialer.DialContext(ctx, "unix", sockPath)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("connect vm-agent socket %q: %w", sockPath, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	errCh := make(chan error, 2)
	go func() {
		_, copyErr := io.Copy(conn, stdin)
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		errCh <- copyErr
	}()
	go func() {
		_, copyErr := io.Copy(stdout, conn)
		_ = conn.Close()
		errCh <- copyErr
	}()

	firstErr := <-errCh
	_ = conn.Close()
	return firstErr
}
