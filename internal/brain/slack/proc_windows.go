//go:build windows

package slack

import "os/exec"

func configureChildProcessGroup(cmd *exec.Cmd) {}

func cleanupOrphanedHeadlessBrowser(profileDir string) {}
