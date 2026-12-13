package controlplane

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/installer"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	defaultGitHubRepo  = "prometeucorp/open-litchi"
	enrollmentTTL      = 15 * time.Minute
	nodeUpdateTimeout  = 2 * time.Minute
	tailscaleProbeWait = 1500 * time.Millisecond
)

type RecommendedURL struct {
	Label   string `json:"label"`
	HTTPURL string `json:"http_url"`
	WSURL   string `json:"ws_url"`
}

type ServerInfo struct {
	Version         string           `json:"version"`
	Commit          string           `json:"commit"`
	BuildDate       string           `json:"build_date"`
	ListenAddr      string           `json:"listen_addr"`
	IsLoopbackOnly  bool             `json:"is_loopback_only"`
	PublicURL       string           `json:"public_url,omitempty"`
	TailscaleDNS    string           `json:"tailscale_dns,omitempty"`
	TailscaleIP     string           `json:"tailscale_ip,omitempty"`
	LANIPs          []string         `json:"lan_ips,omitempty"`
	RecommendedURLs []RecommendedURL `json:"recommended_urls"`
	GitHubRepo      string           `json:"github_repo"`
	SSHAvailable    bool             `json:"ssh_available"`
	SSHHosts        []string         `json:"ssh_hosts,omitempty"`
	SSHKeys         []string         `json:"ssh_keys,omitempty"`
}

type createEnrollmentRequest struct {
	NodeName      string   `json:"node_name"`
	Tags          []string `json:"tags"`
	ServerHTTPURL string   `json:"server_http_url"`
	PoolSizeGB    int      `json:"pool_size_gb"`
	SkipBaseImage bool     `json:"skip_base_image"`
}

type createEnrollmentResponse struct {
	ID             string    `json:"id"`
	Token          string    `json:"token"`
	NodeName       string    `json:"node_name"`
	Tags           []string  `json:"tags"`
	ServerHTTPURL  string    `json:"server_http_url"`
	ServerWSURL    string    `json:"server_ws_url"`
	ExpiresAt      time.Time `json:"expires_at"`
	InstallCommand string    `json:"install_command"`
}

type enrollNodeRequest struct {
	JoinToken string   `json:"join_token"`
	NodeName  string   `json:"node_name"`
	Hostname  string   `json:"hostname"`
	Tags      []string `json:"tags"`
}

type enrollNodeResponse struct {
	NodeID    string   `json:"node_id"`
	NodeName  string   `json:"node_name"`
	NodeToken string   `json:"node_token"`
	Tags      []string `json:"tags"`
}

type nodeUpdateRequest struct {
	Version string `json:"version"`
}

type nodeUpdateBaseImageRequest struct {
	RebuildLocally bool   `json:"rebuild_locally"`
	Version        string `json:"version"`
}

// discoveryHooks allows deterministic unit testing of host discovery without
// shelling out or touching the user's real ~/.ssh directory.
type discoveryHooks struct {
	detectTailscale func(ctx context.Context) (dns string, ip string)
	detectLANIPs    func(excludeIP string) []string
	lookPathSSH     func() bool
	sshDir          func() string
}

func defaultDiscoveryHooks() discoveryHooks {
	return discoveryHooks{
		detectTailscale: detectTailscaleInfo,
		detectLANIPs:    detectLocalLANIPs,
		lookPathSSH: func() bool {
			_, err := exec.LookPath("ssh")
			return err == nil
		},
		sshDir: func() string {
			home, err := os.UserHomeDir()
			if err != nil || strings.TrimSpace(home) == "" {
				return ""
			}
			return filepath.Join(home, ".ssh")
		},
	}
}

func (s *Server) handleInstallNodeScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(installer.NodeInstallScript)
}

