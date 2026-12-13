package blueprint

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultServiceReadyTimeout = 90 * time.Second
	DefaultRuntimeTimeout      = 60 * time.Minute
	DefaultWorkspaceRoot       = "/workspace"

	OrcaRootPrimary   = "primary"
	OrcaRootWorkspace = "workspace"
)

// Blueprint defines the Layer 1 Environment Hub specification parsed from litchi.yaml (v1 or v2).
// Layer 2 autonomous settings live in the opaque AgentRaw node and are decoded exclusively by
// internal/autonomous/blueprint so Layer 1 retains zero L2 types or defaults.
type Blueprint struct {
	Version   int           `yaml:"version" json:"version"`
	Name      string        `yaml:"name,omitempty" json:"name,omitempty"`
	Runtime   RuntimeSpec   `yaml:"runtime,omitempty" json:"runtime"`
	Workspace WorkspaceSpec `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Repos     []RepoSpec    `yaml:"repos,omitempty" json:"repos,omitempty"`
	Build     BuildSpec     `yaml:"build,omitempty" json:"build,omitempty"`
	Start     StartSpec     `yaml:"start,omitempty" json:"start,omitempty"`
	Resume    ResumeSpec    `yaml:"resume,omitempty" json:"resume,omitempty"`
	Services  []ServiceSpec `yaml:"services,omitempty" json:"services,omitempty"`
	Verify    VerifySpec    `yaml:"verify,omitempty" json:"verify,omitempty"`
	AgentRaw  yaml.Node     `yaml:"agent,omitempty" json:"-"`
}

type RuntimeSpec struct {
	Type        string   `yaml:"type" json:"type"`                                     // "vm" | "container" | "microvm"
	VCPU        int      `yaml:"vcpu" json:"vcpu"`
	Memory      string   `yaml:"memory" json:"memory"`                                 // e.g. "4GiB" or "4096MiB"
	Disk        string   `yaml:"disk" json:"disk"`                                     // e.g. "25GiB"
	NodeTags    []string `yaml:"node_tags,omitempty" json:"node_tags,omitempty"`
	Timeout     string   `yaml:"timeout,omitempty" json:"timeout,omitempty"`           // e.g. "60m"
	IdleTimeout string   `yaml:"idle_timeout,omitempty" json:"idle_timeout,omitempty"` // e.g. "30m"
}

type WorkspaceSpec struct {
	Root     string        `yaml:"root,omitempty" json:"root,omitempty"`           // default "/workspace"
	OrcaRoot string        `yaml:"orca_root,omitempty" json:"orca_root,omitempty"` // "primary" | "workspace"
	EnvFiles []EnvFileSpec `yaml:"env_files,omitempty" json:"env_files,omitempty"`
}

type EnvFileSpec struct {
	Path string   `yaml:"path" json:"path"` // relative to /workspace (e.g. "api/.env.local")
	Keys []string `yaml:"keys" json:"keys"` // Vault/runtime env keys materialized into tmpfs
}

// RepoSpec declares a repository cloned into /workspace/<path> in a v2 blueprint.
// Canonical YAML branch key is `branch` (with `default_branch` accepted as a parse alias);
// JSON serializes `default_branch` to align 1:1 with REST/DB ProjectRepo.
type RepoSpec struct {
	Name            string   `yaml:"name" json:"name"`
	URL             string   `yaml:"url" json:"url"`
	Branch          string   `yaml:"branch,omitempty" json:"default_branch,omitempty"`
	Ref             string   `yaml:"ref,omitempty" json:"ref,omitempty"`
	Path            string   `yaml:"path,omitempty" json:"path,omitempty"`
	Primary         bool     `yaml:"primary,omitempty" json:"primary,omitempty"`
	Depth           int      `yaml:"depth,omitempty" json:"depth,omitempty"`
	ProtectBranches []string `yaml:"protect_branches,omitempty" json:"protect_branches,omitempty"`
}

func (r *RepoSpec) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		Name            string   `yaml:"name"`
		URL             string   `yaml:"url"`
		Branch          string   `yaml:"branch"`
		DefaultBranch   string   `yaml:"default_branch"`
		Ref             string   `yaml:"ref"`
		Path            string   `yaml:"path"`
		Primary         bool     `yaml:"primary"`
		Depth           int      `yaml:"depth"`
		ProtectBranches []string `yaml:"protect_branches"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	branch := strings.TrimSpace(raw.Branch)
	defBranch := strings.TrimSpace(raw.DefaultBranch)
	if branch != "" && defBranch != "" && branch != defBranch {
		return fmt.Errorf("repo %q specifies conflicting branch %q and default_branch %q", raw.Name, branch, defBranch)
	}
	if branch == "" {
		branch = defBranch
	}
	*r = RepoSpec{
		Name:            strings.TrimSpace(raw.Name),
		URL:             strings.TrimSpace(raw.URL),
		Branch:          branch,
		Ref:             strings.TrimSpace(raw.Ref),
		Path:            strings.TrimSpace(raw.Path),
		Primary:         raw.Primary,
		Depth:           raw.Depth,
		ProtectBranches: raw.ProtectBranches,
	}
	return nil
}

