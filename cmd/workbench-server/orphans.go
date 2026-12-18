package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type orphanRecord struct {
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	DetectedAt string `json:"detected_at"`
}

// scanOrphans implements the contract's server-lifecycle line: at startup the
// server scans <dataDir>/worktrees/ and reconciles against the persisted
// threads (Task 4.3). A worktree whose <pID>/<tID> matches a live
// (non-archived) persisted thread is not an orphan — the thread survived the
// restart, so its worktree is expected. The rest are surfaced (loudly,
// operator-acted — detection and surfacing only, never auto-swept; D20
// donor). Each finding is logged loudly (worktree_orphan_detected) and
// recorded for GET /api/v1/orphans.
func (s *Server) scanOrphans() {
	s.orphansMu.Lock()
	defer s.orphansMu.Unlock()

	root := filepath.Join(s.dataDir, "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return // no worktrees yet: nothing to scan, not an error
		}
		// A data dir that exists but cannot be read is a loud startup
		// finding, not a silent empty list.
		s.event("orphan_scan_failed", eventRefs{}, map[string]any{"path": root, "error": err.Error()})
		return
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// The layout is <projectID>/<threadID>; a project dir may hold
		// several thread dirs.
		projectDir := filepath.Join(root, e.Name())
		threadEntries, err := os.ReadDir(projectDir)
		if err != nil {
			s.event("orphan_scan_failed", eventRefs{}, map[string]any{"path": projectDir, "error": err.Error()})
			continue
		}
		for _, te := range threadEntries {
			if !te.IsDir() {
				continue
			}
			wt := filepath.Join(projectDir, te.Name())
			// Reconcile against the persisted threads (Task 4.3): a worktree
			// whose <pID>/<tID> matches a live (non-archived) persisted thread
			// is not an orphan — the thread survived the restart, so its
			// worktree is expected, not double-counted.
			if th, ok := s.store.GetThread(te.Name()); ok && th.ProjectID == e.Name() && th.ArchivedAt == nil {
				continue
			}
			if s.store.HasLiveCompanionWorktree(e.Name(), te.Name()) {
				continue
			}
			branch := s.worktreeBranch(wt)
			s.orphans = append(s.orphans, orphanRecord{
				Path:       wt,
				Branch:     branch,
				DetectedAt: time.Now().UTC().Format(time.RFC3339),
			})
			s.event("worktree_orphan_detected", eventRefs{}, map[string]any{"path": wt, "branch": branch})
		}
	}
}

// worktreeBranch reads the branch from the worktree's git (the ground
// truth); an unreadable worktree (the repo it was cut from may be gone)
// reports the directory-derived name instead — never silent.
func (s *Server) worktreeBranch(wt string) string {
	if out, err := runGitOutput(context.Background(), wt, "branch", "--show-current"); err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	return filepath.Base(wt)
}

func (s *Server) handleOrphans(w http.ResponseWriter, r *http.Request) {
	s.orphansMu.Lock()
	out := make([]orphanRecord, len(s.orphans))
	copy(out, s.orphans)
	s.orphansMu.Unlock()
	if out == nil {
		out = []orphanRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"orphans": out})
}
