package node

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sandbox"
	"github.com/prometeucorp/open-litchi/internal/sandbox/mock"
	"github.com/prometeucorp/open-litchi/internal/version"
)

func buildTestTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(data)),
		}); err != nil {
			t.Fatalf("tar WriteHeader: %v", err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar Write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

func TestCollectCapabilitiesReportsVersionArchAndBaseImage(t *testing.T) {
	d := New(Config{
		NodeID:      "cap-node",
		NodeName:    "Cap Node",
		Driver:      mock.New(mock.Config{BaseDir: t.TempDir()}),
		BaseImageVM: "litchi-base-vm",
	})

	caps := d.collectCapabilities(context.Background(), []string{})
	if caps.Version != version.Version {
		t.Fatalf("caps.Version = %q, want %q", caps.Version, version.Version)
	}
	if caps.Arch != runtime.GOARCH {
		t.Fatalf("caps.Arch = %q, want %q", caps.Arch, runtime.GOARCH)
	}
	if caps.BaseImageName != "litchi-base-vm" {
		t.Fatalf("caps.BaseImageName = %q, want litchi-base-vm", caps.BaseImageName)
	}
	if !caps.BaseImageReady {
		t.Fatal("expected BaseImageReady=true for mock driver (no ImageManager)")
	}
	if caps.Provider != "mock" || caps.ProviderKind != "self_hosted" || !caps.SupportsSnapshots || !caps.SupportsHibernate {
		t.Fatalf("unexpected driver capability projection: %+v", caps)
	}
	if caps.AutonomousSupported {
		t.Fatal("expected AutonomousSupported=false before L2 plugin attaches")
	}
	d.SetAutonomousSupported(true)
	caps2 := d.collectCapabilities(context.Background(), []string{})
	if !caps2.AutonomousSupported {
		t.Fatal("expected AutonomousSupported=true after SetAutonomousSupported(true)")
	}
}

func TestHandleSelfUpdateVerifiesChecksumAndReplacesBinaryAtomically(t *testing.T) {
	const (
		tag        = "v0.2.0"
		oldContent = "old-litchi-node-binary"
		newContent = "new-litchi-node-binary-v0.2.0"
	)

	tarballBytes := buildTestTarGz(t, map[string][]byte{
		"litchi-node": []byte(newContent),
		"README.md":   []byte("readme"),
	})
	sum := sha256.Sum256(tarballBytes)
	validSHA := hex.EncodeToString(sum[:])

	tarballName := fmt.Sprintf("litchi-node_0.2.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)

	var serveBadChecksum atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/prometeucorp/open-litchi/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
		case "/prometeucorp/open-litchi/releases/download/" + tag + "/checksums.txt":
			sha := validSHA
			if serveBadChecksum.Load() {
				sha = strings.Repeat("0", 64)
			}
			_, _ = fmt.Fprintf(w, "%s  %s\n", sha, tarballName)
		case "/prometeucorp/open-litchi/releases/download/" + tag + "/" + tarballName:
			_, _ = w.Write(tarballBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	binPath := filepath.Join(t.TempDir(), "litchi-node")
	if err := os.WriteFile(binPath, []byte(oldContent), 0o755); err != nil {
		t.Fatalf("write old binary: %v", err)
	}

	restarted := make(chan struct{}, 1)
	d := New(Config{
		NodeID:   "selfupd-node",
		NodeName: "SelfUpd",
		Driver:   mock.New(mock.Config{BaseDir: t.TempDir()}),
		UpdateHooks: SelfUpdateHooks{
			GitHubAPIBase:      ts.URL,
			GitHubDownloadBase: ts.URL,
			BinaryPath:         binPath,
			RestartDelay:       20 * time.Millisecond,
			RestartFunc:        func() { restarted <- struct{}{} },
		},
	})

	// 1. Checksum mismatch must fail and leave existing binary intact!
	serveBadChecksum.Store(true)
	if _, err := d.handleSelfUpdate(context.Background(), nil); err == nil {
		t.Fatal("expected checksum mismatch to fail")
	}
	gotAfterFail, _ := os.ReadFile(binPath)
	if string(gotAfterFail) != oldContent {
		t.Fatalf("binary modified on checksum mismatch: got %q", string(gotAfterFail))
	}

	// 2. Valid checksum atomically swaps binary and triggers restart callback.
	serveBadChecksum.Store(false)
	rawRes, err := d.handleSelfUpdate(context.Background(), nil)
	if err != nil {
		t.Fatalf("handleSelfUpdate failed: %v", err)
	}
	res, ok := rawRes.(*protocol.NodeActionResponse)
	if !ok || !res.OK || !strings.Contains(res.Message, tag) {
		t.Fatalf("unexpected self_update response: %#v", rawRes)
	}

	gotAfterOK, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read updated binary: %v", err)
	}
	if string(gotAfterOK) != newContent {
		t.Fatalf("updated binary content = %q, want %q", string(gotAfterOK), newContent)
	}

	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected RestartFunc to be called after self-update")
	}
}

func TestDownloadSplitPartsAndHash(t *testing.T) {
	partA := []byte("first-chunk-of-image-")
	partB := []byte("second-chunk-of-image")
	full := append(append([]byte(nil), partA...), partB...)
	wantSum := sha256.Sum256(full)
	wantHex := hex.EncodeToString(wantSum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img.tar.zst.part.aa":
			_, _ = w.Write(partA)
		case "/img.tar.zst.part.ab":
			_, _ = w.Write(partB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	dest := filepath.Join(t.TempDir(), "img.tar.zst")
	gotHex, err := downloadSplitPartsAndHash(context.Background(), ts.Client(), ts.URL+"/img.tar.zst", dest)
	if err != nil {
		t.Fatalf("downloadSplitPartsAndHash: %v", err)
	}
	if gotHex != wantHex {
		t.Fatalf("hash = %s, want %s", gotHex, wantHex)
	}
	assembled, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read assembled file: %v", err)
	}
	if !bytes.Equal(assembled, full) {
		t.Fatalf("assembled bytes mismatch: got %q, want %q", string(assembled), string(full))
	}
}

// fakeImageManagerDriver simulates a local-image driver (like Incus) implementing
// sandbox.ImageManager without shelling out to any CLI binary.
type fakeImageManagerDriver struct {
	*mock.Driver

	mu         sync.Mutex
	ready      bool
	infoText   string
	importErr  error
	importPath string
}

var _ sandbox.ImageManager = (*fakeImageManagerDriver)(nil)

func (f *fakeImageManagerDriver) Name() string { return "incus" }

func (f *fakeImageManagerDriver) CheckBaseImage(_ context.Context, _ string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready, f.infoText, nil
}

func (f *fakeImageManagerDriver) ImportBaseImage(_ context.Context, tarPath, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.importErr != nil {
		return f.importErr
	}
	f.ready = true
	f.importPath = tarPath
	return nil
}

func TestHandleSelfUpdateRejectedWhileBaseImageUpdating(t *testing.T) {
	d := New(Config{
		NodeID:   "guard-node",
		NodeName: "Guard Node",
		Driver:   mock.New(mock.Config{BaseDir: t.TempDir()}),
	})

	d.updateMu.Lock()
	d.baseImgUpdating = true
	d.updateMu.Unlock()

	_, err := d.handleSelfUpdate(context.Background(), nil)
	if err == nil {
		t.Fatal("expected handleSelfUpdate to fail while baseImgUpdating is true")
	}
	const wantErr = "Cannot restart node daemon while a VM image update is in progress"
	if err.Error() != wantErr {
		t.Fatalf("handleSelfUpdate error = %q, want %q", err.Error(), wantErr)
	}
}

func TestBaseImageUpdateProgressPhasesAndVersionPersistence(t *testing.T) {
	const tag = "v0.2.0"
	arch := runtime.GOARCH
	baseAsset := fmt.Sprintf("litchi-base-vm-linux-%s.tar.zst", arch)
	shaAsset := fmt.Sprintf("litchi-base-vm-linux-%s.sha256", arch)

	partA := bytes.Repeat([]byte("A"), 32*1024)
	partB := bytes.Repeat([]byte("B"), 32*1024)
	full := append(append([]byte(nil), partA...), partB...)
	totalBytes := int64(len(full))
	sum := sha256.Sum256(full)
	validSHA := hex.EncodeToString(sum[:])

	prefix := "/prometeucorp/open-litchi/releases/download/" + tag + "/"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/prometeucorp/open-litchi/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
		case prefix + shaAsset:
			_, _ = fmt.Fprintf(w, "%s  %s\n", validSHA, baseAsset)
		case prefix + baseAsset:
			http.NotFound(w, r)
		case prefix + baseAsset + ".part.aa":
			w.Header().Set("Content-Length", strconv.Itoa(len(partA)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write(partA[:len(partA)/2])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(25 * time.Millisecond)
			_, _ = w.Write(partA[len(partA)/2:])
		case prefix + baseAsset + ".part.ab":
			w.Header().Set("Content-Length", strconv.Itoa(len(partB)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodHead {
				return
			}
			time.Sleep(25 * time.Millisecond)
			_, _ = w.Write(partB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	tmpDir := t.TempDir()
	versionFile := filepath.Join(tmpDir, "state", "base-image-version")
	drv := &fakeImageManagerDriver{
		Driver:   mock.New(mock.Config{BaseDir: tmpDir}),
		infoText: "Fingerprint: abc123\nProperties:\n  description: Open Litchi base image (vm, Antigravity CLI (agy))\n",
	}

	var (
		hbMu       sync.Mutex
		heartbeats []protocol.NodeCapabilities
		doneCh     = make(chan struct{}, 1)
	)
	d := New(Config{
		NodeID:      "prog-node",
		NodeName:    "Progress Node",
		Driver:      drv,
		BaseImageVM: "litchi-base-vm",
		UpdateHooks: SelfUpdateHooks{
			GitHubAPIBase:             ts.URL,
			GitHubDownloadBase:        ts.URL,
			BuildBaseScript:           filepath.Join(tmpDir, "missing-build-base.sh"),
			BaseImageVersionFile:      versionFile,
			ProgressHeartbeatInterval: 10 * time.Millisecond,
			OnHeartbeat: func(caps protocol.NodeCapabilities) {
				hbMu.Lock()
				heartbeats = append(heartbeats, caps)
				hbMu.Unlock()
				if !caps.BaseImageUpdating && caps.BaseImagePhase == "" && caps.BaseImageVersion == tag {
					select {
					case doneCh <- struct{}{}:
					default:
					}
				}
			},
		},
	})

	rawRes, err := d.handleUpdateBaseImage(context.Background(), nil)
	if err != nil {
		t.Fatalf("handleUpdateBaseImage: %v", err)
	}
	res, ok := rawRes.(*protocol.NodeActionResponse)
	if !ok || !res.OK {
		t.Fatalf("unexpected handleUpdateBaseImage response: %#v", rawRes)
	}

	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		hbMu.Lock()
		defer hbMu.Unlock()
		t.Fatalf("timed out waiting for base image update completion; heartbeats=%+v", heartbeats)
	}

	hbMu.Lock()
	snaps := append([]protocol.NodeCapabilities(nil), heartbeats...)
	hbMu.Unlock()

	var (
		phasesSeen      []string
		sawMidDownload  bool
		sawVerifying100 bool
		sawImporting100 bool
	)
	for _, s := range snaps {
		if len(phasesSeen) == 0 || phasesSeen[len(phasesSeen)-1] != s.BaseImagePhase {
			phasesSeen = append(phasesSeen, s.BaseImagePhase)
		}
		if s.BaseImagePhase == "downloading" && s.BaseImageUpdating &&
			s.BaseImageTotalBytes == totalBytes &&
			s.BaseImageDownloadedBytes > 0 && s.BaseImageProgressPct > 0 {
			sawMidDownload = true
		}
		if s.BaseImagePhase == "verifying" && s.BaseImageUpdating &&
			s.BaseImageProgressPct == 100 && s.BaseImageDownloadedBytes == totalBytes && s.BaseImageTotalBytes == totalBytes {
			sawVerifying100 = true
		}
		if s.BaseImagePhase == "importing" && s.BaseImageUpdating &&
			s.BaseImageProgressPct == 100 && s.BaseImageDownloadedBytes == totalBytes && s.BaseImageTotalBytes == totalBytes {
			sawImporting100 = true
		}
	}

	wantOrder := []string{"downloading", "verifying", "importing", ""}
	if strings.Join(phasesSeen, "->") != strings.Join(wantOrder, "->") {
		t.Fatalf("observed phase order = %v, want %v", phasesSeen, wantOrder)
	}
	if !sawMidDownload || !sawVerifying100 || !sawImporting100 {
		t.Fatalf("missing expected progress milestones: mid=%v ver=%v imp=%v", sawMidDownload, sawVerifying100, sawImporting100)
	}

	verBytes, err := os.ReadFile(versionFile)
	if err != nil {
		t.Fatalf("read version file %s: %v", versionFile, err)
	}
	if strings.TrimSpace(string(verBytes)) != tag {
		t.Fatalf("version file = %q, want %q", strings.TrimSpace(string(verBytes)), tag)
	}

	caps := d.collectCapabilities(context.Background(), []string{})
	if !caps.BaseImageReady || caps.BaseImageUpdating || caps.BaseImageVersion != tag {
		t.Fatalf("unexpected capabilities after import: %+v", caps)
	}
}

func TestBaseImageUpdateFailedImportSetsErrorAndClearsOnRetry(t *testing.T) {
	const tag = "v0.2.0"
	arch := runtime.GOARCH
	baseAsset := fmt.Sprintf("litchi-base-vm-linux-%s.tar.zst", arch)
	shaAsset := fmt.Sprintf("litchi-base-vm-linux-%s.sha256", arch)

	imgBytes := []byte("prebuilt-vm-image-bytes")
	sum := sha256.Sum256(imgBytes)
	validSHA := hex.EncodeToString(sum[:])

	prefix := "/prometeucorp/open-litchi/releases/download/" + tag + "/"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/prometeucorp/open-litchi/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
		case prefix + shaAsset:
			_, _ = fmt.Fprintf(w, "%s  %s\n", validSHA, baseAsset)
		case prefix + baseAsset:
			w.Header().Set("Content-Length", strconv.Itoa(len(imgBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write(imgBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	tmpDir := t.TempDir()
	versionFile := filepath.Join(tmpDir, "base-image-version")
	drv := &fakeImageManagerDriver{
		Driver:    mock.New(mock.Config{BaseDir: tmpDir}),
		importErr: errors.New("Error: storage pool full"),
	}

	errDone := make(chan protocol.NodeCapabilities, 1)
	okDone := make(chan protocol.NodeCapabilities, 1)
	d := New(Config{
		NodeID:      "fail-node",
		NodeName:    "Fail Node",
		Driver:      drv,
		BaseImageVM: "litchi-base-vm",
		UpdateHooks: SelfUpdateHooks{
			GitHubAPIBase:        ts.URL,
			GitHubDownloadBase:   ts.URL,
			BuildBaseScript:      filepath.Join(tmpDir, "missing-build-base.sh"),
			BaseImageVersionFile: versionFile,
			OnHeartbeat: func(caps protocol.NodeCapabilities) {
				if !caps.BaseImageUpdating && caps.BaseImagePhase == "error" {
					select {
					case errDone <- caps:
					default:
					}
				}
				if !caps.BaseImageUpdating && caps.BaseImagePhase == "" && caps.BaseImageVersion == tag {
					select {
					case okDone <- caps:
					default:
					}
				}
			},
		},
	})

	if _, err := d.handleUpdateBaseImage(context.Background(), nil); err != nil {
		t.Fatalf("handleUpdateBaseImage (fail run): %v", err)
	}

	var errCaps protocol.NodeCapabilities
	select {
	case errCaps = <-errDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for failed import error heartbeat")
	}
	if errCaps.BaseImagePhase != "error" || !strings.Contains(errCaps.BaseImageError, "storage pool full") || errCaps.BaseImageUpdating {
		t.Fatalf("unexpected error caps: %+v", errCaps)
	}

	drv.mu.Lock()
	drv.importErr = nil
	drv.mu.Unlock()

	if _, err := d.handleUpdateBaseImage(context.Background(), nil); err != nil {
		t.Fatalf("handleUpdateBaseImage (retry run): %v", err)
	}
	var okCaps protocol.NodeCapabilities
	select {
	case okCaps = <-okDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for retry import success")
	}
	if okCaps.BaseImageError != "" || okCaps.BaseImagePhase != "" || okCaps.BaseImageVersion != tag {
		t.Fatalf("unexpected capabilities after retry success: %+v", okCaps)
	}
}

func TestCollectCapabilitiesBaseImageVersionFallbackFromImageManagerInfo(t *testing.T) {
	tmpDir := t.TempDir()
	drv := &fakeImageManagerDriver{
		Driver:   mock.New(mock.Config{BaseDir: tmpDir}),
		ready:    true,
		infoText: "Properties:\n  description: Open Litchi base image (vm, Antigravity CLI (agy))\n",
	}

	d := New(Config{
		NodeID:      "fallback-node",
		NodeName:    "Fallback Node",
		Driver:      drv,
		BaseImageVM: "litchi-base-vm",
		UpdateHooks: SelfUpdateHooks{
			BaseImageVersionFile: filepath.Join(tmpDir, "nonexistent-version-file"),
		},
	})

	caps := d.collectCapabilities(context.Background(), []string{})
	if !caps.BaseImageReady || caps.BaseImageVersion != "v0.1.3+" {
		t.Fatalf("Antigravity fallback caps = (ready=%v, version=%q), want (true, v0.1.3+)", caps.BaseImageReady, caps.BaseImageVersion)
	}

	drv.mu.Lock()
	drv.infoText = "Properties:\n  description: Open Litchi base image (vm, Claude Code)\n"
	drv.mu.Unlock()
	d.invalidateBaseImageCache()

	caps2 := d.collectCapabilities(context.Background(), []string{})
	if !caps2.BaseImageReady || caps2.BaseImageVersion != "" {
		t.Fatalf("legacy fallback caps = (ready=%v, version=%q), want (true, \"\")", caps2.BaseImageReady, caps2.BaseImageVersion)
	}
}
