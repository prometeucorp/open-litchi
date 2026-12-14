package hub

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/sanitize"
	"github.com/prometeucorp/open-litchi/internal/store"
)

const snapshotBuildTimeout = 20 * time.Minute

// SnapshotResponse wraps store.Snapshot with a computed staleness flag against
// the parent project's current blueprint_hash.
type SnapshotResponse struct {
	store.Snapshot
	Stale bool `json:"stale"`
}

type buildSnapshotRequest struct {
	NodeID      string `json:"node_id"`
	Provider    string `json:"provider"`
	Region      string `json:"region"`
	RuntimeType string `json:"runtime_type"`
	VCPU        int    `json:"vcpu"`
	MemoryMB    int    `json:"memory_mb"`
	DiskGB      int    `json:"disk_gb"`
}

func (h *Hub) handleListProjectSnapshots(w http.ResponseWriter, r *http.Request) {
	projectID := strings.TrimSpace(r.PathValue("id"))
	proj, err := h.store.GetProjectByIDOrSlug(r.Context(), projectID)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	snaps, err := h.store.ListSnapshotsByProject(r.Context(), proj.ID)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]SnapshotResponse, 0, len(snaps))
	for _, sn := range snaps {
		out = append(out, SnapshotResponse{
			Snapshot: sn,
			Stale:    isSnapshotStale(sn, proj.BlueprintHash),
		})
	}
	WriteJSON(w, http.StatusOK, out)
}

