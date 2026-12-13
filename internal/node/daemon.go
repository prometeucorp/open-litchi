package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	defaultBaseImageVM        = "litchi-base-vm"
	defaultBaseImageContainer = "litchi-base-container"
	defaultProfile            = "litchi-isolated"
	defaultHeartbeatInterval  = 15 * time.Second
	defaultWaitReadyTimeout   = 2 * time.Minute
	defaultSetupTimeout       = 5 * time.Minute
	defaultResumeTimeout      = 4 * time.Minute
	defaultSessionTimeoutSec  = 3600
)

// Config configures a Node Daemon instance.
type Config struct {
	ServerURL          string
	NodeID             string
	NodeName           string
	NodeToken          string
	Tags               []string
	Driver             sandbox.Driver
	BaseImageVM        string
	BaseImageContainer string
	Profile            string
	ClaudeAuthMode     string
	AnthropicKeyFile   string
	ClaudeHome         string
	GitAuthMode        string
	GHBin              string
	HeartbeatInterval  time.Duration
	UpdateHooks        SelfUpdateHooks
}

// Daemon maintains the outbound tunnel to the Control Plane and manages
// sandbox instances and multiplexed streams on this node.
type Daemon struct {
	cfg    Config
	logger *log.Logger

	runMu  sync.RWMutex
	runCtx context.Context

	connMu sync.RWMutex
	srvMux *yamux.Session
	srvRPC *protocol.RPCConn

	sessionsMu sync.RWMutex
	sessions   map[string]*activeSession

	baseImgMu        sync.Mutex
	baseImgCheckedAt time.Time
	baseImgReady     bool
	baseImgInfoText  string

	updateMu        sync.Mutex
	selfUpdating    bool
	baseImgUpdating bool
	baseImgProgress baseImageProgressState
}

type baseImageProgressState struct {
	updating        bool
	phase           string
	progressPct     int
	downloadedBytes int64
	totalBytes      int64
	lastError       string
	version         string
}

type activeSession struct {
	sessionID    string
	instanceName string

	stateForwardMu sync.Mutex

	mu          sync.Mutex
	bridgeConn  io.ReadWriteCloser
	vmMux       *yamux.Session
	vmRPC       *protocol.RPCConn
	timeoutDur  time.Duration
	watchdog    *time.Timer
	watchdogGen uint64
	cancel      context.CancelFunc
	closed      bool
}

func (s *activeSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	wd := s.watchdog
	s.watchdog = nil
	rpcConn := s.vmRPC
	mux := s.vmMux
	bridge := s.bridgeConn
	cancel := s.cancel
	s.mu.Unlock()

	if wd != nil {
		wd.Stop()
	}
	if rpcConn != nil {
		_ = rpcConn.Close()
	}
	if mux != nil {
		_ = mux.Close()
	}
	if bridge != nil {
		_ = bridge.Close()
	}
	if cancel != nil {
		cancel()
	}
}

func (s *activeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *activeSession) getTimeoutDur() time.Duration {
	s.mu.Lock()
	d := s.timeoutDur
	s.mu.Unlock()
	if d <= 0 {
		return time.Duration(defaultSessionTimeoutSec) * time.Second
	}
	return d
}

func (s *activeSession) stopWatchdog() {
	s.mu.Lock()
	s.watchdogGen++
	if s.watchdog != nil {
		s.watchdog.Stop()
		s.watchdog = nil
	}
	s.mu.Unlock()
}

func (s *activeSession) setWatchdog(d time.Duration, fn func()) {
	if d <= 0 {
		d = time.Duration(defaultSessionTimeoutSec) * time.Second
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.watchdogGen++
	gen := s.watchdogGen
	if s.watchdog != nil {
		s.watchdog.Stop()
	}
	s.watchdog = time.AfterFunc(d, func() {
		s.mu.Lock()
		active := !s.closed && s.watchdogGen == gen
		s.mu.Unlock()
		if !active {
			return
		}
		fn()
	})
}

func (s *activeSession) getMux() *yamux.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.vmMux
}

func (s *activeSession) getRPC() *protocol.RPCConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.vmRPC
}

// New constructs a Daemon with sane defaults applied.
func New(cfg Config) *Daemon {
	if strings.TrimSpace(cfg.NodeName) == "" {
		if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
			cfg.NodeName = host
		} else {
			cfg.NodeName = "litchi-node"
		}
	}
	if strings.TrimSpace(cfg.NodeID) == "" {
		cfg.NodeID = "node-" + sanitizeIdentifier(cfg.NodeName, 32)
	}
	if cfg.Tags == nil {
		cfg.Tags = []string{}
	}
	if strings.TrimSpace(cfg.BaseImageVM) == "" {
		cfg.BaseImageVM = defaultBaseImageVM
	}
	if strings.TrimSpace(cfg.BaseImageContainer) == "" {
		cfg.BaseImageContainer = defaultBaseImageContainer
	}
	if strings.TrimSpace(cfg.Profile) == "" {
		cfg.Profile = defaultProfile
	}
	if strings.TrimSpace(cfg.ClaudeAuthMode) == "" {
		cfg.ClaudeAuthMode = AuthModeNone
	}
	if strings.TrimSpace(cfg.GitAuthMode) == "" {
		cfg.GitAuthMode = GitAuthModeNone
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}

	return &Daemon{
		cfg:      cfg,
		logger:   log.New(os.Stderr, "[litchi-node] ", log.LstdFlags),
		sessions: make(map[string]*activeSession),
	}
}

