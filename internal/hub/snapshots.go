package hub

import (
	"context"
	"errors"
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

func (h *Hub) runSnapshotBuildAsync(nodeID string, params protocol.SnapshotBuildParams) {
	ctx, cancel := context.WithTimeout(h.ctx, snapshotBuildTimeout)
	defer cancel()

	var res protocol.SnapshotBuildResult
	err := h.nodeHub.CallNode(ctx, nodeID, protocol.RPCNodeSnapshotBuild, params, &res)
	if h.ctx.Err() != nil {
		return
	}

	bgCtx, bgCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer bgCancel()

	if err != nil {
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
