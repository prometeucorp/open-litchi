package cli

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
)

const (
	DefaultSSHUser       = "litchi"
	DefaultSSHPort       = 22
	DefaultWorkspaceRoot = "/workspace"
)

// Reserved VM loopback ports that must never be exposed in port_forwards.
var reservedForwardPorts = map[int]bool{
	22:   true,
	5900: true,
	9101: true,
	9102: true,
	9222: true,
}

// PortForward describes a local->remote SSH tunnel forward for a service or preview port.
type PortForward struct {
	LocalPort  int    `json:"local_port"`
	RemoteHost string `json:"remote_host"`
	RemotePort int    `json:"remote_port"`
	Label      string `json:"label,omitempty"`
}

// EnvConnectionOutput is the structured JSON emitted by `litchi env create --json`
// and `litchi env resume --json` for scripts, remote editors, and automation.
type EnvConnectionOutput struct {
	Environment   Environment   `json:"environment"`
	Host          string        `json:"host"`
	Port          int           `json:"port"`
	User          string        `json:"user"`
	IdentityFile  string        `json:"identity_file,omitempty"`
	ProxyCommand  string        `json:"proxy_command"`
	WorkspaceRoot string        `json:"workspace_root"`
	ProjectRoot   string        `json:"project_root"`
	PortForwards  []PortForward `json:"port_forwards,omitempty"`
	Previews      []Preview     `json:"previews,omitempty"`
}

// ConnectionOutputOptions carries inputs for BuildEnvConnectionOutput.
type ConnectionOutputOptions struct {
	Environment  Environment
	Connection   *EnvironmentConnectionInfo
	Previews     []Preview
	Services     []ServiceStatus
	IdentityFile string
	Executable   string
	ServerURL    string
	ForwardPorts bool
	PortProber   func(preferred int, used map[int]bool) (int, error)
}

// BuildEnvConnectionOutput builds a neutral, machine-readable JSON object
// containing the environment record plus resolved Zero-NAT SSH connection info.
func BuildEnvConnectionOutput(opts ConnectionOutputOptions) (EnvConnectionOutput, error) {
	env := opts.Environment
	if strings.TrimSpace(env.ID) == "" {
		return EnvConnectionOutput{}, errors.New("cannot build connection output: missing environment id")
	}

	sshHost := ResolveSSHHost(env, opts.Connection)
	sshUser := ResolveSSHUser(env, opts.Connection)
	sshPort := ResolveSSHPort(env, opts.Connection)
	workspaceRoot := ResolveWorkspaceRoot(env, opts.Connection)
	projectRoot := ResolveProjectRoot(env, opts.Connection)

	exe := strings.TrimSpace(opts.Executable)
	if exe == "" {
		exe = "litchi"
	}
	proxyCmd := BuildSSHProxyCommand(exe, env.ID, sshPort, false, ConfigOverrides{})

	previews := opts.Previews
	if len(previews) == 0 && opts.Connection != nil {
		previews = opts.Connection.Previews
	}
	for i := range previews {
		if previews[i].FallbackURL == "" {
			previews[i].FallbackURL = previews[i].EffectiveFallbackURL(opts.ServerURL)
		}
		if previews[i].URL == "" {
			previews[i].URL = previews[i].FallbackURL
		}
	}

	var portForwards []PortForward
	if opts.ForwardPorts {
		prober := opts.PortProber
		if prober == nil {
			prober = probeFreeLocalPort
		}
		var err error
		portForwards, err = buildPortForwards(previews, opts.Services, prober)
		if err != nil {
			return EnvConnectionOutput{}, fmt.Errorf("allocate port forwards: %w", err)
		}
	}

	return EnvConnectionOutput{
		Environment:   env,
		Host:          sshHost,
		Port:          sshPort,
		User:          sshUser,
		IdentityFile:  opts.IdentityFile,
		ProxyCommand:  proxyCmd,
		WorkspaceRoot: workspaceRoot,
		ProjectRoot:   projectRoot,
		PortForwards:  portForwards,
		Previews:      previews,
	}, nil
}

