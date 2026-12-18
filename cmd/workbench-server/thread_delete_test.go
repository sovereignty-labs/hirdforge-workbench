package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeleteThreadRemovesWorktreeKeepsBranch: DELETE removes the thread,
// its conversation, its attachments and its worktree (uncommitted changes
// included — the operator confirmed); the branch and the audit trail
// (events) stay. Absence-of-side-effect: the project repo's checkout and
// the branch are untouched.
func TestDeleteThreadRemovesWorktreeKeepsBranch(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, nil)
	tid, wt, branch := str(th, "id"), str(th, "worktree_path"), str(th, "branch")

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	waitTerminal(t, h, str(ses, "id"))
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	attDir := h.srv.attachmentsDir(tid)
	if err := os.MkdirAll(attDir, 0o700); err != nil {
		t.Fatal(err)
	}
	headBefore := gitOut(t, repo, "rev-parse", "HEAD")

	code, body := h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete: status = %d, body = %v", code, body)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree %s still on disk (err=%v)", wt, err)
	}
	if _, err := os.Stat(attDir); !os.IsNotExist(err) {
		t.Fatalf("attachments dir still on disk (err=%v)", err)
	}
	if got := gitOut(t, repo, "rev-parse", "--verify", "refs/heads/"+branch); got == "" {
		t.Fatalf("branch %s was removed; it must be kept", branch)
	}
	if got := gitOut(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("project checkout moved: %s -> %s", headBefore, got)
	}
	if strings.Contains(gitOut(t, repo, "worktree", "list"), wt) {
		t.Fatalf("git still lists the worktree")
	}
	_, list := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")
	for _, x := range list {
		if str(x, "id") == tid {
			t.Fatalf("deleted thread still listed")
		}
	}
	if code, _ := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil); code != http.StatusNotFound {
		t.Fatalf("messages after delete: status = %d, want 404", code)
	}
	// The audit trail stays: the thread's earlier events keep their rows.
	waitForEvent(t, h, "thread.deleted")
	kept := false
	for _, e := range h.srv.store.ListEvents() {
		if e.Kind == "thread.created" && e.ThreadID != nil && *e.ThreadID == tid {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("thread.created event for %s was removed with the thread", tid)
	}

	if code, _ := h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid, nil); code != http.StatusNotFound {
		t.Fatalf("second delete: status = %d, want 404", code)
	}
}

// TestDeleteThreadRefusesRunningAndParents: a running turn, or task threads
// of its own, is a 409 and nothing is removed.
func TestDeleteThreadRefusesRunningAndParents(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 1, scriptedReply{content: "ok"})
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, nil)
	tid, wt := str(th, "id"), str(th, "worktree_path")

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hold on"})
	code, body := h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid, nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "stop it") {
		t.Fatalf("delete running: status = %d, body = %v", code, body)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("refused delete touched the worktree: %v", err)
	}
	stub.unblock()
	waitTerminal(t, h, str(ses, "id"))

	child, err := h.srv.createChildThread(context.Background(), pid, tid, "sub task")
	if err != nil {
		t.Fatal(err)
	}
	code, body = h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid, nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), child.ID) {
		t.Fatalf("delete parent: status = %d, body = %v", code, body)
	}
	if code, _ := h.reqJSON(http.MethodDelete, "/api/v1/threads/"+child.ID, nil); code != http.StatusNoContent {
		t.Fatalf("delete child: status = %d", code)
	}
	if code, _ := h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid, nil); code != http.StatusNoContent {
		t.Fatalf("delete parent after child: status = %d", code)
	}
}

// TestUnarchiveProject: an archived project comes back live; a second
// unarchive is 409; a project whose path is already open again is 409.
func TestUnarchiveProject(t *testing.T) {
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	pid := str(h.openProject(repo, nil), "id")

	h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/archive", nil)
	code, body := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/unarchive", nil)
	if code != http.StatusOK || body["archived_at"] != nil {
		t.Fatalf("unarchive: status = %d, body = %v", code, body)
	}
	waitForEvent(t, h, "project.unarchived")
	if code, _ := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/unarchive", nil); code != http.StatusConflict {
		t.Fatalf("second unarchive: status = %d, want 409", code)
	}

	// Archive it, reopen the same path as a new project, then try to bring
	// the old one back: two live projects at one path is a conflict.
	h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/archive", nil)
	h.openProject(repo, nil)
	code, body = h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/unarchive", nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "already open") {
		t.Fatalf("unarchive onto a live path: status = %d, body = %v", code, body)
	}
	if code, _ := h.reqJSON(http.MethodPost, "/api/v1/projects/p_404/unarchive", nil); code != http.StatusNotFound {
		t.Fatalf("unknown project: status = %d, want 404", code)
	}
}
