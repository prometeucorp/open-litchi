package incus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

const (
	managedPrefix    = "litchi-"
	managedConfigKey = "user.litchi.managed"
	envIDConfigKey   = "user.litchi.env_id"
	vmAgentBinPath   = "/usr/local/bin/litchi-vm-agent"
)

var (
	_ sandbox.Driver       = (*Driver)(nil)
	_ sandbox.Snapshotter  = (*Driver)(nil)
	_ sandbox.ImageManager = (*Driver)(nil)
)

// Driver implements sandbox.Driver, sandbox.Snapshotter, and sandbox.ImageManager
// backed by a local Incus daemon over Unix socket.
type Driver struct {
	client   incusclient.InstanceServer
	incusBin string
}

// New connects to the Incus daemon over the provided Unix socket path
// (empty path uses the Incus SDK default resolution).
func New(socketPath string) (*Driver, error) {
	c, err := incusclient.ConnectIncusUnix(socketPath, nil)
	if err != nil {
		return nil, fmt.Errorf("connect incus unix (%q): %w", socketPath, err)
	}
	return &Driver{
		client:   c,
		incusBin: "incus",
	}, nil
}

// SetIncusBin overrides the incus CLI binary used by ImportBaseImage (for testing or custom paths).
func (d *Driver) SetIncusBin(bin string) {
	if strings.TrimSpace(bin) != "" {
		d.incusBin = strings.TrimSpace(bin)
	}
}

func (d *Driver) effectiveIncusBin() string {
	if strings.TrimSpace(d.incusBin) != "" {
		return strings.TrimSpace(d.incusBin)
	}
	return "incus"
}

func (d *Driver) Name() string {
	return "incus"
}

