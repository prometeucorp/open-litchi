package node

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/prometeucorp/open-litchi/internal/version"
)

const (
	defaultReleaseRepo            = "prometeucorp/open-litchi"
	defaultGitHubAPIBase          = "https://api.github.com"
	defaultGitHubDownload         = "https://github.com"
	defaultBuildBaseScript        = "/opt/open-litchi/vm-image/build-base.sh"
	defaultVMAgentBundleBin       = "/opt/open-litchi/litchi-vm-agent"
	defaultMCPBundleDir           = "/opt/open-litchi/litchi-mcp"
	defaultIncusStoragePool       = "litchi-pool"
	defaultBaseImageVersionFile   = "/var/lib/litchi/base-image-version"
	defaultProgressHeartbeatEvery = 1500 * time.Millisecond
	defaultHeadProbeTimeout       = 5 * time.Second
	maxSelfUpdateBinaryBytes      = 200 << 20 // 200 MiB safety cap
)

var (
	validReleaseTagRe        = regexp.MustCompile(`^[A-Za-z0-9._\-]+$`)
	errBaseImageImportFailed = errors.New("base image import failed")
)

// SelfUpdateHooks configures endpoints and filesystem/process hooks for node
// self-update and base-image update RPCs (overridable in unit tests).
type SelfUpdateHooks struct {
	GitHubRepo                string
	GitHubAPIBase             string
	GitHubDownloadBase        string
	TargetOS                  string
	TargetArch                string
	BinaryPath                string
	RestartDelay              time.Duration
	RestartFunc               func()
	HTTPClient                *http.Client
	BuildBaseScript           string
	BaseImageCheckFn          func(ctx context.Context, alias string) bool
	BaseImageImportFn         func(ctx context.Context, tarPath, alias string) error
	BaseImageVersionFile      string
	ProgressHeartbeatInterval time.Duration
	OnHeartbeat               func(protocol.NodeCapabilities)
}

func (d *Daemon) effectiveUpdateHooks() SelfUpdateHooks {
	h := d.cfg.UpdateHooks
	if h.GitHubRepo == "" {
		h.GitHubRepo = defaultReleaseRepo
	}
	if h.GitHubAPIBase == "" {
		h.GitHubAPIBase = defaultGitHubAPIBase
	}
	h.GitHubAPIBase = strings.TrimRight(h.GitHubAPIBase, "/")
	if h.GitHubDownloadBase == "" {
		h.GitHubDownloadBase = defaultGitHubDownload
	}
	h.GitHubDownloadBase = strings.TrimRight(h.GitHubDownloadBase, "/")
	if h.TargetOS == "" {
		h.TargetOS = runtime.GOOS
	}
	if h.TargetArch == "" {
		h.TargetArch = runtime.GOARCH
	}
	if h.RestartDelay <= 0 {
		h.RestartDelay = 500 * time.Millisecond
	}
	if h.RestartFunc == nil {
		h.RestartFunc = func() {
			os.Exit(0)
		}
	}
	if h.HTTPClient == nil {
		h.HTTPClient = &http.Client{Timeout: 2 * time.Minute}
	}
	if h.BuildBaseScript == "" {
		h.BuildBaseScript = defaultBuildBaseScript
	}
	if h.ProgressHeartbeatInterval <= 0 {
		h.ProgressHeartbeatInterval = defaultProgressHeartbeatEvery
	}
	return h
}

func (d *Daemon) baseImageVersionFile(hooks SelfUpdateHooks) string {
	if p := strings.TrimSpace(hooks.BaseImageVersionFile); p != "" {
		return p
	}
	if d.cfg.Driver != nil && d.cfg.Driver.Name() == "mock" {
		return ""
	}
	return defaultBaseImageVersionFile
}

func (d *Daemon) snapshotBaseImageProgress() baseImageProgressState {
	d.updateMu.Lock()
	defer d.updateMu.Unlock()
	return d.baseImgProgress
}

func (d *Daemon) resolveBaseImageVersion(ready bool, infoText, memVersion string) string {
	if !ready {
		return ""
	}
	hooks := d.effectiveUpdateHooks()
	if path := d.baseImageVersionFile(hooks); path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	if v := strings.TrimSpace(memVersion); v != "" {
		return v
	}
	if strings.Contains(strings.ToLower(infoText), "antigravity") {
		return "v0.1.3+"
	}
	return ""
}

