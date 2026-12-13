package hub

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/prometeucorp/open-litchi/internal/store"
)

// ScheduleRequest captures node routing constraints for an environment or snapshot build.
type ScheduleRequest struct {
	PreferredNodeID   string
	ProjectID         string
	BlueprintHash     string
	Provider          string
	Region            string
	NodeTags          []string
	RuntimeType       string
	MemoryMB          int
	RequireAutonomous bool
	RequireSnapshots  bool
	RequireHibernate  bool
	PreferCloud       bool
}

// ScheduleDecision contains the chosen online node, resolved provider/region,
// and optional Golden Snapshot affinity.
type ScheduleDecision struct {
	NodeID                string
	Provider              string
	Region                string
	SnapshotID            string
	SnapshotSourceName    string
	SnapshotBlueprintHash string
	SnapshotStale         bool
}

// SelectNode picks an online node honoring preferred node, provider, region,
// required node_tags, runtime type, autonomous/snapshot/hibernate capabilities,
// self-hosted preference (with overflow to elastic cloud nodes when local nodes
// lack memory), fresh Golden Snapshot affinity, highest free memory, and fewest
// active environments.
func (h *Hub) SelectNode(ctx context.Context, req ScheduleRequest) (ScheduleDecision, error) {
	online := h.nodeHub.OnlineNodes()
	if len(online) == 0 {
		return ScheduleDecision{}, ErrNoOnlineNodes
	}

	reqProvider := strings.ToLower(strings.TrimSpace(req.Provider))
	reqRegion := strings.ToLower(strings.TrimSpace(req.Region))
	reqRuntime := strings.ToLower(strings.TrimSpace(req.RuntimeType))

	// Explicit preferred node takes priority if online.
	if preferred := strings.TrimSpace(req.PreferredNodeID); preferred != "" {
		var chosen *OnlineNodeInfo
		for i := range online {
			if online[i].ID == preferred {
				chosen = &online[i]
				break
			}
		}
		if chosen == nil {
			return ScheduleDecision{}, fmt.Errorf("%w: %s", ErrNodeOffline, preferred)
		}
		if req.RequireAutonomous && !chosen.Capabilities.AutonomousSupported {
			return ScheduleDecision{}, fmt.Errorf("preferred node %s does not support autonomous runs", preferred)
		}
		if req.RequireSnapshots && !nodeSupportsSnapshots(*chosen) {
			return ScheduleDecision{}, fmt.Errorf("preferred node %s does not support snapshots", preferred)
		}
		dec := ScheduleDecision{
			NodeID:   chosen.ID,
			Provider: effectiveNodeProvider(*chosen),
			Region:   resolveNodeRegion(*chosen, reqRegion),
		}
		h.attachBestSnapshot(ctx, &dec, req.ProjectID, req.BlueprintHash)
		return dec, nil
	}

	// Filter online candidates against hard constraints.
	candidates := make([]OnlineNodeInfo, 0, len(online))
	for _, n := range online {
		if reqProvider != "" && !strings.EqualFold(effectiveNodeProvider(n), reqProvider) && !strings.EqualFold(strings.TrimSpace(n.Capabilities.Driver), reqProvider) {
			continue
		}
		if reqRegion != "" && !nodeSupportsRegion(n, reqRegion) {
			continue
		}
		if !nodeHasAllTags(n.Tags, req.NodeTags) {
			continue
		}
		if reqRuntime != "" && len(n.Capabilities.SupportedTypes) > 0 && !containsFold(n.Capabilities.SupportedTypes, reqRuntime) {
			continue
		}
		if req.RequireAutonomous && !n.Capabilities.AutonomousSupported {
			continue
		}
		if req.RequireSnapshots && !nodeSupportsSnapshots(n) {
			continue
		}
		if req.RequireHibernate && !nodeSupportsHibernate(n) {
			continue
		}
		candidates = append(candidates, n)
	}
	if len(candidates) == 0 {
		switch {
		case reqProvider != "":
			return ScheduleDecision{}, fmt.Errorf("no online nodes matching provider %q", req.Provider)
		case reqRegion != "":
			return ScheduleDecision{}, fmt.Errorf("no online nodes matching region %q", req.Region)
		case req.RequireAutonomous:
			return ScheduleDecision{}, fmt.Errorf("no online nodes supporting autonomous runs")
		case req.RequireSnapshots:
			return ScheduleDecision{}, fmt.Errorf("no online nodes supporting snapshots")
		case len(req.NodeTags) > 0:
			return ScheduleDecision{}, fmt.Errorf("no online nodes matching required tags %v", req.NodeTags)
		case reqRuntime != "":
			return ScheduleDecision{}, fmt.Errorf("no online nodes supporting runtime %q", req.RuntimeType)
		default:
			return ScheduleDecision{}, ErrNoOnlineNodes
		}
	}

	// Load ready Golden Snapshots for affinity scoring (preferring fresh blueprint_hash).
	type snapMatch struct {
		snap  store.Snapshot
		fresh bool
	}
	snapByNode := make(map[string]snapMatch)
	if req.ProjectID != "" {
		if snaps, err := h.store.ListReadySnapshotsByProject(ctx, req.ProjectID); err == nil {
			for _, sn := range snaps {
				fresh := req.BlueprintHash != "" && sn.BlueprintHash == req.BlueprintHash
				existing, exists := snapByNode[sn.NodeID]
				if !exists || (!existing.fresh && fresh) {
					snapByNode[sn.NodeID] = snapMatch{snap: sn, fresh: fresh}
				}
			}
		}
	}

	// Score candidates:
	// 1. Capacity feasibility (self-hosted nodes with insufficient reported free memory
	//    overflow to elastic cloud nodes or other nodes with enough headroom).
	// 2. Self-hosted vs cloud preference (unless PreferCloud or explicit Provider).
	// 3. Snapshot affinity: fresh hash match (2) > stale ready snapshot (1) > none (0).
	// 4. Higher MemoryFreeMB.
	// 5. Lower ActiveEnvironments.
	// 6. Deterministic ID tie-breaker.
	snapRank := func(nodeID string) int {
		m, ok := snapByNode[nodeID]
		if !ok {
			return 0
		}
		if m.fresh {
			return 2
		}
		return 1
	}
	hasCapacity := func(n OnlineNodeInfo) bool {
		if n.Capabilities.ElasticCapacity {
			return true
		}
		if req.MemoryMB <= 0 || n.Capabilities.MemoryFreeMB <= 0 {
			return true
		}
		return n.Capabilities.MemoryFreeMB >= int64(req.MemoryMB)
	}
	isCloud := func(n OnlineNodeInfo) bool {
		return n.Capabilities.ElasticCapacity || strings.EqualFold(strings.TrimSpace(n.Capabilities.ProviderKind), "cloud")
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]

		aCap, bCap := hasCapacity(a), hasCapacity(b)
		if aCap != bCap {
			return aCap
		}

		if reqProvider == "" {
			aCloud, bCloud := isCloud(a), isCloud(b)
			if aCloud != bCloud {
				if req.PreferCloud {
					return aCloud
				}
				return !aCloud
			}
		}

		aSnap, bSnap := snapRank(a.ID), snapRank(b.ID)
		if aSnap != bSnap {
			return aSnap > bSnap
		}

		if a.Capabilities.MemoryFreeMB != b.Capabilities.MemoryFreeMB {
			return a.Capabilities.MemoryFreeMB > b.Capabilities.MemoryFreeMB
		}
		if a.Capabilities.ActiveEnvironments != b.Capabilities.ActiveEnvironments {
			return a.Capabilities.ActiveEnvironments < b.Capabilities.ActiveEnvironments
		}
		return a.ID < b.ID
	})

	chosen := candidates[0]
	dec := ScheduleDecision{
		NodeID:   chosen.ID,
		Provider: effectiveNodeProvider(chosen),
		Region:   resolveNodeRegion(chosen, reqRegion),
	}
	if m, ok := snapByNode[chosen.ID]; ok {
		dec.SnapshotID = m.snap.ID
		dec.SnapshotSourceName = effectiveSnapshotRef(m.snap)
		dec.SnapshotBlueprintHash = m.snap.BlueprintHash
		dec.SnapshotStale = req.BlueprintHash != "" && m.snap.BlueprintHash != req.BlueprintHash
	}
	return dec, nil
}