func (d *Driver) Capabilities() sandbox.DriverCapabilities {
	return sandbox.DriverCapabilities{
		Provider:          "incus",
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

	caps := &protocol.NodeCapabilities{
		Driver:            "incus",
		Provider:          "incus",
		ProviderKind:      "self_hosted",
		ElasticCapacity:   false,
		SupportsSnapshots: true,
		SupportsHibernate: true,
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		CPUCores:          runtime.NumCPU(),
		SupportedTypes:    []string{string(sandbox.RuntimeVM), string(sandbox.RuntimeContainer)},
	}

	if srv, _, err := d.client.GetServer(); err == nil && srv != nil {
		if srv.Environment.OSName != "" {
			caps.OS = strings.ToLower(srv.Environment.OSName)
		}
		if srv.Environment.KernelArchitecture != "" {
			caps.Arch = srv.Environment.KernelArchitecture
		}
		if drv := strings.ToLower(srv.Environment.Driver); drv != "" {
			var supported []string
			if strings.Contains(drv, "qemu") {
				supported = append(supported, string(sandbox.RuntimeVM))
			}
			if strings.Contains(drv, "lxc") {
				supported = append(supported, string(sandbox.RuntimeContainer))
			}
			if len(supported) > 0 {
				caps.SupportedTypes = supported
			}
		}
	}

	if res, err := d.client.GetServerResources(); err == nil && res != nil {
		if res.CPU.Total > 0 {
			caps.CPUCores = int(res.CPU.Total)
		}
		if res.Memory.Total > 0 {
			caps.MemoryTotalMB = int64(res.Memory.Total / (1024 * 1024))
			if res.Memory.Total >= res.Memory.Used {
				caps.MemoryFreeMB = int64((res.Memory.Total - res.Memory.Used) / (1024 * 1024))
			}
		}
	}

	if poolName := d.pickStoragePool(""); poolName != "" {
		if spRes, err := d.client.GetStoragePoolResources(poolName); err == nil && spRes != nil {
			if spRes.Space.Total >= spRes.Space.Used {
				caps.DiskFreeGB = int64((spRes.Space.Total - spRes.Space.Used) / (1024 * 1024 * 1024))
			}
		}
	}

	if instances, err := d.client.GetInstances(api.InstanceTypeAny); err == nil {
		var managed []string
		active := 0
		for _, inst := range instances {
			if isManaged(inst.Name, inst.Config) {
				managed = append(managed, inst.Name)
				if strings.EqualFold(inst.Status, "Running") {
					active++
				}
			}
		}
		sort.Strings(managed)
		caps.ManagedInstances = managed
		caps.ActiveEnvironments = active
	}

	return caps, nil
}

func (d *Driver) Create(ctx context.Context, spec sandbox.CreateSpec) (sandbox.InstanceRef, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.InstanceRef{}, err
	}
	if strings.TrimSpace(spec.Name) == "" {
		return sandbox.InstanceRef{}, errors.New("incus create: instance name is required")
	}
	if strings.TrimSpace(spec.Image) == "" {
		return sandbox.InstanceRef{}, errors.New("incus create: image alias is required")
	}

	rootSize := ""
	if spec.DiskGB > 0 {
		rootSize = fmt.Sprintf("%dGiB", spec.DiskGB)
	}
	req, err := d.buildInstancePost(spec, api.InstanceSource{
		Type:  "image",
		Alias: spec.Image,
	}, rootSize, "")
	if err != nil {
		return sandbox.InstanceRef{}, err
	}

	op, err := d.client.CreateInstance(req)
	if err != nil {
		return sandbox.InstanceRef{}, fmt.Errorf("incus create instance %q: %w", spec.Name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		return sandbox.InstanceRef{}, fmt.Errorf("incus wait create %q: %w", spec.Name, err)
	}
	return sandbox.InstanceRef{
		ID:     spec.Name,
		Name:   spec.Name,
		Region: spec.Region,
	}, nil
}

func (d *Driver) CreateFromSnapshot(ctx context.Context, spec sandbox.CreateSpec, sourceSnapshot string) (sandbox.InstanceRef, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.InstanceRef{}, err
	}
	if strings.TrimSpace(spec.Name) == "" {
		return sandbox.InstanceRef{}, errors.New("incus create from snapshot: instance name is required")
	}
	if strings.TrimSpace(sourceSnapshot) == "" {
		return sandbox.InstanceRef{}, errors.New("incus create from snapshot: source snapshot is required")
	}

	profile := strings.TrimSpace(spec.Profile)
	if profile == "" {
		profile = "default"
	}

	sourceSize, sourcePool := d.inspectSourceRootDisk(sourceSnapshot, profile)
	rootSize := resolveSnapshotRootDiskSize(spec.DiskGB, sourceSize)

	req, err := d.buildInstancePost(spec, api.InstanceSource{
		Type:         "copy",
		Source:       sourceSnapshot,
		InstanceOnly: true,
	}, rootSize, sourcePool)
	if err != nil {
		return sandbox.InstanceRef{}, err
	}

	op, err := d.client.CreateInstance(req)
	if err != nil {
		return sandbox.InstanceRef{}, fmt.Errorf("incus create from snapshot %q (%s): %w", spec.Name, sourceSnapshot, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		return sandbox.InstanceRef{}, fmt.Errorf("incus wait create from snapshot %q: %w", spec.Name, err)
	}
	return sandbox.InstanceRef{
		ID:     spec.Name,
		Name:   spec.Name,
		Region: spec.Region,
	}, nil
}

func (d *Driver) buildInstancePost(spec sandbox.CreateSpec, source api.InstanceSource, rootSizeOverride, fallbackPool string) (api.InstancesPost, error) {
	var instType api.InstanceType
	switch spec.RuntimeType {
	case "", sandbox.RuntimeVM:
		instType = api.InstanceTypeVM
	case sandbox.RuntimeContainer:
		instType = api.InstanceTypeContainer
	default:
		return api.InstancesPost{}, fmt.Errorf("incus create: unsupported runtime type %q", spec.RuntimeType)
	}

	cfg := api.ConfigMap{
		managedConfigKey: "true",
	}
	for k, v := range spec.Labels {
		cleanKey := strings.TrimSpace(k)
		if cleanKey == "" {
			continue
		}
		if !strings.HasPrefix(cleanKey, "user.") {
			cleanKey = "user." + cleanKey
		}
		cfg[cleanKey] = v
	}
	cfg[managedConfigKey] = "true"
	if strings.TrimSpace(spec.EnvID) != "" {
		cfg[envIDConfigKey] = strings.TrimSpace(spec.EnvID)
	}

	if instType == api.InstanceTypeContainer {
		cfg["security.nesting"] = "true"
	}
	if spec.VCPU > 0 {
		cfg["limits.cpu"] = strconv.Itoa(spec.VCPU)
	}
	if spec.MemoryMB > 0 {
		cfg["limits.memory"] = fmt.Sprintf("%dMiB", spec.MemoryMB)
	}

	profile := strings.TrimSpace(spec.Profile)
	if profile == "" {
		profile = "default"
	}
	profiles := []string{profile}

	var devices api.DevicesMap
	if rootSizeOverride != "" {
		rootDev := map[string]string{
			"type": "disk",
			"path": "/",
			"size": rootSizeOverride,
		}
		if prof, _, err := d.client.GetProfile(profile); err == nil && prof != nil {
			if profRoot, ok := prof.Devices["root"]; ok {
				for k, v := range profRoot {
					rootDev[k] = v
				}
				rootDev["type"] = "disk"
				rootDev["path"] = "/"
				rootDev["size"] = rootSizeOverride
			}
		}
		if rootDev["pool"] == "" && fallbackPool != "" {
			rootDev["pool"] = fallbackPool
		}
		if rootDev["pool"] == "" {
			if pool := d.pickStoragePool(profile); pool != "" {
				rootDev["pool"] = pool
			}
		}
		devices = api.DevicesMap{
			"root": rootDev,
		}
	}

	return api.InstancesPost{
		Name:   spec.Name,
		Type:   instType,
		Source: source,
		InstancePut: api.InstancePut{
			Profiles: profiles,
			Config:   cfg,
			Devices:  devices,
		},
	}, nil
}

const bytesPerGiB int64 = 1024 * 1024 * 1024

// inspectSourceRootDisk inspects a snapshot (or template instance) and its profiles
// to determine the effective root block volume size and storage pool.
func (d *Driver) inspectSourceRootDisk(sourceSnapshot, fallbackProfile string) (size, pool string) {
	instName, snapName, hasSnap := strings.Cut(strings.TrimSpace(sourceSnapshot), "/")
	if instName == "" {
		return "", ""
	}

	var profiles []string
	fillFromDevices := func(devs api.DevicesMap) {
		s, p := extractRootDiskAttrs(devs)
		if size == "" && s != "" {
			size = s
		}
		if pool == "" && p != "" {
			pool = p
		}
	}

	if hasSnap && snapName != "" {
		if snap, _, err := d.client.GetInstanceSnapshot(instName, snapName); err == nil && snap != nil {
			fillFromDevices(snap.ExpandedDevices)
			fillFromDevices(snap.Devices)
			if len(snap.Profiles) > 0 {
				profiles = snap.Profiles
			}
		}
	}

	if size == "" || pool == "" {
		if inst, _, err := d.client.GetInstance(instName); err == nil && inst != nil {
			fillFromDevices(inst.ExpandedDevices)
			fillFromDevices(inst.Devices)
			if len(profiles) == 0 && len(inst.Profiles) > 0 {
				profiles = inst.Profiles
			}
		}
	}

	checked := make(map[string]struct{}, len(profiles)+1)
	if size == "" || pool == "" {
		// In Incus, later profiles override earlier ones.
		for i := len(profiles) - 1; i >= 0; i-- {
			profName := strings.TrimSpace(profiles[i])
			if profName == "" {
				continue
			}
			checked[profName] = struct{}{}
			if prof, _, err := d.client.GetProfile(profName); err == nil && prof != nil {
				fillFromDevices(prof.Devices)
				if size != "" && pool != "" {
					break
				}
			}
		}
	}

	if (size == "" || pool == "") && fallbackProfile != "" {
		if _, seen := checked[fallbackProfile]; !seen {
			if prof, _, err := d.client.GetProfile(fallbackProfile); err == nil && prof != nil {
				fillFromDevices(prof.Devices)
			}
		}
	}

	return size, pool
}

func extractRootDiskAttrs(devs api.DevicesMap) (size, pool string) {
	if len(devs) == 0 {
		return "", ""
	}
	if root, ok := devs["root"]; ok {
		return strings.TrimSpace(root["size"]), strings.TrimSpace(root["pool"])
	}
	for _, dev := range devs {
		if dev["type"] == "disk" && dev["path"] == "/" {
			return strings.TrimSpace(dev["size"]), strings.TrimSpace(dev["pool"])
		}
	}
	return "", ""
}

// resolveSnapshotRootDiskSize returns the root disk "size" device value for a
// snapshot clone. Incus block volumes can be grown on copy, never shrunk.
func resolveSnapshotRootDiskSize(requestedDiskGB int, sourceSize string) string {
	cleanSource := strings.Join(strings.Fields(strings.TrimSpace(sourceSize)), "")
	sourceBytes, err := parseDiskSizeBytes(cleanSource)
	if err != nil || sourceBytes <= 0 {
		if requestedDiskGB > 0 {
			return fmt.Sprintf("%dGiB", requestedDiskGB)
		}
		return ""
	}

	if requestedDiskGB <= 0 {
		return cleanSource
	}

	requestedBytes := int64(requestedDiskGB) * bytesPerGiB
	if requestedBytes > sourceBytes {
		return fmt.Sprintf("%dGiB", requestedDiskGB)
	}
	return cleanSource
}

// parseDiskSizeBytes parses an Incus disk size string (e.g. "30GiB", "30GB",
// "30720MiB", "30000MB", "1TiB") into bytes.
func parseDiskSizeBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty disk size")
	}

	i := 0
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
		i++
	}
	numStr := strings.TrimSpace(s[:i])
	unit := strings.ToUpper(strings.TrimSpace(s[i:]))
	if numStr == "" {
		return 0, fmt.Errorf("invalid disk size %q", raw)
	}

	var mult float64
	switch unit {
	case "", "B":
		mult = 1
	case "KIB":
		mult = 1024
	case "KB":
		mult = 1000
	case "MIB":
		mult = 1024 * 1024
	case "MB":
		mult = 1000 * 1000
	case "GIB":
		mult = 1024 * 1024 * 1024
	case "GB":
		mult = 1000 * 1000 * 1000
	case "TIB":
		mult = 1024 * 1024 * 1024 * 1024
	case "TB":
		mult = 1000 * 1000 * 1000 * 1000
	default:
		return 0, fmt.Errorf("unsupported disk size unit in %q", raw)
	}

	if !strings.Contains(numStr, ".") {
		v, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("invalid disk size %q", raw)
		}
		m := int64(mult)
		if v > (1<<62)/m {
			return 0, fmt.Errorf("disk size overflow in %q", raw)
		}
		return v * m, nil
	}

	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("invalid disk size %q", raw)
	}
	return int64(f * mult), nil
}