func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	info := s.collectServerInfo(r.Context(), r)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) collectServerInfo(ctx context.Context, r *http.Request) ServerInfo {
	hooks := s.discovery
	if hooks.detectTailscale == nil {
		hooks = defaultDiscoveryHooks()
	}

	listenAddr := strings.TrimSpace(s.cfg.ListenAddr)
	reqHost := ""
	if r != nil {
		reqHost = strings.TrimSpace(r.Host)
	}

	checkAddr := listenAddr
	if checkAddr == "" {
		checkAddr = reqHost
	}
	isLoopback := isLoopbackListenAddr(checkAddr)
	port := extractListenPort(listenAddr, reqHost)

	publicURL := strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")
	tsDNS, tsIP := hooks.detectTailscale(ctx)
	lanIPs := hooks.detectLANIPs(tsIP)

	recommended := make([]RecommendedURL, 0, 4)
	seen := make(map[string]struct{})
	addRec := func(label, httpURL string) {
		httpURL = strings.TrimRight(strings.TrimSpace(httpURL), "/")
		if httpURL == "" {
			return
		}
		if _, dup := seen[httpURL]; dup {
			return
		}
		seen[httpURL] = struct{}{}
		recommended = append(recommended, RecommendedURL{
			Label:   label,
			HTTPURL: httpURL,
			WSURL:   httpToWSURL(httpURL),
		})
	}

	if publicURL != "" {
		addRec("Public URL", publicURL)
	}
	if tsDNS != "" {
		addRec("Tailscale MagicDNS", fmt.Sprintf("http://%s:%s", tsDNS, port))
	}
	if tsIP != "" {
		addRec("Tailscale IP", fmt.Sprintf("http://%s:%s", tsIP, port))
	}
	for _, ip := range lanIPs {
		addRec(fmt.Sprintf("LAN (%s)", ip), fmt.Sprintf("http://%s:%s", ip, port))
	}
	if len(recommended) == 0 && r != nil {
		if base := requestBaseURL(r); base != "" {
			addRec("Current Address", base)
		}
	}

	var sshHosts, sshKeys []string
	if sshDir := hooks.sshDir(); sshDir != "" {
		sshHosts = parseSSHConfigHosts(filepath.Join(sshDir, "config"))
		sshKeys = discoverSSHKeys(sshDir)
	}

	return ServerInfo{
		Version:         version.Version,
		Commit:          version.Commit,
		BuildDate:       version.BuildDate,
		ListenAddr:      listenAddr,
		IsLoopbackOnly:  isLoopback,
		PublicURL:       publicURL,
		TailscaleDNS:    tsDNS,
		TailscaleIP:     tsIP,
		LANIPs:          lanIPs,
		RecommendedURLs: recommended,
		GitHubRepo:      defaultGitHubRepo,
		SSHAvailable:    hooks.lookPathSSH(),
		SSHHosts:        sshHosts,
		SSHKeys:         sshKeys,
	}
}