func (h *Hub) attachBestSnapshot(ctx context.Context, dec *ScheduleDecision, projectID, blueprintHash string) {
	if projectID == "" || dec.NodeID == "" {
		return
	}
	snaps, err := h.store.ListReadySnapshotsByProject(ctx, projectID)
	if err != nil || len(snaps) == 0 {
		return
	}
	var fallback *store.Snapshot
	for i := range snaps {
		sn := snaps[i]
		if sn.NodeID != dec.NodeID {
			continue
		}
		if blueprintHash != "" && sn.BlueprintHash == blueprintHash {
			dec.SnapshotID = sn.ID
			dec.SnapshotSourceName = effectiveSnapshotRef(sn)
			dec.SnapshotBlueprintHash = sn.BlueprintHash
			dec.SnapshotStale = false
			return
		}
		if fallback == nil {
			cp := sn
			fallback = &cp
		}
	}
	if fallback != nil {
		dec.SnapshotID = fallback.ID
		dec.SnapshotSourceName = effectiveSnapshotRef(*fallback)
		dec.SnapshotBlueprintHash = fallback.BlueprintHash
		dec.SnapshotStale = blueprintHash != "" && fallback.BlueprintHash != blueprintHash
	}
}

func effectiveSnapshotRef(sn store.Snapshot) string {
	if strings.TrimSpace(sn.DriverSnapshotRef) != "" {
		return strings.TrimSpace(sn.DriverSnapshotRef)
	}
	return strings.TrimSpace(sn.IncusSnapshotName)
}