func (d *Daemon) writeBaseImageVersionFile(hooks SelfUpdateHooks, ver string) {
	ver = strings.TrimSpace(ver)
	if ver == "" {
		return
	}
	path := d.baseImageVersionFile(hooks)
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		d.logger.Printf("warning: create dir for base image version file %s: %v", path, err)
		return
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmpPath, []byte(ver+"\n"), 0o644); err != nil {
		d.logger.Printf("warning: write base image version file %s: %v", path, err)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		d.logger.Printf("warning: rename base image version file %s: %v", path, err)
	}
}

func computeProgressPct(downloaded, total int64) int {
	if total <= 0 || downloaded <= 0 {
		return 0
	}
	pct := int((downloaded * 100) / total)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func (d *Daemon) setBaseImagePhase(phase string, pct int, downloaded, total int64) {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	d.updateMu.Lock()
	d.baseImgProgress.updating = true
	d.baseImgProgress.phase = phase
	d.baseImgProgress.progressPct = pct
	d.baseImgProgress.downloadedBytes = downloaded
	d.baseImgProgress.totalBytes = total
	d.baseImgProgress.lastError = ""
	d.updateMu.Unlock()
	d.sendImmediateHeartbeat()
}

func (d *Daemon) updateBaseImageDownloadProgress(downloaded, total int64) {
	pct := computeProgressPct(downloaded, total)
	d.updateMu.Lock()
	d.baseImgProgress.updating = true
	d.baseImgProgress.phase = "downloading"
	d.baseImgProgress.downloadedBytes = downloaded
	if total > 0 {
		d.baseImgProgress.totalBytes = total
	}
	d.baseImgProgress.progressPct = pct
	d.updateMu.Unlock()
}

func (d *Daemon) completeBaseImageUpdateSuccess(hooks SelfUpdateHooks, installedVersion string) {
	installedVersion = strings.TrimSpace(installedVersion)
	if installedVersion != "" {
		d.writeBaseImageVersionFile(hooks, installedVersion)
	}
	d.updateMu.Lock()
	d.baseImgUpdating = false
	d.baseImgProgress.updating = false
	d.baseImgProgress.phase = ""
	d.baseImgProgress.progressPct = 0
	d.baseImgProgress.downloadedBytes = 0
	d.baseImgProgress.totalBytes = 0
	d.baseImgProgress.lastError = ""
	if installedVersion != "" {
		d.baseImgProgress.version = installedVersion
	}
	d.updateMu.Unlock()
	d.invalidateBaseImageCache()
	d.sendImmediateHeartbeat()
}

func (d *Daemon) completeBaseImageUpdateError(errMsg string) {
	concise := conciseUpdateError(errMsg)
	d.updateMu.Lock()
	d.baseImgUpdating = false
	d.baseImgProgress.updating = false
	d.baseImgProgress.phase = "error"
	d.baseImgProgress.progressPct = 0
	d.baseImgProgress.downloadedBytes = 0
	d.baseImgProgress.totalBytes = 0
	d.baseImgProgress.lastError = concise
	d.updateMu.Unlock()
	d.invalidateBaseImageCache()
	d.sendImmediateHeartbeat()
}

func conciseUpdateError(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return "base image update failed"
	}
	msg := strings.Join(fields, " ")
	const maxLen = 240
	if len(msg) > maxLen {
		return msg[:maxLen-3] + "..."
	}
	return msg
}

