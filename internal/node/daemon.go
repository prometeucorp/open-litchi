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
	"github.com/prometeucorp/open-litchi/internal/sanitize"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	defaultBaseImageVM        = "litchi-base-vm"
	defaultBaseImageContainer = "litchi-base-container"
	defaultProfile            = "litchi-isolated"
	defaultHeartbeatInterval  = 15 * time.Second
	defaultWaitReadyTimeout   = 2 * time.Minute
	defaultSetupTimeout       = 15 * time.Minute
	defaultResumeTimeout      = 6 * time.Minute
	defaultSnapshotTimeout    = 20 * time.Minute
	pendingStatusTTL          = 1 * time.Hour
)

// VMForwarderFunc handles an upstream JSON-RPC call initiated by a VM Agent for envID.
type VMForwarderFunc func(ctx context.Context, envID string, rawParams json.RawMessage) (any, error)

// VMStreamHandlerFunc handles an upstream yamux stream opened by a VM Agent for envID.
type VMStreamHandlerFunc func(envID string, hdr protocol.StreamHeader, vmStream io.ReadWriteCloser)

// EnvLifecycleHook runs before an environment is stopped, hibernated, or destroyed
// while its VM RPC bridge is still live so extensions (such as L2 nodeplugin) can
// gracefully halt agents without coupling L1 to L2.
type EnvLifecycleHook func(ctx context.Context, envID string, force bool)

// Config configures a Layer 1 Node Daemon instance.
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
	GitAuthMode        string
	GHBin              string
	HeartbeatInterval  time.Duration
	UpdateHooks        SelfUpdateHooks
}

// Daemon maintains the outbound tunnel to the Control Plane and manages
// Layer 1 sandbox environments, Golden Snapshots, and multiplexed streams.
type Daemon struct {
	cfg    Config
	logger *log.Logger

	runMu  sync.RWMutex
	runCtx context.Context

	connMu sync.RWMutex
	srvMux *yamux.Session
	srvRPC *protocol.RPCConn

	envsMu sync.RWMutex
	envs   map[string]*activeEnv

	extMu                sync.RWMutex
	autonomousSupported  bool
	extServerRPC         map[string]protocol.RPCHandler
	extVMForwarders      map[string]VMForwarderFunc
	extVMStreamHandlers  map[protocol.StreamKind]VMStreamHandlerFunc
	beforeHibernateHooks []EnvLifecycleHook
	beforeStopHooks      []EnvLifecycleHook
	beforeDestroyHooks   []EnvLifecycleHook

	baseImgMu        sync.Mutex
	baseImgCheckedAt time.Time
	baseImgReady     bool
	baseImgInfoText  string

	updateMu        sync.Mutex
	selfUpdating    bool
	baseImgUpdating bool
	baseImgProgress baseImageProgressState

	pendingMu        sync.Mutex
	pendingSnapshots map[string]*pendingSnapshotStatus
	pendingEnvStates map[string]*pendingEnvState
}

type pendingSnapshotStatus struct {
	notif     protocol.SnapshotStatusNotification
	seq       uint64
	updatedAt time.Time
	delivered bool
}

type pendingEnvState struct {
	notif     protocol.EnvStateNotification
	seq       uint64
	updatedAt time.Time
	delivered bool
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

type activeEnv struct {
	envID string
	ref   sandbox.InstanceRef

	mu         sync.Mutex
	bridgeConn io.ReadWriteCloser
	vmMux      *yamux.Session
	vmRPC      *protocol.RPCConn
	cancel     context.CancelFunc
	closed     bool
}

func (e *activeEnv) close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	rpcConn := e.vmRPC
	mux := e.vmMux
	bridge := e.bridgeConn
	cancel := e.cancel
	e.mu.Unlock()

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

func (e *activeEnv) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

func (e *activeEnv) getMux() *yamux.Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	return e.vmMux
}

func (e *activeEnv) getRPC() *protocol.RPCConn {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	return e.vmRPC
}

// New constructs a pure Layer 1 Node Daemon with sane defaults applied.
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
	if strings.TrimSpace(cfg.GitAuthMode) == "" {
		cfg.GitAuthMode = GitAuthModeNone
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}

	return &Daemon{
		cfg:                 cfg,
		logger:              log.New(os.Stderr, "[litchi-node] ", log.LstdFlags),
		envs:                make(map[string]*activeEnv),
		extServerRPC:        make(map[string]protocol.RPCHandler),
		extVMForwarders:     make(map[string]VMForwarderFunc),
		extVMStreamHandlers: make(map[protocol.StreamKind]VMStreamHandlerFunc),
		pendingSnapshots:    make(map[string]*pendingSnapshotStatus),
		pendingEnvStates:    make(map[string]*pendingEnvState),
	}
}

// --- Layer 2 IoC Extension Surface ---

// SetAutonomousSupported sets whether this node advertises L2 autonomous runner support.
func (d *Daemon) SetAutonomousSupported(supported bool) {
	d.extMu.Lock()
	d.autonomousSupported = supported
	d.extMu.Unlock()
}

// AutonomousSupported reports whether L2 autonomous support is advertised.
func (d *Daemon) AutonomousSupported() bool {
	d.extMu.RLock()
	v := d.autonomousSupported
	d.extMu.RUnlock()
	return v
}

// RegisterServerRPCHandler registers a Server -> Node JSON-RPC handler (used by L2 nodeplugin).
func (d *Daemon) RegisterServerRPCHandler(method string, h protocol.RPCHandler) {
	if strings.TrimSpace(method) == "" || h == nil {
		return
	}
	d.extMu.Lock()
	d.extServerRPC[method] = h
	d.extMu.Unlock()

	if srvRPC := d.getServerRPC(); srvRPC != nil {
		srvRPC.Handle(method, h)
	}
}

// RegisterVMForwarder registers a VM -> Server JSON-RPC handler applied to all VM bridges.
func (d *Daemon) RegisterVMForwarder(method string, h VMForwarderFunc) {
	if strings.TrimSpace(method) == "" || h == nil {
		return
	}
	d.extMu.Lock()
	d.extVMForwarders[method] = h
	d.extMu.Unlock()

	d.envsMu.RLock()
	active := make([]*activeEnv, 0, len(d.envs))
	for _, env := range d.envs {
		active = append(active, env)
	}
	d.envsMu.RUnlock()

	for _, env := range active {
		if vmRPC := env.getRPC(); vmRPC != nil {
			envID := env.envID
			vmRPC.Handle(method, func(ctx context.Context, raw json.RawMessage) (any, error) {
				return h(ctx, envID, raw)
			})
		}
	}
}

// RegisterVMStreamHandler registers a handler for VM-initiated yamux streams of kind
// (such as L2 StreamLLMProxy).
func (d *Daemon) RegisterVMStreamHandler(kind protocol.StreamKind, h VMStreamHandlerFunc) {
	if kind == "" || h == nil {
		return
	}
	d.extMu.Lock()
	d.extVMStreamHandlers[kind] = h
	d.extMu.Unlock()
}

// RegisterEnvBeforeHibernateHook registers a hook invoked before hibernating an environment.
func (d *Daemon) RegisterEnvBeforeHibernateHook(fn EnvLifecycleHook) {
	if fn == nil {
		return
	}
	d.extMu.Lock()
	d.beforeHibernateHooks = append(d.beforeHibernateHooks, fn)
	d.extMu.Unlock()
}

// RegisterEnvBeforeStopHook registers a hook invoked before stopping an environment.
func (d *Daemon) RegisterEnvBeforeStopHook(fn EnvLifecycleHook) {
	if fn == nil {
		return
	}
	d.extMu.Lock()
	d.beforeStopHooks = append(d.beforeStopHooks, fn)
	d.extMu.Unlock()
}

