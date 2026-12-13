package vmagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sanitize"
)

const (
	serviceLogTailBytes     = 2048 // 2 KiB
	serviceHTTPPollInterval = 1 * time.Second
	serviceHTTPProbeTimeout = 3 * time.Second
	serviceTCPPollInterval  = 500 * time.Millisecond
	serviceTCPProbeTimeout  = 1 * time.Second
)

type runningService struct {
	name    string
	spec    blueprint.ServiceSpec
	idx     int
	cmd     *exec.Cmd
	done    chan struct{}
	logPath string

	stateMu sync.Mutex
	ready   bool
	exitErr error
}

func (rs *runningService) getExitErr() error {
	rs.stateMu.Lock()
	defer rs.stateMu.Unlock()
	return rs.exitErr
}

func (rs *runningService) setReady(v bool) {
	rs.stateMu.Lock()
	rs.ready = v
	rs.stateMu.Unlock()
}

func (rs *runningService) isReady() bool {
	rs.stateMu.Lock()
	defer rs.stateMu.Unlock()
	return rs.ready
}

func (rs *runningService) statusSnapshot() protocol.VMServiceStatus {
	readyURL := strings.TrimSpace(rs.spec.ReadyURL)
	serviceURL := ""
	if rs.spec.Port > 0 {
		serviceURL = fmt.Sprintf("http://127.0.0.1:%d", rs.spec.Port)
	} else if readyURL != "" {
		serviceURL = readyURL
	}

	exited := false
	select {
	case <-rs.done:
		exited = true
	default:
	}

	status := "starting"
	ready := false
	if exited {
		if rs.getExitErr() != nil {
			status = "unhealthy"
		} else {
			status = "stopped"
		}
	} else if rs.isReady() {
		status = "healthy"
		ready = true
	}

	return protocol.VMServiceStatus{
		Name:         rs.name,
		Workdir:      rs.spec.Workdir,
		Port:         rs.spec.Port,
		Preview:      rs.spec.Preview,
		PreserveHost: rs.spec.PreserveHost,
		URL:          serviceURL,
		ReadyURL:     readyURL,
		LogPath:      rs.logPath,
		Status:       status,
		Ready:        ready,
	}
}

func (d *Daemon) resolveWorkdir(rawWorkdir string) (string, error) {
	ws := filepath.Clean(d.cfg.Workspace)
	wd := strings.TrimSpace(rawWorkdir)
	if wd == "" || wd == "." {
		return ws, nil
	}
	cleanRel, err := blueprint.ValidateWorkspaceRelPath(wd, true)
	if err != nil {
		return "", err
	}
	if cleanRel == "." {
		return ws, nil
	}
	abs := filepath.Join(ws, filepath.FromSlash(cleanRel))
	if err := ensureNoSymlinkEscape(ws, abs); err != nil {
		return "", err
	}
	return abs, nil
}