// Run connects to the Control Plane and maintains the tunnel with exponential
// backoff until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	if strings.TrimSpace(d.cfg.ServerURL) == "" {
		return errors.New("server URL is required")
	}
	if d.cfg.Driver == nil {
		return errors.New("sandbox driver is required")
	}
	if err := ValidateAuthMode(d.cfg.ClaudeAuthMode); err != nil {
		return err
	}
	if err := ValidateGitAuthMode(d.cfg.GitAuthMode); err != nil {
		return err
	}

	runCtx, runCancel := context.WithCancel(ctx)
	d.runMu.Lock()
	d.runCtx = runCtx
	d.runMu.Unlock()
	defer func() {
		runCancel()
		d.closeAllSessionBridges()
	}()

	const (
		minBackoff = 500 * time.Millisecond
		maxBackoff = 30 * time.Second
	)
	backoff := minBackoff

	for {
		if runCtx.Err() != nil {
			return runCtx.Err()
		}

		registered, err := d.connectAndServe(runCtx)
		if runCtx.Err() != nil {
			return runCtx.Err()
		}
		if registered {
			backoff = minBackoff
		}
		d.logger.Printf("connection to control plane ended (%v); reconnecting in %s", err, backoff)

		timer := time.NewTimer(backoff)
		select {
		case <-runCtx.Done():
			timer.Stop()
			return runCtx.Err()
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (d *Daemon) runContext() context.Context {
	d.runMu.RLock()
	ctx := d.runCtx
	d.runMu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (d *Daemon) setServerConn(mux *yamux.Session, rpcConn *protocol.RPCConn) {
	d.connMu.Lock()
	d.srvMux = mux
	d.srvRPC = rpcConn
	d.connMu.Unlock()
}

func (d *Daemon) clearServerConn(rpcConn *protocol.RPCConn) {
	d.connMu.Lock()
	if d.srvRPC == rpcConn {
		d.srvRPC = nil
		d.srvMux = nil
	}
	d.connMu.Unlock()
}

func (d *Daemon) getServerRPC() *protocol.RPCConn {
	d.connMu.RLock()
	rpcConn := d.srvRPC
	d.connMu.RUnlock()
	return rpcConn
}

func (d *Daemon) getServerMux() *yamux.Session {
	d.connMu.RLock()
	mux := d.srvMux
	d.connMu.RUnlock()
	return mux
}

func (d *Daemon) closeAllSessionBridges() {
	d.sessionsMu.Lock()
	list := make([]*activeSession, 0, len(d.sessions))
	for id, s := range d.sessions {
		list = append(list, s)
		delete(d.sessions, id)
	}
	d.sessionsMu.Unlock()

	for _, s := range list {
		s.close()
	}
}

func (d *Daemon) connectAndServe(ctx context.Context) (registered bool, err error) {
	headers := http.Header{}
	if d.cfg.NodeToken != "" {
		headers.Set("Authorization", "Bearer "+d.cfg.NodeToken)
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 15*time.Second)
	ws, _, err := websocket.Dial(dialCtx, d.cfg.ServerURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	dialCancel()
	if err != nil {
		return false, fmt.Errorf("websocket dial: %w", err)
	}

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	netConn := websocket.NetConn(connCtx, ws, websocket.MessageBinary)
	defer netConn.Close()

	srvMux, err := yamux.Client(netConn, protocol.YamuxConfig())
	if err != nil {
		return false, fmt.Errorf("yamux client: %w", err)
	}
	defer srvMux.Close()

	rpcStream, err := srvMux.Open()
	if err != nil {
		return false, fmt.Errorf("open rpc stream: %w", err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		_ = rpcStream.Close()
		return false, fmt.Errorf("write rpc stream header: %w", err)
	}

	srvRPC := protocol.NewRPCConn(rpcStream)
	d.registerServerRPCHandlers(srvRPC)
	defer srvRPC.Close()

	rpcDone := make(chan error, 1)
	go func() {
		rpcDone <- srvRPC.Serve()
	}()

	d.setServerConn(srvMux, srvRPC)
	defer d.clearServerConn(srvRPC)

	// Reconcile any pre-existing litchi-* instances before registration so the
	// reported capabilities reflect live managed instances and active bridges.
	managed := d.reconcileManagedInstances(connCtx)
	caps := d.collectCapabilities(connCtx, managed)

	regCtx, regCancel := context.WithTimeout(connCtx, 15*time.Second)
	var regRes protocol.NodeRegisterResult
	err = srvRPC.Call(regCtx, "server.node.register", protocol.NodeRegisterParams{
		NodeID:       d.cfg.NodeID,
		Name:         d.cfg.NodeName,
		Tags:         d.cfg.Tags,
		Capabilities: caps,
	}, &regRes)
	regCancel()
	if err != nil {
		return false, fmt.Errorf("server.node.register: %w", err)
	}
	if !regRes.Accepted {
		return false, errors.New("server rejected node registration")
	}
	registered = true
	d.logger.Printf("registered node %s (%s) driver=%s managed=%d active=%d",
		d.cfg.NodeID, d.cfg.NodeName, caps.Driver, len(managed), caps.ActiveSessions)

	go d.acceptServerStreams(connCtx, srvMux)

	ticker := time.NewTicker(d.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-connCtx.Done():
			return registered, connCtx.Err()
		case serveErr := <-rpcDone:
			return registered, fmt.Errorf("rpc stream closed: %w", serveErr)
		case <-srvMux.CloseChan():
			return registered, errors.New("yamux session closed")
		case <-ticker.C:
			hbCaps := d.collectCapabilities(connCtx, nil)
			if err := srvRPC.Notify("server.node.heartbeat", protocol.NodeHeartbeatParams{
				NodeID:       d.cfg.NodeID,
				Capabilities: hbCaps,
				Timestamp:    time.Now().UTC(),
			}); err != nil {
				return registered, fmt.Errorf("heartbeat failed: %w", err)
			}
		}
	}
}

func (d *Daemon) registerServerRPCHandlers(rpcConn *protocol.RPCConn) {
	rpcConn.Handle("node.session.start", d.handleSessionStart)
	rpcConn.Handle("node.session.send_message", d.proxyToVM("vm.agent.send_message"))
	rpcConn.Handle("node.session.human_reply", d.proxyToVM("vm.agent.human_reply"))
	rpcConn.Handle("node.session.takeover", d.proxyToVM("vm.agent.takeover"))
	rpcConn.Handle("node.session.diff", d.proxyToVM("vm.git.diff"))
	rpcConn.Handle("node.session.push", d.handleSessionPush)
	rpcConn.Handle("node.session.pty_resize", d.proxyToVM("vm.pty.resize"))
	rpcConn.Handle("node.pty.resize", d.proxyToVM("vm.pty.resize"))
	rpcConn.Handle("node.session.stop", d.handleSessionStop)
	rpcConn.Handle("node.session.hibernate", d.handleSessionHibernate)
	rpcConn.Handle("node.session.resume", d.handleSessionResume)
	rpcConn.Handle("node.session.destroy", d.handleSessionDestroy)
	rpcConn.Handle("node.snapshot.build", d.handleSnapshotBuild)
	rpcConn.Handle("node.snapshot.delete", d.handleSnapshotDelete)
	rpcConn.Handle("node.self_update", d.handleSelfUpdate)
	rpcConn.Handle("node.update_base_image", d.handleUpdateBaseImage)
}

func (d *Daemon) collectCapabilities(ctx context.Context, managed []string) protocol.NodeCapabilities {
	if managed == nil {
		listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		listed, err := d.cfg.Driver.ListManaged(listCtx)
		cancel()
		if err == nil {
			managed = filterManagedNames(listed)
		}
	}
	d.sessionsMu.RLock()
	activeCount := len(d.sessions)
	d.sessionsMu.RUnlock()

	caps := CollectHostCapabilities(ctx, d.cfg.Driver, activeCount, managed)
	caps.Version = version.Version
	caps.BaseImageName = d.cfg.BaseImageVM
	ready, infoText := d.inspectBaseImage(ctx)
	caps.BaseImageReady = ready

	prog := d.snapshotBaseImageProgress()
	caps.BaseImageUpdating = prog.updating
	caps.BaseImagePhase = prog.phase
	caps.BaseImageProgressPct = prog.progressPct
	caps.BaseImageDownloadedBytes = prog.downloadedBytes
	caps.BaseImageTotalBytes = prog.totalBytes
	caps.BaseImageError = prog.lastError
	caps.BaseImageVersion = d.resolveBaseImageVersion(ready, infoText, prog.version)
	return caps
}

func (d *Daemon) isBaseImageReady(ctx context.Context) bool {
	ready, _ := d.inspectBaseImage(ctx)
	return ready
}

func (d *Daemon) inspectBaseImage(ctx context.Context) (bool, string) {
	if d.cfg.Driver != nil && d.cfg.Driver.Name() == "mock" {
		return true, ""
	}

	const cacheTTL = 30 * time.Second
	d.baseImgMu.Lock()
	if !d.baseImgCheckedAt.IsZero() && time.Since(d.baseImgCheckedAt) < cacheTTL {
		ready := d.baseImgReady
		infoText := d.baseImgInfoText
		d.baseImgMu.Unlock()
		return ready, infoText
	}
	d.baseImgMu.Unlock()

	alias := d.cfg.BaseImageVM
	if alias == "" {
		alias = defaultBaseImageVM
	}

	hooks := d.effectiveUpdateHooks()
	var (
		ready    bool
		infoText string
	)
	if hooks.BaseImageCheckFn != nil {
		ready = hooks.BaseImageCheckFn(ctx, alias)
	} else {
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := exec.CommandContext(checkCtx, hooks.IncusBin, "image", "info", alias).CombinedOutput()
		cancel()
		ready = err == nil
		if ready {
			infoText = string(out)
		}
	}

	d.baseImgMu.Lock()
	d.baseImgReady = ready
	d.baseImgInfoText = infoText
	d.baseImgCheckedAt = time.Now()
	d.baseImgMu.Unlock()
	return ready, infoText
}

func (d *Daemon) invalidateBaseImageCache() {
	d.baseImgMu.Lock()
	d.baseImgCheckedAt = time.Time{}
	d.baseImgInfoText = ""
	d.baseImgMu.Unlock()
}

func (d *Daemon) reconcileManagedInstances(ctx context.Context) []string {
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	listed, err := d.cfg.Driver.ListManaged(listCtx)
	cancel()
	if err != nil {
		d.logger.Printf("list managed instances failed during reconcile: %v", err)
		return nil
	}
	managed := filterManagedNames(listed)
	for _, instName := range managed {
		// Skip snapshot template instances; they are stopped golden templates, not live sessions.
		if strings.HasPrefix(instName, "litchi-tpl-") {
			continue
		}
		if d.hasActiveInstance(instName) {
			continue
		}
		d.tryReconcileInstance(ctx, instName)
	}
	return managed
}

func (d *Daemon) tryReconcileInstance(ctx context.Context, instName string) {
	sessCtx, sessCancel := context.WithCancel(d.runContext())
	probeTimer := time.AfterFunc(5*time.Second, sessCancel)

	bridge, err := d.cfg.Driver.OpenBridge(sessCtx, instName)
	if err != nil {
		probeTimer.Stop()
		sessCancel()
		return
	}

	vmMux, err := yamux.Client(bridge, protocol.YamuxConfig())
	if err != nil {
		probeTimer.Stop()
		_ = bridge.Close()
		sessCancel()
		return
	}

	rpcStream, err := vmMux.Open()
	if err != nil {
		probeTimer.Stop()
		_ = vmMux.Close()
		_ = bridge.Close()
		sessCancel()
		return
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		probeTimer.Stop()
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridge.Close()
		sessCancel()
		return
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	sess := &activeSession{
		instanceName: instName,
		bridgeConn:   bridge,
		vmMux:        vmMux,
		vmRPC:        vmRPC,
		timeoutDur:   time.Duration(defaultSessionTimeoutSec) * time.Second,
		cancel:       sessCancel,
	}
	d.registerVMForwarders(sess, vmRPC)
	go d.watchSessionRPC(sess)

	healthCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	var health protocol.VMHealthResult
	err = vmRPC.Call(healthCtx, "vm.health", nil, &health)
	cancel()
	if !probeTimer.Stop() || err != nil || !health.OK || strings.TrimSpace(health.SessionID) == "" {
		sess.close()
		return
	}

	sess.sessionID = health.SessionID

	d.sessionsMu.Lock()
	if _, exists := d.sessions[sess.sessionID]; exists {
		d.sessionsMu.Unlock()
		sess.close()
		return
	}
	d.sessions[sess.sessionID] = sess
	d.sessionsMu.Unlock()

	go d.acceptVMStreams(sess)

	d.logger.Printf("reconciled running instance %s for session %s", instName, sess.sessionID)
}

func (d *Daemon) hasActiveInstance(instName string) bool {
	d.sessionsMu.RLock()
	defer d.sessionsMu.RUnlock()
	for _, s := range d.sessions {
		if s.instanceName == instName {
			return true
		}
	}
	return false
}

func (d *Daemon) getSession(sessionID string) *activeSession {
	d.sessionsMu.RLock()
	s := d.sessions[sessionID]
	d.sessionsMu.RUnlock()
	return s
}

func (d *Daemon) removeSession(sessionID string) *activeSession {
	d.sessionsMu.Lock()
	s := d.sessions[sessionID]
	delete(d.sessions, sessionID)
	d.sessionsMu.Unlock()
	return s
}

func (d *Daemon) handleSessionStart(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SessionStartParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid session start params: %w", err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, errors.New("session_id is required")
	}

	if existing := d.getSession(params.SessionID); existing != nil {
		return nil, fmt.Errorf("session %s is already active", params.SessionID)
	}

	// Apply defaults from optional blueprint YAML first, then hard defaults.
	if strings.TrimSpace(params.BlueprintYAML) != "" {
		bp, err := blueprint.Parse([]byte(params.BlueprintYAML))
		if err != nil {
			return nil, fmt.Errorf("parse blueprint_yaml: %w", err)
		}
		if params.RuntimeType == "" {
			params.RuntimeType = bp.Runtime.Type
		}
		if params.VCPU <= 0 {
			params.VCPU = bp.Runtime.VCPU
		}
		if params.MemoryMB <= 0 {
			params.MemoryMB = bp.MemoryMB()
		}
		if params.DiskGB <= 0 {
			params.DiskGB = bp.DiskGB()
		}
		if params.TimeoutSec <= 0 {
			params.TimeoutSec = int(bp.TimeoutDuration().Seconds())
		}
		if params.CLIAdapter == "" {
			params.CLIAdapter = bp.Agent.DefaultCLI
		}
	}

	if params.RuntimeType == "" {
		params.RuntimeType = string(sandbox.RuntimeVM)
	}
	if params.VCPU <= 0 {
		params.VCPU = 2
	}
	if params.MemoryMB <= 0 {
		params.MemoryMB = 4096
	}
	if params.DiskGB <= 0 {
		params.DiskGB = 25
	}
	if params.TimeoutSec <= 0 {
		params.TimeoutSec = defaultSessionTimeoutSec
	}
	if params.CLIAdapter == "" {
		params.CLIAdapter = "claude-code"
	}

	var runtimeType sandbox.RuntimeType
	var imageAlias string
	switch strings.ToLower(strings.TrimSpace(params.RuntimeType)) {
	case string(sandbox.RuntimeVM):
		runtimeType = sandbox.RuntimeVM
		imageAlias = d.cfg.BaseImageVM
	case string(sandbox.RuntimeContainer):
		runtimeType = sandbox.RuntimeContainer
		imageAlias = d.cfg.BaseImageContainer
	default:
		return nil, fmt.Errorf("unsupported runtime_type %q", params.RuntimeType)
	}

	authBundle, err := ResolveSessionClaudeAuth(AuthConfig{
		Mode:             d.cfg.ClaudeAuthMode,
		AnthropicKeyFile: d.cfg.AnthropicKeyFile,
		ClaudeHome:       d.cfg.ClaudeHome,
	}, params.Env, params.LLMProxy, nil)
	if err != nil {
		return nil, fmt.Errorf("load claude auth: %w", err)
	}

	instanceName := instanceNameForSession(params.SessionID)
	branchName := params.BranchName
	if strings.TrimSpace(branchName) == "" {
		branchName = "litchi/" + shortSessionID(params.SessionID)
	}

	d.notifySessionState(protocol.SessionStateNotification{
		SessionID:    params.SessionID,
		State:        protocol.StateProvisioning,
		InstanceName: instanceName,
	})

	opCtx, opCancel := context.WithTimeout(d.runContext(), defaultSetupTimeout+defaultWaitReadyTimeout)
	defer opCancel()

	spec := sandbox.CreateSpec{
		Name:        instanceName,
		RuntimeType: runtimeType,
		ImageAlias:  imageAlias,
		Profile:     d.cfg.Profile,
		VCPU:        params.VCPU,
		MemoryMB:    params.MemoryMB,
		DiskGB:      params.DiskGB,
	}
	if snapSource := strings.TrimSpace(params.SnapshotSourceName); snapSource != "" {
		if err := d.cfg.Driver.CreateFromSnapshot(opCtx, spec, snapSource); err != nil {
			return nil, fmt.Errorf("create sandbox %s from snapshot %s: %w", instanceName, snapSource, err)
		}
	} else {
		if err := d.cfg.Driver.Create(opCtx, spec); err != nil {
			return nil, fmt.Errorf("create sandbox %s: %w", instanceName, err)
		}
	}

	var sess *activeSession
	cleanupOnError := func() {
		if sess != nil {
			d.removeSession(params.SessionID)
			sess.close()
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = d.cfg.Driver.Stop(cleanCtx, instanceName, true)
		_ = d.cfg.Driver.Delete(cleanCtx, instanceName)
	}

	if err := d.cfg.Driver.Start(opCtx, instanceName); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("start sandbox %s: %w", instanceName, err)
	}

	if err := d.cfg.Driver.WaitReady(opCtx, instanceName, defaultWaitReadyTimeout); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("wait sandbox ready %s: %w", instanceName, err)
	}

	// The bridge context must live for the entire session lifetime, independent
	// of the RPC call's short-lived context.
	sessCtx, sessCancel := context.WithCancel(d.runContext())
	bridgeConn, err := d.cfg.Driver.OpenBridge(sessCtx, instanceName)
	if err != nil {
		sessCancel()
		cleanupOnError()
		return nil, fmt.Errorf("open vm bridge %s: %w", instanceName, err)
	}

	vmMux, err := yamux.Client(bridgeConn, protocol.YamuxConfig())
	if err != nil {
		_ = bridgeConn.Close()
		sessCancel()
		cleanupOnError()
		return nil, fmt.Errorf("create vm yamux %s: %w", instanceName, err)
	}

	rpcStream, err := vmMux.Open()
	if err != nil {
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		sessCancel()
		cleanupOnError()
		return nil, fmt.Errorf("open vm rpc stream %s: %w", instanceName, err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{
		Kind:      protocol.StreamRPC,
		SessionID: params.SessionID,
	}); err != nil {
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		sessCancel()
		cleanupOnError()
		return nil, fmt.Errorf("write vm rpc header %s: %w", instanceName, err)
	}

	timeoutDur := time.Duration(params.TimeoutSec) * time.Second
	if timeoutDur <= 0 {
		timeoutDur = time.Duration(defaultSessionTimeoutSec) * time.Second
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	sess = &activeSession{
		sessionID:    params.SessionID,
		instanceName: instanceName,
		bridgeConn:   bridgeConn,
		vmMux:        vmMux,
		vmRPC:        vmRPC,
		timeoutDur:   timeoutDur,
		cancel:       sessCancel,
	}
	d.registerVMForwarders(sess, vmRPC)
	go d.watchSessionRPC(sess)
	go d.acceptVMStreams(sess)

	d.sessionsMu.Lock()
	d.sessions[params.SessionID] = sess
	d.sessionsMu.Unlock()

	healthCtx, healthCancel := context.WithTimeout(opCtx, 15*time.Second)
	var health protocol.VMHealthResult
	err = vmRPC.Call(healthCtx, "vm.health", nil, &health)
	healthCancel()
	if err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("vm.health %s: %w", instanceName, err)
	}

	gitToken := d.resolveGitToken(opCtx, params.GitToken)

	setupCtx, setupCancel := context.WithTimeout(opCtx, defaultSetupTimeout)
	err = vmRPC.Call(setupCtx, "vm.setup", protocol.VMSetupParams{
		SessionID:       params.SessionID,
		RepoURL:         params.RepoURL,
		DefaultBranch:   params.DefaultBranch,
		BranchName:      branchName,
		BlueprintYAML:   params.BlueprintYAML,
		Env:             params.Env,
		ClaudeAuth:      authBundle,
		LLMProxy:        params.LLMProxy,
		GitToken:        gitToken,
		ProtectBranches: params.ProtectBranches,
		Persistent:      params.Persistent,
	}, nil)
	setupCancel()
	if err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("vm.setup %s: %w", instanceName, redactTokenErr(err, gitToken))
	}

	// Arm the active-turn watchdog before starting the agent so a fast turn
	// that transitions to ready_for_review cannot be raced by a late setWatchdog.
	// If vm.agent.start fails, cleanupOnError closes sess and stops the watchdog.
	sess.setWatchdog(timeoutDur, func() {
		d.handleSessionTimeout(params.SessionID, instanceName, timeoutDur)
	})

	startCtx, startCancel := context.WithTimeout(opCtx, 30*time.Second)
	err = vmRPC.Call(startCtx, "vm.agent.start", protocol.VMAgentStartParams{
		SessionID:  params.SessionID,
		CLIAdapter: params.CLIAdapter,
		Prompt:     params.Prompt,
	}, nil)
	startCancel()
	if err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("vm.agent.start %s: %w", instanceName, err)
	}

	d.logger.Printf("started session %s on instance %s (runtime=%s auth_mode=%s timeout=%s)",
		params.SessionID, instanceName, runtimeType, authBundle.Mode, timeoutDur)

	return &protocol.SessionStartResult{InstanceName: instanceName}, nil
}

func (d *Daemon) registerVMForwarders(sess *activeSession, vmRPC *protocol.RPCConn) {
	vmRPC.Handle("server.session.state", func(ctx context.Context, raw json.RawMessage) (any, error) {
		sess.stateForwardMu.Lock()
		defer sess.stateForwardMu.Unlock()

		var notif protocol.SessionStateNotification
		if err := json.Unmarshal(raw, &notif); err == nil {
			if notif.SessionID == "" && sess.sessionID != "" {
				notif.SessionID = sess.sessionID
			}
			if notif.InstanceName == "" && sess.instanceName != "" {
				notif.InstanceName = sess.instanceName
			}
			switch notif.State {
			case protocol.StateReadyForReview, protocol.StateNeedsHuman,
				protocol.StateCompleted, protocol.StateFailed,
				protocol.StateDestroyed, protocol.StateHibernated:
				sess.stopWatchdog()
			case protocol.StateRunning:
				timeoutDur := sess.getTimeoutDur()
				sessionID := notif.SessionID
				instanceName := notif.InstanceName
				sess.setWatchdog(timeoutDur, func() {
					d.handleSessionTimeout(sessionID, instanceName, timeoutDur)
				})
			}
			if b, mErr := json.Marshal(notif); mErr == nil {
				raw = b
			}
		}
		return d.forwardToServer(ctx, "server.session.state", raw)
	})

	for _, method := range []string{
		"server.session.event",
		"server.session.artifact",
		"server.session.preview",
	} {
		m := method
		vmRPC.Handle(m, func(ctx context.Context, raw json.RawMessage) (any, error) {
			return d.forwardToServer(ctx, m, raw)
		})
	}
}

func (d *Daemon) forwardToServer(ctx context.Context, method string, rawParams json.RawMessage) (any, error) {
	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return nil, errors.New("control plane disconnected")
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var rawOut json.RawMessage
	if err := srvRPC.Call(callCtx, method, rawParams, &rawOut); err != nil {
		return nil, err
	}
	if len(rawOut) == 0 {
		return nil, nil
	}
	return rawOut, nil
}

func (d *Daemon) notifySessionState(notif protocol.SessionStateNotification) {
	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return
	}
	ctx, cancel := context.WithTimeout(d.runContext(), 10*time.Second)
	defer cancel()
	_ = srvRPC.Call(ctx, "server.session.state", notif, nil)
}

func (d *Daemon) notifySessionEvent(sessionID string, evType protocol.EventType, payload any) {
	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return
	}
	rawPayload, _ := json.Marshal(payload)
	_ = srvRPC.Notify("server.session.event", protocol.SessionEventNotification{
		SessionID: sessionID,
		Type:      evType,
		Payload:   rawPayload,
		Timestamp: time.Now().UTC(),
	})
}

