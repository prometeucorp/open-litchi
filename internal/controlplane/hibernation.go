package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
)

const resumeCallTimeout = 5 * time.Minute

func (s *Server) handleSessionHibernate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	updated, err := s.hibernateSession(r.Context(), id, "manual")
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSessionResume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	updated, err := s.resumeSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeNodeRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) hibernateSession(ctx context.Context, sessionID, reason string) (*store.Session, error) {
	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.NodeID == "" {
		return nil, fmt.Errorf("%w: session has no assigned node", ErrNodeOffline)
	}

	callCtx, cancel := context.WithTimeout(ctx, nodeCallTimeout)
	defer cancel()

	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.hibernate", protocol.SessionHibernateParams{
		SessionID:    sess.ID,
		InstanceName: sess.VMInstanceName,
	}, nil); err != nil {
		return nil, err
	}

	if s.llmProxy != nil {
		s.llmProxy.RevokeSession(sess.ID)
	}
	s.clearSessionActivity(sess.ID)

	if err := s.store.UpdateSessionState(ctx, sess.ID, protocol.StateHibernated, "", ""); err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(map[string]any{
		"state":  protocol.StateHibernated,
		"reason": reason,
	})
	if ev, aErr := s.store.AppendEvent(ctx, sess.ID, protocol.EventStateChange, payload); aErr == nil {
		s.broker.PublishEvent(sess.ID, ev)
	}

	updated, err := s.store.GetSession(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	s.broker.PublishSession(updated)
	return updated, nil
}

func (s *Server) resumeSession(ctx context.Context, sessionID string) (*store.Session, error) {
	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.NodeID == "" {
		return nil, fmt.Errorf("%w: session has no assigned node", ErrNodeOffline)
	}

	runtimeEnv, llmCfg, gitToken := s.buildRuntimeInjection(ctx, sess, nil, false)
	var llmToken string
	if llmCfg != nil {
		llmToken = llmCfg.Token
	}

	blueprintYAML := sess.BlueprintYAML
	if strings.TrimSpace(blueprintYAML) == "" && sess.ProjectID != "" {
		if proj, pErr := s.store.GetProject(ctx, sess.ProjectID); pErr == nil {
			blueprintYAML = proj.BlueprintYAML
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, resumeCallTimeout)
	defer cancel()

	if err := s.hub.CallNode(callCtx, sess.NodeID, "node.session.resume", protocol.SessionResumeParams{
		SessionID:       sess.ID,
		InstanceName:    sess.VMInstanceName,
		CLIAdapter:      sess.CLIAdapter,
		BlueprintYAML:   blueprintYAML,
		RuntimeEnv:      runtimeEnv,
		LLMProxyToken:   llmToken,
		LLMProxy:        llmCfg,
		GitToken:        gitToken,
		ProtectBranches: defaultProtectBranches(sess.DefaultBranch),
	}, nil); err != nil {
		return nil, err
	}

	if err := s.store.UpdateSessionState(ctx, sess.ID, protocol.StateReadyForReview, "", ""); err != nil {
		return nil, err
	}
	s.touchSessionActivity(sess.ID)

	payload, _ := json.Marshal(map[string]any{
		"state":  protocol.StateReadyForReview,
		"reason": "resumed",
	})
	if ev, aErr := s.store.AppendEvent(ctx, sess.ID, protocol.EventStateChange, payload); aErr == nil {
		s.broker.PublishEvent(sess.ID, ev)
	}

	updated, err := s.store.GetSession(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	s.broker.PublishSession(updated)
	return updated, nil
}

// runIdleHibernationSweeper periodically hibernates idle non-persistent ready_for_review sessions.
func (s *Server) runIdleHibernationSweeper(interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.sweepIdleSessionsOnce(time.Now().UTC())
		}
	}
}

func (s *Server) sweepIdleSessionsOnce(now time.Time) {
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()

	idleSessions, err := s.store.ListIdleSessionsForHibernation(ctx, now)
	if err != nil {
		return
	}
	for _, sess := range idleSessions {
		if sess.TakeoverActive {
			continue
		}
		if lastAct := s.lastSessionActivity(sess.ID); !lastAct.IsZero() && now.UTC().Sub(lastAct.UTC()) < time.Duration(sess.IdleTimeoutSec)*time.Second {
			continue
		}
		if sess.NodeID == "" || !s.hub.IsNodeOnline(sess.NodeID) {
			continue
		}
		if _, err := s.hibernateSession(ctx, sess.ID, "idle_timeout"); err != nil {
			log.Printf("[controlplane] idle hibernate failed for session %s: %v", sess.ID, err)
		}
	}
}

func defaultProtectBranches(defaultBranch string) []string {
	out := []string{"main", "master"}
	if defaultBranch != "" && defaultBranch != "main" && defaultBranch != "master" {
		out = append(out, defaultBranch)
	}
	return out
}
