package vmagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
)

const (
	DefaultSockPath  = "/run/litchi/vm-agent.sock"
	DefaultRunDir    = "/run/litchi"
	DefaultWorkspace = "/workspace"

	maxQueuedNotifs   = 256
	maxDiffOutputSize = 4 * 1024 * 1024 // 4 MiB
)

// Config configures the pure Layer 1 VM Agent daemon.
type Config struct {
	SockPath        string
	Workspace       string
	RunDir          string
	HomeDir         string
	SSHHostPubKey   string
	SSHAddr         string
	SSHReadyTimeout time.Duration
	SkipSSHVerify   bool
}

type queuedNotification struct {
	method string
	params any
}

// Daemon runs inside a sandbox VM (or local mock sandbox), serving Layer 1
// Environment Hub yamux streams (RPC, PTY, loopback TCP dial) over a Unix socket.
// Layer 2 Autonomous Agent Runner capabilities attach via IoC hooks so Layer 1
// remains completely decoupled from internal/autonomous/*.
type Daemon struct {
	cfg Config

	ctxMu  sync.RWMutex
	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{}

	mu                sync.Mutex
	envID             string
	defaultBranch     string
	branchName        string
	protectBranches   []string
	gitToken          string
	persistent        bool
	autonomousEnabled bool
	env               map[string]string
	repos             []protocol.RepoSpec
	trackedRepos      []trackedRepo
	blueprint         *blueprint.Blueprint
	services          []*runningService
	sshEnabled        bool
	sshAuthorizedKeys []string
	sshHostPublicKey  string
	ptys              map[string]*os.File
	activeBridgeWG    sync.WaitGroup
	unixListener      net.Listener

	hooksMu        sync.RWMutex
	extraHandlers  map[string]protocol.RPCHandler
	postSetupHooks []func(ctx context.Context, params protocol.VMSetupParams) error
	postResumeHook []func(ctx context.Context, params protocol.VMResumeParams) error
	beforeStopHook []func()

	rpcMu        sync.Mutex
	yamuxSess    *yamux.Session
	rpcConn      *protocol.RPCConn
	queuedNotifs []queuedNotification
}

// New constructs a new pure Layer 1 VM Agent Daemon with sane defaults.
func New(cfg Config) *Daemon {
	isDefaultSock := cfg.SockPath == "" || cfg.SockPath == DefaultSockPath
	if cfg.SockPath == "" {
		cfg.SockPath = DefaultSockPath
	}
	if cfg.Workspace == "" {
		cfg.Workspace = DefaultWorkspace
	}
	if cfg.RunDir == "" {
		if isDefaultSock || filepath.Clean(cfg.Workspace) == DefaultWorkspace {
			cfg.RunDir = DefaultRunDir
		} else {
			cfg.RunDir = filepath.Join(filepath.Dir(filepath.Clean(cfg.Workspace)), ".litchi-run-"+filepath.Base(filepath.Clean(cfg.Workspace)))
		}
	}
	if cfg.SSHHostPubKey == "" && isDefaultSock {
		cfg.SSHHostPubKey = DefaultSSHHostPubKeyPath
	}
	if cfg.SSHAddr == "" && cfg.SSHHostPubKey != "" {
		cfg.SSHAddr = DefaultSSHAddr
	}

	return &Daemon{
		cfg:           cfg,
		ready:         make(chan struct{}),
		env:           make(map[string]string),
		ptys:          make(map[string]*os.File),
		extraHandlers: make(map[string]protocol.RPCHandler),
	}
}

// Ready returns a channel closed once the Unix socket listener is bound.
func (d *Daemon) Ready() <-chan struct{} {
	return d.ready
}

// Workspace returns the configured workspace root directory inside the VM.
func (d *Daemon) Workspace() string {
	return d.cfg.Workspace
}

// RunDir returns the RAM-only tmpfs runtime directory (default /run/litchi).
func (d *Daemon) RunDir() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runDirLocked()
}

func (d *Daemon) runDirLocked() string {
	if strings.TrimSpace(d.cfg.RunDir) != "" {
		return d.cfg.RunDir
	}
	return DefaultRunDir
}