func (d *Daemon) watchSessionRPC(sess *activeSession) {
	err := sess.vmRPC.Serve()
	if sess.isClosed() {
		return
	}
	d.logger.Printf("vm rpc bridge closed unexpectedly for session %s (%s): %v",
		sess.sessionID, sess.instanceName, err)
	sess.close()

	if sess.sessionID != "" {
		d.sessionsMu.Lock()
		if d.sessions[sess.sessionID] == sess {
			delete(d.sessions, sess.sessionID)
		}
		d.sessionsMu.Unlock()
	}
}

func (d *Daemon) handleSessionTimeout(sessionID, instanceName string, timeout time.Duration) {
	sess := d.removeSession(sessionID)
	if sess == nil {
		return
	}

	d.logger.Printf("session %s (%s) exceeded timeout %s; stopping", sessionID, instanceName, timeout)

	if vmRPC := sess.getRPC(); vmRPC != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = vmRPC.Call(stopCtx, "vm.agent.stop", protocol.SessionActionParams{SessionID: sessionID, Force: true}, nil)
		cancel()
	}
	sess.close()

	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := d.cfg.Driver.Stop(stopCtx, instanceName, false); err != nil {
		_ = d.cfg.Driver.Stop(stopCtx, instanceName, true)
	}
	cancel()

	reason := fmt.Sprintf("session timeout exceeded (%s)", timeout)
	d.notifySessionEvent(sessionID, protocol.EventError, map[string]any{"message": reason})
	d.notifySessionState(protocol.SessionStateNotification{
		SessionID:    sessionID,
		State:        protocol.StateFailed,
		Reason:       reason,
		InstanceName: instanceName,
	})
}

