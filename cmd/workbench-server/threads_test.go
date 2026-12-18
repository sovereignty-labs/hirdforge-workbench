package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestThreadCreateOnGitProjectCreatesWorktree(t *testing.T) {
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)

	id := str(th, "id")
	wantBranch := "wb/" + str(proj, "id") + "/" + id
	if got := str(th, "branch"); got != wantBranch {
		t.Errorf("branch = %q, want %q", got, wantBranch)
	}
	if want := gitOut(t, repo, "branch", "--show-current"); str(th, "base_branch") != want {
		t.Errorf("base_branch = %q, want %q", str(th, "base_branch"), want)
	}
	if got, want := str(th, "title"), "thread "+id; got != want {
		t.Errorf("default title = %q, want %q", got, want)
	}

	wt := str(th, "worktree_path")
	if want := filepath.Join(h.dataDir, "worktrees", str(proj, "id"), id); wt != want {
		t.Errorf("worktree_path = %q, want %q", wt, want)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree not on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
		t.Errorf("worktree is not a git checkout: %v", err)
	}
	// The branch exists in the project repo and git lists the worktree.
	wtList := gitOut(t, repo, "worktree", "list", "--porcelain")
	if !strings.Contains(wtList, "worktree "+wt) {
		t.Errorf("project repo does not list the thread worktree:\n%s", wtList)
	}
	if !strings.Contains(wtList, "branch refs/heads/"+wantBranch) {
		t.Errorf("branch %s not registered:\n%s", wantBranch, wtList)
	}
}

func TestThreadCreateNonGitThenSessionStartIs409(t *testing.T) {
	dir := newPlainDir(t)
	h := newTestServerWith(t, nil)
	proj := h.openProject(dir, map[string]any{"git_init_declined": true})
	th := h.createThread(str(proj, "id"), map[string]any{"title": "notes"})

	if str(th, "title") != "notes" {
		t.Errorf("explicit title must pass through, got %q", str(th, "title"))
	}
	if v := th["worktree_path"]; v != "" {
		t.Fatalf("non-git thread must carry no worktree path, got %v", v)
	}

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/sessions",
		map[string]any{"task": "anything at all"})
	if code != http.StatusConflict {
		t.Fatalf("session start on non-git thread: status = %d, want 409", code)
	}
	if str(body, "code") != "conflict" || !strings.Contains(str(body, "error"), "no worktree") {
		t.Errorf("409 body = %v, want conflict naming the missing worktree", body)
	}
}

func TestThreadDiffSurface(t *testing.T) {
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	wt := str(th, "worktree_path")

	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("hello staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "a.txt")
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("hello staged and modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, diff := h.reqJSON(http.MethodGet, "/api/v1/threads/"+str(th, "id")+"/diff", nil)
	if code != http.StatusOK {
		t.Fatalf("GET diff: status = %d, body = %v", code, diff)
	}
	if str(diff, "thread_id") != str(th, "id") || str(diff, "branch") != str(th, "branch") {
		t.Errorf("diff must name its thread/branch, got %v", diff)
	}
	if !strings.Contains(str(diff, "staged"), "a.txt") {
		t.Errorf("staged diff missing the added file: %q", str(diff, "staged"))
	}
	if !strings.Contains(str(diff, "unstaged"), "modified") {
		t.Errorf("unstaged diff missing the modification: %q", str(diff, "unstaged"))
	}
	// D39: untracked files get their own field (git diff shows neither).
	if !strings.Contains(str(diff, "untracked"), "b.txt") {
		t.Errorf("untracked listing missing b.txt: %q", str(diff, "untracked"))
	}
	if strings.Contains(str(diff, "staged"), "b.txt") || strings.Contains(str(diff, "unstaged"), "b.txt") {
		t.Errorf("untracked b.txt leaked into the diff fields: %v", diff)
	}
	if n, _ := diff["ahead_commits"].(float64); n != 0 {
		t.Errorf("ahead_commits = %v, want 0 (Phase 2 makes no commits)", diff["ahead_commits"])
	}

	// A deleted worktree is a 404 AND a loud server event (contract line).
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+str(th, "id")+"/diff", nil)
	if code != http.StatusNotFound || str(body, "code") != "not_found" {
		t.Fatalf("diff with missing worktree: status = %d, body = %v", code, body)
	}
}

func TestThreadArchiveKeepsWorktreeAndBlocksSessions(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "done"})
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	id := str(th, "id")

	code, arch := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/archive", nil)
	if code != http.StatusOK || arch["archived_at"] == nil {
		t.Fatalf("archive: status = %d, body = %v", code, arch)
	}
	if _, err := os.Stat(str(th, "worktree_path")); err != nil {
		t.Errorf("worktree must be retained after archive (diff is the product): %v", err)
	}

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/archive", nil)
	if code != http.StatusConflict || str(body, "code") != "conflict" {
		t.Fatalf("double archive: status = %d, body = %v", code, body)
	}

	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/sessions", map[string]any{"task": "x"})
	if code != http.StatusConflict {
		t.Fatalf("session on archived thread: status = %d, want 409", code)
	}

	code, un := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/unarchive", nil)
	if code != http.StatusOK || un["archived_at"] != nil {
		t.Fatalf("unarchive: status = %d, body = %v", code, un)
	}
	if _, err := os.Stat(str(th, "worktree_path")); err != nil {
		t.Errorf("worktree must still be there after unarchive: %v", err)
	}

	code, again := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/unarchive", nil)
	if code != http.StatusConflict || str(again, "code") != "conflict" {
		t.Fatalf("unarchive of a live thread: status = %d, body = %v", code, again)
	}

	code, missing := h.reqJSON(http.MethodPost, "/api/v1/threads/t_missing/unarchive", nil)
	if code != http.StatusNotFound || str(missing, "code") != "not_found" {
		t.Fatalf("unarchive unknown: status = %d, body = %v", code, missing)
	}

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/sessions", map[string]any{"task": "x", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("session after unarchive: status = %d, want 202, body = %v", code, ses)
	}
	if sid := str(ses, "id"); sid != "" {
		h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil)
	}
}

func TestThreadModelOverrideValidated(t *testing.T) {
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	proj := h.openProject(repo, nil)

	code, body := h.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads",
		map[string]any{"model_override": "not-a-model"})
	if code != http.StatusBadRequest || str(body, "code") != "invalid" {
		t.Fatalf("unknown model_override: status = %d, body = %v", code, body)
	}
	if !strings.Contains(str(body, "error"), "qwen") {
		t.Errorf("400 must name the allowed list, got %v", body)
	}

	// Unknown projects are 404; list of a live project includes the thread.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/projects/p_999/threads", map[string]any{})
	if code != http.StatusNotFound {
		t.Errorf("thread on unknown project: status = %d, want 404", code)
	}
	th := h.createThread(str(proj, "id"), nil)
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+str(proj, "id")+"/threads")
	if code != http.StatusOK || len(list) != 1 || str(list[0], "id") != str(th, "id") {
		t.Fatalf("list threads: status = %d, body = %v", code, list)
	}
}