// HomeDir returns the effective home directory for the VM agent user.
func (d *Daemon) HomeDir() string {
	if h := strings.TrimSpace(d.cfg.HomeDir); h != "" {
		return h
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

// EnvID returns the active Layer 1 environment ID.
func (d *Daemon) EnvID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.envID
}

// SetEnvID sets the active Layer 1 environment ID when not already populated.
func (d *Daemon) SetEnvID(id string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	d.mu.Lock()
	d.envID = id
	d.mu.Unlock()
}

// Context returns the running daemon context (or context.Background() before Run).
func (d *Daemon) Context() context.Context {
	d.ctxMu.RLock()
	ctx := d.ctx
	d.ctxMu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// Blueprint returns a copy of the active parsed Blueprint, or nil if none loaded.
func (d *Daemon) Blueprint() *blueprint.Blueprint {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.blueprint == nil {
		return nil
	}
	cp := *d.blueprint
	return &cp
}

// SetAutonomousEnabled marks whether the Layer 2 autonomous runner is attached.
func (d *Daemon) SetAutonomousEnabled(enabled bool) {
	d.mu.Lock()
	d.autonomousEnabled = enabled
	d.mu.Unlock()
}

// AutonomousEnabled reports whether the Layer 2 autonomous runner is attached.
func (d *Daemon) AutonomousEnabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.autonomousEnabled
}

// EnvSnapshot returns a copy of the current runtime environment variables.
func (d *Daemon) EnvSnapshot() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]string, len(d.env))
	for k, v := range d.env {
		out[k] = v
	}
	return out
}

// UpdateRuntimeEnv atomically updates runtime environment variables, rewrites
// <runDir>/env.sh (excluding LITCHI_INTERNAL_TOKEN / LITCHI_INTERNAL_URL), and
// refreshes any workspace.env_files tmpfs symlinks.
func (d *Daemon) UpdateRuntimeEnv(set map[string]string, unset []string) error {
	d.mu.Lock()
	if d.env == nil {
		d.env = make(map[string]string, len(set))
	}
	for _, k := range unset {
		delete(d.env, k)
	}
	for k, v := range set {
		if k == "LITCHI_INTERNAL_TOKEN" || k == "LITCHI_INTERNAL_URL" {
			continue
		}
		d.env[k] = v
	}
	err := d.writeRuntimeEnvFileLocked()
	var envFiles []blueprint.EnvFileSpec
	if d.blueprint != nil && len(d.blueprint.Workspace.EnvFiles) > 0 {
		envFiles = append([]blueprint.EnvFileSpec(nil), d.blueprint.Workspace.EnvFiles...)
	}
	d.mu.Unlock()

	if err != nil {
		return err
	}
	if len(envFiles) > 0 {
		_ = d.applyWorkspaceEnvFiles(d.Context(), envFiles)
	}
	return nil
}

// RegisterRPCHandler registers a Layer 2 (or extension) JSON-RPC handler on the
// daemon and immediately binds it to any active upstream RPC connection.
func (d *Daemon) RegisterRPCHandler(method string, h protocol.RPCHandler) {
	d.hooksMu.Lock()
	d.extraHandlers[method] = h
	d.hooksMu.Unlock()

	d.rpcMu.Lock()
	rpc := d.rpcConn
	d.rpcMu.Unlock()
	if rpc != nil {
		rpc.Handle(method, h)
	}
}

// RegisterPostSetupHook registers a hook invoked at the end of vm.setup.
func (d *Daemon) RegisterPostSetupHook(fn func(ctx context.Context, params protocol.VMSetupParams) error) {
	if fn == nil {
		return
	}
	d.hooksMu.Lock()
	d.postSetupHooks = append(d.postSetupHooks, fn)
	d.hooksMu.Unlock()
}

// RegisterPostResumeHook registers a hook invoked at the end of vm.resume.
func (d *Daemon) RegisterPostResumeHook(fn func(ctx context.Context, params protocol.VMResumeParams) error) {
	if fn == nil {
		return
	}
	d.hooksMu.Lock()
	d.postResumeHook = append(d.postResumeHook, fn)
	d.hooksMu.Unlock()
}

