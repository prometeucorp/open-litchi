package mock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

var (
	_ sandbox.Driver      = (*Driver)(nil)
	_ sandbox.Snapshotter = (*Driver)(nil)
)

// Config configures the local mock sandbox driver.
type Config struct {
	VMAgentBin        string
	BaseDir           string
	DisableAutonomous bool
	ClaudeBin         string
	CodexBin          string
	OpenCodeBin       string
	AgyBin            string
	MCPPath           string
}

type mockInstance struct {
	ref          sandbox.InstanceRef
	spec         sandbox.CreateSpec
	dir          string
	workspaceDir string
	homeDir      string
	sockPath     string
	logFile      *os.File
	cmd          *exec.Cmd
	exitedCh     chan struct{}
	exitErr      error
	running      bool
}

// Driver runs each sandbox instance as a local litchi-vm-agent daemon in an
// isolated temporary directory with its own Unix socket and loopback HTTP server.
type Driver struct {
	cfg Config

	mu        sync.Mutex
	baseDir   string
	instances map[string]*mockInstance
	snapshots map[string]string // "<instance>/<snap>" -> directory path
}

// New creates a local mock sandbox Driver suitable for macOS/Linux development and E2E tests.
func New(cfg Config) *Driver {
	return &Driver{
		cfg:       cfg,
		baseDir:   cfg.BaseDir,
		instances: make(map[string]*mockInstance),
		snapshots: make(map[string]string),
	}
}

func (d *Driver) Name() string {
	return "mock"
}

func (d *Driver) Capabilities() sandbox.DriverCapabilities {
	return sandbox.DriverCapabilities{
		Provider:          "mock",
		ProviderKind:      "self_hosted",
		ElasticCapacity:   false,
		SupportsSnapshots: true,
		SupportsHibernate: true,
		SupportsRegions:   false,
		SupportedTypes:    []sandbox.RuntimeType{sandbox.RuntimeVM, sandbox.RuntimeContainer},
	}
}

func (d *Driver) HostInfo(ctx context.Context) (*protocol.NodeCapabilities, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	d.mu.Lock()
	managed := make([]string, 0, len(d.instances))
	active := 0
	for name, inst := range d.instances {
		managed = append(managed, name)
		if inst.running {
			active++
		}
	}
	d.mu.Unlock()
	sort.Strings(managed)

	return &protocol.NodeCapabilities{
		Driver:             "mock",
		Provider:           "mock",
		ProviderKind:       "self_hosted",
		ElasticCapacity:    false,
		SupportsSnapshots:  true,
		SupportsHibernate:  true,
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		CPUCores:           runtime.NumCPU(),
		MemoryTotalMB:      8192,
		MemoryFreeMB:       4096,
		DiskFreeGB:         50,
		SupportedTypes:     []string{string(sandbox.RuntimeVM), string(sandbox.RuntimeContainer)},
		ActiveEnvironments: active,
		ManagedInstances:   managed,
	}, nil
}

func (d *Driver) ensureBaseDirLocked() (string, error) {
	if d.baseDir == "" {
		dir, err := os.MkdirTemp("", "litchi-mock-*")
		if err != nil {
			return "", fmt.Errorf("create mock base dir: %w", err)
		}
		d.baseDir = dir
	} else {
		if err := os.MkdirAll(d.baseDir, 0o755); err != nil {
			return "", fmt.Errorf("mkdir mock base dir: %w", err)
		}
	}
	return d.baseDir, nil
}

func (d *Driver) Create(ctx context.Context, spec sandbox.CreateSpec) (sandbox.InstanceRef, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.InstanceRef{}, err
	}
	if strings.TrimSpace(spec.Name) == "" {
		return sandbox.InstanceRef{}, errors.New("mock create: instance name is required")
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if _, exists := d.instances[spec.Name]; exists {
		return sandbox.InstanceRef{}, fmt.Errorf("mock instance %q already exists", spec.Name)
	}

	baseDir, err := d.ensureBaseDirLocked()
	if err != nil {
		return sandbox.InstanceRef{}, err
	}

	instDir := filepath.Join(baseDir, sanitizeFilename(spec.Name))
	workspaceDir := filepath.Join(instDir, "workspace")
	homeDir := filepath.Join(instDir, "home")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return sandbox.InstanceRef{}, fmt.Errorf("create mock workspace dir: %w", err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return sandbox.InstanceRef{}, fmt.Errorf("create mock home dir: %w", err)
	}

	// Keep the Unix socket path short (< 104 bytes on macOS) even when BaseDir
	// is inside a deeply nested t.TempDir().
	sockPath := shortSocketPath(instDir, spec.Name)
	_ = os.Remove(sockPath)

	ref := sandbox.InstanceRef{
		ID:     spec.Name,
		Name:   spec.Name,
		Region: spec.Region,
	}
	d.instances[spec.Name] = &mockInstance{
		ref:          ref,
		spec:         spec,
		dir:          instDir,
		workspaceDir: workspaceDir,
		homeDir:      homeDir,
		sockPath:     sockPath,
	}
	return ref, nil
}