// EffectivePath returns the repository checkout path relative to /workspace.
func (r RepoSpec) EffectivePath() string {
	if p := strings.TrimSpace(r.Path); p != "" {
		return p
	}
	return strings.TrimSpace(r.Name)
}

// EffectiveBranch returns the configured default branch or "main" when omitted.
func (r RepoSpec) EffectiveBranch() string {
	if b := strings.TrimSpace(r.Branch); b != "" {
		return b
	}
	return "main"
}

// CommandStep represents a shell command executed either at /workspace (v1 string form)
// or inside a relative workdir under /workspace (v2 mapping form `{cmd, workdir}`).
type CommandStep struct {
	Cmd     string `yaml:"cmd" json:"cmd"`
	Workdir string `yaml:"workdir,omitempty" json:"workdir,omitempty"`
}

func (c CommandStep) String() string {
	return c.Cmd
}

func (c *CommandStep) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		*c = CommandStep{Cmd: s}
		return nil
	case yaml.MappingNode:
		var raw struct {
			Cmd     string `yaml:"cmd"`
			Command string `yaml:"command"`
			Workdir string `yaml:"workdir"`
			Cwd     string `yaml:"cwd"`
		}
		if err := value.Decode(&raw); err != nil {
			return err
		}
		cmd := strings.TrimSpace(raw.Cmd)
		cmdAlias := strings.TrimSpace(raw.Command)
		if cmd != "" && cmdAlias != "" && cmd != cmdAlias {
			return fmt.Errorf("command step specifies conflicting cmd %q and command %q", cmd, cmdAlias)
		}
		if cmd == "" {
			cmd = cmdAlias
		}
		workdir := strings.TrimSpace(raw.Workdir)
		cwd := strings.TrimSpace(raw.Cwd)
		if workdir != "" && cwd != "" && workdir != cwd {
			return fmt.Errorf("command step %q specifies conflicting workdir %q and cwd %q", cmd, workdir, cwd)
		}
		if workdir == "" {
			workdir = cwd
		}
		*c = CommandStep{
			Cmd:     cmd,
			Workdir: workdir,
		}
		return nil
	default:
		return fmt.Errorf("command step must be a string or {cmd, workdir} object")
	}
}

func (c CommandStep) MarshalYAML() (any, error) {
	if strings.TrimSpace(c.Workdir) == "" {
		return c.Cmd, nil
	}
	type plain CommandStep
	return plain(c), nil
}

type BuildSpec struct {
	Packages []string      `yaml:"packages,omitempty" json:"packages,omitempty"`
	Commands []CommandStep `yaml:"commands,omitempty" json:"commands,omitempty"`
}

type StartSpec struct {
	Commands []CommandStep `yaml:"commands,omitempty" json:"commands,omitempty"`
}

type ResumeSpec struct {
	Commands []CommandStep `yaml:"commands,omitempty" json:"commands,omitempty"`
}

