package controlplane

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/store"
)

// ScheduleRequest captures node routing constraints for a new session or snapshot build.
type ScheduleRequest struct {
	PreferredNodeID string
	ProjectID       string
	NodeTags        []string
	RuntimeType     string
}

// ScheduleDecision contains the chosen online node and optional Golden Snapshot affinity.
type ScheduleDecision struct {
	NodeID             string
	SnapshotID         string
	SnapshotSourceName string
}

// SelectNode picks an online node honoring preferred node, required node_tags,
// ready Golden Snapshot affinity for projectID, and highest free memory.
func (s *Server) SelectNode(ctx context.Context, req ScheduleRequest) (ScheduleDecision, error) {
	online := s.hub.OnlineNodes()
	if len(online) == 0 {
		return ScheduleDecision{}, ErrNoOnlineNodes
	}

	// Explicit preferred node takes priority if online.
	if req.PreferredNodeID != "" {
		found := false
		for _, n := range online {
			if n.ID == req.PreferredNodeID {
				found = true
				break
			}
		}
		if !found {
			return ScheduleDecision{}, fmt.Errorf("%w: %s", ErrNodeOffline, req.PreferredNodeID)
		}
		dec := ScheduleDecision{NodeID: req.PreferredNodeID}
		if req.ProjectID != "" {
			if snap, err := s.store.FindReadySnapshot(ctx, req.ProjectID, req.PreferredNodeID); err == nil && snap != nil {
				dec.SnapshotID = snap.ID
				dec.SnapshotSourceName = snap.IncusSnapshotName
			}
		}
		return dec, nil
	}

	// Filter by required tags (all required tags must match, case-insensitively).
	var candidates []OnlineNodeInfo
	for _, n := range online {
		if !nodeHasAllTags(n.Tags, req.NodeTags) {
			continue
		}
		if req.RuntimeType != "" && len(n.Capabilities.SupportedTypes) > 0 && !containsFold(n.Capabilities.SupportedTypes, req.RuntimeType) {
			continue
		}
		candidates = append(candidates, n)
	}
	if len(candidates) == 0 {
		if len(req.NodeTags) > 0 {
			return ScheduleDecision{}, fmt.Errorf("no online nodes matching required tags %v", req.NodeTags)
		}
		if req.RuntimeType != "" {
			return ScheduleDecision{}, fmt.Errorf("no online nodes supporting runtime %q", req.RuntimeType)
		}
		return ScheduleDecision{}, ErrNoOnlineNodes
	}

	// Load ready Golden Snapshots for snapshot affinity scoring.
	snapByNode := make(map[string]store.Snapshot)
	if req.ProjectID != "" {
		if snaps, err := s.store.ListReadySnapshotsByProject(ctx, req.ProjectID); err == nil {
			for _, sn := range snaps {
				if _, exists := snapByNode[sn.NodeID]; !exists {
					snapByNode[sn.NodeID] = sn
				}
			}
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		_, aSnap := snapByNode[a.ID]
		_, bSnap := snapByNode[b.ID]
		if aSnap != bSnap {
			return aSnap
		}
		if a.Capabilities.MemoryFreeMB != b.Capabilities.MemoryFreeMB {
			return a.Capabilities.MemoryFreeMB > b.Capabilities.MemoryFreeMB
		}
		if a.Capabilities.ActiveSessions != b.Capabilities.ActiveSessions {
			return a.Capabilities.ActiveSessions < b.Capabilities.ActiveSessions
		}
		return a.ID < b.ID
	})

	chosen := candidates[0]
	dec := ScheduleDecision{NodeID: chosen.ID}
	if sn, ok := snapByNode[chosen.ID]; ok {
		dec.SnapshotID = sn.ID
		dec.SnapshotSourceName = sn.IncusSnapshotName
	}
	return dec, nil
}

func nodeHasAllTags(nodeTags, required []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, req := range required {
		req = strings.TrimSpace(req)
		if req == "" {
			continue
		}
		if !containsFold(nodeTags, req) {
			return false
		}
	}
	return true
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), target) {
			return true
		}
	}
	return false
}