func effectiveNodeProvider(n OnlineNodeInfo) string {
	if p := strings.TrimSpace(n.Capabilities.Provider); p != "" {
		return p
	}
	if d := strings.TrimSpace(n.Capabilities.Driver); d != "" {
		return d
	}
	return "incus"
}

func resolveNodeRegion(n OnlineNodeInfo, requested string) string {
	if requested != "" && nodeSupportsRegion(n, requested) {
		return requested
	}
	if r := strings.TrimSpace(n.Capabilities.Region); r != "" {
		return r
	}
	if len(n.Capabilities.Regions) > 0 {
		return strings.TrimSpace(n.Capabilities.Regions[0])
	}
	return ""
}

func nodeSupportsRegion(n OnlineNodeInfo, region string) bool {
	if strings.EqualFold(strings.TrimSpace(n.Capabilities.Region), region) {
		return true
	}
	return containsFold(n.Capabilities.Regions, region)
}

func nodeSupportsSnapshots(n OnlineNodeInfo) bool {
	if n.Capabilities.SupportsSnapshots {
		return true
	}
	// Preserve backwards compatibility for self-hosted Incus/mock nodes that
	// omit the optional SupportsSnapshots flag.
	if !n.Capabilities.ElasticCapacity && !strings.EqualFold(strings.TrimSpace(n.Capabilities.ProviderKind), "cloud") {
		d := strings.ToLower(strings.TrimSpace(n.Capabilities.Driver))
		return d == "" || d == "incus" || d == "mock"
	}
	return false
}

func nodeSupportsHibernate(n OnlineNodeInfo) bool {
	if n.Capabilities.SupportsHibernate {
		return true
	}
	if !n.Capabilities.ElasticCapacity && !strings.EqualFold(strings.TrimSpace(n.Capabilities.ProviderKind), "cloud") {
		d := strings.ToLower(strings.TrimSpace(n.Capabilities.Driver))
		return d == "" || d == "incus" || d == "mock"
	}
	return false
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