func (s *Server) handleCreateNodeEnrollment(w http.ResponseWriter, r *http.Request) {
	var req createEnrollmentRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := s.createEnrollmentInternal(r.Context(), req, requestBaseURL(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) createEnrollmentInternal(ctx context.Context, req createEnrollmentRequest, fallbackBaseURL string) (*createEnrollmentResponse, error) {
	serverHTTPURL := strings.TrimRight(strings.TrimSpace(req.ServerHTTPURL), "/")
	if serverHTTPURL == "" {
		serverHTTPURL = strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")
	}
	if serverHTTPURL == "" {
		serverHTTPURL = strings.TrimRight(strings.TrimSpace(fallbackBaseURL), "/")
	}
	if err := validateHTTPBaseURL(serverHTTPURL); err != nil {
		return nil, err
	}

	nodeName := strings.TrimSpace(req.NodeName)
	if strings.ContainsAny(nodeName, "\r\n\x00") {
		return nil, errors.New("node_name contains invalid characters")
	}
	if req.PoolSizeGB < 0 {
		return nil, errors.New("pool_size_gb must be >= 0")
	}

	tags := cleanTags(req.Tags)

	rawHex, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("generate join token: %w", err)
	}
	joinToken := "litchi_join_" + rawHex
	now := time.Now().UTC()
	expiresAt := now.Add(enrollmentTTL)
	enrID := "enr_" + uuid.NewString()

	enr := &store.NodeEnrollment{
		ID:            enrID,
		TokenHash:     sha256Hex(joinToken),
		NodeName:      nodeName,
		Tags:          tags,
		ServerHTTPURL: serverHTTPURL,
		CreatedAt:     now,
		ExpiresAt:     expiresAt,
	}
	if err := s.store.CreateNodeEnrollment(ctx, enr); err != nil {
		return nil, fmt.Errorf("store enrollment: %w", err)
	}

	installCmd := buildInstallCommand(serverHTTPURL, joinToken, nodeName, tags, req.PoolSizeGB, req.SkipBaseImage)

	return &createEnrollmentResponse{
		ID:             enr.ID,
		Token:          joinToken,
		NodeName:       nodeName,
		Tags:           tags,
		ServerHTTPURL:  serverHTTPURL,
		ServerWSURL:    httpToWSURL(serverHTTPURL),
		ExpiresAt:      expiresAt,
		InstallCommand: installCmd,
	}, nil
}

func (s *Server) handleListNodeEnrollments(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListNodeEnrollments(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleEnrollNode(w http.ResponseWriter, r *http.Request) {
	var req enrollNodeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	joinToken := strings.TrimSpace(req.JoinToken)
	if joinToken == "" {
		writeJSONError(w, http.StatusUnauthorized, "join_token is required")
		return
	}

	reqNodeName := strings.TrimSpace(req.NodeName)
	reqHostname := strings.TrimSpace(req.Hostname)

	preNodeID := ""
	fallbackName := reqHostname
	if reqNodeName != "" {
		preNodeID = store.SanitizeNodeID(reqNodeName)
		fallbackName = reqNodeName
	}

	enr, err := s.store.ConsumeNodeEnrollment(r.Context(), sha256Hex(joinToken), preNodeID, fallbackName, time.Now().UTC())
	if errors.Is(err, store.ErrEnrollmentInvalid) || errors.Is(err, store.ErrEnrollmentExpired) || errors.Is(err, store.ErrEnrollmentUsed) {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to validate enrollment token")
		return
	}

	finalNodeName := reqNodeName
	if finalNodeName == "" {
		finalNodeName = strings.TrimSpace(enr.NodeName)
	}
	if finalNodeName == "" {
		finalNodeName = reqHostname
	}
	if finalNodeName == "" {
		finalNodeName = enr.UsedByNodeID
	}

	tags := cleanTags(req.Tags)
	if len(tags) == 0 && len(enr.Tags) > 0 {
		tags = append([]string(nil), enr.Tags...)
	}

	rawNodeHex, err := randomHex(24)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate node credential")
		return
	}
	nodeToken := "litchi_node_" + rawNodeHex

	if err := s.store.UpsertNodeCredential(r.Context(), enr.UsedByNodeID, finalNodeName, sha256Hex(nodeToken)); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save node credential")
		return
	}

	log.Printf("[controlplane] node enrolled: id=%s name=%s enrollment=%s", enr.UsedByNodeID, finalNodeName, enr.ID)
	writeJSON(w, http.StatusOK, enrollNodeResponse{
		NodeID:    enr.UsedByNodeID,
		NodeName:  finalNodeName,
		NodeToken: nodeToken,
		Tags:      tags,
	})
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "node id is required")
		return
	}

	if _, err := s.store.GetNode(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "node not found")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	force := strings.EqualFold(r.URL.Query().Get("force"), "true") || r.URL.Query().Get("force") == "1"
	if !force {
		activeCount, err := s.store.CountActiveSessionsByNode(r.Context(), id)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if activeCount > 0 {
			writeJSONError(w, http.StatusConflict, fmt.Sprintf("node has %d active session(s); pass ?force=true to remove anyway", activeCount))
			return
		}
	}

	if err := s.store.RevokeNodeCredential(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.DisconnectNode(id)

	if err := s.store.DeleteNode(r.Context(), id); err != nil && !errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	log.Printf("[controlplane] node removed and revoked: id=%s force=%v", id, force)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleNodeSelfUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req nodeUpdateRequest
	if err := decodeJSONOptional(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), nodeUpdateTimeout)
	defer cancel()

	res, err := s.hub.SelfUpdateNode(callCtx, id, req.Version)
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleNodeUpdateBaseImage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req nodeUpdateBaseImageRequest
	if err := decodeJSONOptional(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), nodeCallTimeout)
	defer cancel()

	res, err := s.hub.UpdateNodeBaseImage(callCtx, id, req.RebuildLocally, req.Version)
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Network & SSH Discovery Helpers ---

func detectTailscaleInfo(ctx context.Context) (string, string) {
	bin, err := exec.LookPath("tailscale")
	if err != nil && runtime.GOOS == "darwin" {
		const macAppBin = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		if st, sErr := os.Stat(macAppBin); sErr == nil && !st.IsDir() {
			bin = macAppBin
			err = nil
		}
	}
	if err != nil {
		return "", ""
	}

	cmdCtx, cancel := context.WithTimeout(ctx, tailscaleProbeWait)
	defer cancel()

	out, err := exec.CommandContext(cmdCtx, bin, "status", "--json").Output()
	if err != nil || len(out) == 0 {
		return "", ""
	}

	var status struct {
		BackendState string `json:"BackendState"`
		Self         struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return "", ""
	}
	if status.BackendState != "" && !strings.EqualFold(status.BackendState, "Running") {
		return "", ""
	}

	dnsName := strings.TrimSuffix(strings.TrimSpace(status.Self.DNSName), ".")
	var tsIP string
	for _, rawIP := range status.Self.TailscaleIPs {
		ip := net.ParseIP(strings.TrimSpace(rawIP))
		if ip != nil && ip.To4() != nil {
			tsIP = ip.String()
			break
		}
	}
	if tsIP == "" && len(status.Self.TailscaleIPs) > 0 {
		tsIP = strings.TrimSpace(status.Self.TailscaleIPs[0])
	}
	return dnsName, tsIP
}

func detectLocalLANIPs(excludeIP string) []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var ips []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() {
				continue
			}
			s := v4.String()
			if excludeIP != "" && s == excludeIP {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			ips = append(ips, s)
		}
	}
	sort.Strings(ips)
	return ips
}

