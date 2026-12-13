package blueprint

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const DefaultServiceReadyTimeout = 90 * time.Second

type Blueprint struct {
	Version  int           `yaml:"version"`
	Name     string        `yaml:"name"`
	Runtime  RuntimeSpec   `yaml:"runtime"`
	Build    BuildSpec     `yaml:"build"`
	Start    StartSpec     `yaml:"start"`
	Resume   ResumeSpec    `yaml:"resume"`
	Services []ServiceSpec `yaml:"services"`
	Verify   VerifySpec    `yaml:"verify"`
	Agent    AgentSpec     `yaml:"agent"`
}

type RuntimeSpec struct {
	Type     string   `yaml:"type"` // "vm" | "container"
	VCPU     int      `yaml:"vcpu"`
	Memory   string   `yaml:"memory"` // e.g. "4GiB" or "4096MiB"
	Disk     string   `yaml:"disk"`   // e.g. "25GiB"
	NodeTags []string `yaml:"node_tags"`
	Timeout  string   `yaml:"timeout"` // e.g. "60m"
}

type BuildSpec struct {
	Packages []string `yaml:"packages"`
	Commands []string `yaml:"commands"`
}

type StartSpec struct {
	Commands []string `yaml:"commands"`
}

type ResumeSpec struct {
	Commands []string `yaml:"commands"`
}

type ServiceSpec struct {
	Name         string `yaml:"name"`
	Command      string `yaml:"command"`
	Port         int    `yaml:"port"`
	Preview      bool   `yaml:"preview"`
	ReadyURL     string `yaml:"ready_url"`
	ReadyTimeout string `yaml:"ready_timeout"`
}

func (s ServiceSpec) ReadyTimeoutDuration() time.Duration {
	raw := strings.TrimSpace(s.ReadyTimeout)
	if raw == "" {
		return DefaultServiceReadyTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultServiceReadyTimeout
	}
	return d
}

type VerifySpec struct {
	Commands []string `yaml:"commands"`
}

type AgentSpec struct {
	DefaultCLI   string  `yaml:"default_cli"`
	Browser      *bool   `yaml:"browser"`
	MaxBudgetUSD float64 `yaml:"max_budget_usd"`
	Instructions string  `yaml:"instructions"`
}

func Default() Blueprint {
	browser := true
	return Blueprint{
		Version: 1,
		Runtime: RuntimeSpec{
			Type:    "vm",
			VCPU:    2,
			Memory:  "4GiB",
			Disk:    "25GiB",
			Timeout: "60m",
		},
		Agent: AgentSpec{
			DefaultCLI: "claude-code",
			Browser:    &browser,
		},
	}
}

func Parse(data []byte) (Blueprint, error) {
	bp := Default()
	if len(strings.TrimSpace(string(data))) == 0 {
		return bp, nil
	}
	if err := yaml.Unmarshal(data, &bp); err != nil {
		return Blueprint{}, fmt.Errorf("parse litchi.yaml: %w", err)
	}
	if bp.Version == 0 {
		bp.Version = 1
	}
	if bp.Runtime.Type == "" {
		bp.Runtime.Type = "vm"
	}
	if bp.Runtime.VCPU <= 0 {
		bp.Runtime.VCPU = 2
	}
	if bp.Runtime.Memory == "" {
		bp.Runtime.Memory = "4GiB"
	}
	if bp.Runtime.Disk == "" {
		bp.Runtime.Disk = "25GiB"
	}
	if bp.Runtime.Timeout == "" {
		bp.Runtime.Timeout = "60m"
	}
	bp.Agent.DefaultCLI = normalizeDefaultCLI(bp.Agent.DefaultCLI)
	if bp.Agent.Browser == nil {
		t := true
		bp.Agent.Browser = &t
	}
	for i := range bp.Services {
		if strings.TrimSpace(bp.Services[i].ReadyTimeout) == "" {
			bp.Services[i].ReadyTimeout = "90s"
		}
	}
	if err := bp.Validate(); err != nil {
		return Blueprint{}, err
	}
	return bp, nil
}

func normalizeDefaultCLI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "claude-code"
	}
	switch strings.ToLower(s) {
	case "agy", "antigravity":
		return "antigravity"
	default:
		return s
	}
}

func (b Blueprint) Validate() error {
	if b.Runtime.Type != "vm" && b.Runtime.Type != "container" {
		return fmt.Errorf("invalid runtime.type %q (expected vm or container)", b.Runtime.Type)
	}
	if _, err := ParseMemoryMB(b.Runtime.Memory); err != nil {
		return fmt.Errorf("invalid runtime.memory: %w", err)
	}
	if _, err := ParseDiskGB(b.Runtime.Disk); err != nil {
		return fmt.Errorf("invalid runtime.disk: %w", err)
	}
	if _, err := time.ParseDuration(b.Runtime.Timeout); err != nil {
		return fmt.Errorf("invalid runtime.timeout: %w", err)
	}
	for _, svc := range b.Services {
		if strings.TrimSpace(svc.Command) == "" {
			return fmt.Errorf("service %q missing command", svc.Name)
		}
		if svc.Port < 0 || svc.Port > 65535 {
			return fmt.Errorf("service %q invalid port %d", svc.Name, svc.Port)
		}
		if readyURL := strings.TrimSpace(svc.ReadyURL); readyURL != "" {
			u, err := url.Parse(readyURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("service %q invalid ready_url %q (expected http or https URL)", svc.Name, svc.ReadyURL)
			}
		}
		if rawTimeout := strings.TrimSpace(svc.ReadyTimeout); rawTimeout != "" {
			d, err := time.ParseDuration(rawTimeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("service %q invalid ready_timeout %q (expected positive duration)", svc.Name, svc.ReadyTimeout)
			}
		}
	}
	return nil
}

func (b Blueprint) MemoryMB() int {
	v, err := ParseMemoryMB(b.Runtime.Memory)
	if err != nil {
		return 4096
	}
	return v
}

func (b Blueprint) DiskGB() int {
	v, err := ParseDiskGB(b.Runtime.Disk)
	if err != nil {
		return 25
	}
	return v
}

func (b Blueprint) TimeoutDuration() time.Duration {
	d, err := time.ParseDuration(b.Runtime.Timeout)
	if err != nil {
		return 60 * time.Minute
	}
	return d
}

func ParseMemoryMB(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	switch {
	case strings.HasSuffix(s, "GIB"), strings.HasSuffix(s, "GB"):
		num := strings.TrimSuffix(strings.TrimSuffix(s, "GIB"), "GB")
		v, err := strconv.Atoi(strings.TrimSpace(num))
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("bad size %q", raw)
		}
		return v * 1024, nil
	case strings.HasSuffix(s, "MIB"), strings.HasSuffix(s, "MB"):
		num := strings.TrimSuffix(strings.TrimSuffix(s, "MIB"), "MB")
		v, err := strconv.Atoi(strings.TrimSpace(num))
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("bad size %q", raw)
		}
		return v, nil
	default:
		return 0, fmt.Errorf("unsupported memory unit in %q (use GiB or MiB)", raw)
	}
}

func ParseDiskGB(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if strings.HasSuffix(s, "GIB") || strings.HasSuffix(s, "GB") {
		num := strings.TrimSuffix(strings.TrimSuffix(s, "GIB"), "GB")
		v, err := strconv.Atoi(strings.TrimSpace(num))
		if err != nil || v <= 0 {
			return 0, fmt.Errorf("bad disk size %q", raw)
		}
		return v, nil
	}
	return 0, fmt.Errorf("unsupported disk unit in %q (use GiB or GB)", raw)
}