func (d *Driver) CreateSnapshot(ctx context.Context, ref sandbox.InstanceRef, snapshotName string) (sandbox.SnapshotRef, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.SnapshotRef{}, err
	}
	instanceName := refName(ref)
	snapshotName = strings.TrimSpace(snapshotName)
	if instanceName == "" || snapshotName == "" {
		return sandbox.SnapshotRef{}, errors.New("incus create snapshot: instance ref and snapshotName are required")
	}
	op, err := d.client.CreateInstanceSnapshot(instanceName, api.InstanceSnapshotsPost{
		Name:     snapshotName,
		Stateful: false,
	})
	if err != nil {
		return sandbox.SnapshotRef{}, fmt.Errorf("incus create snapshot %s/%s: %w", instanceName, snapshotName, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		return sandbox.SnapshotRef{}, fmt.Errorf("incus wait create snapshot %s/%s: %w", instanceName, snapshotName, err)
	}
	var sizeBytes int64
	if snap, _, err := d.client.GetInstanceSnapshot(instanceName, snapshotName); err == nil && snap != nil {
		sizeBytes = snap.Size
	}
	return sandbox.SnapshotRef{
		Ref:       instanceName + "/" + snapshotName,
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
		return fmt.Errorf("incus delete snapshot: invalid snapshot ref %q (expected instance/snapshot)", snapshotRef)
	}
	op, err := d.client.DeleteInstanceSnapshot(instanceName, snapshotName)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}
		return fmt.Errorf("incus delete snapshot %s/%s: %w", instanceName, snapshotName, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}
		return fmt.Errorf("incus wait delete snapshot %s/%s: %w", instanceName, snapshotName, err)
	}
	return nil
}

