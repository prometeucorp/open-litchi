package node

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/prometeucorp/open-litchi/internal/version"
)

// CollectHostCapabilities gathers host OS/CPU/RAM/disk metrics and merges
// driver-reported capabilities (provider, kind, elasticity, snapshot/hibernate
// support, supported runtime types, and live resource figures).
func CollectHostCapabilities(ctx context.Context, driver sandbox.Driver, activeEnvs int, managed []string) protocol.NodeCapabilities {
	totalMB, freeMB := hostMemoryMB(ctx)
	diskFreeGB := hostDiskFreeGB("/")

	caps := protocol.NodeCapabilities{
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		Version:            version.Version,
		CPUCores:           runtime.NumCPU(),
		MemoryTotalMB:      totalMB,
		MemoryFreeMB:       freeMB,
		DiskFreeGB:         diskFreeGB,
		SupportedTypes:     []string{string(sandbox.RuntimeVM), string(sandbox.RuntimeContainer)},
		ActiveEnvironments: activeEnvs,
		ManagedInstances:   managed,
	}

	if driver != nil {
		caps.Driver = driver.Name()
		drvCaps := driver.Capabilities()
		if drvCaps.Provider != "" {
			caps.Provider = drvCaps.Provider
		} else {
			caps.Provider = driver.Name()
		}
		if drvCaps.ProviderKind != "" {
			caps.ProviderKind = drvCaps.ProviderKind
		} else {
			caps.ProviderKind = "self_hosted"
		}
		caps.ElasticCapacity = drvCaps.ElasticCapacity
		caps.SupportsSnapshots = drvCaps.SupportsSnapshots
		caps.SupportsHibernate = drvCaps.SupportsHibernate
		if len(drvCaps.Regions) > 0 {
			caps.Regions = append([]string(nil), drvCaps.Regions...)
			if caps.Region == "" {
				caps.Region = drvCaps.Regions[0]
			}
		}
		if len(drvCaps.SupportedTypes) > 0 {
			types := make([]string, 0, len(drvCaps.SupportedTypes))
			for _, rt := range drvCaps.SupportedTypes {
				types = append(types, string(rt))
			}
			caps.SupportedTypes = types
		}

		infoCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		driverCaps, err := driver.HostInfo(infoCtx)
		cancel()
		if err == nil && driverCaps != nil {
			if driverCaps.Driver != "" {
				caps.Driver = driverCaps.Driver
			}
			if driverCaps.Provider != "" {
				caps.Provider = driverCaps.Provider
			}
			if driverCaps.ProviderKind != "" {
				caps.ProviderKind = driverCaps.ProviderKind
			}
			if driverCaps.Region != "" {
				caps.Region = driverCaps.Region
			}
			if len(driverCaps.Regions) > 0 {
				caps.Regions = append([]string(nil), driverCaps.Regions...)
			}
			if driverCaps.ElasticCapacity {
				caps.ElasticCapacity = true
			}
			if driverCaps.OS != "" {
				caps.OS = driverCaps.OS
			}
			if driverCaps.Arch != "" {
				caps.Arch = normalizeArch(driverCaps.Arch)
			}
			if driverCaps.CPUCores > 0 {
				caps.CPUCores = driverCaps.CPUCores
			}
			if driverCaps.MemoryTotalMB > 0 {
				caps.MemoryTotalMB = driverCaps.MemoryTotalMB
			}
			if driverCaps.MemoryFreeMB > 0 {
				caps.MemoryFreeMB = driverCaps.MemoryFreeMB
			}
			if driverCaps.DiskFreeGB > 0 {
				caps.DiskFreeGB = driverCaps.DiskFreeGB
			}
			if len(driverCaps.SupportedTypes) > 0 {
				caps.SupportedTypes = append([]string(nil), driverCaps.SupportedTypes...)
			}
		}
	}

	caps.ActiveEnvironments = activeEnvs
	if managed != nil {
		caps.ManagedInstances = append([]string(nil), managed...)
	}
	return caps
}

func normalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "":
		return runtime.GOARCH
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

func hostDiskFreeGB(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0
	}
	availBytes := uint64(st.Bavail) * uint64(st.Bsize)
	return int64(availBytes / (1024 * 1024 * 1024))
}

func hostMemoryMB(ctx context.Context) (totalMB, freeMB int64) {
	if t, f, ok := parseProcMeminfo("/proc/meminfo"); ok {
		return t, f
	}
	if runtime.GOOS == "darwin" {
		if t, f, ok := darwinMemoryMB(ctx); ok {
			return t, f
		}
	}
	return 0, 0
}

func parseProcMeminfo(path string) (totalMB, freeMB int64, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()

	var memTotalKB, memAvailKB, memFreeKB, buffersKB, cachedKB int64
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			memTotalKB = val
		case "MemAvailable:":
			memAvailKB = val
		case "MemFree:":
			memFreeKB = val
		case "Buffers:":
			buffersKB = val
		case "Cached:":
			cachedKB = val
		}
	}
	if memTotalKB <= 0 {
		return 0, 0, false
	}
	availKB := memAvailKB
	if availKB <= 0 {
		availKB = memFreeKB + buffersKB + cachedKB
	}
	return memTotalKB / 1024, availKB / 1024, true
}

func darwinMemoryMB(ctx context.Context) (totalMB, freeMB int64, ok bool) {
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(cmdCtx, "sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, 0, false
	}
	totalBytes, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || totalBytes <= 0 {
		return 0, 0, false
	}
	totalMB = totalBytes / (1024 * 1024)

	vmOut, err := exec.CommandContext(cmdCtx, "vm_stat").Output()
	if err == nil {
		if f := parseDarwinVMStatFreeMB(string(vmOut)); f > 0 {
			return totalMB, f, true
		}
	}
	return totalMB, totalMB / 2, true
}

func parseDarwinVMStatFreeMB(raw string) int64 {
	var pageSize int64 = 4096
	var freePages, inactivePages, speculativePages int64

	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.Contains(line, "page size of") {
			fields := strings.Fields(line)
			for i, tok := range fields {
				if tok == "of" && i+1 < len(fields) {
					if ps, err := strconv.ParseInt(fields[i+1], 10, 64); err == nil && ps > 0 {
						pageSize = ps
					}
				}
			}
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		valStr := strings.TrimRight(strings.TrimSpace(parts[1]), ".")
		val, err := strconv.ParseInt(valStr, 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "Pages free":
			freePages = val
		case "Pages inactive":
			inactivePages = val
		case "Pages speculative":
			speculativePages = val
		}
	}
	availBytes := (freePages + inactivePages + speculativePages) * pageSize
	if availBytes <= 0 {
		return 0
	}
	return availBytes / (1024 * 1024)
}