func (d *Daemon) handleSelfUpdate(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.NodeSelfUpdateParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return nil, fmt.Errorf("invalid self_update params: %w", err)
		}
	}

	d.updateMu.Lock()
	if d.baseImgUpdating || d.baseImgProgress.updating {
		d.updateMu.Unlock()
		return nil, errors.New("Cannot restart node daemon while a VM image update is in progress")
	}
	if d.selfUpdating {
		d.updateMu.Unlock()
		return nil, errors.New("self-update already in progress")
	}
	d.selfUpdating = true
	d.updateMu.Unlock()

	defer func() {
		d.updateMu.Lock()
		d.selfUpdating = false
		d.updateMu.Unlock()
	}()

	hooks := d.effectiveUpdateHooks()
	tag, err := resolveReleaseTag(ctx, hooks, strings.TrimSpace(params.Version))
	if err != nil {
		return nil, err
	}

	binPath := strings.TrimSpace(hooks.BinaryPath)
	if binPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve current executable: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			binPath = resolved
		} else {
			binPath = exe
		}
	}

	ver := strings.TrimPrefix(tag, "v")
	tarballName := fmt.Sprintf("litchi-node_%s_%s_%s.tar.gz", ver, hooks.TargetOS, hooks.TargetArch)
	checksumsURL := fmt.Sprintf("%s/%s/releases/download/%s/checksums.txt", hooks.GitHubDownloadBase, hooks.GitHubRepo, tag)
	tarballURL := fmt.Sprintf("%s/%s/releases/download/%s/%s", hooks.GitHubDownloadBase, hooks.GitHubRepo, tag, tarballName)

	d.logger.Printf("starting self-update to %s (%s)", tag, tarballName)

	expectedSHA, err := fetchExpectedSHA256(ctx, hooks.HTTPClient, checksumsURL, tarballName)
	if err != nil {
		return nil, fmt.Errorf("fetch checksum for %s: %w", tarballName, err)
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(binPath), ".litchi-update-*")
	if err != nil {
		return nil, fmt.Errorf("create update temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tarballPath := filepath.Join(tmpDir, tarballName)
	gotSHA, err := downloadAndHashFile(ctx, hooks.HTTPClient, tarballURL, tarballPath)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", tarballName, err)
	}
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return nil, fmt.Errorf("checksum mismatch for %s: got %s, expected %s", tarballName, gotSHA, expectedSHA)
	}

	stagedBinPath := filepath.Join(filepath.Dir(binPath), fmt.Sprintf(".%s.new.%d", filepath.Base(binPath), os.Getpid()))
	if err := extractBinaryFromTarGz(tarballPath, "litchi-node", stagedBinPath); err != nil {
		_ = os.Remove(stagedBinPath)
		return nil, fmt.Errorf("extract litchi-node binary: %w", err)
	}

	if err := os.Rename(stagedBinPath, binPath); err != nil {
		_ = os.Remove(stagedBinPath)
		return nil, fmt.Errorf("replace binary %s: %w", binPath, err)
	}

	d.logger.Printf("self-update to %s installed at %s; exiting cleanly for service restart", tag, binPath)
	time.AfterFunc(hooks.RestartDelay, hooks.RestartFunc)

	return &protocol.NodeActionResponse{
		OK:      true,
		Message: fmt.Sprintf("Updated to %s, restarting", tag),
	}, nil
}

func (d *Daemon) handleUpdateBaseImage(ctx context.Context, rawParams json.RawMessage) (any, error) {
	var params protocol.NodeUpdateBaseImageParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return nil, fmt.Errorf("invalid update_base_image params: %w", err)
		}
	}

	hooks := d.effectiveUpdateHooks()
	_, hasImgMgr := d.cfg.Driver.(sandbox.ImageManager)
	if !hasImgMgr && hooks.BaseImageImportFn == nil {
		d.invalidateBaseImageCache()
		driverName := "driver"
		if d.cfg.Driver != nil {
			driverName = d.cfg.Driver.Name()
		}
		return &protocol.NodeActionResponse{
			OK:      true,
			Message: fmt.Sprintf("Driver %s manages base images externally; no local import required", driverName),
		}, nil
	}

	d.updateMu.Lock()
	if d.selfUpdating {
		d.updateMu.Unlock()
		return nil, errors.New("Cannot update base VM image while node self-update is in progress")
	}
	if d.baseImgUpdating || d.baseImgProgress.updating {
		d.updateMu.Unlock()
		return &protocol.NodeActionResponse{
			OK:      true,
			Message: "Base image update already in progress",
		}, nil
	}
	initialPhase := "downloading"
	if params.RebuildLocally {
		initialPhase = "building"
	}
	d.baseImgUpdating = true
	d.baseImgProgress.updating = true
	d.baseImgProgress.phase = initialPhase
	d.baseImgProgress.progressPct = 0
	d.baseImgProgress.downloadedBytes = 0
	d.baseImgProgress.totalBytes = 0
	d.baseImgProgress.lastError = ""
	d.updateMu.Unlock()

	go d.runBaseImageUpdate(d.runContext(), params)

	return &protocol.NodeActionResponse{
		OK:      true,
		Message: "Base image update started",
	}, nil
}