// RegisterEnvBeforeDestroyHook registers a hook invoked before destroying an environment.
func (d *Daemon) RegisterEnvBeforeDestroyHook(fn EnvLifecycleHook) {
	if fn == nil {
		return
	}
	d.extMu.Lock()
	d.beforeDestroyHooks = append(d.beforeDestroyHooks, fn)
	d.extMu.Unlock()
}

// GetEnvRPC returns the live VM Agent JSON-RPC connection for an active environment.
func (d *Daemon) GetEnvRPC(envID string) (*protocol.RPCConn, bool) {
	env := d.getEnv(envID)
	if env == nil {
		return nil, false
	}
	vmRPC := env.getRPC()
	if vmRPC == nil {
		return nil, false
	}
	return vmRPC, true
}

// GetEnvMux returns the live VM yamux session for an active environment.
func (d *Daemon) GetEnvMux(envID string) (*yamux.Session, bool) {
	env := d.getEnv(envID)
	if env == nil {
		return nil, false
	}
	mux := env.getMux()
	if mux == nil {
		return nil, false
	}
	return mux, true
}

// GetEnvInstanceRef returns the sandbox InstanceRef for an active environment.
func (d *Daemon) GetEnvInstanceRef(envID string) (sandbox.InstanceRef, bool) {
	env := d.getEnv(envID)
	if env == nil {
		return sandbox.InstanceRef{}, false
	}
	return env.ref, true
}

// ForwardToServer forwards a JSON-RPC request from this node (or an L2 plugin) to the Control Plane.
func (d *Daemon) ForwardToServer(ctx context.Context, method string, rawParams json.RawMessage) (any, error) {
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

// NotifyServer sends a fire-and-forget JSON-RPC notification to the Control Plane.
func (d *Daemon) NotifyServer(method string, params any) error {
	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return errors.New("control plane disconnected")
	}
	return srvRPC.Notify(method, params)
}

// OpenServerStream opens a new yamux stream toward the Control Plane and writes hdr.
func (d *Daemon) OpenServerStream(hdr protocol.StreamHeader) (io.ReadWriteCloser, error) {
	srvMux := d.getServerMux()
	if srvMux == nil {
		return nil, errors.New("control plane tunnel disconnected")
	}
	srvStream, err := srvMux.Open()
	if err != nil {
		return nil, err
	}
	if err := protocol.WriteStreamHeader(srvStream, hdr); err != nil {
		_ = srvStream.Close()
		return nil, err
	}
	return srvStream, nil
}

// RunContext returns the daemon's active lifecycle context (or context.Background if not yet running).
func (d *Daemon) RunContext() context.Context {
	return d.runContext()
}

// --- Core Lifecycle ---

