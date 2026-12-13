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

var _ sandbox.Driver = (*Driver)(nil)

// Config configures the local mock sandbox driver.
type Config struct {
	VMAgentBin  string
	BaseDir     string
	ClaudeBin   string
	CodexBin    string
	OpenCodeBin string
	AgyBin      string
	MCPPath     string
}

type mockInstance struct {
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
		Driver:          "mock",
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		CPUCores:        runtime.NumCPU(),
		MemoryTotalMB:   8192,
		MemoryFreeMB:    4096,
		DiskFreeGB:      50,
		SupportedTypes:  []string{string(sandbox.RuntimeVM), string(sandbox.RuntimeContainer)},
		ActiveSessions:  active,
		ManagedInstance: managed,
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

func (d *Driver) Create(ctx context.Context, spec sandbox.CreateSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(spec.Name) == "" {
		return errors.New("mock create: instance name is required")
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if _, exists := d.instances[spec.Name]; exists {
		return fmt.Errorf("mock instance %q already exists", spec.Name)
	}

	baseDir, err := d.ensureBaseDirLocked()
	if err != nil {
		return err
	}

	instDir := filepath.Join(baseDir, sanitizeFilename(spec.Name))
	workspaceDir := filepath.Join(instDir, "workspace")
	homeDir := filepath.Join(instDir, "home")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return fmt.Errorf("create mock workspace dir: %w", err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return fmt.Errorf("create mock home dir: %w", err)
	}

	// Keep the Unix socket path short (< 104 bytes on macOS) even when BaseDir
	// is inside a deeply nested t.TempDir().
	sockPath := shortSocketPath(instDir, spec.Name)
	_ = os.Remove(sockPath)

	d.instances[spec.Name] = &mockInstance{
		spec:         spec,
		dir:          instDir,
		workspaceDir: workspaceDir,
		homeDir:      homeDir,
		sockPath:     sockPath,
	}
	return nil
}

func (d *Driver) CreateFromSnapshot(ctx context.Context, spec sandbox.CreateSpec, sourceSnapshot string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(sourceSnapshot) == "" {
		return errors.New("mock create from snapshot: sourceSnapshot is required")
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
		return fmt.Errorf("mock snapshot %q not found", sourceSnapshot)
	}

	if err := d.Create(ctx, spec); err != nil {
		return err
	}

	d.mu.Lock()
	inst := d.instances[spec.Name]
	wsDir := inst.workspaceDir
	d.mu.Unlock()

	if err := copyDirRecursive(snapDir, wsDir); err != nil {
		_ = d.Delete(context.Background(), spec.Name)
		return fmt.Errorf("copy mock snapshot %q -> %q: %w", sourceSnapshot, spec.Name, err)
	}
	return nil
}

func (d *Driver) CreateSnapshot(ctx context.Context, instanceName, snapshotName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(instanceName) == "" || strings.TrimSpace(snapshotName) == "" {
		return errors.New("mock create snapshot: instanceName and snapshotName are required")
	}

	d.mu.Lock()
	inst, ok := d.instances[instanceName]
	if !ok {
		d.mu.Unlock()
		return fmt.Errorf("mock instance %q not found", instanceName)
	}
	baseDir, err := d.ensureBaseDirLocked()
	if err != nil {
		d.mu.Unlock()
		return err
	}
	wsDir := inst.workspaceDir
	d.mu.Unlock()

	snapDir := filepath.Join(baseDir, "_snapshots", sanitizeFilename(instanceName), sanitizeFilename(snapshotName))
	_ = os.RemoveAll(snapDir)
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		return fmt.Errorf("mkdir mock snapshot dir: %w", err)
	}
	if err := copyDirRecursive(wsDir, snapDir); err != nil {
		_ = os.RemoveAll(snapDir)
		return fmt.Errorf("copy workspace to mock snapshot: %w", err)
	}

	key := instanceName + "/" + snapshotName
	d.mu.Lock()
	d.snapshots[key] = snapDir
	d.mu.Unlock()
	return nil
}

func (d *Driver) DeleteSnapshot(ctx context.Context, instanceName, snapshotName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if snapshotName == "" && strings.Contains(instanceName, "/") {
		instanceName, snapshotName, _ = strings.Cut(instanceName, "/")
	}
	key := instanceName + "/" + snapshotName

	d.mu.Lock()
	snapDir := d.snapshots[key]
	delete(d.snapshots, key)
	baseDir := d.baseDir
	d.mu.Unlock()

	if snapDir == "" && baseDir != "" && instanceName != "" && snapshotName != "" {
		snapDir = filepath.Join(baseDir, "_snapshots", sanitizeFilename(instanceName), sanitizeFilename(snapshotName))
	}
	if snapDir != "" {
		_ = os.RemoveAll(snapDir)
	}
	return nil
}

func (d *Driver) Start(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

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
		"--internal-addr", "127.0.0.1:0",
		"--llm-proxy-addr", "127.0.0.1:0",
		"--workspace", inst.workspaceDir,
	}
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

	cmd := exec.Command(vmAgentBin, args...)
	cmd.Dir = inst.workspaceDir
	cmd.Env = replaceEnv(os.Environ(), "HOME", inst.homeDir)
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

func (d *Driver) WaitReady(ctx context.Context, name string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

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

func (d *Driver) OpenBridge(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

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

func (d *Driver) Stop(ctx context.Context, name string, force bool) error {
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

func (d *Driver) Hibernate(ctx context.Context, name string) error {
	return d.Stop(ctx, name, false)
}

func (d *Driver) Resume(ctx context.Context, name string) error {
	if err := d.Start(ctx, name); err != nil {
		return fmt.Errorf("mock resume start %q: %w", name, err)
	}
	if err := d.WaitReady(ctx, name, 15*time.Second); err != nil {
		return fmt.Errorf("mock resume wait ready %q: %w", name, err)
	}
	return nil
}

func (d *Driver) Delete(ctx context.Context, name string) error {
	_ = d.Stop(ctx, name, true)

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

func (d *Driver) ListManaged(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	names := make([]string, 0, len(d.instances))
	for name := range d.instances {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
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