func (d *Driver) Start(ctx context.Context, ref sandbox.InstanceRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := refName(ref)
	op, err := d.client.UpdateInstanceState(name, api.InstanceStatePut{
		Action:  "start",
		Timeout: 60,
	}, "")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already running") {
			return nil
		}
		return fmt.Errorf("incus start %q: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already running") {
			return nil
		}
		return fmt.Errorf("incus wait start %q: %w", name, err)
	}
	return nil
}

func (d *Driver) Stop(ctx context.Context, ref sandbox.InstanceRef, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := refName(ref)
	op, err := d.client.UpdateInstanceState(name, api.InstanceStatePut{
		Action:  "stop",
		Timeout: 30,
		Force:   force,
	}, "")
	if err != nil {
		if isAlreadyStoppedOrNotFound(err) {
			return nil
		}
		return fmt.Errorf("incus stop %q: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		if isAlreadyStoppedOrNotFound(err) {
			return nil
		}
		return fmt.Errorf("incus wait stop %q: %w", name, err)
	}
	return nil
}

func (d *Driver) Hibernate(ctx context.Context, ref sandbox.InstanceRef) error {
	if err := d.Stop(ctx, ref, false); err != nil {
		if fErr := d.Stop(ctx, ref, true); fErr != nil {
			return fmt.Errorf("incus hibernate %q: %w", refName(ref), fErr)
		}
	}
	return nil
}