// Run connects to the Control Plane over WebSocket and maintains the tunnel
// with exponential backoff until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	if strings.TrimSpace(d.cfg.ServerURL) == "" {
		return errors.New("server URL is required")
	}
	if d.cfg.Driver == nil {
		return errors.New("sandbox driver is required")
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
		d.closeAllEnvBridges()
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

func (d *Daemon) closeAllEnvBridges() {
	d.envsMu.Lock()
	list := make([]*activeEnv, 0, len(d.envs))
	for id, e := range d.envs {
		list = append(list, e)
		delete(d.envs, id)
	}
	d.envsMu.Unlock()

	for _, e := range list {
		e.close()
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

	return d.ServeConn(connCtx, netConn)
}

// ServeConn runs the node yamux/JSON-RPC session over an already-established
// full-duplex transport (WebSocket NetConn or in-process net.Pipe for direct cloud nodes).
func (d *Daemon) ServeConn(ctx context.Context, conn io.ReadWriteCloser) (registered bool, err error) {
	if d.cfg.Driver == nil {
		return false, errors.New("sandbox driver is required")
	}

	d.runMu.Lock()
	var runCancel context.CancelFunc
	if d.runCtx == nil {
		d.runCtx, runCancel = context.WithCancel(ctx)
	}
	d.runMu.Unlock()
	if runCancel != nil {
		defer func() {
			runCancel()
			d.runMu.Lock()
			d.runCtx = nil
			d.runMu.Unlock()
			d.closeAllEnvBridges()
		}()
	}

	srvMux, err := yamux.Client(conn, protocol.YamuxConfig())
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
	managed := d.reconcileManagedInstances(ctx)
	caps := d.collectCapabilities(ctx, managed)

	regCtx, regCancel := context.WithTimeout(ctx, 15*time.Second)
	var regRes protocol.NodeRegisterResult
	err = srvRPC.Call(regCtx, protocol.RPCServerNodeRegister, protocol.NodeRegisterParams{
		NodeID:       d.cfg.NodeID,
		Name:         d.cfg.NodeName,
		Tags:         d.cfg.Tags,
		Capabilities: caps,
	}, &regRes)
	regCancel()
	if err != nil {
		return false, fmt.Errorf("%s: %w", protocol.RPCServerNodeRegister, err)
	}
	if !regRes.Accepted {
		return false, errors.New("server rejected node registration")
	}
	registered = true
	d.logger.Printf("registered node %s (%s) driver=%s autonomous=%t managed=%d active=%d",
		d.cfg.NodeID, d.cfg.NodeName, caps.Driver, caps.AutonomousSupported, len(managed), caps.ActiveEnvironments)

	go d.acceptServerStreams(ctx, srvMux)
	go d.replayPendingStatuses(ctx)

	ticker := time.NewTicker(d.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return registered, ctx.Err()
		case serveErr := <-rpcDone:
			return registered, fmt.Errorf("rpc stream closed: %w", serveErr)
		case <-srvMux.CloseChan():
			return registered, errors.New("yamux session closed")
		case <-ticker.C:
			hbCaps := d.collectCapabilities(ctx, nil)
			if err := srvRPC.Notify(protocol.RPCServerNodeHeartbeat, protocol.NodeHeartbeatParams{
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
	// Layer 1 Environment Hub RPCs
	rpcConn.Handle(protocol.RPCNodeEnvCreate, d.handleEnvCreate)
	rpcConn.Handle(protocol.RPCNodeEnvStop, d.handleEnvStop)
	rpcConn.Handle(protocol.RPCNodeEnvHibernate, d.handleEnvHibernate)
	rpcConn.Handle(protocol.RPCNodeEnvResume, d.handleEnvResume)
	rpcConn.Handle(protocol.RPCNodeEnvDestroy, d.handleEnvDestroy)
	rpcConn.Handle(protocol.RPCNodeEnvGitDiff, d.proxyEnvToVM(protocol.RPCVMGitDiff))
	rpcConn.Handle(protocol.RPCNodeEnvGitPush, d.handleEnvGitPush)
	rpcConn.Handle(protocol.RPCNodeEnvServices, d.proxyEnvToVM(protocol.RPCVMServicesStatus))
	rpcConn.Handle(protocol.RPCNodeEnvServiceRestart, d.proxyEnvToVM(protocol.RPCVMServicesRestart))
	rpcConn.Handle(protocol.RPCNodeEnvSSHKeys, d.proxyEnvToVM(protocol.RPCVMSSHKeys))
	rpcConn.Handle(protocol.RPCNodeEnvPTYResize, d.proxyEnvToVM(protocol.RPCVMPTYResize))
	rpcConn.Handle(protocol.RPCNodeSnapshotBuild, d.handleSnapshotBuild)
	rpcConn.Handle(protocol.RPCNodeSnapshotDelete, d.handleSnapshotDelete)
	rpcConn.Handle(protocol.RPCNodeSelfUpdate, d.handleSelfUpdate)
	rpcConn.Handle(protocol.RPCNodeUpdateBaseImage, d.handleUpdateBaseImage)

	// Extension RPCs registered by Layer 2 plugins (e.g. node.run.*)
	d.extMu.RLock()
	for method, h := range d.extServerRPC {
		rpcConn.Handle(method, h)
	}
	d.extMu.RUnlock()
}

func (d *Daemon) collectCapabilities(ctx context.Context, managed []string) protocol.NodeCapabilities {
	if managed == nil {
		listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		listed, err := d.cfg.Driver.ListManaged(listCtx)
		cancel()
		if err == nil {
			managed = extractManagedNames(listed)
		}
	}
	d.envsMu.RLock()
	activeCount := len(d.envs)
	d.envsMu.RUnlock()

	caps := CollectHostCapabilities(ctx, d.cfg.Driver, activeCount, managed)
	caps.Version = version.Version
	caps.AutonomousSupported = d.AutonomousSupported()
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

func (d *Daemon) inspectBaseImage(ctx context.Context) (bool, string) {
	hooks := d.effectiveUpdateHooks()
	im, hasImgMgr := d.cfg.Driver.(sandbox.ImageManager)
	if !hasImgMgr && hooks.BaseImageCheckFn == nil {
		// Drivers without local base images (mock, cloud OCI drivers) are always image-ready.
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

	var (
		ready    bool
		infoText string
	)
	if hooks.BaseImageCheckFn != nil {
		ready = hooks.BaseImageCheckFn(ctx, alias)
	} else {
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		r, info, err := im.CheckBaseImage(checkCtx, alias)
		cancel()
		if err == nil {
			ready = r
			infoText = info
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
	managed := extractManagedNames(listed)
	for _, st := range listed {
		instName := st.Ref.Name
		if instName == "" {
			instName = st.Ref.ID
		}
		if !strings.HasPrefix(instName, "litchi-") {
			continue
		}
		// Skip snapshot template instances; they are stopped golden templates, not live envs.
		if strings.HasPrefix(instName, "litchi-tpl-") {
			continue
		}
		// Only probe running instances (or unknown state).
		if st.State != "" && st.State != "running" {
			continue
		}
		if d.hasActiveInstance(instName) {
			continue
		}
		d.tryReconcileInstance(ctx, st)
	}
	return managed
}

func (d *Daemon) tryReconcileInstance(ctx context.Context, st sandbox.InstanceStatus) {
	envCtx, envCancel := context.WithCancel(d.runContext())
	probeTimer := time.AfterFunc(5*time.Second, envCancel)

	bridge, err := d.cfg.Driver.OpenBridge(envCtx, st.Ref)
	if err != nil {
		probeTimer.Stop()
		envCancel()
		return
	}

	vmMux, err := yamux.Client(bridge, protocol.YamuxConfig())
	if err != nil {
		probeTimer.Stop()
		_ = bridge.Close()
		envCancel()
		return
	}

	rpcStream, err := vmMux.Open()
	if err != nil {
		probeTimer.Stop()
		_ = vmMux.Close()
		_ = bridge.Close()
		envCancel()
		return
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		probeTimer.Stop()
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridge.Close()
		envCancel()
		return
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	env := &activeEnv{
		ref:        st.Ref,
		bridgeConn: bridge,
		vmMux:      vmMux,
		vmRPC:      vmRPC,
		cancel:     envCancel,
	}
	go d.watchEnvRPC(env)

	healthCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	var health protocol.VMHealthResult
	err = vmRPC.Call(healthCtx, protocol.RPCVMHealth, nil, &health)
	cancel()

	// VMHealthResult.UnmarshalJSON automatically maps legacy v0.2.0 "session_id" -> EnvID.
	envID := strings.TrimSpace(health.EnvID)
	if envID == "" {
		envID = strings.TrimSpace(st.EnvID)
	}
	if !probeTimer.Stop() || err != nil || !health.OK || envID == "" {
		env.close()
		return
	}

	env.envID = envID
	d.registerVMForwarders(env, vmRPC)

	d.envsMu.Lock()
	if _, exists := d.envs[env.envID]; exists {
		d.envsMu.Unlock()
		env.close()
		return
	}
	d.envs[env.envID] = env
	d.envsMu.Unlock()

	go d.acceptVMStreams(env)

	d.logger.Printf("reconciled running instance %s for environment %s", st.Ref.Name, env.envID)
}

func (d *Daemon) hasActiveInstance(instName string) bool {
	d.envsMu.RLock()
	defer d.envsMu.RUnlock()
	for _, e := range d.envs {
		if e.ref.Name == instName || e.ref.ID == instName {
			return true
		}
	}
	return false
}

func (d *Daemon) getEnv(envID string) *activeEnv {
	d.envsMu.RLock()
	e := d.envs[envID]
	d.envsMu.RUnlock()
	return e
}

func (d *Daemon) removeEnv(envID string) *activeEnv {
	d.envsMu.Lock()
	e := d.envs[envID]
	delete(d.envs, envID)
	d.envsMu.Unlock()
	return e
}

func (d *Daemon) fireLifecycleHooks(ctx context.Context, hooks []EnvLifecycleHook, envID string, force bool) {
	for _, fn := range hooks {
		fn(ctx, envID, force)
	}
}

func (d *Daemon) snapshotBeforeHibernateHooks() []EnvLifecycleHook {
	d.extMu.RLock()
	out := append([]EnvLifecycleHook(nil), d.beforeHibernateHooks...)
	d.extMu.RUnlock()
	return out
}

func (d *Daemon) snapshotBeforeStopHooks() []EnvLifecycleHook {
	d.extMu.RLock()
	out := append([]EnvLifecycleHook(nil), d.beforeStopHooks...)
	d.extMu.RUnlock()
	return out
}

func (d *Daemon) snapshotBeforeDestroyHooks() []EnvLifecycleHook {
	d.extMu.RLock()
	out := append([]EnvLifecycleHook(nil), d.beforeDestroyHooks...)
	d.extMu.RUnlock()
	return out
}

// --- Layer 1 Environment Lifecycle RPC Handlers ---

func (d *Daemon) handleEnvCreate(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.EnvCreateParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid env create params: %w", err)
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}
	if existing := d.getEnv(params.EnvID); existing != nil {
		return nil, fmt.Errorf("environment %s is already active on this node", params.EnvID)
	}

	// Apply L1 defaults from optional blueprint YAML (zero L2 Agent decoding).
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

	runtimeType, imageRef, err := d.resolveRuntimeAndImage(params.RuntimeType)
	if err != nil {
		return nil, err
	}

	instanceName := instanceNameForEnv(params.EnvID)
	branchName := params.BranchName
	if strings.TrimSpace(branchName) == "" {
		branchName = "litchi/" + shortEnvID(params.EnvID)
	}

	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:        params.EnvID,
		State:        protocol.EnvStateCreating,
		InstanceName: instanceName,
	})

	opCtx, opCancel := context.WithTimeout(d.runContext(), defaultSetupTimeout+defaultWaitReadyTimeout)
	defer opCancel()

	failCreate := func(err error, redactTokens ...string) (any, error) {
		redacted := sanitize.RedactError(err, redactTokens...)
		d.notifyEnvState(protocol.EnvStateNotification{
			EnvID:        params.EnvID,
			State:        protocol.EnvStateError,
			Reason:       redacted.Error(),
			InstanceName: instanceName,
		})
		return nil, redacted
	}

	spec := sandbox.CreateSpec{
		EnvID:       params.EnvID,
		Name:        instanceName,
		RuntimeType: runtimeType,
		Image:       imageRef,
		Profile:     d.cfg.Profile,
		Region:      strings.TrimSpace(params.Region),
		VCPU:        params.VCPU,
		MemoryMB:    params.MemoryMB,
		DiskGB:      params.DiskGB,
		Labels: map[string]string{
			"litchi.managed": "true",
			"litchi.env_id":  params.EnvID,
		},
		ProviderOpts: params.ProviderOpts,
	}

	var ref sandbox.InstanceRef
	if snapSource := strings.TrimSpace(params.SnapshotSourceName); snapSource != "" {
		snapper, ok := d.cfg.Driver.(sandbox.Snapshotter)
		if !ok {
			return failCreate(fmt.Errorf("create sandbox %s from snapshot %s: %w", instanceName, snapSource, sandbox.ErrUnsupported))
		}
		ref, err = snapper.CreateFromSnapshot(opCtx, spec, snapSource)
		if err != nil {
			return failCreate(fmt.Errorf("create sandbox %s from snapshot %s: %w", instanceName, snapSource, err))
		}
	} else {
		ref, err = d.cfg.Driver.Create(opCtx, spec)
		if err != nil {
			return failCreate(fmt.Errorf("create sandbox %s: %w", instanceName, err))
		}
	}
	if ref.Name == "" {
		ref.Name = instanceName
	}
	if ref.ID == "" {
		ref.ID = instanceName
	}

	var env *activeEnv
	cleanupOnError := func() {
		if env != nil {
			d.removeEnv(params.EnvID)
			env.close()
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = d.cfg.Driver.Stop(cleanCtx, ref, true)
		_ = d.cfg.Driver.Delete(cleanCtx, ref)
	}

	if err := d.cfg.Driver.Start(opCtx, ref); err != nil {
		cleanupOnError()
		return failCreate(fmt.Errorf("start sandbox %s: %w", ref.Name, err))
	}

	if err := d.cfg.Driver.WaitReady(opCtx, ref, defaultWaitReadyTimeout); err != nil {
		cleanupOnError()
		return failCreate(fmt.Errorf("wait sandbox ready %s: %w", ref.Name, err))
	}

	// The bridge context must live for the entire environment lifetime, independent
	// of this RPC call's short-lived context.
	envCtx, envCancel := context.WithCancel(d.runContext())
	bridgeConn, err := d.cfg.Driver.OpenBridge(envCtx, ref)
	if err != nil {
		envCancel()
		cleanupOnError()
		return failCreate(fmt.Errorf("open vm bridge %s: %w", ref.Name, err))
	}

	vmMux, err := yamux.Client(bridgeConn, protocol.YamuxConfig())
	if err != nil {
		_ = bridgeConn.Close()
		envCancel()
		cleanupOnError()
		return failCreate(fmt.Errorf("create vm yamux %s: %w", ref.Name, err))
	}

	rpcStream, err := vmMux.Open()
	if err != nil {
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		envCancel()
		cleanupOnError()
		return failCreate(fmt.Errorf("open vm rpc stream %s: %w", ref.Name, err))
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{
		Kind:  protocol.StreamRPC,
		EnvID: params.EnvID,
	}); err != nil {
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		envCancel()
		cleanupOnError()
		return failCreate(fmt.Errorf("write vm rpc header %s: %w", ref.Name, err))
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	env = &activeEnv{
		envID:      params.EnvID,
		ref:        ref,
		bridgeConn: bridgeConn,
		vmMux:      vmMux,
		vmRPC:      vmRPC,
		cancel:     envCancel,
	}
	d.registerVMForwarders(env, vmRPC)
	go d.watchEnvRPC(env)
	go d.acceptVMStreams(env)

	d.envsMu.Lock()
	d.envs[params.EnvID] = env
	d.envsMu.Unlock()

	healthCtx, healthCancel := context.WithTimeout(opCtx, 15*time.Second)
	var health protocol.VMHealthResult
	err = vmRPC.Call(healthCtx, protocol.RPCVMHealth, nil, &health)
	healthCancel()
	if err != nil {
		cleanupOnError()
		return failCreate(fmt.Errorf("vm.health %s: %w", ref.Name, err))
	}

	gitToken := d.resolveGitToken(opCtx, params.GitToken)

	setupCtx, setupCancel := context.WithTimeout(opCtx, defaultSetupTimeout)
	var setupRes protocol.VMSetupResult
	err = vmRPC.Call(setupCtx, protocol.RPCVMSetup, protocol.VMSetupParams{
		EnvID:                 params.EnvID,
		Repos:                 params.Repos,
		RepoURL:               params.RepoURL,
		DefaultBranch:         params.DefaultBranch,
		BranchName:            branchName,
		BlueprintYAML:         params.BlueprintYAML,
		Env:                   params.Env,
		RuntimeFiles:          params.RuntimeFiles,
		EphemeralRuntimeFiles: params.EphemeralRuntimeFiles,
		SSHAuthorizedKeys:     params.SSHAuthorizedKeys,
		SSHEnabled:            params.SSHEnabled,
		GitToken:              gitToken,
		ProtectBranches:       params.ProtectBranches,
		Persistent:            params.Persistent,
	}, &setupRes)
	setupCancel()
	if err != nil {
		cleanupOnError()
		return failCreate(fmt.Errorf("vm.setup %s: %w", ref.Name, err), gitToken)
	}

	// NOTE: Layer 1 node.env.create NEVER invokes vm.agent.start.
	// Autonomous runs are started independently by L2 nodeplugin via node.run.start.
	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:            params.EnvID,
		State:            protocol.EnvStateRunning,
		Reason:           "ready",
		InstanceName:     ref.Name,
		SSHHostPublicKey: setupRes.SSHHostPublicKey,
	})

	d.logger.Printf("created environment %s on instance %s (runtime=%s ssh=%t)",
		params.EnvID, ref.Name, runtimeType, params.SSHEnabled)

	return &protocol.EnvCreateResult{
		InstanceName:     ref.Name,
		InstanceID:       ref.ID,
		Region:           ref.Region,
		ProviderMeta:     ref.ProviderMeta,
		SSHHostPublicKey: setupRes.SSHHostPublicKey,
		Services:         setupRes.Services,
	}, nil
}

func (d *Daemon) resolveRuntimeAndImage(raw string) (sandbox.RuntimeType, string, error) {
	rt := sandbox.RuntimeType(strings.ToLower(strings.TrimSpace(raw)))
	if rt == "" {
		rt = sandbox.RuntimeVM
	}
	if d.cfg.Driver != nil {
		supported := d.cfg.Driver.Capabilities().SupportedTypes
		if len(supported) > 0 {
			ok := false
			for _, s := range supported {
				if s == rt {
					ok = true
					break
				}
			}
			if !ok {
				return "", "", fmt.Errorf("driver %s does not support runtime_type %q", d.cfg.Driver.Name(), rt)
			}
		}
	}

	switch rt {
	case sandbox.RuntimeVM, sandbox.RuntimeMicroVM:
		return rt, d.cfg.BaseImageVM, nil
	case sandbox.RuntimeContainer:
		return rt, d.cfg.BaseImageContainer, nil
	default:
		return "", "", fmt.Errorf("unsupported runtime_type %q", raw)
	}
}

func (d *Daemon) registerVMForwarders(env *activeEnv, vmRPC *protocol.RPCConn) {
	envID := env.envID
	instName := env.ref.Name

	vmRPC.Handle(protocol.RPCServerEnvState, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var notif protocol.EnvStateNotification
		if err := json.Unmarshal(raw, &notif); err == nil {
			notif.EnvID = envID
			if notif.InstanceName == "" && instName != "" {
				notif.InstanceName = instName
			}
			if b, mErr := json.Marshal(notif); mErr == nil {
				raw = b
			}
		}
		return d.ForwardToServer(ctx, protocol.RPCServerEnvState, raw)
	})

	vmRPC.Handle(protocol.RPCServerEnvLog, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var notif protocol.EnvLogNotification
		if err := json.Unmarshal(raw, &notif); err == nil {
			notif.EnvID = envID
			if b, mErr := json.Marshal(notif); mErr == nil {
				raw = b
			}
		}
		return d.ForwardToServer(ctx, protocol.RPCServerEnvLog, raw)
	})

	vmRPC.Handle(protocol.RPCServerEnvPreview, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var params protocol.EnvPreviewRegisterParams
		if err := json.Unmarshal(raw, &params); err == nil {
			params.EnvID = envID
			if b, mErr := json.Marshal(params); mErr == nil {
				raw = b
			}
		}
		return d.ForwardToServer(ctx, protocol.RPCServerEnvPreview, raw)
	})

	// Extension forwarders registered by Layer 2 plugins (e.g. server.run.*).
	d.extMu.RLock()
	for method, h := range d.extVMForwarders {
		fn := h
		vmRPC.Handle(method, func(ctx context.Context, raw json.RawMessage) (any, error) {
			return fn(ctx, envID, raw)
		})
	}
	d.extMu.RUnlock()
}

func (d *Daemon) notifyEnvState(notif protocol.EnvStateNotification) {
	var seq uint64
	if notif.EnvID != "" {
		d.pendingMu.Lock()
		if d.pendingEnvStates == nil {
			d.pendingEnvStates = make(map[string]*pendingEnvState)
		}
		if cur, ok := d.pendingEnvStates[notif.EnvID]; ok {
			seq = cur.seq + 1
		} else {
			seq = 1
		}
		d.pendingEnvStates[notif.EnvID] = &pendingEnvState{
			notif:     notif,
			seq:       seq,
			updatedAt: time.Now().UTC(),
			delivered: false,
		}
		d.pendingMu.Unlock()
	}

	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return
	}
	ctx, cancel := context.WithTimeout(d.runContext(), 10*time.Second)
	defer cancel()
	if err := srvRPC.Call(ctx, protocol.RPCServerEnvState, notif, nil); err == nil && notif.EnvID != "" {
		d.pendingMu.Lock()
		if cur, ok := d.pendingEnvStates[notif.EnvID]; ok && cur.seq == seq {
			cur.delivered = true
		}
		d.pendingMu.Unlock()
	}
}

func (d *Daemon) notifySnapshotStatus(notif protocol.SnapshotStatusNotification) {
	var seq uint64
	if notif.SnapshotID != "" {
		d.pendingMu.Lock()
		if d.pendingSnapshots == nil {
			d.pendingSnapshots = make(map[string]*pendingSnapshotStatus)
		}
		if cur, ok := d.pendingSnapshots[notif.SnapshotID]; ok {
			seq = cur.seq + 1
		} else {
			seq = 1
		}
		d.pendingSnapshots[notif.SnapshotID] = &pendingSnapshotStatus{
			notif:     notif,
			seq:       seq,
			updatedAt: time.Now().UTC(),
			delivered: false,
		}
		d.pendingMu.Unlock()
	}

	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return
	}
	ctx, cancel := context.WithTimeout(d.runContext(), 10*time.Second)
	defer cancel()
	if err := srvRPC.Call(ctx, protocol.RPCServerSnapshotStatus, notif, nil); err == nil && notif.SnapshotID != "" {
		d.pendingMu.Lock()
		if cur, ok := d.pendingSnapshots[notif.SnapshotID]; ok && cur.seq == seq {
			cur.delivered = true
		}
		d.pendingMu.Unlock()
	}
}

func (d *Daemon) replayPendingStatuses(ctx context.Context) {
	cutoff := time.Now().UTC().Add(-pendingStatusTTL)
	var snaps []pendingSnapshotStatus
	var envs []pendingEnvState

	d.pendingMu.Lock()
	for id, st := range d.pendingSnapshots {
		if st.updatedAt.Before(cutoff) {
			delete(d.pendingSnapshots, id)
			continue
		}
		if !st.delivered && (st.notif.Status == "ready" || st.notif.Status == "failed") {
			snaps = append(snaps, *st)
		}
	}
	for id, st := range d.pendingEnvStates {
		if st.updatedAt.Before(cutoff) {
			delete(d.pendingEnvStates, id)
			continue
		}
		if !st.delivered {
			envs = append(envs, *st)
		}
	}
	d.pendingMu.Unlock()

	srvRPC := d.getServerRPC()
	if srvRPC == nil {
		return
	}

	for _, st := range snaps {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := srvRPC.Call(callCtx, protocol.RPCServerSnapshotStatus, st.notif, nil)
		cancel()
		if err == nil {
			d.pendingMu.Lock()
			if cur, ok := d.pendingSnapshots[st.notif.SnapshotID]; ok && cur.seq == st.seq {
				cur.delivered = true
			}
			d.pendingMu.Unlock()
		}
	}

	for _, st := range envs {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := srvRPC.Call(callCtx, protocol.RPCServerEnvState, st.notif, nil)
		cancel()
		if err == nil {
			d.pendingMu.Lock()
			if cur, ok := d.pendingEnvStates[st.notif.EnvID]; ok && cur.seq == st.seq {
				cur.delivered = true
			}
			d.pendingMu.Unlock()
		}
	}
}

func (d *Daemon) watchEnvRPC(env *activeEnv) {
	err := env.vmRPC.Serve()
	if env.isClosed() {
		return
	}
	d.logger.Printf("vm rpc bridge closed unexpectedly for environment %s (%s): %v",
		env.envID, env.ref.Name, err)
	env.close()

	if env.envID != "" {
		d.envsMu.Lock()
		if d.envs[env.envID] == env {
			delete(d.envs, env.envID)
		}
		d.envsMu.Unlock()
	}
}

func (d *Daemon) proxyEnvToVM(vmMethod string) protocol.RPCHandler {
	return func(ctx context.Context, rawParams json.RawMessage) (any, error) {
		var carrier struct {
			EnvID string `json:"env_id"`
		}
		if err := json.Unmarshal(rawParams, &carrier); err != nil {
			return nil, fmt.Errorf("invalid rpc params: %w", err)
		}
		if strings.TrimSpace(carrier.EnvID) == "" {
			return nil, errors.New("env_id is required")
		}
		vmRPC, ok := d.GetEnvRPC(carrier.EnvID)
		if !ok {
			return nil, fmt.Errorf("environment %s is not active on this node", carrier.EnvID)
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

func (d *Daemon) handleEnvGitPush(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.EnvGitPushParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid git push params: %w", err)
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}
	vmRPC, ok := d.GetEnvRPC(params.EnvID)
	if !ok {
		return nil, fmt.Errorf("environment %s is not active on this node", params.EnvID)
	}

	callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	params.GitToken = d.resolveGitToken(callCtx, params.GitToken)

	var rawOut json.RawMessage
	if err := vmRPC.Call(callCtx, protocol.RPCVMGitPush, params, &rawOut); err != nil {
		return nil, sanitize.RedactError(err, params.GitToken)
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

func (d *Daemon) handleEnvStop(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.EnvActionParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid env stop params: %w", err)
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}

	// Run L2 before-stop hooks while the VM RPC bridge is still active.
	d.fireLifecycleHooks(ctx, d.snapshotBeforeStopHooks(), params.EnvID, params.Force)

	env := d.removeEnv(params.EnvID)
	var ref sandbox.InstanceRef
	if env != nil {
		ref = env.ref
		env.close()
	} else {
		ref = d.resolveInstanceRef(ctx, params.EnvID, params.InstanceName, params.ProviderMeta)
	}

	if ref.ID != "" || ref.Name != "" {
		stopCtx, cancel := context.WithTimeout(d.runContext(), 30*time.Second)
		err := d.cfg.Driver.Stop(stopCtx, ref, params.Force)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("stop sandbox %s: %w", ref.Name, err)
		}
	}

	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:        params.EnvID,
		State:        protocol.EnvStateHibernated,
		Reason:       "stopped",
		InstanceName: ref.Name,
	})
	return map[string]any{"ok": true, "instance_name": ref.Name}, nil
}

func (d *Daemon) handleEnvHibernate(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.EnvHibernateParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid env hibernate params: %w", err)
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}

	// Run L2 before-hibernate hooks while the VM RPC bridge is still active.
	d.fireLifecycleHooks(ctx, d.snapshotBeforeHibernateHooks(), params.EnvID, false)

	env := d.removeEnv(params.EnvID)
	var ref sandbox.InstanceRef
	if env != nil {
		ref = env.ref
		if strings.TrimSpace(params.InstanceName) != "" && ref.Name == "" {
			ref.Name = strings.TrimSpace(params.InstanceName)
		}
		env.close()
	} else {
		ref = d.resolveInstanceRef(ctx, params.EnvID, params.InstanceName, params.ProviderMeta)
	}

	hibCtx, cancel := context.WithTimeout(d.runContext(), 45*time.Second)
	err := d.cfg.Driver.Hibernate(hibCtx, ref)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("hibernate sandbox %s: %w", ref.Name, err)
	}

	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:        params.EnvID,
		State:        protocol.EnvStateHibernated,
		Reason:       "hibernated",
		InstanceName: ref.Name,
	})
	d.logger.Printf("hibernated environment %s on instance %s", params.EnvID, ref.Name)
	return map[string]any{"ok": true, "instance_name": ref.Name}, nil
}

