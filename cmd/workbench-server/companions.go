// Linked companion repositories: project-level companion links, per-thread
// companion git worktrees, HTTP endpoints, and read-only project discovery
// tools (`project_list`, `project_read`).
package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	projectListToolName = "project_list"
	projectReadToolName = "project_read"
)

func projectDisplayName(p Project) string {
	if name := strings.TrimSpace(p.Name); name != "" {
		return name
	}
	name := filepath.Base(strings.TrimRight(strings.TrimSpace(p.Path), "/\\"))
	if name != "" && name != "." && name != "/" {
		return name
	}
	if p.RepoURL != nil && *p.RepoURL != "" {
		u := strings.TrimSuffix(strings.TrimRight(*p.RepoURL, "/"), ".git")
		if idx := strings.LastIndex(u, "/"); idx >= 0 && idx+1 < len(u) {
			return u[idx+1:]
		}
	}
	return p.ID
}

func (s *Server) enrichedProjectCompanions(projectID string) []storepkg.ProjectCompanion {
	raw := s.store.ListProjectCompanions(projectID)
	if len(raw) == 0 {
		return nil
	}
	out := make([]storepkg.ProjectCompanion, 0, len(raw))
	for _, c := range raw {
		if cp, ok := s.store.GetProject(c.CompanionProjectID); ok {
			c.Name = projectDisplayName(cp)
			c.Path = cp.Path
			c.RepoURL = cp.RepoURL
			if cp.IsGitRepo {
				c.GitRemoteURL = gitOriginRemoteURL(context.Background(), cp.Path)
			}
		}
		out = append(out, c)
	}
	return out
}

func (s *Server) annotateProject(p Project) Project {
	if p.IsGitRepo {
		p.GitRemoteURL = gitOriginRemoteURL(context.Background(), p.Path)
	}
	p.Companions = s.enrichedProjectCompanions(p.ID)
	return p
}

func (s *Server) annotateProjects(list []Project) []Project {
	for i := range list {
		list[i] = s.annotateProject(list[i])
	}
	return list
}

// --- HTTP API handlers ------------------------------------------------------

type linkCompanionRequest struct {
	CompanionProjectID string `json:"companion_project_id"`
	Access             string `json:"access"` // "rw" (default) | "ro"
}