// ResolveSSHHost computes the canonical <slug>.litchi.internal hostname.
func ResolveSSHHost(env Environment, conn *EnvironmentConnectionInfo) string {
	if conn != nil && strings.TrimSpace(conn.SSHHost) != "" {
		return strings.TrimSpace(conn.SSHHost)
	}
	if strings.TrimSpace(env.SSHHost) != "" {
		return strings.TrimSpace(env.SSHHost)
	}
	slug := firstNonEmpty(env.Slug, SanitizeKeyBase("", env.ID))
	return slug + ".litchi.internal"
}

// ResolveSSHUser returns the VM SSH username (default "litchi").
func ResolveSSHUser(env Environment, conn *EnvironmentConnectionInfo) string {
	if conn != nil && strings.TrimSpace(conn.SSHUser) != "" {
		return strings.TrimSpace(conn.SSHUser)
	}
	if strings.TrimSpace(env.SSHUser) != "" {
		return strings.TrimSpace(env.SSHUser)
	}
	return DefaultSSHUser
}

// ResolveSSHPort returns the VM SSH port (default 22).
func ResolveSSHPort(env Environment, conn *EnvironmentConnectionInfo) int {
	if conn != nil && conn.SSHPort > 0 {
		return conn.SSHPort
	}
	if env.SSHPort > 0 {
		return env.SSHPort
	}
	return DefaultSSHPort
}

// ResolveSSHHostPublicKey returns the server-reported VM SSH host public key.
func ResolveSSHHostPublicKey(env Environment, conn *EnvironmentConnectionInfo) string {
	if conn != nil && strings.TrimSpace(conn.SSHHostPublicKey) != "" {
		return strings.TrimSpace(conn.SSHHostPublicKey)
	}
	return strings.TrimSpace(env.SSHHostPublicKey)
}

// ResolveWorkspaceRoot returns the VM workspace root directory (default "/workspace").
func ResolveWorkspaceRoot(env Environment, conn *EnvironmentConnectionInfo) string {
	if conn != nil && strings.TrimSpace(conn.WorkspaceRoot) != "" {
		return strings.TrimSpace(conn.WorkspaceRoot)
	}
	if strings.TrimSpace(env.WorkspaceRoot) != "" {
		return strings.TrimSpace(env.WorkspaceRoot)
	}
	return DefaultWorkspaceRoot
}

// ResolveProjectRoot computes the default project directory inside the workspace.
func ResolveProjectRoot(env Environment, conn *EnvironmentConnectionInfo) string {
	workspaceRoot := ResolveWorkspaceRoot(env, conn)
	wsEntry := strings.ToLower(strings.TrimSpace(firstNonEmpty(env.WorkspaceEntry, func() string {
		if conn != nil {
			return conn.WorkspaceEntry
		}
		return ""
	}())))

	if wsEntry == "workspace" {
		return workspaceRoot
	}

	if conn != nil && strings.TrimSpace(conn.ProjectRoot) != "" {
		return strings.TrimSpace(conn.ProjectRoot)
	}
	if strings.TrimSpace(env.ProjectRoot) != "" {
		return strings.TrimSpace(env.ProjectRoot)
	}

	repos := env.Repos
	if len(repos) == 0 && conn != nil {
		repos = conn.Repos
	}
	if len(repos) == 0 {
		return workspaceRoot
	}
	for _, r := range repos {
		if r.Primary {
			return joinRepoProjectRoot(workspaceRoot, r)
		}
	}
	return joinRepoProjectRoot(workspaceRoot, repos[0])
}

func joinRepoProjectRoot(workspaceRoot string, r EnvironmentRepo) string {
	sub := strings.TrimSpace(r.Path)
	if sub == "" {
		sub = strings.TrimSpace(r.Name)
	}
	if sub == "" || sub == "." {
		return path.Clean(workspaceRoot)
	}
	if strings.HasPrefix(sub, "/") {
		return path.Clean(sub)
	}
	return path.Join(path.Clean(workspaceRoot), sub)
}