func (d *Daemon) handleEnvResume(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.EnvResumeParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid env resume params: %w", err)
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}

	opCtx, opCancel := context.WithTimeout(d.runContext(), defaultSetupTimeout+defaultWaitReadyTimeout)
	defer opCancel()

	// If an active bridge already exists and passes vm.health, apply vm.resume
	// directly so refreshed SSH keys / runtime files / env take effect cleanly.
	if existing := d.getEnv(params.EnvID); existing != nil {
		if vmRPC := existing.getRPC(); vmRPC != nil {
			hCtx, hCancel := context.WithTimeout(ctx, 5*time.Second)
			var h protocol.VMHealthResult
			hErr := vmRPC.Call(hCtx, protocol.RPCVMHealth, nil, &h)
			hCancel()
			if hErr == nil && h.OK {
				gitToken := d.resolveGitToken(opCtx, params.GitToken)
				var vmRes protocol.VMResumeResult
				rCtx, rCancel := context.WithTimeout(opCtx, defaultResumeTimeout)
				rErr := vmRPC.Call(rCtx, protocol.RPCVMResume, protocol.VMResumeParams{
					EnvID:                 params.EnvID,
					BlueprintYAML:         params.BlueprintYAML,
					RuntimeEnv:            params.RuntimeEnv,
					RuntimeFiles:          params.RuntimeFiles,
					EphemeralRuntimeFiles: params.EphemeralRuntimeFiles,
					SSHAuthorizedKeys:     params.SSHAuthorizedKeys,
					SSHEnabled:            params.SSHEnabled,
					GitToken:              gitToken,
					ProtectBranches:       params.ProtectBranches,
				}, &vmRes)
				rCancel()
				if rErr != nil {
					return nil, fmt.Errorf("vm.resume %s: %w", existing.ref.Name, sanitize.RedactError(rErr, gitToken))
				}
				hostPubKey := vmRes.SSHHostPublicKey
				if hostPubKey == "" {
					hostPubKey = h.SSHHostPublicKey
				}
				d.notifyEnvState(protocol.EnvStateNotification{
					EnvID:            params.EnvID,
					State:            protocol.EnvStateRunning,
					Reason:           "resumed",
					InstanceName:     existing.ref.Name,
					SSHHostPublicKey: hostPubKey,
				})
				return &protocol.EnvResumeResult{
					OK:               true,
					InstanceName:     existing.ref.Name,
					SSHHostPublicKey: hostPubKey,
					Services:         vmRes.Services,
				}, nil
			}
		}
		// Stale or closed bridge: tear down cleanly before resuming the instance.
		d.removeEnv(params.EnvID)
		existing.close()
	}

	ref := d.resolveInstanceRef(ctx, params.EnvID, params.InstanceName, params.ProviderMeta)

	if err := d.cfg.Driver.Resume(opCtx, ref); err != nil {
		return nil, fmt.Errorf("resume sandbox %s: %w", ref.Name, err)
	}

	envCtx, envCancel := context.WithCancel(d.runContext())
	bridgeConn, err := d.cfg.Driver.OpenBridge(envCtx, ref)
	if err != nil {
		envCancel()
		return nil, fmt.Errorf("open vm bridge on resume %s: %w", ref.Name, err)
	}

	vmMux, err := yamux.Client(bridgeConn, protocol.YamuxConfig())
	if err != nil {
		_ = bridgeConn.Close()
		envCancel()
		return nil, fmt.Errorf("create vm yamux on resume %s: %w", ref.Name, err)
	}

	rpcStream, err := vmMux.Open()
	if err != nil {
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		envCancel()
		return nil, fmt.Errorf("open vm rpc stream on resume %s: %w", ref.Name, err)
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{
		Kind:  protocol.StreamRPC,
		EnvID: params.EnvID,
	}); err != nil {
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		envCancel()
		return nil, fmt.Errorf("write vm rpc header on resume %s: %w", ref.Name, err)
	}

	vmRPC := protocol.NewRPCConn(rpcStream)
	env := &activeEnv{
		envID:      params.EnvID,
		ref:        ref,
		bridgeConn: bridgeConn,
		vmMux:      vmMux,
		vmRPC:      vmRPC,
		cancel:     envCancel,
	}
	d.registerVMForwarders(env, vmRPC)
	go d.watchEnvRPC(env)
	go d.acceptVMStreams(env)

	d.envsMu.Lock()
	d.envs[params.EnvID] = env
	d.envsMu.Unlock()

	cleanupBridge := func() {
		d.removeEnv(params.EnvID)
		env.close()
	}

	healthCtx, healthCancel := context.WithTimeout(opCtx, 15*time.Second)
	var health protocol.VMHealthResult
	if err := vmRPC.Call(healthCtx, protocol.RPCVMHealth, nil, &health); err != nil {
		healthCancel()
		cleanupBridge()
		return nil, fmt.Errorf("vm.health on resume %s: %w", ref.Name, err)
	}
	healthCancel()

	gitToken := d.resolveGitToken(opCtx, params.GitToken)
	resumeCtx, resumeCancel := context.WithTimeout(opCtx, defaultResumeTimeout)
	var vmRes protocol.VMResumeResult
	err = vmRPC.Call(resumeCtx, protocol.RPCVMResume, protocol.VMResumeParams{
		EnvID:                 params.EnvID,
		BlueprintYAML:         params.BlueprintYAML,
		RuntimeEnv:            params.RuntimeEnv,
		RuntimeFiles:          params.RuntimeFiles,
		EphemeralRuntimeFiles: params.EphemeralRuntimeFiles,
		SSHAuthorizedKeys:     params.SSHAuthorizedKeys,
		SSHEnabled:            params.SSHEnabled,
		GitToken:              gitToken,
		ProtectBranches:       params.ProtectBranches,
	}, &vmRes)
	resumeCancel()
	if err != nil {
		cleanupBridge()
		return nil, fmt.Errorf("vm.resume %s: %w", ref.Name, sanitize.RedactError(err, gitToken))
	}

	hostPubKey := vmRes.SSHHostPublicKey
	if hostPubKey == "" {
		hostPubKey = health.SSHHostPublicKey
	}

	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:            params.EnvID,
		State:            protocol.EnvStateRunning,
		Reason:           "resumed",
		InstanceName:     ref.Name,
		SSHHostPublicKey: hostPubKey,
	})

	d.logger.Printf("resumed environment %s on instance %s", params.EnvID, ref.Name)
	return &protocol.EnvResumeResult{
		OK:               true,
		InstanceName:     ref.Name,
		SSHHostPublicKey: hostPubKey,
		Services:         vmRes.Services,
	}, nil
}

