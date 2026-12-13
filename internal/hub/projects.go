package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/prometeucorp/open-litchi/internal/blueprint"
	"github.com/prometeucorp/open-litchi/internal/store"
)

// ProjectResponse enriches store.Project with live environment count and latest
// Golden Snapshot health status for the Web UI and CLI.
type ProjectResponse struct {
	store.Project
	ActiveEnvironmentCount int    `json:"active_environment_count"`
	LatestSnapshotStatus   string `json:"latest_snapshot_status"` // "ready" | "building" | "stale" | "failed" | "none"
}

type createProjectRequest struct {
	Name                  string              `json:"name"`
	Slug                  string              `json:"slug"`
	RepoURL               string              `json:"repo_url"`
	DefaultBranch         string              `json:"default_branch"`
	Repos                 []store.ProjectRepo `json:"repos"`
	BlueprintYAML         string              `json:"blueprint_yaml"`
	DefaultIdleTimeoutSec *int                `json:"default_idle_timeout_sec"`
}

type updateProjectRequest struct {
	Name                  *string              `json:"name"`
	Slug                  *string              `json:"slug"`
	RepoURL               *string              `json:"repo_url"`
	DefaultBranch         *string              `json:"default_branch"`
	Repos                 *[]store.ProjectRepo `json:"repos"`
	BlueprintYAML         *string              `json:"blueprint_yaml"`
	DefaultIdleTimeoutSec *int                 `json:"default_idle_timeout_sec"`
}

func (h *Hub) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := h.store.ListProjects(r.Context())
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]ProjectResponse, 0, len(projects))
	for i := range projects {
		out = append(out, h.enrichProject(r.Context(), projects[i]))
	}
	WriteJSON(w, http.StatusOK, out)
}

func (h *Hub) handleGetProject(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	proj, err := h.store.GetProjectByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, h.enrichProject(r.Context(), *proj))
}

func (h *Hub) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req createProjectRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		WriteJSONError(w, http.StatusBadRequest, "name is required")
		return
	}

	bp, err := blueprint.Parse([]byte(req.BlueprintYAML))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid blueprint_yaml: %v", err))
		return
	}

	repos, err := normalizeProjectRepos(req.Repos, bp, req.RepoURL, req.DefaultBranch)
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	projID := uuid.NewString()
	explicitSlug := strings.TrimSpace(req.Slug)
	slug := explicitSlug
	if slug != "" {
		if err := store.ValidateEnvSlug(slug); err != nil {
			WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		slug = store.SanitizeSlug(name, 48)
		if slug == "" {
			slug = "proj-" + projID[:8]
		}
	}

	idleTimeout := 1800
	if req.DefaultIdleTimeoutSec != nil {
		if *req.DefaultIdleTimeoutSec < 0 {
			WriteJSONError(w, http.StatusBadRequest, "default_idle_timeout_sec must be >= 0")
			return
		}
		idleTimeout = *req.DefaultIdleTimeoutSec
	} else if d := bp.IdleTimeoutDuration(); d > 0 {
		idleTimeout = int(d.Seconds())
	}

	proj := store.Project{
		ID:                    projID,
		Name:                  name,
		Slug:                  slug,
		RepoURL:               strings.TrimSpace(req.RepoURL),
		DefaultBranch:         strings.TrimSpace(req.DefaultBranch),
		Repos:                 repos,
		BlueprintYAML:         req.BlueprintYAML,
		DefaultIdleTimeoutSec: idleTimeout,
	}
	proj.BlueprintHash = computeProjectBlueprintHash(proj, bp)

	err = h.store.CreateProject(r.Context(), proj)
	if errors.Is(err, store.ErrDuplicateSlug) && explicitSlug == "" {
		// Retry once with a short random suffix when an auto-derived slug collides.
		suffix := "-" + projID[:6]
		base := store.SanitizeSlug(slug, 57-len(suffix))
		if base == "" {
			base = "proj"
		}
		proj.Slug = base + suffix
		err = h.store.CreateProject(r.Context(), proj)
	}
	if errors.Is(err, store.ErrDuplicateSlug) {
		WriteJSONError(w, http.StatusConflict, "project slug already in use")
		return
	}
	if errors.Is(err, store.ErrSlugInvalid) {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	saved, err := h.store.GetProject(r.Context(), projID)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusCreated, h.enrichProject(r.Context(), *saved))
}