func (d *Driver) Resume(ctx context.Context, ref sandbox.InstanceRef) error {
	if err := d.Start(ctx, ref); err != nil {
		return fmt.Errorf("incus resume start %q: %w", refName(ref), err)
	}
	if err := d.WaitReady(ctx, ref, 90*time.Second); err != nil {
		return fmt.Errorf("incus resume wait ready %q: %w", refName(ref), err)
	}
	return nil
}

func (d *Driver) Delete(ctx context.Context, ref sandbox.InstanceRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := refName(ref)

	// Best-effort force stop if currently running.
	if state, _, err := d.client.GetInstanceState(name); err == nil && state != nil {
		if !strings.EqualFold(state.Status, "Stopped") {
			_ = d.Stop(ctx, ref, true)
		}
	} else if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}

	op, err := d.client.DeleteInstance(name)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}
		return fmt.Errorf("incus delete %q: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}
		return fmt.Errorf("incus wait delete %q: %w", name, err)
	}
	return nil
}

func (d *Driver) Inspect(ctx context.Context, ref sandbox.InstanceRef) (sandbox.InstanceStatus, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.InstanceStatus{}, err
	}
	name := refName(ref)
	if name == "" {
		return sandbox.InstanceStatus{Ref: ref, State: "missing"}, nil
	}
	inst, _, err := d.client.GetInstance(name)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			return sandbox.InstanceStatus{Ref: ref, State: "missing"}, nil
		}
		return sandbox.InstanceStatus{}, fmt.Errorf("incus inspect %q: %w", name, err)
	}
	return instanceToStatus(*inst), nil
}

