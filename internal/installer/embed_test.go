package installer_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/installer"
)

func TestNodeInstallScriptEmbeddedAndSynced(t *testing.T) {
	if len(installer.NodeInstallScript) == 0 {
		t.Fatal("installer.NodeInstallScript is empty")
	}

	if !bytes.HasPrefix(installer.NodeInstallScript, []byte("#!/usr/bin/env bash\n")) {
		t.Fatalf("expected bash shebang in embedded install-node.sh")
	}

	scriptsCopyPath := filepath.Join("..", "..", "scripts", "install-node.sh")
	scriptsCopy, err := os.ReadFile(scriptsCopyPath)
	if err != nil {
		t.Fatalf("read %s: %v", scriptsCopyPath, err)
	}

	if !bytes.Equal(installer.NodeInstallScript, scriptsCopy) {
		t.Fatalf("internal/installer/install-node.sh and scripts/install-node.sh differ; keep them byte-for-byte identical")
	}

	requiredMarkers := []string{
		"==> [step:",
		"step preflight",
		"step incus",
		"step binaries",
		"step enroll",
		"step base-image",
		"step done",
	}
	for _, marker := range requiredMarkers {
		if !bytes.Contains(installer.NodeInstallScript, []byte(marker)) {
			t.Errorf("embedded install-node.sh missing required marker %q", marker)
		}
	}
}