type ServiceSpec struct {
	Name         string            `yaml:"name" json:"name"`
	Workdir      string            `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Command      string            `yaml:"command" json:"command"`
	Port         int               `yaml:"port,omitempty" json:"port,omitempty"`
	Preview      bool              `yaml:"preview,omitempty" json:"preview,omitempty"`
	PreserveHost bool              `yaml:"preserve_host,omitempty" json:"preserve_host,omitempty"`
	ReadyURL     string            `yaml:"ready_url,omitempty" json:"ready_url,omitempty"`
	ReadyTimeout string            `yaml:"ready_timeout,omitempty" json:"ready_timeout,omitempty"`
	Env          map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
}

func (s *ServiceSpec) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		Name         string            `yaml:"name"`
		Workdir      string            `yaml:"workdir"`
		Cwd          string            `yaml:"cwd"`
		Command      string            `yaml:"command"`
		Port         int               `yaml:"port"`
		Preview      bool              `yaml:"preview"`
		PreserveHost bool              `yaml:"preserve_host"`
		ReadyURL     string            `yaml:"ready_url"`
		ReadyTimeout string            `yaml:"ready_timeout"`
		Env          map[string]string `yaml:"env"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	workdir := strings.TrimSpace(raw.Workdir)
	cwd := strings.TrimSpace(raw.Cwd)
	if workdir != "" && cwd != "" && workdir != cwd {
		return fmt.Errorf("service %q specifies conflicting workdir %q and cwd %q", raw.Name, workdir, cwd)
	}
	if workdir == "" {
		workdir = cwd
	}
	*s = ServiceSpec{
		Name:         strings.TrimSpace(raw.Name),
		Workdir:      workdir,
		Command:      raw.Command,
		Port:         raw.Port,
		Preview:      raw.Preview,
		PreserveHost: raw.PreserveHost,
		ReadyURL:     strings.TrimSpace(raw.ReadyURL),
		ReadyTimeout: strings.TrimSpace(raw.ReadyTimeout),
		Env:          raw.Env,
	}
	return nil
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
	Commands []CommandStep `yaml:"commands,omitempty" json:"commands,omitempty"`
}

func Default() Blueprint {
	return Blueprint{
		Version: 1,
		Runtime: RuntimeSpec{
			Type:    "vm",
			VCPU:    2,
			Memory:  "4GiB",
			Disk:    "25GiB",
			Timeout: "60m",
		},
		Workspace: WorkspaceSpec{
			Root:     DefaultWorkspaceRoot,
			OrcaRoot: OrcaRootPrimary,
		},
	}
}

