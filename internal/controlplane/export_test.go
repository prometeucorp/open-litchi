package controlplane

import (
	"context"
	"io"
	"time"
)

// TouchSessionActivityForTest exposes touchSessionActivity for external controlplane_test cases.
func (s *Server) TouchSessionActivityForTest(sessionID string) {
	s.touchSessionActivity(sessionID)
}

// LastSessionActivityForTest exposes lastSessionActivity for external controlplane_test cases.
func (s *Server) LastSessionActivityForTest(sessionID string) time.Time {
	return s.lastSessionActivity(sessionID)
}

// SweepIdleSessionsOnceForTest exposes sweepIdleSessionsOnce for external controlplane_test cases.
func (s *Server) SweepIdleSessionsOnceForTest(now time.Time) {
	s.sweepIdleSessionsOnce(now)
}

// SetDiscoveryHooksForTest overrides local network/Tailscale/SSH discovery hooks for deterministic tests.
func (s *Server) SetDiscoveryHooksForTest(
	tailscaleFn func(ctx context.Context) (string, string),
	lanFn func(excludeIP string) []string,
	sshAvailFn func() bool,
	sshDirFn func() string,
) {
	if tailscaleFn != nil {
		s.discovery.detectTailscale = tailscaleFn
	}
	if lanFn != nil {
		s.discovery.detectLANIPs = lanFn
	}
	if sshAvailFn != nil {
		s.discovery.lookPathSSH = sshAvailFn
	}
	if sshDirFn != nil {
		s.discovery.sshDir = sshDirFn
	}
}

// SetSSHProvisionerForTest overrides SSH execution and polling timings for deterministic tests.
func (s *Server) SetSSHProvisionerForTest(
	runner func(ctx context.Context, args []string, stdin io.Reader, outWriter io.Writer) error,
	waitTimeout time.Duration,
	pollInterval time.Duration,
) {
	s.sshProv.sshBin = "test-ssh"
	s.sshProv.runSSH = runner
	if waitTimeout > 0 {
		s.sshProv.waitOnlineTimeout = waitTimeout
	}
	if pollInterval > 0 {
		s.sshProv.pollInterval = pollInterval
	}
}