func (d *Daemon) runBaseImageUpdate(parentCtx context.Context, params protocol.NodeUpdateBaseImageParams) {
	completed := false
	defer func() {
		if !completed {
			d.completeBaseImageUpdateError("base image update aborted unexpectedly")
		}
	}()

	hooks := d.effectiveUpdateHooks()
	alias := d.cfg.BaseImageVM
	if alias == "" {
		alias = defaultBaseImageVM
	}

	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Minute)
	defer cancel()

	var prebuiltErr error
	if !params.RebuildLocally {
		d.setBaseImagePhase("downloading", 0, 0, 0)
		tag, err := d.tryImportPrebuiltBaseImage(ctx, hooks, alias, strings.TrimSpace(params.Version))
		if err == nil {
			d.logger.Printf("prebuilt base image %q (%s) imported successfully", alias, tag)
			completed = true
			d.completeBaseImageUpdateSuccess(hooks, tag)
			return
		}
		prebuiltErr = err
		if errors.Is(err, errBaseImageImportFailed) || ctx.Err() != nil {
			d.logger.Printf("prebuilt base image %q update failed: %v", alias, err)
			completed = true
			d.completeBaseImageUpdateError(err.Error())
			return
		}
		d.logger.Printf("prebuilt base image import unavailable (%v); falling back to local build", err)
	}

	if _, err := os.Stat(hooks.BuildBaseScript); err != nil {
		d.logger.Printf("base image build script not found at %s: %v", hooks.BuildBaseScript, err)
		errMsg := fmt.Sprintf("local build script not found at %s", hooks.BuildBaseScript)
		if prebuiltErr != nil {
			errMsg = prebuiltErr.Error()
		}
		completed = true
		d.completeBaseImageUpdateError(errMsg)
		return
	}

	d.setBaseImagePhase("building", 0, 0, 0)
	d.logger.Printf("building base image %q locally via %s", alias, hooks.BuildBaseScript)
	cmd := exec.CommandContext(
		ctx,
		"bash",
		hooks.BuildBaseScript,
		"--mode", "vm",
		"--alias", alias,
		"--vm-agent-bin", defaultVMAgentBundleBin,
		"--mcp-dir", defaultMCPBundleDir,
		"--storage", defaultIncusStoragePool,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		d.logger.Printf("local base image build failed: %v (%s)", err, tailString(string(out), 400))
		msg := fmt.Sprintf("local base image build failed: %v", err)
		if detail := tailString(string(out), 180); detail != "" {
			msg = fmt.Sprintf("%s (%s)", msg, detail)
		}
		completed = true
		d.completeBaseImageUpdateError(msg)
		return
	}

	builtVersion := strings.TrimSpace(params.Version)
	if builtVersion == "" || strings.EqualFold(builtVersion, "latest") {
		builtVersion = strings.TrimSpace(version.Version)
	}
	d.logger.Printf("local base image %q built successfully (version=%s)", alias, builtVersion)
	completed = true
	d.completeBaseImageUpdateSuccess(hooks, builtVersion)
}