func (d *Driver) WaitReady(ctx context.Context, ref sandbox.InstanceRef, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	name := refName(ref)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		if err := d.probeReady(waitCtx, name); err == nil {
			return nil
		} else {
			lastErr = err
		}

		select {
		case <-waitCtx.Done():
			if lastErr != nil {
				return fmt.Errorf("instance %q not ready before timeout: %w (last error: %v)", name, waitCtx.Err(), lastErr)
			}
			return fmt.Errorf("instance %q not ready before timeout: %w", name, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (d *Driver) probeReady(ctx context.Context, name string) error {
	dataDone := make(chan bool)
	op, err := d.client.ExecInstance(name, api.InstanceExecPost{
		Command:     []string{"true"},
		Interactive: false,
		WaitForWS:   true,
	}, &incusclient.InstanceExecArgs{
		Stdout:   io.Discard,
		Stderr:   io.Discard,
		DataDone: dataDone,
	})
	if err != nil {
		return err
	}
	if err := op.WaitContext(ctx); err != nil {
		return err
	}
	select {
	case <-dataDone:
	case <-ctx.Done():
		return ctx.Err()
	}

	opAPI := op.Get()
	if ret, ok := opAPI.Metadata["return"]; ok {
		if code, ok := ret.(float64); ok && int(code) != 0 {
			return fmt.Errorf("exec true exited with status %d", int(code))
		}
	}
	return nil
}

func (d *Driver) OpenBridge(ctx context.Context, ref sandbox.InstanceRef) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := refName(ref)

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	dataDone := make(chan bool)

	op, err := d.client.ExecInstance(name, api.InstanceExecPost{
		Command:     []string{vmAgentBinPath, "bridge"},
		Interactive: false,
		WaitForWS:   true,
	}, &incusclient.InstanceExecArgs{
		Stdin:    stdinR,
		Stdout:   stdoutW,
		Stderr:   io.Discard,
		DataDone: dataDone,
	})
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("incus open bridge %q: %w", name, err)
	}

	b := &execBridge{
		stdinR:  stdinR,
		stdinW:  stdinW,
		stdoutR: stdoutR,
		stdoutW: stdoutW,
		op:      op,
	}

	go func() {
		<-dataDone
		_ = stdoutW.Close()
		_ = stdinR.Close()
		_ = op.Wait()
	}()

	return b, nil
}

func (d *Driver) ListManaged(ctx context.Context) ([]sandbox.InstanceStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	instances, err := d.client.GetInstances(api.InstanceTypeAny)
	if err != nil {
		return nil, fmt.Errorf("incus list instances: %w", err)
	}
	statuses := make([]sandbox.InstanceStatus, 0, len(instances))
	for _, inst := range instances {
		if isManaged(inst.Name, inst.Config) {
			statuses = append(statuses, instanceToStatus(inst))
		}
	}
	sort.Slice(statuses, func(i, j int) bool {
		return statuses[i].Ref.Name < statuses[j].Ref.Name
	})
	return statuses, nil
}

// CheckBaseImage implements sandbox.ImageManager using the native Incus SDK
// (no CLI subprocesses required when connected to Incus).
func (d *Driver) CheckBaseImage(ctx context.Context, alias string) (bool, string, error) {
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return false, "", errors.New("image alias is required")
	}

	if d.client != nil {
		entry, _, err := d.client.GetImageAlias(alias)
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) || strings.Contains(strings.ToLower(err.Error()), "not found") {
				return false, "", nil
			}
			return false, "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Fingerprint: %s\n", entry.Target)
		if img, _, imgErr := d.client.GetImage(entry.Target); imgErr == nil && img != nil {
			if len(img.Properties) > 0 {
				b.WriteString("Properties:\n")
				keys := make([]string, 0, len(img.Properties))
				for k := range img.Properties {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					fmt.Fprintf(&b, "  %s: %s\n", k, img.Properties[k])
				}
			}
		}
		return true, b.String(), nil
	}

	out, err := exec.CommandContext(ctx, d.effectiveIncusBin(), "image", "info", alias).CombinedOutput()
	if err != nil {
		return false, "", nil
	}
	return true, string(out), nil
}