func (d *Daemon) proxyToVM(vmMethod string) protocol.RPCHandler {
	return func(ctx context.Context, rawParams json.RawMessage) (any, error) {
		var carrier struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(rawParams, &carrier); err != nil {
			return nil, fmt.Errorf("invalid rpc params: %w", err)
		}
		if strings.TrimSpace(carrier.SessionID) == "" {
			return nil, errors.New("session_id is required")
		}
		sess := d.getSession(carrier.SessionID)
		if sess == nil {
			return nil, fmt.Errorf("session %s is not active on this node", carrier.SessionID)
		}
		vmRPC := sess.getRPC()
		if vmRPC == nil {
			return nil, fmt.Errorf("vm rpc bridge closed for session %s", carrier.SessionID)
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

func (d *Daemon) handleSessionPush(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SessionPushParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid push params: %w", err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, errors.New("session_id is required")
	}
	sess := d.getSession(params.SessionID)
	if sess == nil {
		return nil, fmt.Errorf("session %s is not active on this node", params.SessionID)
	}
	vmRPC := sess.getRPC()
	if vmRPC == nil {
		return nil, fmt.Errorf("vm rpc bridge closed for session %s", params.SessionID)
	}

	callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	params.GitToken = d.resolveGitToken(callCtx, params.GitToken)

	var rawOut json.RawMessage
	if err := vmRPC.Call(callCtx, "vm.git.push", params, &rawOut); err != nil {
		return nil, redactTokenErr(err, params.GitToken)
	}
	if len(rawOut) == 0 {
		return nil, nil
	}
	return rawOut, nil
}

func (d *Daemon) resolveGitToken(ctx context.Context, existing string) string {
	if tok := strings.TrimSpace(existing); tok != "" {
		return tok
	}
	if normalizeGitAuthMode(d.cfg.GitAuthMode) == GitAuthModeNone {
		return ""
	}
	tok, err := LoadGitToken(ctx, GitAuthConfig{
		Mode:  d.cfg.GitAuthMode,
		GHBin: d.cfg.GHBin,
	})
	if err != nil {
		d.logger.Printf("git-auth-mode=%s failed to resolve transient git token (continuing without token): %v", d.cfg.GitAuthMode, err)
		return ""
	}
	return tok
}

func redactTokenErr(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, token) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, token, "[REDACTED]"))
}