func (s *Server) handleListProjectCompanions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetProject(id); !ok {
		mapAPIError(w, errNotFound("project "+id))
		return
	}
	list := s.enrichedProjectCompanions(id)
	if list == nil {
		list = []storepkg.ProjectCompanion{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleLinkProjectCompanion(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	var req linkCompanionRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	linked, err := s.linkProjectCompanion(projectID, req.CompanionProjectID, req.Access)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, linked)
}

func (s *Server) handleUnlinkProjectCompanion(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	companionID := r.PathValue("companion_id")
	if _, ok := s.store.GetProject(projectID); !ok {
		mapAPIError(w, errNotFound("project "+projectID))
		return
	}
	if err := s.store.RemoveProjectCompanion(projectID, companionID); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("project.companion_unlinked", eventRefs{projectID: projectID}, map[string]any{
		"companion_project_id": companionID,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) linkProjectCompanion(projectID, companionProjectID, access string) (storepkg.ProjectCompanion, error) {
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		return storepkg.ProjectCompanion{}, errNotFound("project " + projectID)
	}
	if proj.ArchivedAt != nil {
		return storepkg.ProjectCompanion{}, errConflict("project " + projectID + " is archived")
	}
	companionProjectID = strings.TrimSpace(companionProjectID)
	if companionProjectID == "" {
		return storepkg.ProjectCompanion{}, errInvalid("companion_project_id is required")
	}
	if companionProjectID == projectID {
		return storepkg.ProjectCompanion{}, errInvalid("a project cannot be linked to itself")
	}
	compProj, ok := s.store.GetProject(companionProjectID)
	if !ok {
		return storepkg.ProjectCompanion{}, errNotFound("companion project " + companionProjectID)
	}
	if compProj.ArchivedAt != nil {
		return storepkg.ProjectCompanion{}, errConflict("companion project " + companionProjectID + " is archived")
	}
	if !compProj.IsGitRepo {
		return storepkg.ProjectCompanion{}, errConflict("companion project " + companionProjectID + " must be a git repository")
	}
	access = strings.ToLower(strings.TrimSpace(access))
	if access == "" {
		access = storepkg.CompanionAccessRW
	}
	if !storepkg.ValidCompanionAccess(access) {
		return storepkg.ProjectCompanion{}, errInvalid("access must be 'rw' or 'ro'")
	}
	saved, err := s.store.SetProjectCompanion(storepkg.ProjectCompanion{
		ProjectID:          projectID,
		CompanionProjectID: companionProjectID,
		Access:             access,
	})
	if err != nil {
		return storepkg.ProjectCompanion{}, err
	}
	saved.Name = projectDisplayName(compProj)
	saved.Path = compProj.Path
	saved.RepoURL = compProj.RepoURL
	if compProj.IsGitRepo {
		saved.GitRemoteURL = gitOriginRemoteURL(context.Background(), compProj.Path)
	}
	s.event("project.companion_linked", eventRefs{projectID: projectID}, map[string]any{
		"companion_project_id": companionProjectID,
		"name":                 saved.Name,
		"access":               saved.Access,
	})
	return saved, nil
}

func (s *Server) handleListThreadCompanions(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	list := s.store.ListThreadCompanions(threadID)
	if list == nil {
		list = []storepkg.ThreadCompanion{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleAttachThreadCompanion(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	var req linkCompanionRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	tc, err := s.attachThreadCompanion(r.Context(), threadID, req.CompanionProjectID, req.Access)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tc)
}

func (s *Server) handleDetachThreadCompanion(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	companionID := r.PathValue("companion_id")
	if err := s.detachThreadCompanion(r.Context(), threadID, companionID); err != nil {
		mapAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) attachThreadCompanion(ctx context.Context, threadID, companionProjectID, access string) (storepkg.ThreadCompanion, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return storepkg.ThreadCompanion{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return storepkg.ThreadCompanion{}, errConflict("thread " + threadID + " is archived")
	}
	companionProjectID = strings.TrimSpace(companionProjectID)
	if companionProjectID == "" {
		return storepkg.ThreadCompanion{}, errInvalid("companion_project_id is required")
	}
	if companionProjectID == th.ProjectID {
		return storepkg.ThreadCompanion{}, errInvalid("cannot attach a thread's own project as a companion")
	}
	compProj, ok := s.store.GetProject(companionProjectID)
	if !ok {
		return storepkg.ThreadCompanion{}, errNotFound("companion project " + companionProjectID)
	}
	if compProj.ArchivedAt != nil {
		return storepkg.ThreadCompanion{}, errConflict("companion project " + companionProjectID + " is archived")
	}
	if !compProj.IsGitRepo {
		return storepkg.ThreadCompanion{}, errConflict("companion project " + companionProjectID + " must be a git repository")
	}
	access = strings.ToLower(strings.TrimSpace(access))
	if access == "" {
		access = storepkg.CompanionAccessRW
	}
	if !storepkg.ValidCompanionAccess(access) {
		return storepkg.ThreadCompanion{}, errInvalid("access must be 'rw' or 'ro'")
	}
	return s.materializeThreadCompanion(ctx, th, compProj, access)
}

func (s *Server) detachThreadCompanion(ctx context.Context, threadID, companionProjectID string) error {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return errNotFound("thread " + threadID)
	}
	if _, sid, live := s.runningTurn(threadID); live {
		return errConflict("thread " + threadID + " has a running session " + sid + ": stop it before detaching a companion")
	}
	tc, ok := s.store.GetThreadCompanion(threadID, companionProjectID)
	if !ok {
		return errNotFound("companion " + companionProjectID + " on thread " + threadID)
	}
	if tc.WorktreePath != "" {
		if _, err := s.removeWorktree(ctx, tc.WorktreePath); err != nil {
			return errInternal("remove companion worktree " + tc.WorktreePath + ": " + err.Error())
		}
	}
	if err := s.store.RemoveThreadCompanion(threadID, companionProjectID); err != nil {
		return err
	}
	s.event("thread.companion_detached", eventRefs{projectID: th.ProjectID, threadID: threadID}, map[string]any{
		"companion_project_id": companionProjectID,
		"name":                 tc.Name,
		"branch_kept":          tc.Branch,
	})
	return nil
}

// --- Per-thread companion worktree lifecycle --------------------------------

// materializeThreadCompanion ensures a dedicated per-thread git worktree exists
// for compProj on thread th (branch wb/<compProj.ID>/<th.ID>) and persists the
// thread_companions row. Idempotent: if already materialized on disk, updates
// access/metadata without recreating the worktree.
func (s *Server) materializeThreadCompanion(ctx context.Context, th Thread, compProj Project, access string) (storepkg.ThreadCompanion, error) {
	if access == "" {
		access = storepkg.CompanionAccessRW
	}
	if existing, ok := s.store.GetThreadCompanion(th.ID, compProj.ID); ok && existing.WorktreePath != "" {
		if _, err := os.Stat(existing.WorktreePath); err == nil {
			existing.Access = access
			existing.Name = projectDisplayName(compProj)
			return s.store.UpsertThreadCompanion(existing)
		}
	}
	repoRoot, err := s.ensureRepoRoot(ctx, compProj)
	if err != nil {
		return storepkg.ThreadCompanion{}, err
	}
	base, baseBranch, err := repoHeadAndBranch(ctx, repoRoot)
	if err != nil {
		return storepkg.ThreadCompanion{}, errInternal("companion repo " + projectDisplayName(compProj) + ": " + err.Error())
	}
	branch := "wb/" + compProj.ID + "/" + th.ID
	wt, err := s.addWorktree(ctx, repoRoot, base, branch)
	if err != nil {
		return storepkg.ThreadCompanion{}, errInternal("companion worktree create for " + projectDisplayName(compProj) + ": " + err.Error())
	}
	saved, err := s.store.UpsertThreadCompanion(storepkg.ThreadCompanion{
		ThreadID:           th.ID,
		CompanionProjectID: compProj.ID,
		Name:               projectDisplayName(compProj),
		Access:             access,
		Branch:             branch,
		BaseBranch:         baseBranch,
		WorktreePath:       wt,
	})
	if err != nil {
		_, _ = s.removeWorktree(ctx, wt)
		return storepkg.ThreadCompanion{}, err
	}
	s.event("thread.companion_attached", eventRefs{projectID: th.ProjectID, threadID: th.ID}, map[string]any{
		"companion_project_id": compProj.ID,
		"name":                 saved.Name,
		"access":               saved.Access,
		"branch":               saved.Branch,
		"base":                 saved.BaseBranch,
		"worktree":             saved.WorktreePath,
	})
	return saved, nil
}

// syncThreadCompanions ensures every live git companion configured on
// th.ProjectID has a materialized per-thread worktree on th, syncs project-
// level access changes, and returns the active CompanionRoots for the turn.
func (s *Server) syncThreadCompanions(ctx context.Context, th Thread) []harness.CompanionRoot {
	if th.WorktreePath == "" {
		return nil
	}
	projLinks := s.store.ListProjectCompanions(th.ProjectID)
	projLinkMap := make(map[string]storepkg.ProjectCompanion, len(projLinks))
	for _, pc := range projLinks {
		projLinkMap[pc.CompanionProjectID] = pc
		compProj, ok := s.store.GetProject(pc.CompanionProjectID)
		if !ok || compProj.ArchivedAt != nil || !compProj.IsGitRepo {
			continue
		}
		if _, err := s.materializeThreadCompanion(ctx, th, compProj, pc.Access); err != nil {
			s.event("thread.companion_sync_failed", eventRefs{projectID: th.ProjectID, threadID: th.ID}, map[string]any{
				"companion_project_id": pc.CompanionProjectID,
				"error":                err.Error(),
			})
		}
	}

	attached := s.store.ListThreadCompanions(th.ID)
	roots := make([]harness.CompanionRoot, 0, len(attached))
	for _, tc := range attached {
		compProj, ok := s.store.GetProject(tc.CompanionProjectID)
		if !ok || compProj.ArchivedAt != nil {
			continue
		}
		if tc.WorktreePath == "" {
			continue
		}
		if _, err := os.Stat(tc.WorktreePath); err != nil {
			continue
		}
		access := tc.Access
		if pc, linked := projLinkMap[tc.CompanionProjectID]; linked {
			access = pc.Access
		}
		roots = append(roots, harness.CompanionRoot{
			ProjectID:  tc.CompanionProjectID,
			Name:       tc.Name,
			Path:       tc.WorktreePath,
			Branch:     tc.Branch,
			BaseBranch: tc.BaseBranch,
			Writable:   access == storepkg.CompanionAccessRW,
		})
	}
	return roots
}

// removeThreadCompanionWorktrees removes every per-thread companion worktree
// owned by th (keeping git branches, matching the primary worktree delete rule).
func (s *Server) removeThreadCompanionWorktrees(ctx context.Context, th Thread) error {
	for _, tc := range s.store.ListThreadCompanions(th.ID) {
		if tc.WorktreePath == "" {
			continue
		}
		if _, err := s.removeWorktree(ctx, tc.WorktreePath); err != nil {
			s.event("thread.delete_failed", eventRefs{projectID: th.ProjectID, threadID: th.ID}, map[string]any{
				"error":                err.Error(),
				"stage":                "companion_worktree",
				"companion_project_id": tc.CompanionProjectID,
			})
			return errInternal("remove companion worktree " + tc.WorktreePath + ": " + err.Error())
		}
	}
	return nil
}

// resolveThreadCompanion looks up a materialized companion on threadID by
// companion name (case-insensitive), companion_project_id, or worktree_path.
func (s *Server) resolveThreadCompanion(threadID, repoRef string) (storepkg.ThreadCompanion, bool) {
	ref := strings.TrimSpace(repoRef)
	if ref == "" {
		return storepkg.ThreadCompanion{}, false
	}
	low := strings.ToLower(ref)
	for _, tc := range s.store.ListThreadCompanions(threadID) {
		if tc.CompanionProjectID == ref ||
			strings.EqualFold(tc.Name, ref) ||
			strings.ToLower(filepath.Base(tc.WorktreePath)) == low ||
			filepath.Clean(tc.WorktreePath) == filepath.Clean(ref) {
			return tc, true
		}
	}
	return storepkg.ThreadCompanion{}, false
}

// --- Read-only Project Discovery Tools (project_list, project_read) ---------

type projectListTool struct {
	server *Server
}

func (t *projectListTool) Name() string { return projectListToolName }

func (t *projectListTool) Description() string {
	return "List live (non-archived) projects registered in Workbench along with their IDs, names, paths, repo URLs, and linked companion repositories."
}

func (t *projectListTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *projectListTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	projects := t.server.store.ListProjects()
	out := make([]map[string]any, 0, len(projects))
	for _, p := range projects {
		if p.ArchivedAt != nil {
			continue
		}
		p = t.server.annotateProject(p)
		entry := map[string]any{
			"id":          p.ID,
			"name":        projectDisplayName(p),
			"path":        p.Path,
			"is_git_repo": p.IsGitRepo,
		}
		if p.RepoURL != nil {
			entry["repo_url"] = *p.RepoURL
		}
		if p.GitRemoteURL != "" {
			entry["git_remote_url"] = p.GitRemoteURL
		}
		if len(p.Companions) > 0 {
			entry["companions"] = p.Companions
		}
		out = append(out, entry)
	}
	return jsonToolOutput(map[string]any{"projects": out})
}

type projectReadTool struct {
	server *Server
}

func (t *projectReadTool) Name() string { return projectReadToolName }

func (t *projectReadTool) Description() string {
	return "Read details and linked companion repositories for one Workbench project by project_id or project name."
}

func (t *projectReadTool) Parameters() map[string]string {
	return map[string]string{
		"project": "Project ID (e.g. p_1_...) or project name (e.g. infra-deploy)",
	}
}

func (t *projectReadTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ref := parseOptionalString(args, "project", "projectId", "project_id", "name")
	if ref == "" {
		return toolpkg.ToolResult{Error: "project (ID or name) is required"}
	}
	if p, ok := t.server.store.GetProject(ref); ok {
		return jsonToolOutput(t.server.annotateProject(p))
	}
	for _, p := range t.server.store.ListProjects() {
		if p.ArchivedAt != nil {
			continue
		}
		if strings.EqualFold(projectDisplayName(p), ref) {
			return jsonToolOutput(t.server.annotateProject(p))
		}
	}
	return toolpkg.ToolResult{Error: "project " + ref + " not found"}
}
