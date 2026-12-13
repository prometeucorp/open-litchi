package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
)

const (
	DefaultRelayGracePeriodSeconds = 300
	DefaultSSHUser                 = "litchi"
	DefaultSSHPort                 = 22
	DefaultWorkspaceRoot           = "/workspace"

	maxStdinPayloadBytes = 1 << 20 // 1 MiB
)

// Reserved VM loopback ports that must never be exposed in portForwards.
var reservedForwardPorts = map[int]bool{
	22:   true,
	5900: true,
	9101: true,
	9102: true,
	9222: true,
}

// OrcaRecipeResult matches stablyai/orca EphemeralVmRecipeResultSchema.
// When SchemaVersion == 2, CheckoutMode is "provisioned-root".
// When SchemaVersion == 1, CheckoutMode is omitted.
type OrcaRecipeResult struct {
	SchemaVersion int            `json:"schemaVersion"`
	CheckoutMode  string         `json:"checkoutMode,omitempty"`
	Connection    OrcaConnection `json:"connection"`
	UserData      *OrcaUserData  `json:"userData,omitempty"`
}

// OrcaConnection describes the SSH connection block returned to Orca.
type OrcaConnection struct {
	Type        string        `json:"type"`
	ProjectRoot string        `json:"projectRoot"`
	Target      OrcaSSHTarget `json:"target"`
}

// OrcaSSHTarget strictly mirrors stablyai/orca Zod .strict() EphemeralVmRecipeSshTargetSchema.
// ONLY allowed keys may exist on this struct. JumpHost MUST NEVER be set with ProxyCommand.
type OrcaSSHTarget struct {
	Label                   string            `json:"label,omitempty"`
	Host                    string            `json:"host"`
	Port                    int               `json:"port,omitempty"`
	Username                string            `json:"username"`
	IdentityFile            string            `json:"identityFile,omitempty"`
	IdentityAgent           string            `json:"identityAgent,omitempty"`
	IdentitiesOnly          bool              `json:"identitiesOnly,omitempty"`
	ProxyCommand            string            `json:"proxyCommand,omitempty"`
	JumpHost                string            `json:"jumpHost,omitempty"`
	ConfigHost              string            `json:"configHost,omitempty"`
	RelayGracePeriodSeconds int               `json:"relayGracePeriodSeconds,omitempty"`
	PortForwards            []OrcaPortForward `json:"portForwards,omitempty"`
}

// OrcaPortForward represents a local->remote SSH port forward for Orca.
type OrcaPortForward struct {
	LocalPort  int    `json:"localPort"`
	RemoteHost string `json:"remoteHost"`
	RemotePort int    `json:"remotePort"`
	Label      string `json:"label,omitempty"`
}

// OrcaUserData holds Litchi metadata echoed back by Orca on suspend/resume/destroy.
type OrcaUserData struct {
	EnvironmentID string           `json:"environmentId"`
	Slug          string           `json:"slug"`
	ProjectID     string           `json:"projectId,omitempty"`
	ServerURL     string           `json:"serverUrl,omitempty"`
	WorkspaceRoot string           `json:"workspaceRoot,omitempty"`
	SSHHost       string           `json:"sshHost,omitempty"`
	IdentityFile  string           `json:"identityFile,omitempty"`
	PreviewURLs   []OrcaPreviewURL `json:"previewUrls,omitempty"`
}

// OrcaPreviewURL summarizes a Review App preview URL inside userData.
type OrcaPreviewURL struct {
	Name        string `json:"name,omitempty"`
	Port        int    `json:"port"`
	URL         string `json:"url"`
	FallbackURL string `json:"fallbackUrl,omitempty"`
}

// OrcaLifecyclePayload is piped by Orca to stdin on suspend, resume, and destroy.
// On failed-create destroy, RecipeResult may be nil while InstanceID is present.
type OrcaLifecyclePayload struct {
	InstanceID   string            `json:"instanceId"`
	RecipeResult *OrcaRecipeResult `json:"recipeResult,omitempty"`
}

// OrcaBuildOptions carries inputs for building a strict OrcaRecipeResult.
type OrcaBuildOptions struct {
	Environment   Environment
	Connection    *EnvironmentConnectionInfo
	Previews      []Preview
	Services      []ServiceStatus
	IdentityFile  string
	Executable    string
	ServerURL     string
	OrcaRepoURL   string
	SchemaVersion int // 0 => auto (2); 1 => v1 fallback without checkoutMode
	ForwardPorts  bool
	PortProber    func(preferred int, used map[int]bool) (int, error)
}