// NormalizeGitRepoURL normalizes HTTPS and SSH Git URLs into a canonical
// lowercase "host/owner/repo" form.
func NormalizeGitRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.TrimRight(s, "/")

	if !strings.Contains(s, "://") {
		if at := strings.Index(s, "@"); at >= 0 {
			rest := s[at+1:]
			if colon := strings.Index(rest, ":"); colon > 0 {
				host := strings.ToLower(rest[:colon])
				repoPath := strings.TrimLeft(rest[colon+1:], "/")
				return host + "/" + strings.ToLower(repoPath)
			}
		}
		return strings.ToLower(s)
	}

	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return strings.ToLower(s)
	}
	host := strings.ToLower(u.Host)
	repoPath := strings.TrimLeft(u.Path, "/")
	return host + "/" + strings.ToLower(repoPath)
}

// BuildSSHProxyCommand formats the ProxyCommand string invoking the resolved litchi binary.
func BuildSSHProxyCommand(exePath, envID string, port int, autoResume bool, overrides ConfigOverrides) string {
	parts := []string{
		shellQuoteArg(exePath),
		"env",
		"ssh-proxy",
		"--env",
		shellQuoteArg(envID),
	}
	if port > 0 && port != DefaultSSHPort {
		parts = append(parts, "--port", strconv.Itoa(port))
	}
	if autoResume {
		parts = append(parts, "--auto-resume")
	}
	if strings.TrimSpace(overrides.ServerURL) != "" {
		parts = append(parts, "--server", shellQuoteArg(strings.TrimSpace(overrides.ServerURL)))
	}
	if strings.TrimSpace(overrides.ConfigPath) != "" {
		parts = append(parts, "--config", shellQuoteArg(strings.TrimSpace(overrides.ConfigPath)))
	}
	return strings.Join(parts, " ")
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '_' || c == '-' || c == ':' || c == '@') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildPortForwards(previews []Preview, services []ServiceStatus, prober func(preferred int, used map[int]bool) (int, error)) ([]PortForward, error) {
	type targetPort struct {
		port  int
		label string
	}
	seenRemote := make(map[int]bool)
	var targets []targetPort

	for _, p := range previews {
		port := p.EffectivePort()
		if port < 1 || port > 65535 || reservedForwardPorts[port] || seenRemote[port] {
			continue
		}
		seenRemote[port] = true
		targets = append(targets, targetPort{port: port, label: p.Name})
	}
	for _, s := range services {
		if s.Port < 1 || s.Port > 65535 || reservedForwardPorts[s.Port] || seenRemote[s.Port] {
			continue
		}
		seenRemote[s.Port] = true
		targets = append(targets, targetPort{port: s.Port, label: s.Name})
	}

	if len(targets) == 0 {
		return nil, nil
	}

	usedLocal := make(map[int]bool, len(targets))
	forwards := make([]PortForward, 0, len(targets))
	for _, t := range targets {
		localPort, err := prober(t.port, usedLocal)
		if err != nil {
			return nil, err
		}
		usedLocal[localPort] = true
		forwards = append(forwards, PortForward{
			LocalPort:  localPort,
			RemoteHost: "127.0.0.1",
			RemotePort: t.port,
			Label:      t.label,
		})
	}
	return forwards, nil
}

func probeFreeLocalPort(preferred int, used map[int]bool) (int, error) {
	if preferred > 1024 && preferred <= 65535 && !used[preferred] {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferred))
		if err == nil {
			_ = ln.Close()
			return preferred, nil
		}
	}
	for attempt := 0; attempt < 32; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, fmt.Errorf("probe free local port: %w", err)
		}
		addr := ln.Addr().(*net.TCPAddr)
		port := addr.Port
		_ = ln.Close()
		if !used[port] {
			return port, nil
		}
	}
	return 0, errors.New("could not find a free local port")
}