func (d *Daemon) handleSessionStop(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SessionActionParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid stop params: %w", err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, errors.New("session_id is required")
	}

	sess := d.removeSession(params.SessionID)
	instanceName := ""
	if sess != nil {
		instanceName = sess.instanceName
		if vmRPC := sess.getRPC(); vmRPC != nil {
			stopAgentCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = vmRPC.Call(stopAgentCtx, "vm.agent.stop", params, nil)
			cancel()
		}
		sess.close()
	} else {
		instanceName = d.findManagedInstanceForSession(ctx, params.SessionID)
	}

	if instanceName != "" {
		stopCtx, cancel := context.WithTimeout(d.runContext(), 30*time.Second)
		err := d.cfg.Driver.Stop(stopCtx, instanceName, params.Force)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("stop sandbox %s: %w", instanceName, err)
		}
	}

	d.notifySessionState(protocol.SessionStateNotification{
		SessionID:    params.SessionID,
		State:        protocol.StateHibernated,
		Reason:       "stopped",
		InstanceName: instanceName,
	})
	return map[string]any{"ok": true}, nil
}

func (d *Daemon) handleSessionHibernate(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SessionHibernateParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid hibernate params: %w", err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, errors.New("session_id is required")
	}

	sess := d.removeSession(params.SessionID)
	instanceName := strings.TrimSpace(params.InstanceName)
	if sess != nil {
		if instanceName == "" {
			instanceName = sess.instanceName
		}
		if vmRPC := sess.getRPC(); vmRPC != nil {
			stopAgentCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = vmRPC.Call(stopAgentCtx, "vm.agent.stop", protocol.SessionActionParams{
				SessionID: params.SessionID,
			}, nil)
			cancel()
		}
		sess.close()
	} else if instanceName == "" {
		instanceName = d.findManagedInstanceForSession(ctx, params.SessionID)
		if instanceName == "" {
			instanceName = instanceNameForSession(params.SessionID)
		}
	}

	hibCtx, cancel := context.WithTimeout(d.runContext(), 45*time.Second)
	err := d.cfg.Driver.Hibernate(hibCtx, instanceName)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("hibernate sandbox %s: %w", instanceName, err)
	}

	d.notifySessionState(protocol.SessionStateNotification{
		SessionID:    params.SessionID,
		State:        protocol.StateHibernated,
		Reason:       "hibernated",
		InstanceName: instanceName,
	})
	d.logger.Printf("hibernated session %s on instance %s", params.SessionID, instanceName)
	return map[string]any{"ok": true, "instance_name": instanceName}, nil
}