func (d *Daemon) tryImportPrebuiltBaseImage(ctx context.Context, hooks SelfUpdateHooks, alias, requestedVersion string) (string, error) {
	tag, err := resolveReleaseTag(ctx, hooks, requestedVersion)
	if err != nil {
		return "", err
	}

	arch := hooks.TargetArch
	baseAsset := fmt.Sprintf("litchi-base-vm-linux-%s.tar.zst", arch)
	shaAsset := fmt.Sprintf("litchi-base-vm-linux-%s.sha256", arch)
	baseURL := fmt.Sprintf("%s/%s/releases/download/%s", hooks.GitHubDownloadBase, hooks.GitHubRepo, tag)

	expectedSHA, err := fetchExpectedSHA256(ctx, hooks.HTTPClient, baseURL+"/"+shaAsset, baseAsset)
	if err != nil {
		return "", err
	}

	tmpDir, err := os.MkdirTemp("", "litchi-base-img-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	imgPath := filepath.Join(tmpDir, baseAsset)
	dlClient := &http.Client{Timeout: 20 * time.Minute}
	if hooks.HTTPClient != nil && hooks.HTTPClient.Transport != nil {
		dlClient.Transport = hooks.HTTPClient.Transport
	}

	assetURL := baseURL + "/" + baseAsset
	probe := probeBaseImageDownload(ctx, dlClient, assetURL)
	tracker := &downloadProgressTracker{
		daemon:        d,
		totalBytes:    probe.totalBytes,
		interval:      hooks.ProgressHeartbeatInterval,
		lastHeartbeat: time.Now(),
	}
	if probe.totalBytes > 0 {
		d.setBaseImagePhase("downloading", 0, 0, probe.totalBytes)
	}

	var gotSHA string
	if probe.useSplit {
		gotSHA, err = downloadSplitPartsAndHashWithProgress(ctx, dlClient, assetURL, imgPath, tracker)
		if err != nil {
			return "", fmt.Errorf("download prebuilt base image: %w", err)
		}
	} else {
		gotSHA, err = downloadAndHashFileWithProgress(ctx, dlClient, assetURL, imgPath, tracker)
		if err != nil {
			// Fall back to split chunks (.part.aa, .part.ab, ...) per release contract.
			tracker.reset(0)
			gotSHA, err = downloadSplitPartsAndHashWithProgress(ctx, dlClient, assetURL, imgPath, tracker)
			if err != nil {
				return "", fmt.Errorf("download prebuilt base image: %w", err)
			}
		}
	}

	downloaded := tracker.downloaded
	total := tracker.totalBytes
	if total <= 0 && downloaded > 0 {
		total = downloaded
	}

	d.setBaseImagePhase("verifying", 100, downloaded, total)
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return "", fmt.Errorf("base image checksum mismatch: got %s, expected %s", gotSHA, expectedSHA)
	}

	d.setBaseImagePhase("importing", 100, downloaded, total)
	if hooks.BaseImageImportFn != nil {
		if err := hooks.BaseImageImportFn(ctx, imgPath, alias); err != nil {
			return "", fmt.Errorf("%w: %v", errBaseImageImportFailed, err)
		}
		return tag, nil
	}
	im, ok := d.cfg.Driver.(sandbox.ImageManager)
	if !ok {
		return "", fmt.Errorf("%w: %v", errBaseImageImportFailed, sandbox.ErrUnsupported)
	}
	if err := im.ImportBaseImage(ctx, imgPath, alias); err != nil {
		return "", fmt.Errorf("%w: %v", errBaseImageImportFailed, err)
	}
	return tag, nil
}

func (d *Daemon) sendImmediateHeartbeat() {
	hooks := d.effectiveUpdateHooks()
	srvRPC := d.getServerRPC()
	if srvRPC == nil && hooks.OnHeartbeat == nil {
		return
	}
	hbCtx, cancel := context.WithTimeout(d.runContext(), 10*time.Second)
	defer cancel()
	caps := d.collectCapabilities(hbCtx, nil)
	if hooks.OnHeartbeat != nil {
		hooks.OnHeartbeat(caps)
	}
	if srvRPC == nil {
		return
	}
	_ = srvRPC.Notify(protocol.RPCServerNodeHeartbeat, protocol.NodeHeartbeatParams{
		NodeID:       d.cfg.NodeID,
		Capabilities: caps,
		Timestamp:    time.Now().UTC(),
	})
}