func (d *Daemon) handleEnvDestroy(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.EnvActionParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid env destroy params: %w", err)
	}
	if strings.TrimSpace(params.EnvID) == "" {
		return nil, errors.New("env_id is required")
	}

	// Run L2 before-destroy hooks while the VM RPC bridge is still active.
	d.fireLifecycleHooks(ctx, d.snapshotBeforeDestroyHooks(), params.EnvID, true)

	env := d.removeEnv(params.EnvID)
	var ref sandbox.InstanceRef
	if env != nil {
		ref = env.ref
		env.close()
	} else {
		ref = d.resolveInstanceRef(ctx, params.EnvID, params.InstanceName, params.ProviderMeta)
	}

	if ref.ID != "" || ref.Name != "" {
		destroyCtx, cancel := context.WithTimeout(d.runContext(), 45*time.Second)
		_ = d.cfg.Driver.Stop(destroyCtx, ref, true)
		err := d.cfg.Driver.Delete(destroyCtx, ref)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("delete sandbox %s: %w", ref.Name, err)
		}
	}

	d.notifyEnvState(protocol.EnvStateNotification{
		EnvID:        params.EnvID,
		State:        protocol.EnvStateDestroyed,
		Reason:       "destroyed",
		InstanceName: ref.Name,
	})
	return map[string]any{"ok": true}, nil
}