func (d *Daemon) handleSessionResume(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SessionResumeParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid resume params: %w", err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, errors.New("session_id is required")
	}

	if existing := d.getSession(params.SessionID); existing != nil {
		if vmRPC := existing.getRPC(); vmRPC != nil {
			hCtx, hCancel := context.WithTimeout(ctx, 5*time.Second)
			var h protocol.VMHealthResult
			hErr := vmRPC.Call(hCtx, "vm.health", nil, &h)
			hCancel()
			if hErr == nil && h.OK {
				existing.stopWatchdog()
				d.notifySessionState(protocol.SessionStateNotification{
					SessionID:    params.SessionID,
					State:        protocol.StateReadyForReview,
					Reason:       "resumed",
					InstanceName: existing.instanceName,
				})
				return map[string]any{"ok": true, "instance_name": existing.instanceName}, nil
			}
		}
		// Stale or closed bridge: tear down cleanly before resuming the VM.
		d.removeSession(params.SessionID)
		existing.close()
	}

	instanceName := strings.TrimSpace(params.InstanceName)
	if instanceName == "" {
		instanceName = d.findManagedInstanceForSession(ctx, params.SessionID)
	}
	if instanceName == "" {
		instanceName = instanceNameForSession(params.SessionID)
	}

	llmProxy := params.LLMProxy
	if llmProxy == nil && strings.TrimSpace(params.LLMProxyToken) != "" {
		llmProxy = &protocol.LLMProxyRuntimeConfig{
			Enabled: true,
			Token:   params.LLMProxyToken,
		}
	}

	authBundle, err := ResolveSessionClaudeAuth(AuthConfig{
		Mode:             d.cfg.ClaudeAuthMode,
		AnthropicKeyFile: d.cfg.AnthropicKeyFile,
		ClaudeHome:       d.cfg.ClaudeHome,
	}, params.RuntimeEnv, llmProxy, params.ClaudeAuth)
	if err != nil {
		return nil, fmt.Errorf("load claude auth for resume: %w", err)
	}

	opCtx, opCancel := context.WithTimeout(d.runContext(), defaultSetupTimeout+defaultWaitReadyTimeout)
	defer opCancel()

	if err := d.cfg.Driver.Resume(opCtx, instanceName); err != nil {
		return nil, fmt.Errorf("resume sandbox %s: %w", instanceName, err)
	}

	sessCtx, sessCancel := context.WithCancel(d.runContext())
	bridgeConn, err := d.cfg.Driver.OpenBridge(sessCtx, instanceName)
	if err != nil {
		sessCancel()
		return nil, fmt.Errorf("open vm bridge on resume %s: %w", instanceName, err)
	}

	vmMux, err := yamux.Client(bridgeConn, protocol.YamuxConfig())
	if err != nil {
		_ = bridgeConn.Close()
		sessCancel()
		return nil, fmt.Errorf("create vm yamux on resume %s: %w", instanceName, err)
	}

	rpcStream, err := vmMux.Open()
	if err != nil {
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		sessCancel()
		return nil, fmt.Errorf("open vm rpc stream on resume %s: %w", instanceName, err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{
		Kind:      protocol.StreamRPC,
		SessionID: params.SessionID,
	}); err != nil {
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		sessCancel()
		return nil, fmt.Errorf("write vm rpc header on resume %s: %w", instanceName, err)
	}

	timeoutDur := time.Duration(defaultSessionTimeoutSec) * time.Second
	if strings.TrimSpace(params.BlueprintYAML) != "" {
		if bp, bpErr := blueprint.Parse([]byte(params.BlueprintYAML)); bpErr == nil {
			if bpDur := bp.TimeoutDuration(); bpDur > 0 {
				timeoutDur = bpDur
			}
		}
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	sess := &activeSession{
		sessionID:    params.SessionID,
		instanceName: instanceName,
		bridgeConn:   bridgeConn,
		vmMux:        vmMux,
		vmRPC:        vmRPC,
		timeoutDur:   timeoutDur,
		cancel:       sessCancel,
	}
	d.registerVMForwarders(sess, vmRPC)
	go d.watchSessionRPC(sess)
	go d.acceptVMStreams(sess)

	d.sessionsMu.Lock()
	d.sessions[params.SessionID] = sess
	d.sessionsMu.Unlock()

	cleanupBridge := func() {
		d.removeSession(params.SessionID)
		sess.close()
	}

	healthCtx, healthCancel := context.WithTimeout(opCtx, 15*time.Second)
	var health protocol.VMHealthResult
	if err := vmRPC.Call(healthCtx, "vm.health", nil, &health); err != nil {
		healthCancel()
		cleanupBridge()
		return nil, fmt.Errorf("vm.health on resume %s: %w", instanceName, err)
	}
	healthCancel()

	// Re-inject fresh runtime env, auth, LLM proxy config, and git guardrails
	// via vm.resume without touching preserved workspace state. The CLI adapter
	// will auto-start cleanly on the next vm.agent.send_message turn.
	gitToken := d.resolveGitToken(opCtx, params.GitToken)
	resumeParams := protocol.SessionResumeParams{
		SessionID:       params.SessionID,
		InstanceName:    instanceName,
		CLIAdapter:      params.CLIAdapter,
		BlueprintYAML:   params.BlueprintYAML,
		RuntimeEnv:      params.RuntimeEnv,
		LLMProxyToken:   params.LLMProxyToken,
		LLMProxy:        llmProxy,
		ClaudeAuth:      authBundle,
		GitToken:        gitToken,
		ProtectBranches: params.ProtectBranches,
	}
	resumeCtx, resumeCancel := context.WithTimeout(opCtx, defaultResumeTimeout)
	if err := vmRPC.Call(resumeCtx, "vm.resume", resumeParams, nil); err != nil {
		resumeCancel()
		cleanupBridge()
		return nil, fmt.Errorf("vm.resume %s: %w", instanceName, redactTokenErr(err, gitToken))
	}
	resumeCancel()

	// Do NOT arm the active-turn watchdog on bare resume: no agent turn is running
	// yet. The watchdog will arm automatically when a user message transitions the
	// session into StateRunning.
	d.notifySessionState(protocol.SessionStateNotification{
		SessionID:    params.SessionID,
		State:        protocol.StateReadyForReview,
		Reason:       "resumed",
		InstanceName: instanceName,
	})

	d.logger.Printf("resumed session %s on instance %s (auth_mode=%s)", params.SessionID, instanceName, authBundle.Mode)
	return map[string]any{"ok": true, "instance_name": instanceName}, nil
}

func (d *Daemon) handleSnapshotBuild(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SnapshotBuildParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid snapshot build params: %w", err)
	}
	if strings.TrimSpace(params.RepoURL) == "" {
		return nil, errors.New("repo_url is required for snapshot build")
	}

	if strings.TrimSpace(params.BlueprintYAML) != "" {
		bp, err := blueprint.Parse([]byte(params.BlueprintYAML))
		if err != nil {
			return nil, fmt.Errorf("parse blueprint_yaml: %w", err)
		}
		if params.RuntimeType == "" {
			params.RuntimeType = bp.Runtime.Type
		}
		if params.VCPU <= 0 {
			params.VCPU = bp.Runtime.VCPU
		}
		if params.MemoryMB <= 0 {
			params.MemoryMB = bp.MemoryMB()
		}
		if params.DiskGB <= 0 {
			params.DiskGB = bp.DiskGB()
		}
	}

	if params.RuntimeType == "" {
		params.RuntimeType = string(sandbox.RuntimeVM)
	}
	if params.VCPU <= 0 {
		params.VCPU = 2
	}
	if params.MemoryMB <= 0 {
		params.MemoryMB = 4096
	}
	if params.DiskGB <= 0 {
		params.DiskGB = 25
	}

	var runtimeType sandbox.RuntimeType
	var imageAlias string
	switch strings.ToLower(strings.TrimSpace(params.RuntimeType)) {
	case string(sandbox.RuntimeVM):
		runtimeType = sandbox.RuntimeVM
		imageAlias = d.cfg.BaseImageVM
	case string(sandbox.RuntimeContainer):
		runtimeType = sandbox.RuntimeContainer
		imageAlias = d.cfg.BaseImageContainer
	default:
		return nil, fmt.Errorf("unsupported runtime_type %q", params.RuntimeType)
	}

	projSlug := sanitizeIdentifier(params.ProjectID, 12)
	if projSlug == "" {
		projSlug = "proj"
	}
	snapShort := shortSessionID(params.SnapshotID)
	tplName := fmt.Sprintf("litchi-tpl-%s-%s", projSlug, snapShort)
	snapName := "snap-" + snapShort
	sourceName := tplName + "/" + snapName

	opCtx, opCancel := context.WithTimeout(d.runContext(), 15*time.Minute)
	defer opCancel()

	spec := sandbox.CreateSpec{
		Name:        tplName,
		RuntimeType: runtimeType,
		ImageAlias:  imageAlias,
		Profile:     d.cfg.Profile,
		VCPU:        params.VCPU,
		MemoryMB:    params.MemoryMB,
		DiskGB:      params.DiskGB,
	}
	if err := d.cfg.Driver.Create(opCtx, spec); err != nil {
		return nil, fmt.Errorf("create template sandbox %s: %w", tplName, err)
	}

	cleanupTemplate := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = d.cfg.Driver.Stop(cleanCtx, tplName, true)
		_ = d.cfg.Driver.Delete(cleanCtx, tplName)
	}

	if err := d.cfg.Driver.Start(opCtx, tplName); err != nil {
		cleanupTemplate()
		return nil, fmt.Errorf("start template sandbox %s: %w", tplName, err)
	}
	if err := d.cfg.Driver.WaitReady(opCtx, tplName, defaultWaitReadyTimeout); err != nil {
		cleanupTemplate()
		return nil, fmt.Errorf("wait template sandbox ready %s: %w", tplName, err)
	}

	bridgeCtx, bridgeCancel := context.WithCancel(opCtx)
	bridgeConn, err := d.cfg.Driver.OpenBridge(bridgeCtx, tplName)
	if err != nil {
		bridgeCancel()
		cleanupTemplate()
		return nil, fmt.Errorf("open template bridge %s: %w", tplName, err)
	}
	vmMux, err := yamux.Client(bridgeConn, protocol.YamuxConfig())
	if err != nil {
		_ = bridgeConn.Close()
		bridgeCancel()
		cleanupTemplate()
		return nil, fmt.Errorf("create template yamux %s: %w", tplName, err)
	}
	rpcStream, err := vmMux.Open()
	if err != nil {
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		bridgeCancel()
		cleanupTemplate()
		return nil, fmt.Errorf("open template rpc stream %s: %w", tplName, err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		bridgeCancel()
		cleanupTemplate()
		return nil, fmt.Errorf("write template rpc header %s: %w", tplName, err)
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	go func() { _ = vmRPC.Serve() }()

	closeBridge := func() {
		_ = vmRPC.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		bridgeCancel()
	}

	healthCtx, healthCancel := context.WithTimeout(opCtx, 15*time.Second)
	var health protocol.VMHealthResult
	if err := vmRPC.Call(healthCtx, "vm.health", nil, &health); err != nil {
		healthCancel()
		closeBridge()
		cleanupTemplate()
		return nil, fmt.Errorf("template vm.health %s: %w", tplName, err)
	}
	healthCancel()

	// SECURITY: Golden Snapshot builds NEVER receive general runtime secrets,
	// Vault Env, ClaudeAuth, or LLMProxy credentials. GitToken is transient,
	// memory-only, used strictly via ephemeral GIT_ASKPASS for git clone/fetch,
	// and never exposed to build.commands or written to disk.
	gitToken := d.resolveGitToken(opCtx, params.GitToken)
	var buildRes protocol.VMSnapshotBuildStepsResult
	if err := vmRPC.Call(opCtx, "vm.snapshot.build_steps", protocol.VMSnapshotBuildStepsParams{
		RepoURL:       params.RepoURL,
		DefaultBranch: params.DefaultBranch,
		BlueprintYAML: params.BlueprintYAML,
		GitToken:      gitToken,
	}, &buildRes); err != nil {
		closeBridge()
		cleanupTemplate()
		return nil, fmt.Errorf("template vm.snapshot.build_steps %s: %w", tplName, redactTokenErr(err, gitToken))
	}

	closeBridge()

	// Cleanly stop template so filesystem state is flushed before taking the immutable snapshot.
	stopCtx, stopCancel := context.WithTimeout(opCtx, 45*time.Second)
	if err := d.cfg.Driver.Stop(stopCtx, tplName, false); err != nil {
		if fErr := d.cfg.Driver.Stop(stopCtx, tplName, true); fErr != nil {
			stopCancel()
			cleanupTemplate()
			return nil, fmt.Errorf("stop template sandbox %s: %w", tplName, fErr)
		}
	}
	stopCancel()

	if err := d.cfg.Driver.CreateSnapshot(opCtx, tplName, snapName); err != nil {
		cleanupTemplate()
		return nil, fmt.Errorf("create snapshot %s: %w", sourceName, err)
	}

	d.logger.Printf("built golden snapshot %s (commit=%s)", sourceName, buildRes.BaseCommitSHA)
	return &protocol.SnapshotBuildResult{
		IncusSourceName: sourceName,
		BaseCommitSHA:   buildRes.BaseCommitSHA,
	}, nil
}

func (d *Daemon) handleSnapshotDelete(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SnapshotDeleteParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid snapshot delete params: %w", err)
	}
	src := strings.TrimSpace(params.IncusSourceName)
	if src == "" {
		return nil, errors.New("incus_source_name is required")
	}

	instName, snapName, hasSlash := strings.Cut(src, "/")
	delCtx, cancel := context.WithTimeout(d.runContext(), 45*time.Second)
	defer cancel()

	if err := d.cfg.Driver.DeleteSnapshot(delCtx, instName, snapName); err != nil {
		return nil, fmt.Errorf("delete snapshot %s: %w", src, err)
	}
	// Each snapshot build uses a dedicated template instance (litchi-tpl-*), so
	// remove the stopped template once its snapshot is deleted to reclaim disk.
	if hasSlash && strings.HasPrefix(instName, "litchi-tpl-") {
		_ = d.cfg.Driver.Delete(delCtx, instName)
	}
	return map[string]any{"ok": true}, nil
}