func (d *Driver) CreateFromSnapshot(ctx context.Context, spec sandbox.CreateSpec, sourceSnapshot string) (sandbox.InstanceRef, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.InstanceRef{}, err
	}
	if strings.TrimSpace(sourceSnapshot) == "" {
		return sandbox.InstanceRef{}, errors.New("mock create from snapshot: sourceSnapshot is required")
	}

	d.mu.Lock()
	snapDir, ok := d.snapshots[sourceSnapshot]
	if !ok && d.baseDir != "" {
		if instName, snapName, found := strings.Cut(sourceSnapshot, "/"); found {
			candidate := filepath.Join(d.baseDir, "_snapshots", sanitizeFilename(instName), sanitizeFilename(snapName))
			if st, err := os.Stat(candidate); err == nil && st.IsDir() {
				snapDir = candidate
				ok = true
			}
		}
	}
	d.mu.Unlock()
	if !ok {
		return sandbox.InstanceRef{}, fmt.Errorf("mock snapshot %q not found", sourceSnapshot)
	}

	ref, err := d.Create(ctx, spec)
	if err != nil {
		return sandbox.InstanceRef{}, err
	}

	d.mu.Lock()
	inst := d.instances[spec.Name]
	wsDir := inst.workspaceDir
	d.mu.Unlock()

	if err := copyDirRecursive(snapDir, wsDir); err != nil {
		_ = d.Delete(context.Background(), ref)
		return sandbox.InstanceRef{}, fmt.Errorf("copy mock snapshot %q -> %q: %w", sourceSnapshot, spec.Name, err)
	}
	return ref, nil
}

func (d *Driver) CreateSnapshot(ctx context.Context, ref sandbox.InstanceRef, snapshotName string) (sandbox.SnapshotRef, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.SnapshotRef{}, err
	}
	instanceName := refName(ref)
	snapshotName = strings.TrimSpace(snapshotName)
	if instanceName == "" || snapshotName == "" {
		return sandbox.SnapshotRef{}, errors.New("mock create snapshot: instance ref and snapshotName are required")
	}

	d.mu.Lock()
	inst, ok := d.instances[instanceName]
	if !ok {
		d.mu.Unlock()
		return sandbox.SnapshotRef{}, fmt.Errorf("mock instance %q not found", instanceName)
	}
	baseDir, err := d.ensureBaseDirLocked()
	if err != nil {
		d.mu.Unlock()
		return sandbox.SnapshotRef{}, err
	}
	wsDir := inst.workspaceDir
	d.mu.Unlock()

	snapDir := filepath.Join(baseDir, "_snapshots", sanitizeFilename(instanceName), sanitizeFilename(snapshotName))
	_ = os.RemoveAll(snapDir)
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		return sandbox.SnapshotRef{}, fmt.Errorf("mkdir mock snapshot dir: %w", err)
	}
	if err := copyDirRecursive(wsDir, snapDir); err != nil {
		_ = os.RemoveAll(snapDir)
		return sandbox.SnapshotRef{}, fmt.Errorf("copy workspace to mock snapshot: %w", err)
	}

	sizeBytes := dirSizeBytes(snapDir)
	key := instanceName + "/" + snapshotName
	d.mu.Lock()
	d.snapshots[key] = snapDir
	d.mu.Unlock()
	return sandbox.SnapshotRef{
		Ref:       key,
		SizeBytes: sizeBytes,
	}, nil
}

func (d *Driver) DeleteSnapshot(ctx context.Context, snapshotRef string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	instanceName, snapshotName, hasSlash := strings.Cut(strings.TrimSpace(snapshotRef), "/")
	instanceName = strings.TrimSpace(instanceName)
	snapshotName = strings.TrimSpace(snapshotName)
	if !hasSlash || instanceName == "" || snapshotName == "" {
		return fmt.Errorf("mock delete snapshot: invalid snapshot ref %q (expected instance/snapshot)", snapshotRef)
	}
	key := instanceName + "/" + snapshotName

	d.mu.Lock()
	snapDir := d.snapshots[key]
	delete(d.snapshots, key)
	baseDir := d.baseDir
	d.mu.Unlock()

	if snapDir == "" && baseDir != "" {
		snapDir = filepath.Join(baseDir, "_snapshots", sanitizeFilename(instanceName), sanitizeFilename(snapshotName))
	}
	if snapDir != "" {
		_ = os.RemoveAll(snapDir)
	}
	return nil
}