// ResolveOrcaSchemaVersion inspects ORCA_RECIPE_RESULT_SCHEMA_VERSION.
// Returns 1 only when explicitly set to "1"; defaults to 2.
func ResolveOrcaSchemaVersion(getenv func(string) string) int {
	if getenv == nil {
		return 2
	}
	if strings.TrimSpace(getenv("ORCA_RECIPE_RESULT_SCHEMA_VERSION")) == "1" {
		return 1
	}
	return 2
}

// BuildOrcaRecipeResult constructs a strict Orca v2 (or v1 fallback) JSON result.
func BuildOrcaRecipeResult(opts OrcaBuildOptions) (OrcaRecipeResult, error) {
	env := opts.Environment
	if strings.TrimSpace(env.ID) == "" {
		return OrcaRecipeResult{}, errors.New("cannot build Orca result: missing environment id")
	}

	schemaVer := opts.SchemaVersion
	if schemaVer != 1 {
		schemaVer = 2
	}

	slug := firstNonEmpty(env.Slug, SanitizeKeyBase("", env.ID))
	sshHost := ResolveSSHHost(env, opts.Connection)
	sshUser := ResolveSSHUser(env, opts.Connection)
	sshPort := ResolveSSHPort(env, opts.Connection)
	workspaceRoot := ResolveWorkspaceRoot(env, opts.Connection)
	projectRoot := ResolveProjectRoot(env, opts.Connection, opts.OrcaRepoURL)

	exe := strings.TrimSpace(opts.Executable)
	if exe == "" {
		exe = "litchi"
	}
	proxyCmd := BuildSSHProxyCommand(exe, env.ID, sshPort, false, ConfigOverrides{})

	previews := opts.Previews
	if len(previews) == 0 && opts.Connection != nil {
		previews = opts.Connection.Previews
	}

	var previewURLs []OrcaPreviewURL
	for _, p := range previews {
		port := p.EffectivePort()
		fb := p.EffectiveFallbackURL(opts.ServerURL)
		if p.URL == "" && fb == "" {
			continue
		}
		previewURLs = append(previewURLs, OrcaPreviewURL{
			Name:        p.Name,
			Port:        port,
			URL:         firstNonEmpty(p.URL, fb),
			FallbackURL: fb,
		})
	}

	var portForwards []OrcaPortForward
	if opts.ForwardPorts {
		prober := opts.PortProber
		if prober == nil {
			prober = probeFreeLocalPort
		}
		var err error
		portForwards, err = buildPortForwards(previews, opts.Services, prober)
		if err != nil {
			return OrcaRecipeResult{}, fmt.Errorf("allocate port forwards: %w", err)
		}
	}

	label := "litchi-" + slug
	if env.Name != "" && len(env.Name) <= 48 {
		label = "litchi-" + SanitizeKeyBase(env.Name, slug)
	}

	res := OrcaRecipeResult{
		SchemaVersion: schemaVer,
		Connection: OrcaConnection{
			Type:        "ssh",
			ProjectRoot: projectRoot,
			Target: OrcaSSHTarget{
				Label:                   label,
				Host:                    sshHost,
				Port:                    sshPort,
				Username:                sshUser,
				IdentityFile:            opts.IdentityFile,
				IdentitiesOnly:          true,
				ProxyCommand:            proxyCmd,
				JumpHost:                "", // NEVER set together with ProxyCommand
				RelayGracePeriodSeconds: DefaultRelayGracePeriodSeconds,
				PortForwards:            portForwards,
			},
		},
		UserData: &OrcaUserData{
			EnvironmentID: env.ID,
			Slug:          slug,
			ProjectID:     env.ProjectID,
			ServerURL:     opts.ServerURL,
			WorkspaceRoot: workspaceRoot,
			SSHHost:       sshHost,
			IdentityFile:  opts.IdentityFile,
			PreviewURLs:   previewURLs,
		},
	}

	if schemaVer == 2 {
		res.CheckoutMode = "provisioned-root"
	}

	if err := ValidateOrcaRecipeResult(res); err != nil {
		return OrcaRecipeResult{}, err
	}
	return res, nil
}