func (h *Hub) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	existing, err := h.store.GetProjectByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req updateProjectRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	updated := *existing
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" {
			WriteJSONError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		updated.Name = n
	}
	if req.Slug != nil {
		sl := strings.TrimSpace(*req.Slug)
		if sl != "" {
			if err := store.ValidateEnvSlug(sl); err != nil {
				WriteJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		updated.Slug = sl
	}
	if req.BlueprintYAML != nil {
		updated.BlueprintYAML = *req.BlueprintYAML
	}

	bp, err := blueprint.Parse([]byte(updated.BlueprintYAML))
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid blueprint_yaml: %v", err))
		return
	}

	if req.Repos != nil {
		repos, err := normalizeProjectRepos(*req.Repos, bp, "", "")
		if err != nil {
			WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		updated.Repos = repos
		// Resync legacy single-repo columns from updated primary repo.
		updated.RepoURL = ""
		updated.DefaultBranch = ""
	} else {
		if req.RepoURL != nil {
			updated.RepoURL = strings.TrimSpace(*req.RepoURL)
		}
		if req.DefaultBranch != nil {
			updated.DefaultBranch = strings.TrimSpace(*req.DefaultBranch)
		}
		if req.RepoURL != nil || req.DefaultBranch != nil {
			if len(updated.Repos) <= 1 && updated.RepoURL != "" {
				branch := updated.DefaultBranch
				if branch == "" {
					branch = "main"
				}
				updated.Repos = []store.ProjectRepo{{
					Name:          "workspace",
					URL:           updated.RepoURL,
					DefaultBranch: branch,
					Path:          "/workspace",
					Primary:       true,
				}}
			}
		} else if req.BlueprintYAML != nil && len(bp.Repos) > 0 {
			repos, err := normalizeProjectRepos(nil, bp, updated.RepoURL, updated.DefaultBranch)
			if err != nil {
				WriteJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			updated.Repos = repos
		}
	}

	if req.DefaultIdleTimeoutSec != nil {
		if *req.DefaultIdleTimeoutSec < 0 {
			WriteJSONError(w, http.StatusBadRequest, "default_idle_timeout_sec must be >= 0")
			return
		}
		updated.DefaultIdleTimeoutSec = *req.DefaultIdleTimeoutSec
	}

	updated.BlueprintHash = computeProjectBlueprintHash(updated, bp)

	err = h.store.UpdateProject(r.Context(), updated)
	if errors.Is(err, store.ErrDuplicateSlug) {
		WriteJSONError(w, http.StatusConflict, "project slug already in use")
		return
	}
	if errors.Is(err, store.ErrSlugInvalid) {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	saved, err := h.store.GetProject(r.Context(), existing.ID)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, h.enrichProject(r.Context(), *saved))
}

func (h *Hub) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	idOrSlug := strings.TrimSpace(r.PathValue("id"))
	proj, err := h.store.GetProjectByIDOrSlug(r.Context(), idOrSlug)
	if errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	force := isQueryTrue(r, "force")
	if !force {
		activeCount, err := h.store.CountActiveEnvironmentsByProject(r.Context(), proj.ID)
		if err != nil {
			WriteJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if activeCount > 0 {
			WriteJSONError(w, http.StatusConflict, fmt.Sprintf("project has %d active environment(s); pass ?force=true to delete anyway", activeCount))
			return
		}
	}

	if err := h.store.DeleteProject(r.Context(), proj.ID); errors.Is(err, store.ErrNotFound) {
		WriteJSONError(w, http.StatusNotFound, "project not found")
		return
	} else if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Hub) enrichProject(ctx context.Context, p store.Project) ProjectResponse {
	activeCount, _ := h.store.CountActiveEnvironmentsByProject(ctx, p.ID)
	snaps, _ := h.store.ListSnapshotsByProject(ctx, p.ID)

	snapStatus := "none"
	hasReadyFresh := false
	hasReadyStale := false
	hasBuilding := false
	hasFailed := false
	for _, sn := range snaps {
		switch sn.Status {
		case "building":
			hasBuilding = true
		case "ready":
			if p.BlueprintHash != "" && sn.BlueprintHash != p.BlueprintHash {
				hasReadyStale = true
			} else {
				hasReadyFresh = true
			}
		case "failed":
			hasFailed = true
		}
	}
	switch {
	case hasBuilding && !hasReadyFresh:
		snapStatus = "building"
	case hasReadyFresh:
		snapStatus = "ready"
	case hasReadyStale:
		snapStatus = "stale"
	case hasFailed:
		snapStatus = "failed"
	default:
		snapStatus = "none"
	}

	return ProjectResponse{
		Project:                p,
		ActiveEnvironmentCount: activeCount,
		LatestSnapshotStatus:   snapStatus,
	}
}

func normalizeProjectRepos(raw []store.ProjectRepo, bp blueprint.Blueprint, repoURL, defaultBranch string) ([]store.ProjectRepo, error) {
	if len(raw) > 0 {
		out := make([]store.ProjectRepo, 0, len(raw))
		seen := make(map[string]struct{}, len(raw))
		primaryCount := 0
		for i, r := range raw {
			u := strings.TrimSpace(r.URL)
			if u == "" {
				return nil, fmt.Errorf("repos[%d].url is required", i)
			}
			name := strings.TrimSpace(r.Name)
			if name == "" {
				name = inferRepoNameFromURL(u, i)
			}
			key := strings.ToLower(name)
			if _, dup := seen[key]; dup {
				return nil, fmt.Errorf("duplicate repo name %q", name)
			}
			seen[key] = struct{}{}

			br := strings.TrimSpace(r.DefaultBranch)
			if br == "" {
				br = "main"
			}
			p := strings.TrimSpace(r.Path)
			if p == "" {
				p = "/workspace/" + name
			} else if !strings.HasPrefix(p, "/") {
				clean, err := blueprint.ValidateWorkspaceRelPath(p, true)
				if err != nil {
					return nil, fmt.Errorf("repos[%d].path: %w", i, err)
				}
				if clean == "." {
					p = "/workspace"
				} else {
					p = "/workspace/" + clean
				}
			}
			if r.Primary {
				primaryCount++
			}
			out = append(out, store.ProjectRepo{
				Name:            name,
				URL:             u,
				DefaultBranch:   br,
				Ref:             strings.TrimSpace(r.Ref),
				Path:            p,
				Primary:         r.Primary,
				Depth:           r.Depth,
				ProtectBranches: append([]string(nil), r.ProtectBranches...),
			})
		}
		if primaryCount == 0 && len(out) > 0 {
			out[0].Primary = true
		}
		return out, nil
	}

	if len(bp.Repos) > 0 {
		ordered := bp.OrderedRepos()
		out := make([]store.ProjectRepo, 0, len(ordered))
		primarySet := false
		for _, r := range ordered {
			br := strings.TrimSpace(r.Branch)
			if br == "" {
				br = "main"
			}
			rel := r.EffectivePath()
			absPath := "/workspace/" + rel
			if clean, err := blueprint.ValidateWorkspaceRelPath(rel, true); err == nil {
				if clean == "." {
					absPath = "/workspace"
				} else {
					absPath = "/workspace/" + clean
				}
			}
			if r.Primary {
				primarySet = true
			}
			out = append(out, store.ProjectRepo{
				Name:            r.Name,
				URL:             r.URL,
				DefaultBranch:   br,
				Ref:             r.Ref,
				Path:            absPath,
				Primary:         r.Primary,
				Depth:           r.Depth,
				ProtectBranches: append([]string(nil), r.ProtectBranches...),
			})
		}
		if !primarySet && len(out) > 0 {
			out[0].Primary = true
		}
		return out, nil
	}

	if u := strings.TrimSpace(repoURL); u != "" {
		br := strings.TrimSpace(defaultBranch)
		if br == "" {
			br = "main"
		}
		return []store.ProjectRepo{{
			Name:          "workspace",
			URL:           u,
			DefaultBranch: br,
			Path:          "/workspace",
			Primary:       true,
		}}, nil
	}

	return []store.ProjectRepo{}, nil
}

func computeProjectBlueprintHash(proj store.Project, bp blueprint.Blueprint) string {
	// Include effective project repos in the blueprint hash so updating a
	// project's repo list marks previously built Golden Snapshots stale.
	if len(bp.Repos) == 0 {
		eff := proj.EffectiveRepos()
		if len(eff) > 0 {
			bp.Repos = make([]blueprint.RepoSpec, 0, len(eff))
			for _, r := range eff {
				rel := strings.TrimPrefix(strings.TrimPrefix(r.Path, "/workspace"), "/")
				if rel == "" {
					rel = "."
				}
				bp.Repos = append(bp.Repos, blueprint.RepoSpec{
					Name:    r.Name,
					URL:     r.URL,
					Branch:  r.DefaultBranch,
					Path:    rel,
					Primary: r.Primary,
				})
			}
		}
	}
	return bp.BlueprintHash("")
}

func inferRepoNameFromURL(rawURL string, idx int) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	if idxColon := strings.LastIndex(trimmed, ":"); idxColon >= 0 && !strings.Contains(trimmed, "://") {
		trimmed = trimmed[idxColon+1:]
	}
	base := path.Base(trimmed)
	clean := store.SanitizeSlug(base, 48)
	if clean == "" {
		return fmt.Sprintf("repo-%d", idx+1)
	}
	return clean
}