func (d *Driver) Start(ctx context.Context, ref sandbox.InstanceRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := refName(ref)

	vmAgentBin, err := d.resolveVMAgentBin()
	if err != nil {
		return err
	}

	d.mu.Lock()
	inst, ok := d.instances[name]
	if !ok {
		d.mu.Unlock()
		return fmt.Errorf("mock instance %q not found", name)
	}
	if inst.running {
		d.mu.Unlock()
		return nil
	}

	_ = os.Remove(inst.sockPath)
	logPath := filepath.Join(inst.dir, "vm-agent.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		d.mu.Unlock()
		return fmt.Errorf("open mock vm-agent log: %w", err)
	}

	args := []string{
		"daemon",
		"--sock", inst.sockPath,
		"--workspace", inst.workspaceDir,
	}
	if d.cfg.DisableAutonomous {
		args = append(args, "--autonomous=false")
	} else {
		args = append(args,
			"--internal-addr", "127.0.0.1:0",
			"--llm-proxy-addr", "127.0.0.1:0",
		)
		if d.cfg.MCPPath != "" {
			args = append(args, "--mcp-path", d.cfg.MCPPath)
		}
		if d.cfg.ClaudeBin != "" {
			args = append(args, "--claude-bin", d.cfg.ClaudeBin)
		}
		if d.cfg.CodexBin != "" {
			args = append(args, "--codex-bin", d.cfg.CodexBin)
		}
		if d.cfg.OpenCodeBin != "" {
			args = append(args, "--opencode-bin", d.cfg.OpenCodeBin)
		}
		if d.cfg.AgyBin != "" {
			args = append(args, "--agy-bin", d.cfg.AgyBin)
		}
	}

	cmd := exec.Command(vmAgentBin, args...)
	cmd.Dir = inst.workspaceDir
	env := replaceEnv(os.Environ(), "HOME", inst.homeDir)
	for k, v := range inst.spec.BootstrapEnv {
		env = replaceEnv(env, k, v)
	}
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		d.mu.Unlock()
		return fmt.Errorf("start mock vm-agent for %q: %w", name, err)
	}

	exitedCh := make(chan struct{})
	inst.cmd = cmd
	inst.logFile = logFile
	inst.exitedCh = exitedCh
	inst.exitErr = nil
	inst.running = true
	d.mu.Unlock()

	go func() {
		waitErr := cmd.Wait()
		d.mu.Lock()
		inst.exitErr = waitErr
		inst.running = false
		if inst.logFile != nil {
			_ = inst.logFile.Close()
			inst.logFile = nil
		}
		d.mu.Unlock()
		close(exitedCh)
	}()

	return nil
}

