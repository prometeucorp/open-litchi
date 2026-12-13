package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	maxLocalAuthFiles     = 16
	maxLocalAuthFileBytes = 64 * 1024 // 64 KiB cap matching vmagent confinement
)

type localAuthSpec struct {
	localRelPath string
	runtimePath  string
	homeSymlink  string
}

// Allowlisted local CLI credential files eligible for --sync-local-auth.
// Matches vmagent/envfile.go's hardcoded /home/litchi/ symlink allowlist.
var localAuthAllowlist = []localAuthSpec{
	{
		localRelPath: filepath.Join(".claude", ".credentials.json"),
		runtimePath:  "claude/credentials.json",
		homeSymlink:  ".claude/.credentials.json",
	},
	{
		localRelPath: ".claude.json",
		runtimePath:  "claude/claude.json",
		homeSymlink:  ".claude.json",
	},
	{
		localRelPath: filepath.Join(".codex", "auth.json"),
		runtimePath:  "codex/auth.json",
		homeSymlink:  ".codex/auth.json",
	},
	{
		localRelPath: filepath.Join(".config", "opencode", "auth.json"),
		runtimePath:  "opencode/auth.json",
		homeSymlink:  ".config/opencode/auth.json",
	},
	{
		localRelPath: filepath.Join(".config", "gcloud", "application_default_credentials.json"),
		runtimePath:  "gcloud/application_default_credentials.json",
		homeSymlink:  ".config/gcloud/application_default_credentials.json",
	},
}

// CollectLocalAuthFiles gathers existing allowlisted local CLI credential files
// from homeDir to transmit transiently via ephemeral_runtime_files.
// Warnings go strictly to warnOut (stderr) and never include secret contents.
func CollectLocalAuthFiles(homeDir string, warnOut io.Writer) ([]EphemeralRuntimeFile, error) {
	if homeDir == "" {
		return nil, errors.New("home directory is empty")
	}

	files := make([]EphemeralRuntimeFile, 0, len(localAuthAllowlist))
	for _, spec := range localAuthAllowlist {
		if len(files) >= maxLocalAuthFiles {
			break
		}
		fullPath := filepath.Join(homeDir, spec.localRelPath)
		info, err := os.Stat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (%v)\n", spec.homeSymlink, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (not a regular file)\n", spec.homeSymlink)
			}
			continue
		}
		if info.Size() == 0 {
			continue
		}
		if info.Size() > maxLocalAuthFileBytes {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (exceeds %d byte limit)\n", spec.homeSymlink, maxLocalAuthFileBytes)
			}
			continue
		}

		data, err := os.ReadFile(fullPath)
		if err != nil {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (%v)\n", spec.homeSymlink, err)
			}
			continue
		}
		if len(data) == 0 || len(data) > maxLocalAuthFileBytes {
			continue
		}
		if bytes.IndexByte(data, 0) >= 0 {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping %s (contains binary NUL byte)\n", spec.homeSymlink)
			}
			continue
		}

		files = append(files, EphemeralRuntimeFile{
			Path:        spec.runtimePath,
			Content:     string(data),
			Mode:        "0600",
			HomeSymlink: spec.homeSymlink,
		})
	}
	return files, nil
}