// ValidateOrcaRecipeResult enforces critical stablyai/orca Zod .strict() invariants.
func ValidateOrcaRecipeResult(res OrcaRecipeResult) error {
	if res.SchemaVersion != 1 && res.SchemaVersion != 2 {
		return fmt.Errorf("invalid Orca schemaVersion %d", res.SchemaVersion)
	}
	if res.SchemaVersion == 1 && res.CheckoutMode != "" {
		return errors.New("checkoutMode must be omitted for schemaVersion 1")
	}
	if res.SchemaVersion == 2 && res.CheckoutMode != "provisioned-root" {
		return fmt.Errorf("unexpected checkoutMode %q for schemaVersion 2", res.CheckoutMode)
	}
	if res.Connection.Type != "ssh" {
		return fmt.Errorf("invalid connection.type %q", res.Connection.Type)
	}
	if strings.TrimSpace(res.Connection.ProjectRoot) == "" {
		return errors.New("connection.projectRoot must not be empty")
	}
	t := res.Connection.Target
	if strings.TrimSpace(t.Host) == "" {
		return errors.New("connection.target.host must not be empty")
	}
	if strings.TrimSpace(t.Username) == "" {
		return errors.New("connection.target.username must not be empty")
	}
	if t.ProxyCommand != "" && t.JumpHost != "" {
		return errors.New("connection.target.jumpHost and proxyCommand are mutually exclusive")
	}
	if t.RelayGracePeriodSeconds != 0 && (t.RelayGracePeriodSeconds < 60 || t.RelayGracePeriodSeconds > 604800) {
		return fmt.Errorf("relayGracePeriodSeconds %d out of allowed range [60, 604800]", t.RelayGracePeriodSeconds)
	}
	return nil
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

// ResolveProjectRoot computes connection.projectRoot for single-repo and multi-repo environments.
func ResolveProjectRoot(env Environment, conn *EnvironmentConnectionInfo, orcaRepoURL string) string {
	workspaceRoot := ResolveWorkspaceRoot(env, conn)
	orcaRoot := strings.ToLower(strings.TrimSpace(firstNonEmpty(env.OrcaRoot, func() string {
		if conn != nil {
			return conn.OrcaRoot
		}
		return ""
	}())))

	if orcaRoot == "workspace" {
		return workspaceRoot
	}

	repos := env.Repos
	if len(repos) == 0 && conn != nil {
		repos = conn.Repos
	}

	if len(repos) == 0 {
		if conn != nil && strings.TrimSpace(conn.ProjectRoot) != "" {
			return strings.TrimSpace(conn.ProjectRoot)
		}
		if strings.TrimSpace(env.ProjectRoot) != "" {
			return strings.TrimSpace(env.ProjectRoot)
		}
		return workspaceRoot
	}

	// Match ORCA_REPO_URL against checked-out environment repos first.
	if strings.TrimSpace(orcaRepoURL) != "" {
		target := NormalizeGitRepoURL(orcaRepoURL)
		for _, r := range repos {
			if NormalizeGitRepoURL(r.URL) == target && target != "" {
				return joinRepoProjectRoot(workspaceRoot, r)
			}
		}
	}

	// Honor explicit server-computed project_root if provided.
	if conn != nil && strings.TrimSpace(conn.ProjectRoot) != "" {
		return strings.TrimSpace(conn.ProjectRoot)
	}
	if strings.TrimSpace(env.ProjectRoot) != "" {
		return strings.TrimSpace(env.ProjectRoot)
	}

	// Fall back to primary repo, then repos[0].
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
// lowercase "host/owner/repo" form so ORCA_REPO_URL matches env.repos[].url
// across SSH/HTTPS clone styles.
func NormalizeGitRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.TrimRight(s, "/")

	// Handle SCP-like SSH syntax: git@github.com:org/repo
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

// RepoNameFromGitURL extracts the repository basename (e.g. "api") from a Git URL.
func RepoNameFromGitURL(raw string) string {
	norm := NormalizeGitRepoURL(raw)
	if norm == "" {
		return ""
	}
	base := path.Base(norm)
	if base == "." || base == "/" {
		return ""
	}
	return base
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

// ReadOrcaLifecyclePayload reads an optional Orca lifecycle JSON payload from stdin.
// Returns (nil, nil) without blocking when stdin is a terminal or empty.
func ReadOrcaLifecyclePayload(r io.Reader) (*OrcaLifecyclePayload, error) {
	if r == nil {
		return nil, nil
	}
	if f, ok := r.(*os.File); ok {
		info, err := f.Stat()
		if err != nil {
			return nil, nil
		}
		if (info.Mode() & os.ModeCharDevice) != 0 {
			return nil, nil
		}
	}

	raw, err := io.ReadAll(io.LimitReader(r, maxStdinPayloadBytes))
	if err != nil {
		return nil, fmt.Errorf("read stdin lifecycle payload: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var payload OrcaLifecyclePayload
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("parse stdin Orca lifecycle JSON: %w", err)
	}
	return &payload, nil
}

func buildPortForwards(previews []Preview, services []ServiceStatus, prober func(preferred int, used map[int]bool) (int, error)) ([]OrcaPortForward, error) {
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
	forwards := make([]OrcaPortForward, 0, len(targets))
	for _, t := range targets {
		localPort, err := prober(t.port, usedLocal)
		if err != nil {
			return nil, err
		}
		usedLocal[localPort] = true
		forwards = append(forwards, OrcaPortForward{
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
