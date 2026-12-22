package hub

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
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	defaultGitHubRepo    = "prometeucorp/open-litchi"
	enrollmentTTL        = 15 * time.Minute
	nodeUpdateTimeout    = 2 * time.Minute
	pendingNodeUpdateTTL = 5 * time.Minute
	tailscaleProbeWait   = 1500 * time.Millisecond
)

type RecommendedURL struct {
	Label   string `json:"label"`
	HTTPURL string `json:"http_url"`
	WSURL   string `json:"ws_url"`
}

// ServerCapabilities describes the active server feature set for CLI & Web UI discovery.
type ServerCapabilities struct {
	AutonomousEnabled     bool           `json:"autonomous_enabled"`
	BrainEnabled          bool           `json:"brain_enabled"`
	SSHTunnelEnabled      bool           `json:"ssh_tunnel_enabled"`
	LLMProxyEnabled       bool           `json:"llm_proxy_enabled"`
	PreviewWildcardDomain string         `json:"preview_wildcard_domain,omitempty"`
	PreviewScheme         string         `json:"preview_scheme,omitempty"`
	SupportedDrivers      []string       `json:"supported_drivers"`
	Extensions            map[string]any `json:"extensions,omitempty"`
}

type ServerInfo struct {
	Version           string              `json:"version"`
	Commit            string              `json:"commit"`
	BuildDate         string              `json:"build_date"`
	ListenAddr        string              `json:"listen_addr"`
	IsLoopbackOnly    bool                `json:"is_loopback_only"`
	PublicURL         string              `json:"public_url,omitempty"`
	TailscaleDNS      string              `json:"tailscale_dns,omitempty"`
	TailscaleIP       string              `json:"tailscale_ip,omitempty"`
	LANIPs            []string            `json:"lan_ips,omitempty"`
	RecommendedURLs   []RecommendedURL    `json:"recommended_urls"`
	GitHubRepo        string              `json:"github_repo"`
	SSHAvailable      bool                `json:"ssh_available"`
	SSHHosts          []string            `json:"ssh_hosts,omitempty"`
	SSHKeys           []string            `json:"ssh_keys,omitempty"`
	AutonomousEnabled bool                `json:"autonomous_enabled"`
	BrainEnabled      bool                `json:"brain_enabled"`
	Capabilities      *ServerCapabilities `json:"capabilities"`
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

type pendingBaseImageUpdate struct {
	version        string
	rebuildLocally bool
	expiresAt      time.Time
}

type nodeUpdateRequest struct {
	Version          string `json:"version"`
	IncludeBaseImage *bool  `json:"include_base_image,omitempty"`
	RebuildLocally   bool   `json:"rebuild_locally,omitempty"`
}

type nodeUpdateResponse struct {
	OK               bool   `json:"ok"`
	Message          string `json:"message"`
	DaemonRestarting bool   `json:"daemon_restarting,omitempty"`
	BaseImageQueued  bool   `json:"base_image_queued,omitempty"`
	BaseImageStarted bool   `json:"base_image_started,omitempty"`
}

type nodeUpdateBaseImageRequest struct {
	RebuildLocally bool   `json:"rebuild_locally"`
	Version        string `json:"version"`
}

type localGitSigningConfig struct {
	gpgFormat  string
	signingKey string
	gpgSign    string
}

// discoveryHooks allows deterministic unit testing of host discovery without
// shelling out or touching the user's real ~/.ssh directory.
type discoveryHooks struct {
	detectTailscale       func(ctx context.Context) (dns string, ip string)
	detectLANIPs          func(excludeIP string) []string
	lookPathSSH           func() bool
	sshDir                func() string
	detectLocalGit        func(ctx context.Context) (name string, email string)
	detectLocalGitSigning func(ctx context.Context) localGitSigningConfig
	detectGitHubCLI       func(ctx context.Context) (ghUserPayload, error)
	fetchGitHubUser       func(ctx context.Context, token string) (ghUserPayload, error)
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
		detectLocalGit:        defaultDetectLocalGit,
		detectLocalGitSigning: defaultDetectLocalGitSigning,
		detectGitHubCLI:       defaultDetectGitHubCLI,
		fetchGitHubUser:       defaultFetchGitHubUser,
	}
}