func (d *Daemon) resolveInstanceRef(ctx context.Context, envID, instanceName string, providerMeta map[string]string) sandbox.InstanceRef {
	name := strings.TrimSpace(instanceName)
	if name != "" {
		return sandbox.InstanceRef{
			ID:           name,
			Name:         name,
			ProviderMeta: providerMeta,
		}
	}
	if st, ok := d.findManagedInstanceForEnv(ctx, envID); ok {
		if len(st.Ref.ProviderMeta) == 0 && len(providerMeta) > 0 {
			st.Ref.ProviderMeta = providerMeta
		}
		return st.Ref
	}
	fallback := instanceNameForEnv(envID)
	return sandbox.InstanceRef{
		ID:           fallback,
		Name:         fallback,
		ProviderMeta: providerMeta,
	}
}

func (d *Daemon) findManagedInstanceForEnv(ctx context.Context, envID string) (sandbox.InstanceStatus, bool) {
	candidate := instanceNameForEnv(envID)
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	listed, err := d.cfg.Driver.ListManaged(listCtx)
	cancel()
	if err != nil {
		return sandbox.InstanceStatus{}, false
	}
	for _, st := range listed {
		if st.EnvID != "" && st.EnvID == envID {
			return st, true
		}
	}
	for _, st := range listed {
		if st.Ref.Name == candidate || st.Ref.ID == candidate {
			return st, true
		}
	}
	return sandbox.InstanceStatus{}, false
}