var ignoredSSHConfigHosts = map[string]struct{}{
	"github.com":      {},
	"ssh.github.com":  {},
	"gist.github.com": {},
	"gitlab.com":      {},
	"bitbucket.org":   {},
	"codeberg.org":    {},
	"sr.ht":           {},
	"git.sr.ht":       {},
}

func isIgnoredSSHConfigHost(alias string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(alias), "."))
	_, ignored := ignoredSSHConfigHosts[normalized]
	return ignored
}

func parseSSHConfigHosts(configPath string) []string {
	f, err := os.Open(configPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	seen := make(map[string]struct{})
	var hosts []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if !strings.EqualFold(fields[0], "Host") {
			continue
		}
		for _, alias := range fields[1:] {
			alias = strings.TrimSpace(alias)
			if alias == "" || strings.ContainsAny(alias, "*?!") || strings.HasPrefix(alias, "-") {
				continue
			}
			if isIgnoredSSHConfigHost(alias) {
				continue
			}
			if _, dup := seen[alias]; dup {
				continue
			}
			seen[alias] = struct{}{}
			hosts = append(hosts, alias)
		}
	}
	return hosts
}

// discoverSSHKeys lists paths to local SSH keys by scanning *.pub files and
// stripping the .pub suffix (verifying the companion key exists via os.Stat
// without ever reading any private key contents).
func discoverSSHKeys(sshDir string) []string {
	matches, err := filepath.Glob(filepath.Join(sshDir, "*.pub"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	var keys []string
	for _, pub := range matches {
		privPath := strings.TrimSuffix(pub, ".pub")
		if st, err := os.Stat(privPath); err == nil && !st.IsDir() {
			keys = append(keys, privPath)
		}
	}
	sort.Strings(keys)
	return keys
}

func isLoopbackListenAddr(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func extractListenPort(listenAddr, reqHost string) string {
	if listenAddr != "" {
		if _, p, err := net.SplitHostPort(listenAddr); err == nil && p != "" {
			return p
		}
	}
	if reqHost != "" {
		if _, p, err := net.SplitHostPort(reqHost); err == nil && p != "" {
			return p
		}
	}
	return "8090"
}

func requestBaseURL(r *http.Request) string {
	if r == nil || strings.TrimSpace(r.Host) == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + strings.TrimSpace(r.Host)
}

func httpToWSURL(httpURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(httpURL), "/")
	if strings.HasPrefix(trimmed, "https://") {
		trimmed = "wss://" + strings.TrimPrefix(trimmed, "https://")
	} else if strings.HasPrefix(trimmed, "http://") {
		trimmed = "ws://" + strings.TrimPrefix(trimmed, "http://")
	}
	if strings.HasSuffix(trimmed, "/ws/node") {
		return trimmed
	}
	return trimmed + "/ws/node"
}

func validateHTTPBaseURL(raw string) error {
	if raw == "" {
		return errors.New("server_http_url is required")
	}
	if strings.ContainsAny(raw, " \t\r\n'\"`$;&|<>\\\x00") {
		return errors.New("server_http_url contains invalid characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid server_http_url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("server_http_url must use http:// or https://")
	}
	if strings.TrimSpace(u.Host) == "" {
		return errors.New("server_http_url must include host")
	}
	return nil
}

func cleanTags(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{})
	for _, t := range raw {
		t = strings.TrimSpace(t)
		if t == "" || strings.ContainsAny(t, "\r\n\x00") {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func buildInstallCommand(serverHTTPURL, joinToken, nodeName string, tags []string, poolSizeGB int, skipBaseImage bool) string {
	args := buildInstallFlags(serverHTTPURL, joinToken, nodeName, tags, poolSizeGB, skipBaseImage, false)
	return fmt.Sprintf("curl -fsSL %s/install/node.sh | sudo bash -s -- %s", serverHTTPURL, strings.Join(args, " "))
}

func buildInstallFlags(serverHTTPURL, joinToken, nodeName string, tags []string, poolSizeGB int, skipBaseImage bool, alwaysQuote bool) []string {
	q := func(s string) string {
		if alwaysQuote || needsShellQuote(s) {
			return shellQuote(s)
		}
		return s
	}
	args := []string{
		"--server", q(serverHTTPURL),
		"--join-token", q(joinToken),
	}
	if nodeName != "" {
		args = append(args, "--name", q(nodeName))
	}
	if len(tags) > 0 {
		args = append(args, "--tags", q(strings.Join(tags, ",")))
	}
	if poolSizeGB > 0 {
		args = append(args, "--pool-size", fmt.Sprintf("%dGiB", poolSizeGB))
	}
	if skipBaseImage {
		args = append(args, "--skip-base-image")
	}
	return args
}

func needsShellQuote(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == '/' || r == ':' || r == ',' {
			continue
		}
		return true
	}
	return false
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