// RegisterBeforeStopHook registers a cleanup callback invoked during Daemon shutdown
// before Layer 1 services and the yamux bridge close.
func (d *Daemon) RegisterBeforeStopHook(fn func()) {
	if fn == nil {
		return
	}
	d.hooksMu.Lock()
	d.beforeStopHook = append(d.beforeStopHook, fn)
	d.hooksMu.Unlock()
}

// Run starts the Unix socket yamux listener and blocks until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	d.ctxMu.Lock()
	d.ctx = runCtx
	d.cancel = cancel
	d.ctxMu.Unlock()
	defer cancel()

	if err := os.MkdirAll(d.cfg.Workspace, 0o755); err != nil {
		return fmt.Errorf("ensure workspace %q: %w", d.cfg.Workspace, err)
	}

	if err := os.MkdirAll(filepath.Dir(d.cfg.SockPath), 0o755); err != nil {
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	_ = os.Remove(d.cfg.SockPath)

	unixLn, err := net.Listen("unix", d.cfg.SockPath)
	if err != nil {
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
				if runCtx.Err() != nil || errors.Is(err, net.ErrClosed) {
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
				d.handleBridgeConn(runCtx, c)
			}(conn)
		}
	}()

	var runErr error
	select {
	case <-runCtx.Done():
	case err := <-acceptErrCh:
		if err != nil {
			runErr = err
		}
	}

	d.shutdown()
	return runErr
}