func (h *Hub) effectiveDiscoveryHooks() discoveryHooks {
	hooks := h.discovery
	if hooks.detectTailscale == nil &&
		hooks.detectLANIPs == nil &&
		hooks.lookPathSSH == nil &&
		hooks.sshDir == nil &&
		hooks.detectLocalGit == nil &&
		hooks.detectLocalGitSigning == nil &&
		hooks.detectGitHubCLI == nil &&
		hooks.fetchGitHubUser == nil {
		return defaultDiscoveryHooks()
	}
	return hooks
}

func (h *Hub) handleInstallNodeScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(installer.NodeInstallScript)
}

func (h *Hub) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	info := h.collectServerInfo(r.Context(), r)
	WriteJSON(w, http.StatusOK, info)
}

func (h *Hub) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := h.store.ListNodes(r.Context())
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, nodes)
}

func (h *Hub) collectServerInfo(ctx context.Context, r *http.Request) ServerInfo {
	hooks := h.discovery
	if hooks.detectTailscale == nil {
		hooks = defaultDiscoveryHooks()
	}

	listenAddr := strings.TrimSpace(h.cfg.ListenAddr)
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

	publicURL := strings.TrimRight(strings.TrimSpace(h.cfg.PublicURL), "/")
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

	h.capMu.RLock()
	autoEnabled := h.cfg.AutonomousEnabled
	brainEnabled := h.cfg.BrainEnabled
	llmEnabled := h.llmProxyEnabled
	var ext map[string]any
	if len(h.customCaps) > 0 {
		ext = make(map[string]any, len(h.customCaps))
		for k, v := range h.customCaps {
			ext[k] = v
		}
	}
	h.capMu.RUnlock()

	driverSet := map[string]struct{}{"incus": {}}
	for _, n := range h.nodeHub.OnlineNodes() {
		if d := strings.ToLower(strings.TrimSpace(n.Capabilities.Driver)); d != "" {
			driverSet[d] = struct{}{}
		}
		if p := strings.ToLower(strings.TrimSpace(n.Capabilities.Provider)); p != "" {
			driverSet[p] = struct{}{}
		}
	}
	drivers := make([]string, 0, len(driverSet))
	for d := range driverSet {
		drivers = append(drivers, d)
	}
	sort.Strings(drivers)

	caps := &ServerCapabilities{
		AutonomousEnabled:     autoEnabled,
		BrainEnabled:          brainEnabled,
		SSHTunnelEnabled:      true,
		LLMProxyEnabled:       llmEnabled,
		PreviewWildcardDomain: h.previewDomain,
		PreviewScheme:         h.previewScheme,
		SupportedDrivers:      drivers,
		Extensions:            ext,
	}

	return ServerInfo{
		Version:           version.Version,
		Commit:            version.Commit,
		BuildDate:         version.BuildDate,
		ListenAddr:        listenAddr,
		IsLoopbackOnly:    isLoopback,
		PublicURL:         publicURL,
		TailscaleDNS:      tsDNS,
		TailscaleIP:       tsIP,
		LANIPs:            lanIPs,
		RecommendedURLs:   recommended,
		GitHubRepo:        defaultGitHubRepo,
		SSHAvailable:      hooks.lookPathSSH(),
		SSHHosts:          sshHosts,
		SSHKeys:           sshKeys,
		AutonomousEnabled: autoEnabled,
		BrainEnabled:      brainEnabled,
		Capabilities:      caps,
	}
}

func (h *Hub) handleCreateNodeEnrollment(w http.ResponseWriter, r *http.Request) {
	var req createEnrollmentRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := h.createEnrollmentInternal(r.Context(), req, requestBaseURL(r))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	WriteJSON(w, http.StatusCreated, res)
}