// --- Golden Snapshot RPC Handlers ---

func (d *Daemon) handleSnapshotBuild(ctx context.Context, rawParams json.RawMessage) (any, error) {
	snapper, ok := d.cfg.Driver.(sandbox.Snapshotter)
	if !ok {
		return nil, fmt.Errorf("snapshot build: %w", sandbox.ErrUnsupported)
	}

	var params protocol.SnapshotBuildParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid snapshot build params: %w", err)
	}
	if len(params.Repos) == 0 && strings.TrimSpace(params.RepoURL) == "" {
		return nil, errors.New("repos or repo_url is required for snapshot build")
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

	runtimeType, imageRef, err := d.resolveRuntimeAndImage(params.RuntimeType)
	if err != nil {
		return nil, err
	}

	projSlug := sanitizeIdentifier(params.ProjectID, 12)
	if projSlug == "" {
		projSlug = "proj"
	}
	snapShort := shortEnvID(params.SnapshotID)
	tplName := fmt.Sprintf("litchi-tpl-%s-%s", projSlug, snapShort)
	snapName := "snap-" + snapShort

	opCtx, opCancel := context.WithTimeout(d.runContext(), defaultSnapshotTimeout)
	defer opCancel()

	failSnapshot := func(err error) (any, error) {
		if params.SnapshotID != "" {
			d.notifySnapshotStatus(protocol.SnapshotStatusNotification{
				SnapshotID:   params.SnapshotID,
				ProjectID:    params.ProjectID,
				Status:       "failed",
				ErrorMessage: sanitize.RedactToken(err.Error(), params.GitToken),
			})
		}
		return nil, err
	}

	spec := sandbox.CreateSpec{
		Name:        tplName,
		RuntimeType: runtimeType,
		Image:       imageRef,
		Profile:     d.cfg.Profile,
		Region:      strings.TrimSpace(params.Region),
		VCPU:        params.VCPU,
		MemoryMB:    params.MemoryMB,
		DiskGB:      params.DiskGB,
		Labels: map[string]string{
			"litchi.managed":  "true",
			"litchi.template": "true",
		},
	}
	tplRef, err := d.cfg.Driver.Create(opCtx, spec)
	if err != nil {
		return failSnapshot(fmt.Errorf("create template sandbox %s: %w", tplName, err))
	}
	if tplRef.Name == "" {
		tplRef.Name = tplName
	}
	if tplRef.ID == "" {
		tplRef.ID = tplName
	}

	cleanupTemplate := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = d.cfg.Driver.Stop(cleanCtx, tplRef, true)
		_ = d.cfg.Driver.Delete(cleanCtx, tplRef)
	}

	if err := d.cfg.Driver.Start(opCtx, tplRef); err != nil {
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("start template sandbox %s: %w", tplName, err))
	}
	if err := d.cfg.Driver.WaitReady(opCtx, tplRef, defaultWaitReadyTimeout); err != nil {
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("wait template sandbox ready %s: %w", tplName, err))
	}

	bridgeCtx, bridgeCancel := context.WithCancel(opCtx)
	bridgeConn, err := d.cfg.Driver.OpenBridge(bridgeCtx, tplRef)
	if err != nil {
		bridgeCancel()
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("open template bridge %s: %w", tplName, err))
	}
	vmMux, err := yamux.Client(bridgeConn, protocol.YamuxConfig())
	if err != nil {
		_ = bridgeConn.Close()
		bridgeCancel()
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("create template yamux %s: %w", tplName, err))
	}
	rpcStream, err := vmMux.Open()
	if err != nil {
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		bridgeCancel()
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("open template rpc stream %s: %w", tplName, err))
	}
	if err := protocol.WriteStreamHeader(rpcStream, protocol.StreamHeader{Kind: protocol.StreamRPC}); err != nil {
		_ = rpcStream.Close()
		_ = vmMux.Close()
		_ = bridgeConn.Close()
		bridgeCancel()
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("write template rpc header %s: %w", tplName, err))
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
	if err := vmRPC.Call(healthCtx, protocol.RPCVMHealth, nil, &health); err != nil {
		healthCancel()
		closeBridge()
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("template vm.health %s: %w", tplName, err))
	}
	healthCancel()

	// SECURITY: Golden Snapshot builds NEVER receive general runtime secrets,
	// Vault Env, SSH keys, or CLI OAuth credentials. GitToken is transient,
	// memory-only, used strictly via ephemeral GIT_ASKPASS for git clone/fetch.
	gitToken := d.resolveGitToken(opCtx, params.GitToken)
	var buildRes protocol.VMSnapshotBuildStepsResult
	if err := vmRPC.Call(opCtx, protocol.RPCVMSnapshotBuildSteps, protocol.VMSnapshotBuildStepsParams{
		Repos:         params.Repos,
		RepoURL:       params.RepoURL,
		DefaultBranch: params.DefaultBranch,
		BlueprintYAML: params.BlueprintYAML,
		GitToken:      gitToken,
	}, &buildRes); err != nil {
		closeBridge()
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("template vm.snapshot.build_steps %s: %w", tplName, sanitize.RedactError(err, gitToken)))
	}

	closeBridge()

	// Cleanly stop template so filesystem state is flushed before taking the immutable snapshot.
	stopCtx, stopCancel := context.WithTimeout(opCtx, 45*time.Second)
	if err := d.cfg.Driver.Stop(stopCtx, tplRef, false); err != nil {
		if fErr := d.cfg.Driver.Stop(stopCtx, tplRef, true); fErr != nil {
			stopCancel()
			cleanupTemplate()
			return failSnapshot(fmt.Errorf("stop template sandbox %s: %w", tplName, fErr))
		}
	}
	stopCancel()

	snapRef, err := snapper.CreateSnapshot(opCtx, tplRef, snapName)
	if err != nil {
		cleanupTemplate()
		return failSnapshot(fmt.Errorf("create snapshot %s/%s: %w", tplName, snapName, err))
	}

	d.logger.Printf("built golden snapshot %s (commit=%s repos=%d)", snapRef.Ref, buildRes.BaseCommitSHA, len(buildRes.RepoCommits))
	res := &protocol.SnapshotBuildResult{
		DriverSnapshotRef: snapRef.Ref,
		IncusSourceName:   snapRef.Ref,
		BaseCommitSHA:     buildRes.BaseCommitSHA,
		RepoCommits:       buildRes.RepoCommits,
		SizeBytes:         snapRef.SizeBytes,
	}
	if params.SnapshotID != "" {
		d.notifySnapshotStatus(protocol.SnapshotStatusNotification{
			SnapshotID:        params.SnapshotID,
			ProjectID:         params.ProjectID,
			Status:            "ready",
			DriverSnapshotRef: res.DriverSnapshotRef,
			IncusSourceName:   res.IncusSourceName,
			BaseCommitSHA:     res.BaseCommitSHA,
			RepoCommits:       res.RepoCommits,
			SizeBytes:         res.SizeBytes,
		})
	}
	return res, nil
}