func (d *Daemon) shutdown() {
	d.ctxMu.RLock()
	cancel := d.cancel
	d.ctxMu.RUnlock()
	if cancel != nil {
		cancel()
	}

	d.mu.Lock()
	unixLn := d.unixListener
	d.mu.Unlock()

	if unixLn != nil {
		_ = unixLn.Close()
	}
	_ = os.Remove(d.cfg.SockPath)

	// Invoke Layer 2 / extension cleanup hooks before tearing down L1 services & bridge.
	d.hooksMu.RLock()
	beforeStop := append([]func(){}, d.beforeStopHook...)
	d.hooksMu.RUnlock()
	for _, fn := range beforeStop {
		fn()
	}

	d.stopServices()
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

// OpenUpstreamStream opens a VM-initiated yamux stream over the active node bridge
// and writes hdr as its stream header (used by L2 LLMProxy relay).
func (d *Daemon) OpenUpstreamStream(ctx context.Context, hdr protocol.StreamHeader) (*yamux.Stream, error) {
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

// NotifyUpstream sends a JSON-RPC notification over the active node bridge,
// queuing it in bounded memory if the bridge is temporarily disconnected.
func (d *Daemon) NotifyUpstream(method string, params any) {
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

// CallUpstream performs a synchronous JSON-RPC call over the active node bridge.
func (d *Daemon) CallUpstream(ctx context.Context, method string, params any, out any) error {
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

// EmitLog sends a Layer 1 environment infrastructure log notification upstream.
func (d *Daemon) EmitLog(eventType protocol.EnvEventType, payload any) {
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
	if eventType == "" {
		eventType = protocol.EnvEventLog
	}

	d.NotifyUpstream(protocol.RPCServerEnvLog, protocol.EnvLogNotification{
		EnvID:     d.EnvID(),
		Type:      eventType,
		Payload:   raw,
		Timestamp: time.Now().UTC(),
	})
}

// RegisterPreview registers a running loopback HTTP preview port with the Control Plane.
func (d *Daemon) RegisterPreview(ctx context.Context, name string, port int, readyURL string) (protocol.EnvPreviewRegisterResult, error) {
	var res protocol.EnvPreviewRegisterResult
	err := d.CallUpstream(ctx, protocol.RPCServerEnvPreview, protocol.EnvPreviewRegisterParams{
		EnvID:    d.EnvID(),
		Name:     name,
		Port:     port,
		ReadyURL: readyURL,
	}, &res)
	return res, err
}

func (d *Daemon) registerRPCHandlers(rpc *protocol.RPCConn) {
	rpc.Handle(protocol.RPCVMHealth, d.rpcHealth)
	rpc.Handle(protocol.RPCVMSetup, d.rpcSetup)
	rpc.Handle(protocol.RPCVMResume, d.rpcResume)
	rpc.Handle(protocol.RPCVMSnapshotBuildSteps, d.rpcSnapshotBuildSteps)
	rpc.Handle(protocol.RPCVMGitDiff, d.rpcGitDiff)
	rpc.Handle(protocol.RPCVMGitPush, d.rpcGitPush)
	rpc.Handle(protocol.RPCVMPTYResize, d.rpcPTYResize)
	rpc.Handle(protocol.RPCVMServicesStatus, d.rpcServicesStatus)
	rpc.Handle(protocol.RPCVMServicesRestart, d.rpcServicesRestart)
	rpc.Handle(protocol.RPCVMSSHKeys, d.rpcSSHKeys)

	d.hooksMu.RLock()
	for method, h := range d.extraHandlers {
		rpc.Handle(method, h)
	}
	d.hooksMu.RUnlock()
}

func (d *Daemon) rpcHealth(ctx context.Context, _ json.RawMessage) (any, error) {
	pubKey, sshReady, _ := d.pollSSHHostPublicKey(ctx, false)
	d.mu.Lock()
	envID := d.envID
	auto := d.autonomousEnabled
	if pubKey == "" {
		pubKey = d.sshHostPublicKey
	}
	d.mu.Unlock()

	return protocol.VMHealthResult{
		OK:                true,
		EnvID:             envID,
		Workspace:         d.cfg.Workspace,
		AutonomousEnabled: auto,
		SSHReady:          sshReady,
		SSHHostPublicKey:  pubKey,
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
	if params.EnvID != "" {
		d.envID = params.EnvID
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
	d.sshEnabled = params.SSHEnabled
	d.env = make(map[string]string, len(params.Env))
	for k, v := range params.Env {
		if k == "LITCHI_INTERNAL_TOKEN" || k == "LITCHI_INTERNAL_URL" {
			continue
		}
		d.env[k] = v
	}
	gitToken := d.gitToken
	protected := d.protectedBranchesLocked(nil)
	askpassErr := d.writeGitAskpassLocked(gitToken)
	envFileErr := d.writeRuntimeEnvFileLocked()
	d.mu.Unlock()

	if askpassErr != nil {
		return nil, askpassErr
	}
	if envFileErr != nil {
		return nil, envFileErr
	}

	if err := os.MkdirAll(d.cfg.Workspace, 0o755); err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}

	// Materialize RAM-only runtime_files + ephemeral_runtime_files strictly inside tmpfs.
	allRuntimeFiles := make([]protocol.RuntimeFile, 0, len(params.RuntimeFiles)+len(params.EphemeralRuntimeFiles))
	allRuntimeFiles = append(allRuntimeFiles, params.RuntimeFiles...)
	allRuntimeFiles = append(allRuntimeFiles, params.EphemeralRuntimeFiles...)
	if err := d.applyRuntimeFiles(allRuntimeFiles); err != nil {
		return nil, err
	}

	// Apply ephemeral SSH authorized_keys (replace=true on fresh setup).
	if _, err := d.applySSHAuthorizedKeys(params.SSHAuthorizedKeys, true); err != nil {
		return nil, err
	}

	// Setup repositories: v2 explicit params.Repos, v1 single RepoURL, or Golden Snapshot / blueprint repos.
	var tracked []trackedRepo
	switch {
	case len(params.Repos) > 0:
		norm, err := normalizeRepoSpecs(d.cfg.Workspace, params.Repos)
		if err != nil {
			return nil, err
		}
		if err := d.setupRepos(ctx, norm, params.BranchName, gitToken, false); err != nil {
			return nil, err
		}
		tracked = norm
	case strings.TrimSpace(params.RepoURL) != "":
		if err := d.setupGitRepo(ctx, params.RepoURL, params.DefaultBranch, params.BranchName, gitToken); err != nil {
			return nil, err
		}
		tracked = []trackedRepo{{
			Name:          "workspace",
			URL:           strings.TrimSpace(params.RepoURL),
			RelPath:       ".",
			AbsDir:        filepath.Clean(d.cfg.Workspace),
			DefaultBranch: strings.TrimSpace(params.DefaultBranch),
			Branch:        strings.TrimSpace(params.BranchName),
			Primary:       true,
		}}
	}

	// Load blueprint from inline YAML, /workspace/litchi.yaml, or primary repo litchi.yaml.
	bp, err := d.loadBlueprint(params.BlueprintYAML, tracked)
	if err != nil {
		return nil, err
	}

	// If no explicit Repos/RepoURL were provided in params, check blueprint v2 repos or snapshot single-repo branch checkout.
	if len(tracked) == 0 {
		if bp.IsMultiRepo() {
			norm, err := normalizeRepoSpecs(d.cfg.Workspace, blueprintReposToProtocol(bp.OrderedRepos()))
			if err != nil {
				return nil, err
			}
			if err := d.setupRepos(ctx, norm, params.BranchName, gitToken, false); err != nil {
				return nil, err
			}
			tracked = norm
		} else if strings.TrimSpace(params.BranchName) != "" {
			if _, sErr := os.Stat(filepath.Join(d.cfg.Workspace, ".git")); sErr == nil {
				if err := checkoutGitBranch(ctx, d.cfg.Workspace, os.Environ(), params.BranchName); err != nil {
					return nil, err
				}
			}
		}
	}

	// Initialize clean local umbrella git root when workspace.entry == "workspace"
	// and no repository is cloned directly at ".".
	if bp.EffectiveWorkspaceEntry() == blueprint.WorkspaceEntryWorkspace && len(tracked) > 0 {
		if err := d.ensureUmbrellaGitRoot(ctx, tracked); err != nil {
			return nil, err
		}
	}

	bpCopy := bp
	d.mu.Lock()
	d.blueprint = &bpCopy
	d.trackedRepos = tracked
	d.repos = trackedToProtocolRepos(tracked)
	d.mu.Unlock()

	// Install git pre-push guardrail hooks across every repository in the workspace.
	if err := d.installAllPrePushHooks(tracked, protected); err != nil {
		return nil, err
	}

	if err := d.writeWorkspaceMetadata(); err != nil {
		return nil, fmt.Errorf("write workspace metadata: %w", err)
	}

	// Materialize workspace.env_files as RAM-only tmpfs symlinks.
	if err := d.applyWorkspaceEnvFiles(ctx, bp.Workspace.EnvFiles); err != nil {
		return nil, err
	}

	// Run blueprint start commands sequentially.
	if err := d.runCommandSteps(ctx, "vm.setup", bp.Start.Commands, d.MergedProcessEnv(), gitToken); err != nil {
		return nil, err
	}

	// Start blueprint services and block until every service passes its readiness gate.
	if err := d.startAndWaitServices(ctx, bp); err != nil {
		return nil, err
	}

	// Poll ephemeral SSH host public key if SSH is enabled or keys were provided.
	var sshPubKey string
	if params.SSHEnabled || len(params.SSHAuthorizedKeys) > 0 {
		pubKey, _, sshErr := d.pollSSHHostPublicKey(ctx, params.SSHEnabled)
		if sshErr != nil {
			return nil, sshErr
		}
		sshPubKey = pubKey
	}

	// Invoke registered post-setup hooks (if any).
	d.hooksMu.RLock()
	hooks := append([]func(context.Context, protocol.VMSetupParams) error(nil), d.postSetupHooks...)
	d.hooksMu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, params); err != nil {
			return nil, err
		}
	}

	return protocol.VMSetupResult{
		OK:               true,
		SSHHostPublicKey: sshPubKey,
		Services:         d.ServiceStates(),
	}, nil
}

func (d *Daemon) rpcResume(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.VMResumeParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.resume params: %w", err)
		}
	}

	d.mu.Lock()
	if params.EnvID != "" {
		d.envID = params.EnvID
	}
	if len(params.RuntimeEnv) > 0 {
		if d.env == nil {
			d.env = make(map[string]string, len(params.RuntimeEnv))
		}
		for k, v := range params.RuntimeEnv {
			if k == "LITCHI_INTERNAL_TOKEN" || k == "LITCHI_INTERNAL_URL" {
				continue
			}
			d.env[k] = v
		}
	}
	if params.GitToken != "" {
		d.gitToken = params.GitToken
	}
	if len(params.ProtectBranches) > 0 {
		d.protectBranches = append([]string(nil), params.ProtectBranches...)
	}
	d.sshEnabled = params.SSHEnabled
	gitToken := d.gitToken
	protected := d.protectedBranchesLocked(nil)
	askpassErr := d.writeGitAskpassLocked(gitToken)
	envFileErr := d.writeRuntimeEnvFileLocked()
	d.mu.Unlock()

	if askpassErr != nil {
		return nil, askpassErr
	}
	if envFileErr != nil {
		return nil, envFileErr
	}

	allRuntimeFiles := make([]protocol.RuntimeFile, 0, len(params.RuntimeFiles)+len(params.EphemeralRuntimeFiles))
	allRuntimeFiles = append(allRuntimeFiles, params.RuntimeFiles...)
	allRuntimeFiles = append(allRuntimeFiles, params.EphemeralRuntimeFiles...)
	if err := d.applyRuntimeFiles(allRuntimeFiles); err != nil {
		return nil, err
	}

	if _, err := d.applySSHAuthorizedKeys(params.SSHAuthorizedKeys, true); err != nil {
		return nil, err
	}

	bp, err := d.loadBlueprintForResume(params.BlueprintYAML)
	if err != nil {
		return nil, err
	}

	bpCopy := bp
	d.mu.Lock()
	d.blueprint = &bpCopy
	if len(d.trackedRepos) == 0 && bp.IsMultiRepo() {
		if norm, nErr := normalizeRepoSpecs(d.cfg.Workspace, blueprintReposToProtocol(bp.OrderedRepos())); nErr == nil {
			d.trackedRepos = norm
			d.repos = trackedToProtocolRepos(norm)
		}
	}
	tracked := append([]trackedRepo(nil), d.trackedRepos...)
	d.mu.Unlock()

	if len(tracked) == 0 {
		tracked = d.resolveTrackedRepos()
	}

	if err := d.installAllPrePushHooks(tracked, protected); err != nil {
		return nil, err
	}
	if err := d.writeWorkspaceMetadata(); err != nil {
		return nil, fmt.Errorf("write workspace metadata: %w", err)
	}
	if err := d.applyWorkspaceEnvFiles(ctx, bp.Workspace.EnvFiles); err != nil {
		return nil, err
	}

	if err := d.runCommandSteps(ctx, "vm.resume", bp.Resume.Commands, d.MergedProcessEnv(), gitToken); err != nil {
		return nil, err
	}

	if err := d.startAndWaitServices(ctx, bp); err != nil {
		return nil, err
	}

	var sshPubKey string
	if params.SSHEnabled || len(params.SSHAuthorizedKeys) > 0 {
		pubKey, _, sshErr := d.pollSSHHostPublicKey(ctx, params.SSHEnabled)
		if sshErr != nil {
			return nil, sshErr
		}
		sshPubKey = pubKey
	}

	d.hooksMu.RLock()
	hooks := append([]func(context.Context, protocol.VMResumeParams) error(nil), d.postResumeHook...)
	d.hooksMu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, params); err != nil {
			return nil, err
		}
	}

	return protocol.VMResumeResult{
		OK:               true,
		SSHHostPublicKey: sshPubKey,
		Services:         d.ServiceStates(),
	}, nil
}