func (h *Hub) createEnrollmentInternal(ctx context.Context, req createEnrollmentRequest, fallbackBaseURL string) (*createEnrollmentResponse, error) {
	serverHTTPURL := strings.TrimRight(strings.TrimSpace(req.ServerHTTPURL), "/")
	if serverHTTPURL == "" {
		serverHTTPURL = strings.TrimRight(strings.TrimSpace(h.cfg.PublicURL), "/")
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
	if err := h.store.CreateNodeEnrollment(ctx, enr); err != nil {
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

func (h *Hub) handleListNodeEnrollments(w http.ResponseWriter, r *http.Request) {
	list, err := h.store.ListNodeEnrollments(r.Context())
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, list)
}

func (h *Hub) handleEnrollNode(w http.ResponseWriter, r *http.Request) {
	var req enrollNodeRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	joinToken := strings.TrimSpace(req.JoinToken)
	if joinToken == "" {
		WriteJSONError(w, http.StatusUnauthorized, "join_token is required")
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

	enr, err := h.store.ConsumeNodeEnrollment(r.Context(), sha256Hex(joinToken), preNodeID, fallbackName, time.Now().UTC())
	if errors.Is(err, store.ErrEnrollmentInvalid) || errors.Is(err, store.ErrEnrollmentExpired) || errors.Is(err, store.ErrEnrollmentUsed) {
		WriteJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "failed to validate enrollment token")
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
		WriteJSONError(w, http.StatusInternalServerError, "failed to generate node credential")
		return
	}
	nodeToken := "litchi_node_" + rawNodeHex

	if err := h.store.UpsertNodeCredential(r.Context(), enr.UsedByNodeID, finalNodeName, sha256Hex(nodeToken)); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "failed to save node credential")
		return
	}

	log.Printf("[hub] node enrolled: id=%s name=%s enrollment=%s", enr.UsedByNodeID, finalNodeName, enr.ID)
	WriteJSON(w, http.StatusOK, enrollNodeResponse{
		NodeID:    enr.UsedByNodeID,
		NodeName:  finalNodeName,
		NodeToken: nodeToken,
		Tags:      tags,
	})
}

func (h *Hub) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		WriteJSONError(w, http.StatusBadRequest, "node id is required")
		return
	}

	if _, err := h.store.GetNode(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "node not found")
		return
	} else if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	force := isQueryTrue(r, "force")
	if !force {
		activeCount, err := h.store.CountActiveEnvironmentsByNode(r.Context(), id)
		if err != nil {
			WriteJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if activeCount > 0 {
			WriteJSONError(w, http.StatusConflict, fmt.Sprintf("node has %d active environment(s); pass ?force=true to remove anyway", activeCount))
			return
		}
	}

	if err := h.store.RevokeNodeCredential(r.Context(), id); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.nodeHub.DisconnectNode(id)

	h.clearPendingBaseImageUpdate(id)

	if err := h.store.DeleteNode(r.Context(), id); err != nil && !errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	log.Printf("[hub] node removed and revoked: id=%s force=%v", id, force)
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func normalizeVersionTag(v string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), "v")
}

func (h *Hub) setPendingBaseImageUpdate(nodeID string, pending pendingBaseImageUpdate) {
	h.watchMu.Lock()
	if h.pendingBaseImageUpdates == nil {
		h.pendingBaseImageUpdates = make(map[string]pendingBaseImageUpdate)
	}
	h.pendingBaseImageUpdates[nodeID] = pending
	h.watchMu.Unlock()
}

func (h *Hub) clearPendingBaseImageUpdate(nodeID string) {
	h.watchMu.Lock()
	delete(h.pendingBaseImageUpdates, nodeID)
	h.watchMu.Unlock()
}

func (h *Hub) takePendingBaseImageUpdate(nodeID string) (pendingBaseImageUpdate, bool) {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	pending, ok := h.pendingBaseImageUpdates[nodeID]
	if ok {
		delete(h.pendingBaseImageUpdates, nodeID)
	}
	return pending, ok
}