func (d *Daemon) acceptVMStreams(sess *activeSession) {
	vmMux := sess.getMux()
	if vmMux == nil {
		return
	}
	for {
		vmStream, err := vmMux.Accept()
		if err != nil {
			if !sess.isClosed() && !errors.Is(err, io.EOF) && !errors.Is(err, yamux.ErrSessionShutdown) {
				d.logger.Printf("accept vm yamux stream for session %s error: %v", sess.sessionID, err)
			}
			return
		}
		go d.handleVMStream(sess, vmStream)
	}
}

func (d *Daemon) handleVMStream(sess *activeSession, vmStream io.ReadWriteCloser) {
	hdr, err := protocol.ReadStreamHeader(vmStream)
	if err != nil {
		_ = vmStream.Close()
		return
	}

	switch hdr.Kind {
	case protocol.StreamLLMProxy:
		// Confine stream strictly to the originating session so a VM cannot
		// spoof another session's ID.
		if hdr.SessionID != "" && sess.sessionID != "" && hdr.SessionID != sess.sessionID {
			d.logger.Printf("vm llm_proxy stream rejected: session mismatch (%q != %q)", hdr.SessionID, sess.sessionID)
			_ = vmStream.Close()
			return
		}
		hdr.SessionID = sess.sessionID

		srvMux := d.getServerMux()
		if srvMux == nil {
			_ = vmStream.Close()
			return
		}
		srvStream, err := srvMux.Open()
		if err != nil {
			d.logger.Printf("open server llm_proxy stream for session %s failed: %v", sess.sessionID, err)
			_ = vmStream.Close()
			return
		}
		if err := protocol.WriteStreamHeader(srvStream, hdr); err != nil {
			_ = srvStream.Close()
			_ = vmStream.Close()
			return
		}
		splice(vmStream, srvStream)
	default:
		d.logger.Printf("unexpected vm-initiated stream kind %q from session %s", hdr.Kind, sess.sessionID)
		_ = vmStream.Close()
	}
}