// ImportBaseImage implements sandbox.ImageManager by importing a unified base
// VM image archive (.tar.zst) into Incus under the specified alias.
func (d *Driver) ImportBaseImage(ctx context.Context, tarPath, alias string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tarPath = strings.TrimSpace(tarPath)
	alias = strings.TrimSpace(alias)
	if tarPath == "" || alias == "" {
		return errors.New("incus import base image: tarPath and alias are required")
	}

	bin := d.effectiveIncusBin()
	// Best-effort remove existing alias before importing updated base image.
	_ = exec.CommandContext(ctx, bin, "image", "alias", "delete", alias).Run()

	out, err := exec.CommandContext(ctx, bin, "image", "import", tarPath, "--alias", alias).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(detail) > 300 {
			detail = detail[len(detail)-300:]
		}
		if detail != "" {
			return fmt.Errorf("incus image import failed: %w (%s)", err, detail)
		}
		return fmt.Errorf("incus image import failed: %w", err)
	}
	return nil
}

func (d *Driver) pickStoragePool(profile string) string {
	if profile != "" {
		if prof, _, err := d.client.GetProfile(profile); err == nil && prof != nil {
			if pool := prof.Devices["root"]["pool"]; pool != "" {
				return pool
			}
		}
	}
	pools, err := d.client.GetStoragePoolNames()
	if err != nil || len(pools) == 0 {
		return ""
	}
	for _, preferred := range []string{"litchi-pool", "default"} {
		for _, p := range pools {
			if p == preferred {
				return p
			}
		}
	}
	return pools[0]
}

func refName(ref sandbox.InstanceRef) string {
	if s := strings.TrimSpace(ref.ID); s != "" {
		return s
	}
	return strings.TrimSpace(ref.Name)
}

func instanceToStatus(inst api.Instance) sandbox.InstanceStatus {
	state := "stopped"
	switch strings.ToLower(strings.TrimSpace(inst.Status)) {
	case "running":
		state = "running"
	case "frozen":
		state = "suspended"
	case "stopped":
		state = "stopped"
	}
	envID := ""
	if inst.Config != nil {
		envID = strings.TrimSpace(inst.Config[envIDConfigKey])
	}
	return sandbox.InstanceStatus{
		Ref: sandbox.InstanceRef{
			ID:   inst.Name,
			Name: inst.Name,
		},
		State: state,
		EnvID: envID,
	}
}

func isManaged(name string, cfg api.ConfigMap) bool {
	if strings.HasPrefix(name, managedPrefix) {
		return true
	}
	return cfg != nil && cfg[managedConfigKey] == "true"
}

func isAlreadyStoppedOrNotFound(err error) bool {
	if err == nil {
		return false
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already stopped") || strings.Contains(msg, "not found")
}

type execBridge struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	op      incusclient.Operation
	once    sync.Once
}

func (b *execBridge) Read(p []byte) (int, error) {
	return b.stdoutR.Read(p)
}

func (b *execBridge) Write(p []byte) (int, error) {
	return b.stdinW.Write(p)
}

func (b *execBridge) Close() error {
	b.once.Do(func() {
		_ = b.stdinW.Close()
		_ = b.stdoutR.Close()
		_ = b.stdinR.Close()
		_ = b.stdoutW.Close()
		if b.op != nil {
			_ = b.op.Cancel()
		}
	})
	return nil
}
