package main

import (
	"net/http"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// Task 9.8 — the activity pane's Open PRs list: read-only, from the forge,
// for the PROJECT's repo_url. The pane never merges, pushes, or comments
// (the spec's boundary: `scm_write`/push stays denied until a push-preview
// surface exists; this is a glance list, not a client).
//
// The three states the web needs, with silence as the one option that is
// never on the table:
//
//   - unavailable (200, available:false + reason): a local-path project has
//     no forge to ask, and a repo the server holds no credential for is not
//     listed (the spec's "empty-state when clone-only/local or no token").
//     The reason says which — the pane shows it, so the empty is explained,
//     never inferred.
//   - failure (502, loud): the forge was asked and did not answer well. The
//     error reaches the pane; a listing failure never renders as "no PRs".
//   - listing (200, available:true): the forge answered; pulls is the list
//     (possibly genuinely empty).

type pullsResponse struct {
	Available bool           `json:"available"`
	Reason    string         `json:"reason,omitempty"`
	Pulls     []scmspkg.Pull `json:"pulls"`
}

// handleProjectPulls serves GET /api/v1/projects/{id}/pulls.
func (s *Server) handleProjectPulls(w http.ResponseWriter, r *http.Request) {
	proj, ok := s.store.GetProject(r.PathValue("id"))
	if !ok {
		mapAPIError(w, errNotFound("project "+r.PathValue("id")))
		return
	}
	if proj.RepoURL == nil {
		writeJSON(w, http.StatusOK, pullsResponse{
			Available: false,
			Reason:    "local-path project: there is no forge to list PRs from",
			Pulls:     []scmspkg.Pull{},
		})
		return
	}
	if s.forge == nil {
		writeJSON(w, http.StatusOK, pullsResponse{
			Available: false,
			Reason:    "no SCM forge is configured on this server",
			Pulls:     []scmspkg.Pull{},
		})
		return
	}
	repoURL := *proj.RepoURL
	hasCred, err := s.forge.HasCredential(r.Context(), repoURL)
	if err != nil {
		// A credential-store fault is louder than "no token": say so.
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "forge credential lookup for " + repoURL + ": " + err.Error(),
		})
		return
	}
	if !hasCred {
		writeJSON(w, http.StatusOK, pullsResponse{
			Available: false,
			Reason:    "no forge credential for " + repoURL + "'s host: list open PRs needs one (remember a token: workbench-server --remember-gitea-token <host>=<token>)",
			Pulls:     []scmspkg.Pull{},
		})
		return
	}
	pulls, err := s.forge.ListPulls(r.Context(), repoURL)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if pulls == nil {
		pulls = []scmspkg.Pull{}
	}
	writeJSON(w, http.StatusOK, pullsResponse{Available: true, Pulls: pulls})
}