// rpcSnapshotBuildSteps runs blueprint build.packages and build.commands inside
// a template instance with zero runtime secrets so Golden Snapshots remain clean.
// Optional params.GitToken is transient, memory-only, passed strictly to ephemeral
// GIT_ASKPASS clone/fetch, never stored on daemon state, never written to tmpfs
// or disk, and never exposed to build.commands.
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

	var tracked []trackedRepo
	switch {
	case len(params.Repos) > 0:
		norm, err := normalizeRepoSpecs(d.cfg.Workspace, params.Repos)
		if err != nil {
			return nil, err
		}
		if err := d.setupRepos(ctx, norm, "", params.GitToken, true); err != nil {
			return nil, err
		}
		tracked = norm
	case strings.TrimSpace(params.RepoURL) != "":
		if err := d.setupGitRepo(ctx, params.RepoURL, params.DefaultBranch, "", params.GitToken); err != nil {
			return nil, err
		}
		tracked = []trackedRepo{{
			Name:          "workspace",
			URL:           strings.TrimSpace(params.RepoURL),
			RelPath:       ".",
			AbsDir:        filepath.Clean(d.cfg.Workspace),
			DefaultBranch: strings.TrimSpace(params.DefaultBranch),
			Primary:       true,
		}}
	}

	bp, err := d.loadBlueprint(params.BlueprintYAML, tracked)
	if err != nil {
		return nil, err
	}

	if len(tracked) == 0 && bp.IsMultiRepo() {
		norm, err := normalizeRepoSpecs(d.cfg.Workspace, blueprintReposToProtocol(bp.OrderedRepos()))
		if err != nil {
			return nil, err
		}
		if err := d.setupRepos(ctx, norm, "", params.GitToken, true); err != nil {
			return nil, err
		}
		tracked = norm
	}

	cleanEnv := cleanSnapshotBuildEnv(os.Environ())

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
					upd.Env = append(cleanEnv, "DEBIAN_FRONTEND=noninteractive")
					_, _ = upd.CombinedOutput()
					installCmd = exec.CommandContext(ctx, "apt-get", args...)
				} else if sudoPath, sErr := exec.LookPath("sudo"); sErr == nil && sudoPath != "" {
					upd := exec.CommandContext(ctx, "sudo", "-n", "apt-get", "update", "-qq")
					upd.Env = append(cleanEnv, "DEBIAN_FRONTEND=noninteractive")
					_, _ = upd.CombinedOutput()
					args := append([]string{"-n", "apt-get", "install", "-y", "--no-install-recommends"}, pkgs...)
					installCmd = exec.CommandContext(ctx, "sudo", args...)
				}
				if installCmd != nil {
					installCmd.Env = append(cleanEnv, "DEBIAN_FRONTEND=noninteractive")
					if out, iErr := installCmd.CombinedOutput(); iErr != nil {
						return nil, fmt.Errorf("install build packages failed: %w (%s)", iErr, strings.TrimSpace(string(out)))
					}
				}
			}
		}
	}

	// Run build.commands with clean non-secret environment (never expose GitToken or Vault secrets).
	if err := d.runCommandSteps(ctx, "vm.snapshot.build_steps", bp.Build.Commands, cleanEnv, params.GitToken); err != nil {
		return nil, err
	}

	// Scrub any ambient CLI auth dirs before final Golden Snapshot hygiene verification.
	home := d.HomeDir()
	if home != "" {
		_ = os.Remove(filepath.Join(home, ".claude", ".credentials.json"))
		_ = os.Remove(filepath.Join(home, ".claude.json"))
		_ = os.Remove(filepath.Join(home, ".codex", "auth.json"))
		_ = os.Remove(filepath.Join(home, ".config", "opencode", "auth.json"))
		_ = os.RemoveAll(filepath.Join(home, ".gemini"))
		_ = os.RemoveAll(filepath.Join(home, ".config", "antigravity"))
		_ = os.RemoveAll(filepath.Join(home, ".config", "gcloud"))
		_ = os.RemoveAll(filepath.Join(home, ".config", "gh"))
		_ = os.Remove(filepath.Join(home, ".local", "bin", "litchi-git-askpass"))
	}

	repoDirs := make([]string, 0, len(tracked))
	for _, r := range tracked {
		repoDirs = append(repoDirs, r.AbsDir)
	}
	if err := verifyCleanSnapshotWorkspace(d.cfg.Workspace, home, d.RunDir(), repoDirs, params.GitToken); err != nil {
		return nil, err
	}

	var baseSHA string
	var repoCommits map[string]string
	if len(tracked) > 0 {
		repoCommits = make(map[string]string, len(tracked))
		primary, _ := findTargetRepo(tracked, "")
		for _, r := range tracked {
			if _, sErr := os.Stat(filepath.Join(r.AbsDir, ".git")); sErr == nil {
				if out, gErr := runGitInDir(ctx, r.AbsDir, cleanEnv, "rev-parse", "HEAD"); gErr == nil {
					sha := strings.TrimSpace(out)
					if sha != "" {
						repoCommits[r.Name] = sha
						if r.Name == primary.Name && r.RelPath == primary.RelPath {
							baseSHA = sha
						}
					}
				}
			}
		}
		if baseSHA == "" {
			for _, r := range tracked {
				if sha := repoCommits[r.Name]; sha != "" {
					baseSHA = sha
					break
				}
			}
		}
	} else if _, sErr := os.Stat(filepath.Join(d.cfg.Workspace, ".git")); sErr == nil {
		if out, gErr := runGitInDir(ctx, d.cfg.Workspace, cleanEnv, "rev-parse", "HEAD"); gErr == nil {
			baseSHA = strings.TrimSpace(out)
		}
	}

	if len(repoCommits) == 0 {
		repoCommits = nil
	}

	return protocol.VMSnapshotBuildStepsResult{
		BaseCommitSHA: baseSHA,
		RepoCommits:   repoCommits,
	}, nil
}

