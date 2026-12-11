package controlplane

import "time"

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