func (d *Daemon) runCommandSteps(ctx context.Context, source string, steps []blueprint.CommandStep, env []string, redactTokens ...string) error {
	for _, step := range steps {
		cmdStr := strings.TrimSpace(step.Cmd)
		if cmdStr == "" {
			continue
		}
		cmdDir, err := d.resolveWorkdir(step.Workdir)
		if err != nil {
			return fmt.Errorf("%s command %q invalid workdir %q: %w", source, cmdStr, step.Workdir, err)
		}

		d.EmitLog(protocol.EnvEventLog, map[string]any{
			"source":  source,
			"command": cmdStr,
			"workdir": step.Workdir,
		})

		cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
		cmd.Dir = cmdDir
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()

		sanitizedOut := sanitize.RedactTokens(string(out), redactTokens...)
		if len(sanitizedOut) > 0 {
			d.EmitLog(protocol.EnvEventLog, map[string]any{
				"source": source,
				"text":   sanitize.SanitizeString(sanitizedOut),
			})
		}
		if runErr != nil {
			return fmt.Errorf("%s command %q failed: %w (%s)", source, cmdStr, runErr, strings.TrimSpace(sanitizedOut))
		}
	}
	return nil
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

		d.mu.Lock()
		d.services = append(d.services, rs)
		d.mu.Unlock()

		if svc.Preview && svc.Port > 0 {
			pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, _ = d.RegisterPreview(pCtx, rs.name, svc.Port, strings.TrimSpace(svc.ReadyURL))
			cancel()
		}

		if err := d.waitServiceReady(ctx, svc, rs); err != nil {
			d.stopServices()
			return err
		}

		rs.setReady(true)
		status := rs.statusSnapshot()

		readyTarget := status.ReadyURL
		if readyTarget == "" {
			readyTarget = status.URL
		}
		if readyTarget == "" {
			readyTarget = "running"
		}
		d.EmitLog(protocol.EnvEventLog, map[string]any{
			"source":    "vm.services",
			"service":   status.Name,
			"workdir":   status.Workdir,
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
	cmdDir, err := d.resolveWorkdir(svc.Workdir)
	if err != nil {
		return nil, fmt.Errorf("invalid workdir %q: %w", svc.Workdir, err)
	}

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
	cmd.Dir = cmdDir
	cmd.Env = mergeEnvOverrides(d.MergedProcessEnv(), svc.Env)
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
		spec:    svc,
		idx:     idx,
		cmd:     cmd,
		done:    make(chan struct{}),
		logPath: logPath,
	}
	go func() {
		waitErr := cmd.Wait()
		rs.stateMu.Lock()
		rs.exitErr = waitErr
		rs.stateMu.Unlock()
		close(rs.done)
	}()

	return rs, nil
}

func mergeEnvOverrides(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	envMap := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range overrides {
		envMap[k] = v
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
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

func stopSingleService(svc *runningService) {
	if svc == nil || svc.cmd == nil || svc.cmd.Process == nil {
		return
	}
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

func (d *Daemon) stopServices() {
	d.mu.Lock()
	svcs := d.services
	d.services = nil
	d.mu.Unlock()

	for _, svc := range svcs {
		stopSingleService(svc)
	}
}

// ServiceStates returns the live status of every managed blueprint service.
func (d *Daemon) ServiceStates() []protocol.VMServiceStatus {
	d.mu.Lock()
	svcs := append([]*runningService(nil), d.services...)
	d.mu.Unlock()

	out := make([]protocol.VMServiceStatus, 0, len(svcs))
	for _, rs := range svcs {
		out = append(out, rs.statusSnapshot())
	}
	return out
}

// FirstReadyServiceURL returns the local URL of the first ready preview service,
// falling back to the first ready service with a port or ready_url.
func (d *Daemon) FirstReadyServiceURL() string {
	states := d.ServiceStates()

	resolveURL := func(svc protocol.VMServiceStatus) string {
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

	for _, svc := range states {
		if !svc.Ready || !svc.Preview {
			continue
		}
		if u := resolveURL(svc); u != "" {
			return u
		}
	}
	for _, svc := range states {
		if !svc.Ready {
			continue
		}
		if u := resolveURL(svc); u != "" {
			return u
		}
	}
	return ""
}

func (d *Daemon) rpcServicesStatus(_ context.Context, _ json.RawMessage) (any, error) {
	return protocol.EnvServicesResult{
		Services: d.ServiceStates(),
	}, nil
}

func (d *Daemon) rpcServicesRestart(ctx context.Context, raw json.RawMessage) (any, error) {
	var params protocol.EnvServiceRestartParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("invalid vm.services.restart params: %w", err)
		}
	}

	targetName := strings.TrimSpace(params.Name)
	if targetName == "" {
		bp := d.Blueprint()
		if bp == nil {
			return protocol.EnvServicesResult{Services: d.ServiceStates()}, nil
		}
		if err := d.startAndWaitServices(ctx, *bp); err != nil {
			return nil, err
		}
		return protocol.EnvServicesResult{Services: d.ServiceStates()}, nil
	}

	d.mu.Lock()
	matchIdx := -1
	var oldSvc *runningService
	for i, rs := range d.services {
		if rs.name == targetName {
			matchIdx = i
			oldSvc = rs
			break
		}
	}
	var spec blueprint.ServiceSpec
	var specIdx int
	foundSpec := false
	if oldSvc != nil {
		spec = oldSvc.spec
		specIdx = oldSvc.idx
		foundSpec = true
	} else if d.blueprint != nil {
		for i, s := range d.blueprint.Services {
			display := strings.TrimSpace(s.Name)
			if display == "" {
				display = sanitizeServiceName(s.Name, s.Port, i)
			}
			if display == targetName {
				spec = s
				specIdx = i
				foundSpec = true
				break
			}
		}
	}
	d.mu.Unlock()

	if !foundSpec {
		return nil, fmt.Errorf("service %q not found", targetName)
	}

	if oldSvc != nil {
		stopSingleService(oldSvc)
	}

	newRS, err := d.startService(spec, specIdx)
	if err != nil {
		return nil, fmt.Errorf("restart service %q: %w", targetName, err)
	}

	d.mu.Lock()
	if matchIdx >= 0 && matchIdx < len(d.services) && d.services[matchIdx] == oldSvc {
		d.services[matchIdx] = newRS
	} else {
		d.services = append(d.services, newRS)
	}
	d.mu.Unlock()

	if spec.Preview && spec.Port > 0 {
		pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = d.RegisterPreview(pCtx, newRS.name, spec.Port, strings.TrimSpace(spec.ReadyURL))
		cancel()
	}

	if err := d.waitServiceReady(ctx, spec, newRS); err != nil {
		stopSingleService(newRS)
		return nil, err
	}
	newRS.setReady(true)

	status := newRS.statusSnapshot()
	d.EmitLog(protocol.EnvEventLog, map[string]any{
		"source":    "vm.services",
		"service":   status.Name,
		"workdir":   status.Workdir,
		"port":      status.Port,
		"url":       status.URL,
		"ready_url": status.ReadyURL,
		"log_path":  status.LogPath,
		"status":    "ready",
		"text":      fmt.Sprintf("service %s restarted and READY", status.Name),
	})

	return protocol.EnvServicesResult{
		Services: d.ServiceStates(),
	}, nil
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