func (d *Daemon) handleSnapshotDelete(ctx context.Context, rawParams json.RawMessage) (any, error) {
	snapper, ok := d.cfg.Driver.(sandbox.Snapshotter)
	if !ok {
		return nil, fmt.Errorf("snapshot delete: %w", sandbox.ErrUnsupported)
	}

	var params protocol.SnapshotDeleteParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, fmt.Errorf("invalid snapshot delete params: %w", err)
	}
	src := strings.TrimSpace(params.DriverSnapshotRef)
	if src == "" {
		src = strings.TrimSpace(params.IncusSourceName)
	}
	if src == "" {
		return nil, errors.New("driver_snapshot_ref is required")
	}

	delCtx, cancel := context.WithTimeout(d.runContext(), 45*time.Second)
	defer cancel()

	if err := snapper.DeleteSnapshot(delCtx, src); err != nil {
		return nil, fmt.Errorf("delete snapshot %s: %w", src, err)
	}
	// Each snapshot build uses a dedicated template instance (litchi-tpl-*), so
	// remove the stopped template once its snapshot is deleted to reclaim disk.
	if instName, _, hasSlash := strings.Cut(src, "/"); hasSlash && strings.HasPrefix(instName, "litchi-tpl-") {
		_ = d.cfg.Driver.Delete(delCtx, sandbox.InstanceRef{ID: instName, Name: instName})
	}
	return map[string]any{"ok": true}, nil
}

// --- Multiplexed Stream Dispatch (Server <-> Node <-> VM) ---

func (d *Daemon) acceptVMStreams(env *activeEnv) {
	vmMux := env.getMux()
	if vmMux == nil {
		return
	}
	for {
		vmStream, err := vmMux.Accept()
		if err != nil {
			if !env.isClosed() && !errors.Is(err, io.EOF) && !errors.Is(err, yamux.ErrSessionShutdown) {
				d.logger.Printf("accept vm yamux stream for env %s error: %v", env.envID, err)
			}
			return
		}
		go d.handleVMStream(env, vmStream)
	}
}

func (d *Daemon) handleVMStream(env *activeEnv, vmStream io.ReadWriteCloser) {
	hdr, err := protocol.ReadStreamHeader(vmStream)
	if err != nil {
		_ = vmStream.Close()
		return
	}

	d.extMu.RLock()
	handler := d.extVMStreamHandlers[hdr.Kind]
	d.extMu.RUnlock()
	if handler != nil {
		handler(env.envID, hdr, vmStream)
		return
	}

	d.logger.Printf("unexpected vm-initiated stream kind %q from environment %s", hdr.Kind, env.envID)
	_ = vmStream.Close()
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
		if hdr.Kind == protocol.StreamTCPDial && !isAllowedTCPDialTarget(hdr.Target) {
			d.logger.Printf("stream tcp_dial rejected: forbidden or non-loopback target %q", hdr.Target)
			_ = srvStream.Close()
			return
		}
		env := d.getEnv(hdr.EnvID)
		if env == nil {
			d.logger.Printf("stream %s rejected: environment %s not active", hdr.Kind, hdr.EnvID)
			_ = srvStream.Close()
			return
		}
		vmMux := env.getMux()
		if vmMux == nil {
			_ = srvStream.Close()
			return
		}
		vmStream, err := vmMux.Open()
		if err != nil {
			d.logger.Printf("open vm stream (%s) for environment %s failed: %v", hdr.Kind, hdr.EnvID, err)
			_ = srvStream.Close()
			return
		}
		if err := protocol.WriteStreamHeader(vmStream, hdr); err != nil {
			_ = vmStream.Close()
			_ = srvStream.Close()
			return
		}
		Splice(srvStream, vmStream)
	default:
		d.logger.Printf("unexpected server stream kind %q", hdr.Kind)
		_ = srvStream.Close()
	}
}

// Splice copies bidirectionally between a and b with clean half-close propagation.
func Splice(a, b io.ReadWriteCloser) {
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

// isAllowedTCPDialTarget enforces strict IPv4 loopback confinement (127.0.0.1:<port>)
// AND rejects reserved internal VM ports (9101 MCP, 9102 LLMProxy, 9222 CDP).
func isAllowedTCPDialTarget(target string) bool {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(target))
	if err != nil || host != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	return !protocol.IsBlockedTCPDialPort(port)
}

func extractManagedNames(statuses []sandbox.InstanceStatus) []string {
	out := make([]string, 0, len(statuses))
	for _, st := range statuses {
		name := st.Ref.Name
		if name == "" {
			name = st.Ref.ID
		}
		if strings.HasPrefix(name, "litchi-") {
			out = append(out, name)
		}
	}
	return out
}

func shortEnvID(envID string) string {
	s := strings.ToLower(strings.TrimSpace(envID))
	if _, err := uuid.Parse(s); err == nil {
		return strings.ReplaceAll(s, "-", "")[:12]
	}
	clean := sanitizeIdentifier(s, 24)
	if clean == "" {
		return strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	return clean
}

func instanceNameForEnv(envID string) string {
	return "litchi-" + shortEnvID(envID)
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
