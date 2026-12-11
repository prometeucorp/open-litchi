package controlplane

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/protocol"
	"github.com/prometeucorp/open-litchi/internal/store"
	"github.com/google/uuid"
)

const snapshotBuildTimeout = 20 * time.Minute

type buildSnapshotRequest struct {
	NodeID      string `json:"node_id"`
	RuntimeType string `json:"runtime_type"`
	VCPU        int    `json:"vcpu"`
	MemoryMB    int    `json:"memory_mb"`
	DiskGB      int    `json:"disk_gb"`
}

func (s *Server) handleListProjectSnapshots(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), projectID); errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	snaps, err := s.store.ListSnapshotsByProject(r.Context(), projectID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snaps)
}

func (s *Server) handleBuildProjectSnapshot(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	proj, err := s.store.GetProject(r.Context(), projectID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req buildSnapshotRequest
	if err := decodeJSONOptional(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	bp, err := blueprint.Parse([]byte(proj.BlueprintYAML))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	runtimeType := strings.TrimSpace(req.RuntimeType)
	if runtimeType == "" {
		runtimeType = bp.Runtime.Type
	}
	if runtimeType != "vm" && runtimeType != "container" {
		writeJSONError(w, http.StatusBadRequest, "invalid runtime_type (expected vm or container)")
		return
	}

	decision, err := s.SelectNode(r.Context(), ScheduleRequest{
		PreferredNodeID: strings.TrimSpace(req.NodeID),
		NodeTags:        bp.Runtime.NodeTags,
		RuntimeType:     runtimeType,
	})
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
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

	snapID := uuid.NewString()
	snap := store.Snapshot{
		ID:        snapID,
		ProjectID: proj.ID,
		NodeID:    decision.NodeID,
		Status:    "building",
	}
	if err := s.store.CreateSnapshot(r.Context(), snap); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := s.store.GetSnapshot(r.Context(), snapID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// SECURITY: SnapshotBuildParams intentionally carries ZERO general runtime
	// secrets, Vault env, API keys, or OAuth credentials so Golden Snapshots
	// stay clean. Only an optional, transient, memory-only GitToken is resolved
	// (Vault GITHUB_TOKEN/GIT_TOKEN or host env fallback) strictly for ephemeral
	// GIT_ASKPASS during git clone/fetch; it is never exposed to build.commands
	// or written to disk.
	gitToken := s.vault.LookupGitToken(r.Context(), proj.ID)
	buildParams := protocol.SnapshotBuildParams{
		SnapshotID:    snapID,
		ProjectID:     proj.ID,
		RepoURL:       proj.RepoURL,
		DefaultBranch: proj.DefaultBranch,
		BlueprintYAML: proj.BlueprintYAML,
		RuntimeType:   runtimeType,
		VCPU:          vcpu,
		MemoryMB:      memoryMB,
		DiskGB:        diskGB,
		GitToken:      gitToken,
	}

	s.spawnBackground(func() {
		s.runSnapshotBuildAsync(decision.NodeID, buildParams)
	})

	writeJSON(w, http.StatusCreated, stored)
}

func (s *Server) runSnapshotBuildAsync(nodeID string, params protocol.SnapshotBuildParams) {
	ctx, cancel := context.WithTimeout(s.ctx, snapshotBuildTimeout)
	defer cancel()

	var res protocol.SnapshotBuildResult
	err := s.hub.CallNode(ctx, nodeID, "node.snapshot.build", params, &res)
	if s.ctx.Err() != nil {
		return
	}

	bgCtx, bgCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer bgCancel()

	if err != nil {
		errMsg := err.Error()
		if params.GitToken != "" {
			errMsg = strings.ReplaceAll(errMsg, params.GitToken, "[REDACTED]")
		}
		log.Printf("[controlplane] snapshot %s build failed on node %s: %s", params.SnapshotID, nodeID, errMsg)
		_ = s.store.UpdateSnapshotStatus(bgCtx, params.SnapshotID, "failed", "", "", 0, errMsg)
		return
	}

	if uErr := s.store.UpdateSnapshotStatus(bgCtx, params.SnapshotID, "ready", res.IncusSourceName, res.BaseCommitSHA, res.SizeBytes, ""); uErr != nil {
		log.Printf("[controlplane] failed updating ready snapshot %s: %v", params.SnapshotID, uErr)
	}
}

func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, err := s.store.GetSnapshot(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "snapshot not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if snap.IncusSnapshotName != "" && snap.NodeID != "" && s.hub.IsNodeOnline(snap.NodeID) {
		delCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		if dErr := s.hub.CallNode(delCtx, snap.NodeID, "node.snapshot.delete", protocol.SnapshotDeleteParams{
			IncusSourceName: snap.IncusSnapshotName,
		}, nil); dErr != nil {
			log.Printf("[controlplane] best-effort delete snapshot %s on node %s failed: %v", id, snap.NodeID, dErr)
		}
		cancel()
	}

	if err := s.store.DeleteSnapshot(r.Context(), id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