func (h *Hub) handleNodeRegistered(nodeID string, caps protocol.NodeCapabilities) {
	pending, ok := h.takePendingBaseImageUpdate(nodeID)
	if !ok || time.Now().After(pending.expiresAt) {
		return
	}
	if strings.EqualFold(strings.TrimSpace(caps.ProviderKind), "cloud") || caps.BaseImageUpdating {
		return
	}
	if !pending.rebuildLocally && pending.version != "" && caps.BaseImageReady && caps.BaseImageVersion != "" &&
		normalizeVersionTag(caps.BaseImageVersion) == normalizeVersionTag(pending.version) {
		return
	}

	h.SpawnBackground(func() {
		callCtx, cancel := context.WithTimeout(h.ctx, nodeCallTimeout)
		defer cancel()
		res, err := h.nodeHub.UpdateNodeBaseImage(callCtx, nodeID, pending.rebuildLocally, pending.version)
		if err != nil {
			log.Printf("[hub] chained VM image update failed on node %s (version=%q): %v", nodeID, pending.version, err)
			return
		}
		log.Printf("[hub] chained VM image update started on node %s (version=%q): %s", nodeID, pending.version, res.Message)
	})
}

func (h *Hub) handleNodeSelfUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req nodeUpdateRequest
	if err := DecodeJSONOptional(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	targetVersion := strings.TrimSpace(req.Version)
	includeBaseImage := true
	if req.IncludeBaseImage != nil {
		includeBaseImage = *req.IncludeBaseImage
	}

	caps, online := h.nodeHub.GetNodeCapabilities(id)
	if !online {
		WriteNodeRPCError(w, fmt.Errorf("%w: %s", ErrNodeOffline, id))
		return
	}

	isCloud := strings.EqualFold(strings.TrimSpace(caps.ProviderKind), "cloud")
	daemonMatches := targetVersion != "" && caps.Version != "" &&
		normalizeVersionTag(caps.Version) == normalizeVersionTag(targetVersion)
	imageMatches := !req.RebuildLocally && targetVersion != "" && caps.BaseImageReady && caps.BaseImageVersion != "" &&
		normalizeVersionTag(caps.BaseImageVersion) == normalizeVersionTag(targetVersion)
	imageNeedsUpdate := includeBaseImage && !isCloud && !imageMatches

	callCtx, cancel := context.WithTimeout(r.Context(), nodeUpdateTimeout)
	defer cancel()

	// If daemon is already on targetVersion and only the VM image needs updating,
	// skip restarting the daemon and go straight to updating the base VM image.
	if daemonMatches && imageNeedsUpdate {
		h.clearPendingBaseImageUpdate(id)
		res, err := h.nodeHub.UpdateNodeBaseImage(callCtx, id, req.RebuildLocally, targetVersion)
		if err != nil {
			WriteNodeRPCError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, nodeUpdateResponse{
			OK:               res.OK,
			Message:          res.Message,
			BaseImageStarted: true,
		})
		return
	}

	if imageNeedsUpdate {
		h.setPendingBaseImageUpdate(id, pendingBaseImageUpdate{
			version:        targetVersion,
			rebuildLocally: req.RebuildLocally,
			expiresAt:      time.Now().Add(pendingNodeUpdateTTL),
		})
	} else {
		h.clearPendingBaseImageUpdate(id)
	}

	res, err := h.nodeHub.SelfUpdateNode(callCtx, id, targetVersion)
	if err != nil {
		h.clearPendingBaseImageUpdate(id)
		WriteNodeRPCError(w, err)
		return
	}

	msg := res.Message
	if imageNeedsUpdate {
		msg = fmt.Sprintf("%s; VM image will update automatically after reconnect", strings.TrimSuffix(msg, "."))
	}
	WriteJSON(w, http.StatusOK, nodeUpdateResponse{
		OK:               res.OK,
		Message:          msg,
		DaemonRestarting: true,
		BaseImageQueued:  imageNeedsUpdate,
	})
}

func (h *Hub) handleNodeUpdateBaseImage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req nodeUpdateBaseImageRequest
	if err := DecodeJSONOptional(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	h.clearPendingBaseImageUpdate(id)

	callCtx, cancel := context.WithTimeout(r.Context(), nodeCallTimeout)
	defer cancel()

	res, err := h.nodeHub.UpdateNodeBaseImage(callCtx, id, req.RebuildLocally, req.Version)
	if err != nil {
		WriteNodeRPCError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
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

func isQueryTrue(r *http.Request, key string) bool {
	if r == nil {
		return false
	}
	v := strings.TrimSpace(r.URL.Query().Get(key))
	return strings.EqualFold(v, "true") || v == "1"
}