func resolveReleaseTag(ctx context.Context, hooks SelfUpdateHooks, requested string) (string, error) {
	if requested != "" && !strings.EqualFold(requested, "latest") {
		if !validReleaseTagRe.MatchString(requested) || strings.Contains(requested, "..") {
			return "", fmt.Errorf("invalid target version %q", requested)
		}
		return requested, nil
	}

	fetchTag := func(endpoint string, isList bool) (string, int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", 0, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "open-litchi-node")
		resp, err := hooks.HTTPClient.Do(req)
		if err != nil {
			return "", 0, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", resp.StatusCode, err
		}
		if resp.StatusCode != http.StatusOK {
			return "", resp.StatusCode, fmt.Errorf("github releases API returned %d", resp.StatusCode)
		}
		if !isList {
			var rel struct {
				TagName string `json:"tag_name"`
			}
			if err := json.Unmarshal(body, &rel); err != nil {
				return "", resp.StatusCode, err
			}
			if strings.TrimSpace(rel.TagName) == "" {
				return "", resp.StatusCode, errors.New("empty tag_name in release response")
			}
			return strings.TrimSpace(rel.TagName), resp.StatusCode, nil
		}
		var list []struct {
			TagName string `json:"tag_name"`
			Draft   bool   `json:"draft"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return "", resp.StatusCode, err
		}
		for _, r := range list {
			if !r.Draft && strings.TrimSpace(r.TagName) != "" {
				return strings.TrimSpace(r.TagName), resp.StatusCode, nil
			}
		}
		return "", resp.StatusCode, errors.New("no published releases found")
	}

	latestURL := fmt.Sprintf("%s/repos/%s/releases/latest", hooks.GitHubAPIBase, hooks.GitHubRepo)
	tag, status, err := fetchTag(latestURL, false)
	if err == nil {
		return tag, nil
	}
	if status == http.StatusNotFound {
		listURL := fmt.Sprintf("%s/repos/%s/releases?per_page=10", hooks.GitHubAPIBase, hooks.GitHubRepo)
		tag, _, listErr := fetchTag(listURL, true)
		if listErr == nil {
			return tag, nil
		}
		return "", fmt.Errorf("resolve latest release: %w", listErr)
	}
	return "", fmt.Errorf("resolve latest release: %w", err)
}

func fetchExpectedSHA256(ctx context.Context, client *http.Client, checksumURL, filename string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "open-litchi-node")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, checksumURL)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", err
	}
	return parseSHA256FromChecksums(string(body), filename)
}

func parseSHA256FromChecksums(raw, filename string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if name == filename || filepath.Base(name) == filename {
			if len(sum) != 64 {
				return "", fmt.Errorf("invalid sha256 length for %s", filename)
			}
			if _, err := hex.DecodeString(sum); err != nil {
				return "", fmt.Errorf("invalid sha256 hex for %s", filename)
			}
			return sum, nil
		}
	}
	return "", fmt.Errorf("checksum entry for %s not found", filename)
}

type baseImageProbeResult struct {
	useSplit   bool
	totalBytes int64
}

func probeBaseImageDownload(ctx context.Context, client *http.Client, singleURL string) baseImageProbeResult {
	headSize := func(rawURL string) (status int, length int64, ok bool) {
		probeCtx, cancel := context.WithTimeout(ctx, defaultHeadProbeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(probeCtx, http.MethodHead, rawURL, nil)
		if err != nil {
			return 0, 0, false
		}
		req.Header.Set("User-Agent", "open-litchi-node")
		resp, err := client.Do(req)
		if err != nil {
			return 0, 0, false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.ContentLength, true
	}

	status, length, ok := headSize(singleURL)
	if !ok {
		return baseImageProbeResult{}
	}
	if status == http.StatusOK {
		if length < 0 {
			length = 0
		}
		return baseImageProbeResult{useSplit: false, totalBytes: length}
	}
	if status != http.StatusNotFound {
		return baseImageProbeResult{}
	}

	var total int64
	partsFound := 0
	allKnown := true
	for i := 0; i < 26*26; i++ {
		if ctx.Err() != nil {
			break
		}
		suffix := string([]byte{byte('a' + i/26), byte('a' + i%26)})
		partURL := singleURL + ".part." + suffix
		pStatus, pLen, pOK := headSize(partURL)
		if !pOK {
			allKnown = false
			break
		}
		if pStatus == http.StatusNotFound {
			break
		}
		if pStatus != http.StatusOK {
			allKnown = false
			break
		}
		partsFound++
		if pLen > 0 {
			total += pLen
		} else {
			allKnown = false
		}
	}
	if partsFound == 0 {
		return baseImageProbeResult{}
	}
	if !allKnown {
		total = 0
	}
	return baseImageProbeResult{useSplit: true, totalBytes: total}
}

type downloadProgressTracker struct {
	daemon        *Daemon
	totalBytes    int64
	downloaded    int64
	interval      time.Duration
	lastHeartbeat time.Time
}

func (t *downloadProgressTracker) reset(total int64) {
	if t == nil {
		return
	}
	t.downloaded = 0
	t.totalBytes = total
	t.daemon.updateBaseImageDownloadProgress(0, total)
}

func (t *downloadProgressTracker) setTotal(n int64) {
	if t == nil || n <= 0 || t.totalBytes > 0 {
		return
	}
	t.totalBytes = n
	t.daemon.updateBaseImageDownloadProgress(t.downloaded, t.totalBytes)
	t.lastHeartbeat = time.Now()
	t.daemon.sendImmediateHeartbeat()
}

func (t *downloadProgressTracker) add(n int64) {
	if t == nil || n <= 0 {
		return
	}
	t.downloaded += n
	t.daemon.updateBaseImageDownloadProgress(t.downloaded, t.totalBytes)
	if t.interval > 0 && time.Since(t.lastHeartbeat) >= t.interval {
		t.lastHeartbeat = time.Now()
		t.daemon.sendImmediateHeartbeat()
	}
}

type progressReader struct {
	r       io.Reader
	tracker *downloadProgressTracker
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 && pr.tracker != nil {
		pr.tracker.add(int64(n))
	}
	return n, err
}

func downloadAndHashFile(ctx context.Context, client *http.Client, rawURL, destPath string) (string, error) {
	return downloadAndHashFileWithProgress(ctx, client, rawURL, destPath, nil)
}

func downloadAndHashFileWithProgress(ctx context.Context, client *http.Client, rawURL, destPath string, tracker *downloadProgressTracker) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "open-litchi-node")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, rawURL)
	}
	if tracker != nil && resp.ContentLength > 0 {
		tracker.setTotal(resp.ContentLength)
	}

	out, err := os.Create(destPath)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var bodyReader io.Reader = resp.Body
	if tracker != nil {
		bodyReader = &progressReader{r: resp.Body, tracker: tracker}
	}
	if _, err := io.Copy(io.MultiWriter(out, h), bodyReader); err != nil {
		_ = out.Close()
		_ = os.Remove(destPath)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(destPath)
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func downloadSplitPartsAndHash(ctx context.Context, client *http.Client, baseAssetURL, destPath string) (string, error) {
	return downloadSplitPartsAndHashWithProgress(ctx, client, baseAssetURL, destPath, nil)
}

func downloadSplitPartsAndHashWithProgress(ctx context.Context, client *http.Client, baseAssetURL, destPath string, tracker *downloadProgressTracker) (string, error) {
	out, err := os.Create(destPath)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	partsFound := 0

	for i := 0; i < 26*26; i++ {
		suffix := string([]byte{byte('a' + i/26), byte('a' + i%26)})
		partURL := baseAssetURL + ".part." + suffix
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, partURL, nil)
		if err != nil {
			_ = out.Close()
			_ = os.Remove(destPath)
			return "", err
		}
		req.Header.Set("User-Agent", "open-litchi-node")
		resp, err := client.Do(req)
		if err != nil {
			_ = out.Close()
			_ = os.Remove(destPath)
			return "", err
		}
		if resp.StatusCode == http.StatusNotFound {
			_ = resp.Body.Close()
			if partsFound == 0 {
				_ = out.Close()
				_ = os.Remove(destPath)
				return "", errors.New("no single or split base image assets found")
			}
			break
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			_ = out.Close()
			_ = os.Remove(destPath)
			return "", fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, partURL)
		}
		var bodyReader io.Reader = resp.Body
		if tracker != nil {
			bodyReader = &progressReader{r: resp.Body, tracker: tracker}
		}
		if _, err := io.Copy(io.MultiWriter(out, h), bodyReader); err != nil {
			_ = resp.Body.Close()
			_ = out.Close()
			_ = os.Remove(destPath)
			return "", err
		}
		_ = resp.Body.Close()
		partsFound++
	}

	if err := out.Close(); err != nil {
		_ = os.Remove(destPath)
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func extractBinaryFromTarGz(tarGzPath, binaryName, destPath string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != binaryName {
			continue
		}
		if hdr.Size > maxSelfUpdateBinaryBytes {
			return fmt.Errorf("binary %s exceeds maximum size", binaryName)
		}

		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, io.LimitReader(tr, maxSelfUpdateBinaryBytes+1)); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	}

	return fmt.Errorf("binary %q not found in archive", binaryName)
}

func tailString(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[len(s)-maxLen:]
}
