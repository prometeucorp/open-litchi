package hub

import (
	"context"
	"log"
	"time"
)

// runIdleHibernationSweeper periodically reaps expired environment leases and
// hibernates idle non-persistent running environments.
func (h *Hub) runIdleHibernationSweeper(interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			h.SweepIdleEnvironmentsOnce(time.Now().UTC())
		}
	}
}

// SweepIdleEnvironmentsOnce executes one pass of expired-lease reaping and idle
// hibernation checks, honoring live SSH/TCP/PTY stream counts, in-memory
// activity timestamps, and registered Layer 2 IdleVetoFunc hooks.
func (h *Hub) SweepIdleEnvironmentsOnce(now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	ctx, cancel := context.WithTimeout(h.ctx, 30*time.Second)
	defer cancel()

	if reaped, err := h.store.ReapExpiredLeases(ctx, now); err == nil && reaped > 0 {
		log.Printf("[hub] reaped %d expired environment lease(s)", reaped)
	}

	idleEnvs, err := h.store.ListIdleEnvironmentsForHibernation(ctx, now)
	if err != nil {
		return
	}
	for _, env := range idleEnvs {
		// Never hibernate while an interactive SSH, TCP tunnel, or Web PTY stream is open.
		if h.ActiveStreamCount(env.ID) > 0 {
			continue
		}
		if lastAct := h.lastEnvironmentActivity(env.ID); !lastAct.IsZero() && now.Sub(lastAct.UTC()) < time.Duration(env.IdleTimeoutSec)*time.Second {
			continue
		}
		if veto, reason := h.checkIdleVetoes(ctx, env); veto {
			if reason != "" {
				log.Printf("[hub] skipping idle hibernate for env %s: %s", env.ID, reason)
			}
			continue
		}
		if env.NodeID == "" || !h.nodeHub.IsNodeOnline(env.NodeID) {
			continue
		}
		if _, err := h.HibernateEnvironment(ctx, env.ID, "idle_timeout", false); err != nil {
			log.Printf("[hub] idle hibernate failed for env %s: %v", env.ID, err)
		}
	}
}