func Parse(data []byte) (Blueprint, error) {
	bp := Default()
	bp.Version = 0 // Distinguish omitted version from explicit version: 1.
	if len(strings.TrimSpace(string(data))) == 0 {
		bp.Version = 1
		return bp, nil
	}
	if err := yaml.Unmarshal(data, &bp); err != nil {
		return Blueprint{}, fmt.Errorf("parse litchi.yaml: %w", err)
	}
	if bp.Version == 0 {
		if len(bp.Repos) > 0 {
			bp.Version = 2
		} else {
			bp.Version = 1
		}
	}
	bp.Runtime.Type = strings.ToLower(strings.TrimSpace(bp.Runtime.Type))
	if bp.Runtime.Type == "" {
		bp.Runtime.Type = "vm"
	}
	if bp.Runtime.VCPU <= 0 {
		bp.Runtime.VCPU = 2
	}
	if strings.TrimSpace(bp.Runtime.Memory) == "" {
		bp.Runtime.Memory = "4GiB"
	}
	if strings.TrimSpace(bp.Runtime.Disk) == "" {
		bp.Runtime.Disk = "25GiB"
	}
	if strings.TrimSpace(bp.Runtime.Timeout) == "" {
		bp.Runtime.Timeout = "60m"
	}
	bp.Runtime.IdleTimeout = strings.TrimSpace(bp.Runtime.IdleTimeout)

	bp.Workspace.Root = strings.TrimSpace(bp.Workspace.Root)
	if bp.Workspace.Root == "" {
		bp.Workspace.Root = DefaultWorkspaceRoot
	}
	bp.Workspace.OrcaRoot = strings.ToLower(strings.TrimSpace(bp.Workspace.OrcaRoot))
	if bp.Workspace.OrcaRoot == "" {
		bp.Workspace.OrcaRoot = OrcaRootPrimary
	}

	for i := range bp.Repos {
		if bp.Repos[i].Path == "" && bp.Repos[i].Name != "" {
			bp.Repos[i].Path = bp.Repos[i].Name
		}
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

func (b Blueprint) Validate() error {
	if b.Version != 1 && b.Version != 2 {
		return fmt.Errorf("unsupported blueprint version %d (expected 1 or 2)", b.Version)
	}
	switch b.Runtime.Type {
	case "vm", "container", "microvm":
	default:
		return fmt.Errorf("invalid runtime.type %q (expected vm, container, or microvm)", b.Runtime.Type)
	}
	if b.Runtime.VCPU <= 0 {
		return fmt.Errorf("invalid runtime.vcpu %d (must be positive)", b.Runtime.VCPU)
	}
	if _, err := ParseMemoryMB(b.Runtime.Memory); err != nil {
		return fmt.Errorf("invalid runtime.memory: %w", err)
	}
	if _, err := ParseDiskGB(b.Runtime.Disk); err != nil {
		return fmt.Errorf("invalid runtime.disk: %w", err)
	}
	if d, err := time.ParseDuration(b.Runtime.Timeout); err != nil || d <= 0 {
		return fmt.Errorf("invalid runtime.timeout %q (expected positive duration)", b.Runtime.Timeout)
	}
	if b.Runtime.IdleTimeout != "" {
		if d, err := time.ParseDuration(b.Runtime.IdleTimeout); err != nil || d <= 0 {
			return fmt.Errorf("invalid runtime.idle_timeout %q (expected positive duration)", b.Runtime.IdleTimeout)
		}
	}

	if root := strings.TrimSpace(b.Workspace.Root); root != "" && root != DefaultWorkspaceRoot {
		return fmt.Errorf("invalid workspace.root %q (only %q is supported)", root, DefaultWorkspaceRoot)
	}
	if orcaRoot := strings.ToLower(strings.TrimSpace(b.Workspace.OrcaRoot)); orcaRoot != "" &&
		orcaRoot != OrcaRootPrimary && orcaRoot != OrcaRootWorkspace {
		return fmt.Errorf("invalid workspace.orca_root %q (expected %q or %q)", b.Workspace.OrcaRoot, OrcaRootPrimary, OrcaRootWorkspace)
	}

	seenEnvFiles := make(map[string]struct{}, len(b.Workspace.EnvFiles))
	for i, ef := range b.Workspace.EnvFiles {
		cleanPath, err := ValidateWorkspaceRelPath(ef.Path, false)
		if err != nil {
			return fmt.Errorf("workspace.env_files[%d].path: %w", i, err)
		}
		if _, dup := seenEnvFiles[cleanPath]; dup {
			return fmt.Errorf("duplicate workspace.env_files path %q", cleanPath)
		}
		seenEnvFiles[cleanPath] = struct{}{}
		if len(ef.Keys) == 0 {
			return fmt.Errorf("workspace.env_files[%d] (%q) must specify at least one key", i, cleanPath)
		}
		for _, k := range ef.Keys {
			if !isValidEnvKey(k) {
				return fmt.Errorf("workspace.env_files[%d] (%q) has invalid env key %q", i, cleanPath, k)
			}
		}
	}

	seenNames := make(map[string]struct{}, len(b.Repos))
	seenPaths := make(map[string]string, len(b.Repos))
	primaryCount := 0
	var nonDotPaths []string

	for i, repo := range b.Repos {
		if !isValidRepoName(repo.Name) {
			return fmt.Errorf("repos[%d].name %q is invalid (expected 1-63 chars of [a-zA-Z0-9._-], starting with alphanumeric)", i, repo.Name)
		}
		nameKey := strings.ToLower(repo.Name)
		if _, dup := seenNames[nameKey]; dup {
			return fmt.Errorf("duplicate repo name %q", repo.Name)
		}
		seenNames[nameKey] = struct{}{}

		if strings.TrimSpace(repo.URL) == "" {
			return fmt.Errorf("repo %q missing url", repo.Name)
		}
		if repo.Depth < 0 {
			return fmt.Errorf("repo %q invalid depth %d (must be >= 0)", repo.Name, repo.Depth)
		}
		if repo.Primary {
			primaryCount++
			if primaryCount > 1 {
				return fmt.Errorf("multiple repos marked primary: true (at most one allowed)")
			}
		}

		cleanPath, err := ValidateWorkspaceRelPath(repo.EffectivePath(), true)
		if err != nil {
			return fmt.Errorf("repo %q path: %w", repo.Name, err)
		}
		pathKey := strings.ToLower(cleanPath)
		if prev, dup := seenPaths[pathKey]; dup {
			return fmt.Errorf("repo %q path %q collides with repo %q", repo.Name, cleanPath, prev)
		}
		seenPaths[pathKey] = repo.Name
		if cleanPath != "." {
			nonDotPaths = append(nonDotPaths, pathKey)
		}
	}

	// Prevent nested non-umbrella repo clones (e.g. "api" and "api/sub") while
	// allowing an umbrella repo at "." alongside nested sibling repos.
	sort.Strings(nonDotPaths)
	for i := 0; i < len(nonDotPaths); i++ {
		for j := i + 1; j < len(nonDotPaths); j++ {
			if strings.HasPrefix(nonDotPaths[j], nonDotPaths[i]+"/") {
				return fmt.Errorf("nested repo paths %q and %q are not allowed (only umbrella path '.' may contain child repos)", nonDotPaths[i], nonDotPaths[j])
			}
		}
	}

	if err := validateCommandSteps("build.commands", b.Build.Commands); err != nil {
		return err
	}
	if err := validateCommandSteps("start.commands", b.Start.Commands); err != nil {
		return err
	}
	if err := validateCommandSteps("resume.commands", b.Resume.Commands); err != nil {
		return err
	}
	if err := validateCommandSteps("verify.commands", b.Verify.Commands); err != nil {
		return err
	}

	for _, svc := range b.Services {
		if strings.TrimSpace(svc.Command) == "" {
			return fmt.Errorf("service %q missing command", svc.Name)
		}
		if svc.Port < 0 || svc.Port > 65535 {
			return fmt.Errorf("service %q invalid port %d", svc.Name, svc.Port)
		}
		if strings.TrimSpace(svc.Workdir) != "" {
			if _, err := ValidateWorkspaceRelPath(svc.Workdir, true); err != nil {
				return fmt.Errorf("service %q workdir: %w", svc.Name, err)
			}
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
		for k := range svc.Env {
			if !isValidEnvKey(k) {
				return fmt.Errorf("service %q has invalid env key %q", svc.Name, k)
			}
		}
	}
	return nil
}

// ValidateWorkspaceRelPath validates that raw is a clean relative POSIX path confined
// inside /workspace, rejecting empty paths, leading '/', backslashes, NUL bytes,
// '..' traversal segments, and '.git' path components. When allowDot is false,
// "." is also rejected.
func ValidateWorkspaceRelPath(raw string, allowDot bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	if strings.ContainsRune(trimmed, 0) || strings.ContainsRune(trimmed, '\\') {
		return "", fmt.Errorf("path %q contains forbidden characters", raw)
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("path %q must be relative to /workspace", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path %q must not contain '..' traversal", raw)
		}
		if seg == ".git" {
			return "", fmt.Errorf("path %q must not target .git", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("path %q escapes /workspace", raw)
	}
	if cleaned == "." && !allowDot {
		return "", fmt.Errorf("path %q must point to a file or subdirectory under /workspace", raw)
	}
	return cleaned, nil
}

// IsMultiRepo reports whether the blueprint declares explicit repositories under `repos:`.
func (b Blueprint) IsMultiRepo() bool {
	return len(b.Repos) > 0
}

// WorkspaceRoot returns the canonical workspace root inside the VM ("/workspace").
func (b Blueprint) WorkspaceRoot() string {
	if r := strings.TrimSpace(b.Workspace.Root); r != "" {
		return r
	}
	return DefaultWorkspaceRoot
}

// PrimaryRepo returns the primary RepoSpec (marked `primary: true`, or the first
// repo when none is explicitly marked), or nil for v1 single-repo blueprints.
func (b Blueprint) PrimaryRepo() *RepoSpec {
	if len(b.Repos) == 0 {
		return nil
	}
	for i := range b.Repos {
		if b.Repos[i].Primary {
			cp := b.Repos[i]
			return &cp
		}
	}
	cp := b.Repos[0]
	return &cp
}

// OrderedRepos returns repos ordered with any umbrella repo (`path: "."`) first
// so directory creation/cloning never fails on non-empty /workspace.
func (b Blueprint) OrderedRepos() []RepoSpec {
	if len(b.Repos) == 0 {
		return nil
	}
	out := make([]RepoSpec, 0, len(b.Repos))
	for _, r := range b.Repos {
		if clean, err := ValidateWorkspaceRelPath(r.EffectivePath(), true); err == nil && clean == "." {
			out = append(out, r)
		}
	}
	for _, r := range b.Repos {
		if clean, err := ValidateWorkspaceRelPath(r.EffectivePath(), true); err != nil || clean != "." {
			out = append(out, r)
		}
	}
	return out
}

// EffectiveOrcaRoot returns the resolved Orca checkout root mode ("primary" or "workspace").
func (b Blueprint) EffectiveOrcaRoot() string {
	if strings.EqualFold(strings.TrimSpace(b.Workspace.OrcaRoot), OrcaRootWorkspace) {
		return OrcaRootWorkspace
	}
	if p := b.PrimaryRepo(); p != nil {
		if clean, err := ValidateWorkspaceRelPath(p.EffectivePath(), true); err == nil && clean == "." {
			return OrcaRootWorkspace
		}
	}
	return OrcaRootPrimary
}

// BlueprintHash returns a deterministic SHA-256 hex digest over the snapshot-affecting
// parts of the blueprint and baseImageVersion:
// (base_image_version, runtime.type, repos[].{name,url,path}, build.packages, build.commands).
// Runtime-only sections (start, resume, services, verify, workspace.env_files, agent)
// intentionally do not affect the hash.
func (b Blueprint) BlueprintHash(baseImageVersion string) string {
	type hashRepo struct {
		Name string `json:"name"`
		URL  string `json:"url"`
		Path string `json:"path"`
	}
	type hashCmd struct {
		Cmd     string `json:"cmd"`
		Workdir string `json:"workdir,omitempty"`
	}
	type hashDoc struct {
		BaseImageVersion string     `json:"base_image_version"`
		RuntimeType      string     `json:"runtime_type"`
		Repos            []hashRepo `json:"repos"`
		Packages         []string   `json:"packages"`
		Commands         []hashCmd  `json:"commands"`
	}

	rt := strings.ToLower(strings.TrimSpace(b.Runtime.Type))
	if rt == "" {
		rt = "vm"
	}

	repos := make([]hashRepo, 0, len(b.Repos))
	for _, r := range b.Repos {
		p := r.EffectivePath()
		if clean, err := ValidateWorkspaceRelPath(p, true); err == nil {
			p = clean
		}
		repos = append(repos, hashRepo{
			Name: strings.TrimSpace(r.Name),
			URL:  strings.TrimSpace(r.URL),
			Path: p,
		})
	}
	sort.Slice(repos, func(i, j int) bool {
		if repos[i].Path != repos[j].Path {
			return repos[i].Path < repos[j].Path
		}
		return repos[i].Name < repos[j].Name
	})

	pkgSet := make(map[string]struct{}, len(b.Build.Packages))
	pkgs := make([]string, 0, len(b.Build.Packages))
	for _, pkg := range b.Build.Packages {
		pkg = strings.TrimSpace(pkg)
		if pkg == "" {
			continue
		}
		if _, dup := pkgSet[pkg]; dup {
			continue
		}
		pkgSet[pkg] = struct{}{}
		pkgs = append(pkgs, pkg)
	}
	sort.Strings(pkgs)

	cmds := make([]hashCmd, 0, len(b.Build.Commands))
	for _, step := range b.Build.Commands {
		cmd := strings.TrimSpace(step.Cmd)
		if cmd == "" {
			continue
		}
		wd := strings.TrimSpace(step.Workdir)
		if wd != "" {
			if clean, err := ValidateWorkspaceRelPath(wd, true); err == nil {
				wd = clean
			}
			if wd == "." {
				wd = ""
			}
		}
		cmds = append(cmds, hashCmd{Cmd: cmd, Workdir: wd})
	}

	doc := hashDoc{
		BaseImageVersion: strings.TrimSpace(baseImageVersion),
		RuntimeType:      rt,
		Repos:            repos,
		Packages:         pkgs,
		Commands:         cmds,
	}
	raw, _ := json.Marshal(doc)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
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
	if err != nil || d <= 0 {
		return DefaultRuntimeTimeout
	}
	return d
}

// IdleTimeoutDuration returns the parsed runtime.idle_timeout duration, or 0 when unset.
func (b Blueprint) IdleTimeoutDuration() time.Duration {
	raw := strings.TrimSpace(b.Runtime.IdleTimeout)
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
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

func validateCommandSteps(field string, steps []CommandStep) error {
	for i, step := range steps {
		if strings.TrimSpace(step.Workdir) != "" {
			if _, err := ValidateWorkspaceRelPath(step.Workdir, true); err != nil {
				return fmt.Errorf("%s[%d].workdir: %w", field, i, err)
			}
		}
	}
	return nil
}

func isValidRepoName(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i, r := range name {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !isAlnum {
			return false
		}
		if i > 0 && !isAlnum && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func isValidEnvKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i, r := range k {
		isLetter := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if i > 0 && !isLetter && !isDigit {
			return false
		}
	}
	return true
}
