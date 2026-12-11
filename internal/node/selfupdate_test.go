package node

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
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
		t.Fatal("expected BaseImageReady=true for mock driver")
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
