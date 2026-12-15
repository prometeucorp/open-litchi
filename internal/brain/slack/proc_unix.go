//go:build !windows

package slack

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func configureChildProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if err := syscall.Kill(-pid, syscall.SIGTERM); err == nil {
			time.AfterFunc(1500*time.Millisecond, func() {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			})
			return nil
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 2500 * time.Millisecond
}

// cleanupOrphanedHeadlessBrowser checks if slackcli's dedicated Chromium profile
// directory has a SingletonLock held by an orphaned `--headless` Chrome process
// from an earlier crash, and terminates only that headless process so interactive
// browser sign-in can open cleanly.
func cleanupOrphanedHeadlessBrowser(profileDir string) {
	if strings.TrimSpace(profileDir) == "" {
		return
	}
	lockPath := filepath.Join(profileDir, "SingletonLock")
	target, err := os.Readlink(lockPath)
	if err != nil || target == "" {
		return
	}
	idx := strings.LastIndexByte(target, '-')
	if idx <= 0 || idx+1 >= len(target) {
		return
	}
	pid, err := strconv.Atoi(target[idx+1:])
	if err != nil || pid <= 1 {
		return
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return
	}

	psCtx, psCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer psCancel()
	out, err := exec.CommandContext(psCtx, "ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return
	}
	cmdline := string(out)
	if !strings.Contains(cmdline, profileDir) || !strings.Contains(cmdline, "--headless") {
		return
	}

	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