func (h *Hub) handleBuildProjectSnapshot(w http.ResponseWriter, r *http.Request) {
	projectID := strings.TrimSpace(r.PathValue("id"))
	proj, err := h.store.GetProjectByIDOrSlug(r.Context(), projectID)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req buildSnapshotRequest
	if err := DecodeJSONOptional(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	bp, err := blueprint.Parse([]byte(proj.BlueprintYAML))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	runtimeType := strings.ToLower(strings.TrimSpace(req.RuntimeType))
	if runtimeType == "" {
		runtimeType = strings.ToLower(strings.TrimSpace(bp.Runtime.Type))
	}
	if runtimeType == "" {
		runtimeType = "vm"
	}
	if runtimeType != "vm" && runtimeType != "container" && runtimeType != "microvm" {
		WriteJSONError(w, http.StatusBadRequest, "invalid runtime_type (expected vm, container, or microvm)")
		return
	}

	decision, err := h.SelectNode(r.Context(), ScheduleRequest{
		PreferredNodeID:  strings.TrimSpace(req.NodeID),
		Provider:         strings.TrimSpace(req.Provider),
		Region:           strings.TrimSpace(req.Region),
		NodeTags:         bp.Runtime.NodeTags,
		RuntimeType:      runtimeType,
		RequireSnapshots: true,
	})
	if err != nil {
		WriteJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	vcpu := req.VCPU
	if vcpu <= 0 {
		vcpu = bp.Runtime.VCPU
	}
	memoryMB := req.MemoryMB
	if memoryMB <= 0 {
		memoryMB = bp.MemoryMB()
	}
	diskGB := req.DiskGB
	if diskGB <= 0 {
		diskGB = bp.DiskGB()
	}

	bpHash := proj.BlueprintHash
	if bpHash == "" {
		bpHash = computeProjectBlueprintHash(*proj, bp)
	}

	snapID := uuid.NewString()
	snap := store.Snapshot{
		ID:            snapID,
		ProjectID:     proj.ID,
		NodeID:        decision.NodeID,
		Driver:        decision.Provider,
		BlueprintHash: bpHash,
		Status:        "building",
	}
	if err := h.store.CreateSnapshot(r.Context(), snap); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := h.store.GetSnapshot(r.Context(), snapID)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// SECURITY: SnapshotBuildParams intentionally carries ZERO general runtime
	// secrets, Vault env, API keys, SSH keys, or OAuth credentials so Golden
	// Snapshots stay clean. Only an optional, transient, memory-only GitToken is
	// resolved strictly for ephemeral GIT_ASKPASS during git clone/fetch.
	gitToken := h.vault.LookupGitToken(r.Context(), proj.ID)
	effRepos := proj.EffectiveRepos()
	protoRepos := make([]protocol.RepoSpec, 0, len(effRepos))
	for _, r := range effRepos {
		protoRepos = append(protoRepos, protocol.RepoSpec{
			Name:            r.Name,
			URL:             r.URL,
			Branch:          r.DefaultBranch,
			DefaultBranch:   r.DefaultBranch,
			Ref:             r.Ref,
			Path:            r.Path,
			Primary:         r.Primary,
			Depth:           r.Depth,
			ProtectBranches: append([]string(nil), r.ProtectBranches...),
		})
	}

	buildParams := protocol.SnapshotBuildParams{
		SnapshotID:    snapID,
		ProjectID:     proj.ID,
		Repos:         protoRepos,
		RepoURL:       proj.RepoURL,
		DefaultBranch: proj.DefaultBranch,
		BlueprintYAML: proj.BlueprintYAML,
		RuntimeType:   runtimeType,
		Region:        decision.Region,
		VCPU:          vcpu,
		MemoryMB:      memoryMB,
		DiskGB:        diskGB,
		GitToken:      gitToken,
	}

	h.SpawnBackground(func() {
		h.runSnapshotBuildAsync(decision.NodeID, buildParams)
	})

	WriteJSON(w, http.StatusCreated, SnapshotResponse{
		Snapshot: *stored,
		Stale:    false,
	})
}

func (h *Hub) registerSnapshotWatcher(snapshotID string) (<-chan protocol.SnapshotStatusNotification, func()) {
	ch := make(chan protocol.SnapshotStatusNotification, 1)
	h.watchMu.Lock()
	if h.snapshotWatchers == nil {
		h.snapshotWatchers = make(map[string]chan protocol.SnapshotStatusNotification)
	}
	h.snapshotWatchers[snapshotID] = ch
	h.watchMu.Unlock()
	return ch, func() {
		h.watchMu.Lock()
		if cur, ok := h.snapshotWatchers[snapshotID]; ok && cur == ch {
			delete(h.snapshotWatchers, snapshotID)
		}
		h.watchMu.Unlock()
	}
}

func (h *Hub) notifySnapshotWatcher(notif protocol.SnapshotStatusNotification) {
	h.watchMu.Lock()
	ch := h.snapshotWatchers[notif.SnapshotID]
	h.watchMu.Unlock()
	if ch != nil {
		select {
		case ch <- notif:
		default:
		}
	}
}

func (h *Hub) handleSnapshotStatusNotification(ctx context.Context, nodeID string, notif protocol.SnapshotStatusNotification) {
	status := strings.ToLower(strings.TrimSpace(notif.Status))
	if status != "ready" && status != "failed" {
		return
	}

	snap, err := h.store.GetSnapshot(ctx, notif.SnapshotID)
	if err != nil {
		return
	}
	if nodeID != "" && snap.NodeID != "" && snap.NodeID != nodeID {
		return
	}
	// Never downgrade an already-ready snapshot.
	if snap.Status == "ready" && status != "ready" {
		return
	}

	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if status == "ready" {
		snapshotRef := strings.TrimSpace(notif.DriverSnapshotRef)
		if snapshotRef == "" {
			snapshotRef = strings.TrimSpace(notif.IncusSourceName)
		}
		if uErr := h.store.UpdateSnapshotStatus(bgCtx, notif.SnapshotID, "ready", snapshotRef, notif.BaseCommitSHA, notif.RepoCommits, notif.SizeBytes, ""); uErr != nil {
			log.Printf("[hub] failed updating ready snapshot %s from async status: %v", notif.SnapshotID, uErr)
		} else {
			log.Printf("[hub] snapshot %s ready on node %s (ref=%s)", notif.SnapshotID, snap.NodeID, snapshotRef)
		}
	} else {
		errMsg := strings.TrimSpace(notif.ErrorMessage)
		if errMsg == "" {
			errMsg = "snapshot build failed on node"
		}
		if uErr := h.store.UpdateSnapshotStatus(bgCtx, notif.SnapshotID, "failed", "", "", nil, 0, errMsg); uErr != nil {
			log.Printf("[hub] failed updating failed snapshot %s from async status: %v", notif.SnapshotID, uErr)
		} else {
			log.Printf("[hub] snapshot %s build failed on node %s (async): %s", notif.SnapshotID, snap.NodeID, errMsg)
		}
	}
	h.notifySnapshotWatcher(notif)
}

func isTransportDisconnectErr(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *protocol.RPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "rpc connection closed") ||
		strings.Contains(msg, "session shutdown") ||
		strings.Contains(msg, "yamux") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "use of closed network connection")
}