func cleanSnapshotBuildEnv(env []string) []string {
	return filterEnvKeys(env,
		"GIT_ASKPASS",
		"GIT_CONFIG_GLOBAL",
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
		"LITCHI_INTERNAL_URL",
	)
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

func (d *Daemon) loadBlueprint(inlineYAML string, tracked []trackedRepo) (blueprint.Blueprint, error) {
	if strings.TrimSpace(inlineYAML) != "" {
		return blueprint.Parse([]byte(inlineYAML))
	}
	candidates := []string{filepath.Join(d.cfg.Workspace, "litchi.yaml")}
	if len(tracked) > 0 {
		if primary, ok := findTargetRepo(tracked, ""); ok && primary.AbsDir != filepath.Clean(d.cfg.Workspace) {
			candidates = append(candidates, filepath.Join(primary.AbsDir, "litchi.yaml"))
		}
	}
	for _, bpPath := range candidates {
		data, err := os.ReadFile(bpPath)
		if err == nil {
			return blueprint.Parse(data)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return blueprint.Blueprint{}, fmt.Errorf("read %s: %w", bpPath, err)
		}
	}
	return blueprint.Default(), nil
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
	cmd.Env = append(d.MergedProcessEnv(), "TERM=xterm-256color")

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

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		_, _ = io.Copy(stream, ptmx)
	}()

	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		_, _ = io.Copy(ptmx, stream)
	}()

	select {
	case <-outDone:
		_ = stream.Close()
	case <-inDone:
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

// validateLoopbackTarget enforces strict 127.0.0.1:<port> confinement and blocks
// internal reserved control/CDP/LLM-relay ports (9101, 9102, 9222) on StreamTCPDial.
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
	if protocol.IsBlockedTCPDialPort(port) {
		return "", fmt.Errorf("target port %d rejected: reserved internal port", port)
	}
	return fmt.Sprintf("127.0.0.1:%d", port), nil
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

// MergedProcessEnv returns the current OS environment merged with Layer 1 runtime
// environment variables (never including L2 LITCHI_INTERNAL_TOKEN/URL).
func (d *Daemon) MergedProcessEnv() []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if k == "LITCHI_INTERNAL_TOKEN" || k == "LITCHI_INTERNAL_URL" {
				continue
			}
			envMap[k] = v
		}
	}

	d.mu.Lock()
	for k, v := range d.env {
		if k == "LITCHI_INTERNAL_TOKEN" || k == "LITCHI_INTERNAL_URL" {
			continue
		}
		envMap[k] = v
	}
	if d.envID != "" {
		envMap["LITCHI_ENV_ID"] = d.envID
	}
	if d.cfg.Workspace != "" {
		envMap["LITCHI_WORKSPACE_ROOT"] = d.cfg.Workspace
	}
	if d.gitToken != "" {
		envMap["GIT_ASKPASS"] = d.gitAskpassHelperPathLocked()
		envMap["GIT_TERMINAL_PROMPT"] = "0"
		envMap["GCM_INTERACTIVE"] = "never"
		if envMap["GH_TOKEN"] == "" && envMap["GITHUB_TOKEN"] == "" {
			envMap["GH_TOKEN"] = d.gitToken
		}
	}
	d.mu.Unlock()

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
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
