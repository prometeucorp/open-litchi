package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

const (
	maxLocalAuthFiles          = 16
	maxLocalAuthFileBytes      = 64 * 1024       // 64 KiB cap matching vmagent confinement
	maxCompactSourceFileBytes  = 8 * 1024 * 1024 // 8 MiB safety cap when compacting ~/.claude.json
	macOSClaudeKeychainService = "Claude Code-credentials"
	keychainLookupTimeout      = 5 * time.Second
)

// Allowlist of small auth/onboarding fields preserved when compacting an
// oversized ~/.claude.json (which frequently grows >200 KiB due to local
// project history and feature-flag caches).
var claudeJSONCompactKeys = []string{
	"hasCompletedOnboarding",
	"oauthAccount",
	"userID",
	"lastOnboardingVersion",
	"theme",
	"autoUpdates",
	"knownAccounts",
}

// Package-level hooks overridable in unit tests.
var (
	userHomeDirFn             = os.UserHomeDir
	macOSClaudeKeychainReader = defaultReadMacOSClaudeKeychain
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
// On macOS, when ~/.claude/.credentials.json is absent on disk and homeDir
// matches the active OS user home directory, it falls back to reading Claude
// Code's OAuth credentials from the macOS login Keychain.
// Warnings go strictly to warnOut (stderr) and never include secret contents.
func CollectLocalAuthFiles(homeDir string, warnOut io.Writer) ([]EphemeralRuntimeFile, error) {
	if homeDir == "" {
		return nil, errors.New("home directory is empty")
	}

	files := make([]EphemeralRuntimeFile, 0, len(localAuthAllowlist))
	hasClaudeCreds := false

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

		var data []byte
		if info.Size() > maxLocalAuthFileBytes {
			if spec.homeSymlink == ".claude.json" && info.Size() <= maxCompactSourceFileBytes {
				raw, readErr := os.ReadFile(fullPath)
				if readErr == nil && bytes.IndexByte(raw, 0) < 0 {
					if compacted, ok := compactClaudeJSON(raw); ok {
						data = compacted
					}
				}
			}
			if len(data) == 0 {
				if warnOut != nil {
					fmt.Fprintf(warnOut, "litchi: warning: skipping %s (exceeds %d byte limit)\n", spec.homeSymlink, maxLocalAuthFileBytes)
				}
				continue
			}
		} else {
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				if warnOut != nil {
					fmt.Fprintf(warnOut, "litchi: warning: skipping %s (%v)\n", spec.homeSymlink, readErr)
				}
				continue
			}
			data = raw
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

		if spec.homeSymlink == ".claude/.credentials.json" {
			hasClaudeCreds = true
		}
		files = append(files, EphemeralRuntimeFile{
			Path:        spec.runtimePath,
			Content:     string(data),
			Mode:        "0600",
			HomeSymlink: spec.homeSymlink,
		})
	}

	// macOS Keychain fallback for Claude Code OAuth credentials.
	// Only queried when homeDir matches the active OS user home so isolated test
	// temp directories never read the developer's login Keychain.
	if !hasClaudeCreds && len(files) < maxLocalAuthFiles && isActiveOSHomeDir(homeDir) {
		if data, err := macOSClaudeKeychainReader(); err == nil {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) > 0 && len(trimmed) <= maxLocalAuthFileBytes && bytes.IndexByte(trimmed, 0) < 0 && json.Valid(trimmed) {
				files = append(files, EphemeralRuntimeFile{
					Path:        "claude/credentials.json",
					Content:     string(trimmed),
					Mode:        "0600",
					HomeSymlink: ".claude/.credentials.json",
				})
			} else if len(trimmed) > maxLocalAuthFileBytes && warnOut != nil {
				fmt.Fprintf(warnOut, "litchi: warning: skipping macOS Keychain %s (exceeds %d byte limit)\n", macOSClaudeKeychainService, maxLocalAuthFileBytes)
			}
		}
	}

	return files, nil
}

func isActiveOSHomeDir(homeDir string) bool {
	realHome, err := userHomeDirFn()
	if err != nil || realHome == "" {
		return false
	}
	return filepath.Clean(homeDir) == filepath.Clean(realHome)
}

func defaultReadMacOSClaudeKeychain() ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, os.ErrNotExist
	}
	ctx, cancel := context.WithTimeout(context.Background(), keychainLookupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-s", macOSClaudeKeychainService, "-w")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(out), nil
}

// compactClaudeJSON extracts only the minimal auth/onboarding keys from an
// oversized ~/.claude.json object so it fits cleanly inside maxLocalAuthFileBytes
// without shipping local project history or feature-flag caches to remote VMs.
func compactClaudeJSON(raw []byte) ([]byte, bool) {
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed) == 0 {
		return nil, false
	}
	compact := make(map[string]json.RawMessage, len(claudeJSONCompactKeys))
	for _, key := range claudeJSONCompactKeys {
		if val, ok := parsed[key]; ok {
			compact[key] = val
		}
	}
	if len(compact) == 0 {
		return nil, false
	}
	out, err := json.Marshal(compact)
	if err != nil || len(out) == 0 || len(out) > maxLocalAuthFileBytes {
		return nil, false
	}
	return out, true
}