func (h *Hub) runSnapshotBuildAsync(nodeID string, params protocol.SnapshotBuildParams) {
	ctx, cancel := context.WithTimeout(h.ctx, snapshotBuildTimeout)
	defer cancel()

	watchCh, cleanupWatch := h.registerSnapshotWatcher(params.SnapshotID)
	defer cleanupWatch()

	var res protocol.SnapshotBuildResult
	err := h.nodeHub.CallNode(ctx, nodeID, protocol.RPCNodeSnapshotBuild, params, &res)
	if h.ctx.Err() != nil {
		return
	}

	bgCtx, bgCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer bgCancel()

	if err != nil {
		// If the RPC stream broke due to a transient tunnel drop (e.g. Tailscale blip),
		// keep the snapshot in "building" and wait for litchi-node to finish and deliver
		// server.snapshot.status upon reconnect (or until snapshotBuildTimeout expires).
		if isTransportDisconnectErr(err) && ctx.Err() == nil {
			log.Printf("[hub] snapshot %s lost RPC channel to node %s (%v); awaiting async completion", params.SnapshotID, nodeID, err)
			select {
			case <-watchCh:
				return
			case <-ctx.Done():
				if h.ctx.Err() != nil {
					return
				}
				if cur, gErr := h.store.GetSnapshot(bgCtx, params.SnapshotID); gErr == nil && cur.Status != "building" {
					return
				}
				err = ctx.Err()
			}
		}

		// If an async status notification already finalized the snapshot, keep it.
		if cur, gErr := h.store.GetSnapshot(bgCtx, params.SnapshotID); gErr == nil && cur.Status != "building" {
			return
		}
		errMsg := sanitize.RedactToken(err.Error(), params.GitToken)
		log.Printf("[hub] snapshot %s build failed on node %s: %s", params.SnapshotID, nodeID, errMsg)
		_ = h.store.UpdateSnapshotStatus(bgCtx, params.SnapshotID, "failed", "", "", nil, 0, errMsg)
		return
	}

	snapshotRef := strings.TrimSpace(res.DriverSnapshotRef)
	if snapshotRef == "" {
		snapshotRef = strings.TrimSpace(res.IncusSourceName)
	}
	if uErr := h.store.UpdateSnapshotStatus(bgCtx, params.SnapshotID, "ready", snapshotRef, res.BaseCommitSHA, res.RepoCommits, res.SizeBytes, ""); uErr != nil {
		log.Printf("[hub] failed updating ready snapshot %s: %v", params.SnapshotID, uErr)
	}
}

func (h *Hub) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	snap, err := h.store.GetSnapshot(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "snapshot not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	snapRef := effectiveSnapshotRef(*snap)
	if snapRef != "" && snap.NodeID != "" && h.nodeHub.IsNodeOnline(snap.NodeID) {
		delCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		if dErr := h.nodeHub.CallNode(delCtx, snap.NodeID, protocol.RPCNodeSnapshotDelete, protocol.SnapshotDeleteParams{
			DriverSnapshotRef: snapRef,
			IncusSourceName:   snap.IncusSnapshotName,
		}, nil); dErr != nil {
			log.Printf("[hub] best-effort delete snapshot %s on node %s failed: %v", id, snap.NodeID, dErr)
		}
		cancel()
	}

	if err := h.store.DeleteSnapshot(r.Context(), id); err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func isSnapshotStale(sn store.Snapshot, projectBlueprintHash string) bool {
	if sn.Status != "ready" || projectBlueprintHash == "" {
		return false
	}
	return sn.BlueprintHash != projectBlueprintHash
}