func (d *Driver) WaitReady(ctx context.Context, ref sandbox.InstanceRef, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	name := refName(ref)

	d.mu.Lock()
	inst, ok := d.instances[name]
	if !ok {
		d.mu.Unlock()
		return fmt.Errorf("mock instance %q not found", name)
	}
	sockPath := inst.sockPath
	exitedCh := inst.exitedCh
	d.mu.Unlock()

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if exitedCh != nil {
			select {
			case <-exitedCh:
				d.mu.Lock()
				exitErr := inst.exitErr
				d.mu.Unlock()
				return fmt.Errorf("mock vm-agent for %q exited prematurely: %v", name, exitErr)
			default:
			}
		}

		dialer := net.Dialer{Timeout: 200 * time.Millisecond}
		conn, err := dialer.DialContext(waitCtx, "unix", sockPath)
		if err == nil {
			_ = conn.Close()
			return nil
		}

		select {
		case <-waitCtx.Done():
			return fmt.Errorf("mock instance %q socket %s not ready: %w", name, sockPath, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (d *Driver) OpenBridge(ctx context.Context, ref sandbox.InstanceRef) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := refName(ref)

	d.mu.Lock()
	inst, ok := d.instances[name]
	if !ok {
		d.mu.Unlock()
		return nil, fmt.Errorf("mock instance %q not found", name)
	}
	sockPath := inst.sockPath
	d.mu.Unlock()

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("mock open bridge %q (%s): %w", name, sockPath, err)
	}
	return conn, nil
}

func (d *Driver) Stop(ctx context.Context, ref sandbox.InstanceRef, force bool) error {
	name := refName(ref)

	d.mu.Lock()
	inst, ok := d.instances[name]
	if !ok {
		d.mu.Unlock()
		return nil
	}
	cmd := inst.cmd
	exitedCh := inst.exitedCh
	running := inst.running
	sockPath := inst.sockPath
	d.mu.Unlock()

	if running && cmd != nil && cmd.Process != nil {
		if force {
			_ = cmd.Process.Kill()
		} else {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}

		if exitedCh != nil {
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			select {
			case <-exitedCh:
			case <-timer.C:
				_ = cmd.Process.Kill()
				<-exitedCh
			case <-ctx.Done():
				_ = cmd.Process.Kill()
				<-exitedCh
			}
		}
	}

	_ = os.Remove(sockPath)
	return nil
}

func (d *Driver) Hibernate(ctx context.Context, ref sandbox.InstanceRef) error {
	return d.Stop(ctx, ref, false)
}

func (d *Driver) Resume(ctx context.Context, ref sandbox.InstanceRef) error {
	if err := d.Start(ctx, ref); err != nil {
		return fmt.Errorf("mock resume start %q: %w", refName(ref), err)
	}
	if err := d.WaitReady(ctx, ref, 15*time.Second); err != nil {
		return fmt.Errorf("mock resume wait ready %q: %w", refName(ref), err)
	}
	return nil
}

func (d *Driver) Delete(ctx context.Context, ref sandbox.InstanceRef) error {
	_ = d.Stop(ctx, ref, true)
	name := refName(ref)

	d.mu.Lock()
	inst, ok := d.instances[name]
	if !ok {
		d.mu.Unlock()
		return nil
	}
	delete(d.instances, name)
	d.mu.Unlock()

	_ = os.Remove(inst.sockPath)
	if inst.dir != "" {
		_ = os.RemoveAll(inst.dir)
	}
	return nil
}

func (d *Driver) Inspect(ctx context.Context, ref sandbox.InstanceRef) (sandbox.InstanceStatus, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.InstanceStatus{}, err
	}
	name := refName(ref)
	d.mu.Lock()
	inst, ok := d.instances[name]
	if !ok {
		d.mu.Unlock()
		return sandbox.InstanceStatus{Ref: ref, State: "missing"}, nil
	}
	state := "stopped"
	if inst.running {
		state = "running"
	}
	st := sandbox.InstanceStatus{
		Ref:   inst.ref,
		State: state,
		EnvID: inst.spec.EnvID,
	}
	d.mu.Unlock()
	return st, nil
}

func (d *Driver) ListManaged(ctx context.Context) ([]sandbox.InstanceStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	statuses := make([]sandbox.InstanceStatus, 0, len(d.instances))
	for _, inst := range d.instances {
		state := "stopped"
		if inst.running {
			state = "running"
		}
		statuses = append(statuses, sandbox.InstanceStatus{
			Ref:   inst.ref,
			State: state,
			EnvID: inst.spec.EnvID,
		})
	}
	sort.Slice(statuses, func(i, j int) bool {
		return statuses[i].Ref.Name < statuses[j].Ref.Name
	})
	return statuses, nil
}

func (d *Driver) resolveVMAgentBin() (string, error) {
	if d.cfg.VMAgentBin != "" {
		if _, err := os.Stat(d.cfg.VMAgentBin); err != nil {
			return "", fmt.Errorf("mock vm-agent binary %q: %w", d.cfg.VMAgentBin, err)
		}
		return d.cfg.VMAgentBin, nil
	}
	if p, err := exec.LookPath("litchi-vm-agent"); err == nil {
		return p, nil
	}
	for _, candidate := range []string{"./bin/litchi-vm-agent", "bin/litchi-vm-agent"} {
		if abs, err := filepath.Abs(candidate); err == nil {
			if _, statErr := os.Stat(abs); statErr == nil {
				return abs, nil
			}
		}
	}
	return "", errors.New("mock driver: litchi-vm-agent binary not configured (set Config.VMAgentBin)")
}

func refName(ref sandbox.InstanceRef) string {
	if s := strings.TrimSpace(ref.ID); s != "" {
		return s
	}
	return strings.TrimSpace(ref.Name)
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func shortSocketPath(instDir, name string) string {
	sum := sha256.Sum256([]byte(instDir + "\x00" + name))
	tag := hex.EncodeToString(sum[:8])
	return filepath.Join("/tmp", fmt.Sprintf("litchi-m-%s.sock", tag))
}

func sanitizeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "instance"
	}
	return out
}

func replaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			out = append(out, prefix+value)
			replaced = true
		} else {
			out = append(out, kv)
		}
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func copyDirRecursive(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			return os.Symlink(linkTarget, target)
		}
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()

		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}