func (d *Daemon) handleSessionDestroy(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.SessionActionParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid destroy params: %w", err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, errors.New("session_id is required")
	}

	sess := d.removeSession(params.SessionID)
	instanceName := ""
	if sess != nil {
		instanceName = sess.instanceName
		if vmRPC := sess.getRPC(); vmRPC != nil {
			stopAgentCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_ = vmRPC.Call(stopAgentCtx, "vm.agent.stop", protocol.SessionActionParams{
				SessionID: params.SessionID,
				Force:     true,
			}, nil)
			cancel()
		}
		sess.close()
	} else {
		instanceName = d.findManagedInstanceForSession(ctx, params.SessionID)
	}

	if instanceName != "" {
		destroyCtx, cancel := context.WithTimeout(d.runContext(), 45*time.Second)
		_ = d.cfg.Driver.Stop(destroyCtx, instanceName, true)
		err := d.cfg.Driver.Delete(destroyCtx, instanceName)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("delete sandbox %s: %w", instanceName, err)
		}
	}

	return map[string]any{"ok": true}, nil
}

func (d *Daemon) findManagedInstanceForSession(ctx context.Context, sessionID string) string {
	candidate := instanceNameForSession(sessionID)
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	listed, err := d.cfg.Driver.ListManaged(listCtx)
	cancel()
	if err != nil {
		return ""
	}
	for _, name := range listed {
		if name == candidate {
			return name
		}
	}
	return ""
}

func (d *Daemon) acceptServerStreams(ctx context.Context, srvMux *yamux.Session) {
	for {
		stream, err := srvMux.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, io.EOF) && !errors.Is(err, yamux.ErrSessionShutdown) {
				d.logger.Printf("accept server yamux stream error: %v", err)
			}
			return
		}
		go d.handleServerStream(stream)
	}
}

func (d *Daemon) handleServerStream(srvStream io.ReadWriteCloser) {
	hdr, err := protocol.ReadStreamHeader(srvStream)
	if err != nil {
		_ = srvStream.Close()
		return
	}

	switch hdr.Kind {
	case protocol.StreamPTY, protocol.StreamTCPDial:
		if hdr.Kind == protocol.StreamTCPDial && !isLoopbackTarget(hdr.Target) {
			d.logger.Printf("stream tcp_dial rejected: non-loopback target %q", hdr.Target)
			_ = srvStream.Close()
			return
		}
		sess := d.getSession(hdr.SessionID)
		if sess == nil {
			d.logger.Printf("stream %s rejected: session %s not active", hdr.Kind, hdr.SessionID)
			_ = srvStream.Close()
			return
		}
		vmMux := sess.getMux()
		if vmMux == nil {
			_ = srvStream.Close()
			return
		}
		vmStream, err := vmMux.Open()
		if err != nil {
			d.logger.Printf("open vm stream (%s) for session %s failed: %v", hdr.Kind, hdr.SessionID, err)
			_ = srvStream.Close()
			return
		}
		if err := protocol.WriteStreamHeader(vmStream, hdr); err != nil {
			_ = vmStream.Close()
			_ = srvStream.Close()
			return
		}
		splice(srvStream, vmStream)
	default:
		d.logger.Printf("unexpected server stream kind %q", hdr.Kind)
		_ = srvStream.Close()
	}
}

func splice(a, b io.ReadWriteCloser) {
	defer a.Close()
	defer b.Close()

	type closeWriter interface {
		CloseWrite() error
	}

	var wg sync.WaitGroup
	wg.Add(2)

	copyOne := func(dst, src io.ReadWriteCloser) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}

	go copyOne(a, b)
	go copyOne(b, a)
	wg.Wait()
}

func isLoopbackTarget(target string) bool {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(target))
	if err != nil || host != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(portStr)
	return err == nil && port >= 1 && port <= 65535
}

func filterManagedNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if strings.HasPrefix(n, "litchi-") {
			out = append(out, n)
		}
	}
	return out
}

func shortSessionID(sessionID string) string {
	s := strings.ToLower(strings.TrimSpace(sessionID))
	if _, err := uuid.Parse(s); err == nil {
		return strings.ReplaceAll(s, "-", "")[:12]
	}
	clean := sanitizeIdentifier(s, 24)
	if clean == "" {
		return strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	return clean
}

func instanceNameForSession(sessionID string) string {
	return "litchi-" + shortSessionID(sessionID)
}

func sanitizeIdentifier(raw string, maxLen int) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if maxLen > 0 && len(out) > maxLen {
		out = strings.TrimRight(out[:maxLen], "-")
	}
	return out
}
