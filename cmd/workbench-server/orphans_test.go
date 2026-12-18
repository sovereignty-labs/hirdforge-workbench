package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// The contract's lifecycle line: every worktree on disk with no in-memory
// thread is an orphan after a restart — detection and surfacing only, never
// auto-swept (D20 donor).
func TestStartupOrphanScan(t *testing.T) {
	// A worktree layout left by a previous server run (not necessarily a
	// live git worktree — the source repo may be gone; the scan must still
	// report it).
	h := newTestServerWith(t, nil)
	deadWT := filepath.Join(h.dataDir, "worktrees", "p_1", "t_1")
	if err := os.MkdirAll(deadWT, 0o700); err != nil {
		t.Fatal(err)
	}
	// A second server over the same data dir performs the scan at startup.
	h2 := newTestServerWithDir(t, h.dataDir)

	code, body := h2.reqJSON(http.MethodGet, "/api/v1/orphans", nil)
	if code != http.StatusOK {
		t.Fatalf("GET orphans: status = %d", code)
	}
	list, _ := body["orphans"].([]any)
	if len(list) != 1 {
		t.Fatalf("orphans = %v, want exactly the one leftover", list)
	}
	orphan := list[0].(map[string]any)
	if orphan["path"] != deadWT {
		t.Errorf("orphan path = %v, want %s", orphan["path"], deadWT)
	}
	// Not a live git worktree: the branch falls back to the directory name
	// (never silent, never guessed).
	if orphan["branch"] != "t_1" {
		t.Errorf("orphan branch = %v, want fallback t_1", orphan["branch"])
	}
	if orphan["detected_at"] == "" || orphan["detected_at"] == nil {
		t.Error("orphan must carry detected_at")
	}
}

// A fresh data dir has no orphans; a thread created in THIS run is not an
// orphan (only the startup scan produces the list — Phase 2 semantics).
func TestOrphansEmptyOnFreshDataDir(t *testing.T) {
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	proj := h.openProject(repo, nil)
	h.createThread(str(proj, "id"), nil)

	code, body := h.reqJSON(http.MethodGet, "/api/v1/orphans", nil)
	if code != http.StatusOK {
		t.Fatalf("GET orphans: status = %d", code)
	}
	list, ok := body["orphans"].([]any)
	if !ok || len(list) != 0 {
		t.Fatalf("fresh server must report zero orphans, got %v", body["orphans"])
	}
}
