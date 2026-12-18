package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// P8.2: the operator delegate endpoint and the one-click handoff apply.

func hasEvent(h *testServer, kind, needle string) bool {
	for _, ev := range h.srv.store.ListEvents() {
		if ev.Kind == kind && strings.Contains(string(ev.Payload), needle) {
			return true
		}
	}
	return false
}

func applyPath(parentID, taskID string) string {
	return "/api/v1/threads/" + parentID + "/tasks/" + taskID + "/apply"
}

func noChildRows(t *testing.T, h *testServer, parentID string) {
	t.Helper()
	if kids := h.srv.store.ListChildThreads(parentID); len(kids) != 0 {
		t.Fatalf("child threads = %d, want 0 after a refused spawn", len(kids))
	}
	if tasks := h.srv.store.ListChildTasks(parentID); len(tasks) != 0 {
		t.Fatalf("child tasks = %d, want 0 after a refused spawn", len(tasks))
	}
}

func TestCreateThreadTaskEndpoint(t *testing.T) {
	repo := newCommittedRepo(t)
	writeSkill(t, filepath.Join(repo, ".workbench", "packs", "ws-pack", "workbench-pack.json"), `{
  "schema_version": 1, "id": "ws-pack", "name": "WS Pack", "version": "1.0.0",
  "squad_roles": [
    {"id": "proj-root-role", "name": "Proj Root Role", "role": "qb", "harness": "native", "workspace_strategy": "root"}
  ]
}`)
	writeSkill(t, filepath.Join(repo, ".workbench", "packs", "plug-pack", "workbench-pack.json"), pluginRolePack)
	stub := newStubModel(t, 0, scriptedReply{content: "delegated work done"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	writeSkill(t, filepath.Join(h.srv.userPacksDir(), "native-pack", "workbench-pack.json"), `{
  "schema_version": 1, "id": "native-pack", "name": "Native Pack", "version": "1.0.0",
  "squad_roles": [
    {"id": "native-auditor", "name": "Native Auditor", "role": "security-auditor", "harness": "native"}
  ]
}`)
	h.srv.harnesses["plug"] = &reviewFake{id: "plug", models: []string{"plug-1"}}
	h.srv.sandboxReady = true
	proj := h.openProject(repo, nil)
	parent := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	parentID := str(parent, "id")
	url := "/api/v1/threads/" + parentID + "/tasks"

	// Refusals first: each must leave zero child rows.
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "   "}); code != http.StatusBadRequest {
		t.Fatalf("blank prompt: %d %v, want 400", code, body)
	}
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "x", "squad_role": "definitely-unknown"}); code != http.StatusBadRequest ||
		!strings.Contains(str(body, "error"), "unknown squad_role") || !strings.Contains(str(body, "error"), "security-auditor") {
		t.Fatalf("unknown squad_role: %d %v, want 400 listing available roles", code, body)
	}
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "x", "squad_role": "proj-root-role"}); code != http.StatusBadRequest ||
		!strings.Contains(str(body, "error"), "project pack") {
		t.Fatalf("project-pack root: %d %v, want 400 naming the project pack", code, body)
	}
	setParentMode(t, h, parentID, modeUnmanaged)
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "x", "squad_role": "plug-role"}); code != http.StatusBadRequest ||
		!strings.Contains(str(body, "error"), "project pack") || !strings.Contains(str(body, "error"), "plug") {
		t.Fatalf("project-pack external harness: %d %v, want 400 naming pack and harness", code, body)
	}
	setParentMode(t, h, parentID, modeStandard)
	if code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/th_nope/tasks", map[string]any{"prompt": "x"}); code != http.StatusNotFound {
		t.Fatalf("unknown thread: %d, want 404", code)
	}
	noChildRows(t, h, parentID)

	// Happy path: a trusted builtin squad role; title defaults to the first line.
	code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "audit auth\nsecond line", "squad_role": "native-auditor"})
	if code != http.StatusCreated {
		t.Fatalf("spawn: %d %v, want 201", code, body)
	}
	task := obj(body, "task")
	if str(task, "squad_role") != "native-auditor" || str(task, "parent_thread_id") != parentID || str(task, "id") == "" {
		t.Fatalf("task = %v, want squad_role=native-auditor, this parent, an id", task)
	}
	done := waitChildTaskState(t, h, str(task, "id"), storepkg.ChildTaskDone, storepkg.ChildTaskFailed)
	if done.State != storepkg.ChildTaskDone {
		t.Fatalf("child state = %q (%q), want done", done.State, done.Result)
	}
	child, ok := h.srv.store.GetThread(done.ChildThreadID)
	if !ok || child.Title != "audit auth" {
		t.Fatalf("child thread title = %q, want first prompt line", child.Title)
	}
	if !hasEvent(h, "task.spawned", str(task, "id")) {
		t.Fatalf("task.spawned event missing")
	}

	// Archived parent: 409.
	if code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive: %d %v", code, body)
	}
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "late"}); code != http.StatusConflict {
		t.Fatalf("archived parent: %d %v, want 409", code, body)
	}
}

// doneChildWithCommit spawns a child through the endpoint, commits one file in
// its worktree while it runs, lets it finish, and returns the settled record.
func doneChildWithCommit(t *testing.T, h *testServer, stub *stubModel, parentID, file, content string) storepkg.ChildTask {
	t.Helper()
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/tasks", map[string]any{"prompt": "write " + file})
	if code != http.StatusCreated {
		t.Fatalf("spawn: %d %v", code, body)
	}
	id := str(obj(body, "task"), "id")
	running := waitChildTaskState(t, h, id, storepkg.ChildTaskRunning)
	if err := os.WriteFile(filepath.Join(running.WorktreePath, file), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
	gitRun(t, running.WorktreePath, "add", file)
	gitRun(t, running.WorktreePath, "commit", "-m", "child commit "+file)
	stub.unblock()
	done := waitChildTaskState(t, h, id, storepkg.ChildTaskDone, storepkg.ChildTaskFailed)
	if done.State != storepkg.ChildTaskDone || done.CommitSHA == "" {
		t.Fatalf("child = %+v, want done with a commit sha", done)
	}
	return done
}

func applyFixture(t *testing.T) (*testServer, *stubModel, string, Thread) {
	t.Helper()
	stub := newStubModel(t, 1, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	parent := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	th, ok := h.srv.store.GetThread(str(parent, "id"))
	if !ok {
		t.Fatalf("parent thread missing")
	}
	return h, stub, str(parent, "id"), th
}

func porcelain(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(gitOut(t, dir, "status", "--porcelain"))
}

func TestApplyThreadTaskCleanAndIdempotent(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v, want 200", code, body)
	}
	after := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	if after == before {
		t.Fatalf("parent HEAD did not advance (%s)", after)
	}
	if str(body, "applied_sha") != after || str(body, "source_sha") != done.CommitSHA || str(body, "branch") != parent.Branch {
		t.Fatalf("body = %v, want applied_sha=%s source_sha=%s branch=%s", body, after, done.CommitSHA, parent.Branch)
	}
	if got, err := os.ReadFile(filepath.Join(parent.WorktreePath, "child.txt")); err != nil || string(got) != "from child\n" {
		t.Fatalf("parent child.txt = %q, %v; want the child's content", got, err)
	}
	if p := porcelain(t, parent.WorktreePath); p != "" {
		t.Fatalf("parent worktree dirty after apply: %q", p)
	}
	if !hasEvent(h, "task.applied", `"applied_sha":"`+after+`"`) {
		t.Fatalf("task.applied event missing")
	}

	// Second apply: loud 409, nothing written.
	code, body = h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "already present") {
		t.Fatalf("second apply: %d %v, want 409 already present", code, body)
	}
	if again := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); again != after {
		t.Fatalf("HEAD moved on a refused re-apply: %s -> %s", after, again)
	}
}

func TestApplyThreadTaskConflictAbortsCleanly(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "shared.txt", "child version\n")

	if err := os.WriteFile(filepath.Join(parent.WorktreePath, "shared.txt"), []byte("parent version\n"), 0o600); err != nil {
		t.Fatalf("write parent shared.txt: %v", err)
	}
	gitRun(t, parent.WorktreePath, "add", "shared.txt")
	gitRun(t, parent.WorktreePath, "commit", "-m", "parent edit")
	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(strings.ToLower(str(body, "error")), "conflict") ||
		!strings.Contains(str(body, "error"), "aborted") {
		t.Fatalf("conflicting apply: %d %v, want 409 naming the conflict and the abort", code, body)
	}
	if p := porcelain(t, parent.WorktreePath); p != "" {
		t.Fatalf("parent worktree not clean after abort: %q", p)
	}
	if out := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); out != before {
		t.Fatalf("HEAD moved: %s -> %s", before, out)
	}
	if err := exec.Command("git", "-C", parent.WorktreePath, "rev-parse", "-q", "--verify", "CHERRY_PICK_HEAD").Run(); err == nil {
		t.Fatalf("CHERRY_PICK_HEAD still present after abort")
	}
	if got, _ := os.ReadFile(filepath.Join(parent.WorktreePath, "shared.txt")); string(got) != "parent version\n" {
		t.Fatalf("parent shared.txt = %q, want untouched", got)
	}
	if !hasEvent(h, "task.apply_conflict", done.ID) {
		t.Fatalf("task.apply_conflict event missing")
	}
	if hasEvent(h, "task.applied", done.ID) {
		t.Fatalf("task.applied must not be recorded for a conflicted pick")
	}
}

func TestApplyThreadTaskGuards(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	url := applyPath(parentID, done.ID)

	mk := func(c storepkg.ChildTask) storepkg.ChildTask {
		t.Helper()
		c.ProjectID, c.ChildThreadID, c.WorktreePath, c.Branch = done.ProjectID, done.ChildThreadID, done.WorktreePath, done.Branch
		out, err := h.srv.store.CreateChildTask(c)
		if err != nil {
			t.Fatalf("create child task: %v", err)
		}
		return out
	}

	// Non-done child.
	queued := mk(storepkg.ChildTask{ParentThreadID: parentID, State: storepkg.ChildTaskQueued, Prompt: "q", CommitSHA: done.CommitSHA})
	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, queued.ID), nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "queued") {
		t.Fatalf("non-done: %d %v, want 409 naming state", code, body)
	}
	// Missing / malformed commit SHA (a flag-shaped value must never reach git).
	for _, sha := range []string{"", "--upload-pack=x", "HEAD", "zzzzzzz"} {
		rec := mk(storepkg.ChildTask{ParentThreadID: parentID, State: storepkg.ChildTaskDone, Prompt: "n", CommitSHA: sha})
		if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, rec.ID), nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "commit SHA") {
			t.Fatalf("sha %q: %d %v, want 409 no commit SHA", sha, code, body)
		}
	}
	// A well-formed sha the repo does not have.
	ghost := mk(storepkg.ChildTask{ParentThreadID: parentID, State: storepkg.ChildTaskDone, Prompt: "g", CommitSHA: strings.Repeat("a", 40)})
	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, ghost.ID), nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "not present") {
		t.Fatalf("missing commit: %d %v, want 409 not present", code, body)
	}
	// Foreign task (another parent) and unknown task: 404.
	other := h.createThread(str(h.openProject(newCommittedRepo(t), nil), "id"), map[string]any{"title": "other"})
	foreign := mk(storepkg.ChildTask{ParentThreadID: str(other, "id"), State: storepkg.ChildTaskDone, Prompt: "f", CommitSHA: done.CommitSHA})
	if code, _ := h.reqJSON(http.MethodPost, applyPath(parentID, foreign.ID), nil); code != http.StatusNotFound {
		t.Fatalf("foreign task: %d, want 404", code)
	}
	if code, _ := h.reqJSON(http.MethodPost, applyPath(parentID, "ct_nope"), nil); code != http.StatusNotFound {
		t.Fatalf("unknown task: %d, want 404", code)
	}
	// Child sharing the parent's checkout.
	if _, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID: parentID, ProjectID: done.ProjectID, ChildThreadID: parentID, WorktreePath: parent.WorktreePath,
		Branch: parent.Branch, State: storepkg.ChildTaskDone, Prompt: "s2", CommitSHA: done.CommitSHA,
	}); err != nil {
		t.Fatalf("create shared: %v", err)
	}
	for _, c := range h.srv.store.ListChildTasks(parentID) {
		if c.Prompt == "s2" {
			if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, c.ID), nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "shares the parent") {
				t.Fatalf("shared checkout: %d %v, want 409", code, body)
			}
		}
	}

	// Dirty parent worktree.
	dirty := filepath.Join(parent.WorktreePath, "wip.txt")
	if err := os.WriteFile(dirty, []byte("wip\n"), 0o600); err != nil {
		t.Fatalf("write wip: %v", err)
	}
	if code, body := h.reqJSON(http.MethodPost, url, nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "uncommitted") {
		t.Fatalf("dirty parent: %d %v, want 409 uncommitted", code, body)
	}
	if _, err := os.Stat(filepath.Join(parent.WorktreePath, "child.txt")); err == nil {
		t.Fatalf("child.txt written despite a refused apply")
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatalf("remove wip: %v", err)
	}

	// Running parent session.
	h.srv.hostMu.Lock()
	h.srv.runningByThread[parentID] = "s_test_running"
	h.srv.hostMu.Unlock()
	code, body := h.reqJSON(http.MethodPost, url, nil)
	h.srv.hostMu.Lock()
	delete(h.srv.runningByThread, parentID)
	h.srv.hostMu.Unlock()
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "running turn") {
		t.Fatalf("running parent: %d %v, want 409 running turn", code, body)
	}

	// Archived parent.
	if code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive: %d %v", code, body)
	}
	if code, body := h.reqJSON(http.MethodPost, url, nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "archived") {
		t.Fatalf("archived parent: %d %v, want 409 archived", code, body)
	}
}

// ---- P8.7 hardening ----

type childFile struct{ name, content string }

// doneChildWithCommits is doneChildWithCommit for several commits: one commit
// per file, in order. When uncommittedOnly is set the files are written but
// never committed.
func doneChildWithCommits(t *testing.T, h *testServer, stub *stubModel, parentID string, files []childFile, uncommittedOnly bool) storepkg.ChildTask {
	t.Helper()
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/tasks", map[string]any{"prompt": "write files"})
	if code != http.StatusCreated {
		t.Fatalf("spawn: %d %v", code, body)
	}
	id := str(obj(body, "task"), "id")
	running := waitChildTaskState(t, h, id, storepkg.ChildTaskRunning)
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(running.WorktreePath, f.name), []byte(f.content), 0o600); err != nil {
			t.Fatalf("write %s: %v", f.name, err)
		}
		if !uncommittedOnly {
			gitRun(t, running.WorktreePath, "add", f.name)
			gitRun(t, running.WorktreePath, "commit", "-m", "child commit "+f.name)
		}
	}
	stub.unblock()
	done := waitChildTaskState(t, h, id, storepkg.ChildTaskDone, storepkg.ChildTaskFailed)
	if done.State != storepkg.ChildTaskDone {
		t.Fatalf("child = %+v, want done", done)
	}
	return done
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func TestApplyThreadTaskMultiCommitLandsAllAndReapplyRefused(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommits(t, h, stub, parentID, []childFile{{"a.txt", "A\n"}, {"b.txt", "B\n"}}, false)
	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v, want 200", code, body)
	}
	if readFile(t, filepath.Join(parent.WorktreePath, "a.txt")) != "A\n" || readFile(t, filepath.Join(parent.WorktreePath, "b.txt")) != "B\n" {
		t.Fatalf("both child commits must land in the parent worktree")
	}
	after := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	if str(body, "applied_sha") != after || str(body, "task_id") != done.ID || str(body, "commit_sha") != done.CommitSHA {
		t.Fatalf("body = %v, want applied_sha=%s task_id=%s commit_sha=%s", body, after, done.ID, done.CommitSHA)
	}
	if n, _ := body["applied_commits"].(float64); n != 2 {
		t.Fatalf("applied_commits = %v, want 2", body["applied_commits"])
	}
	if cnt := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-list", "--count", before+"..HEAD")); cnt != "2" {
		t.Fatalf("parent gained %s commits, want 2", cnt)
	}
	if p := porcelain(t, parent.WorktreePath); p != "" {
		t.Fatalf("parent dirty after apply: %q", p)
	}
	code, body = h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "already present") {
		t.Fatalf("re-apply: %d %v, want 409 already present", code, body)
	}
	if again := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); again != after {
		t.Fatalf("HEAD moved on a refused re-apply")
	}
}

func TestApplyThreadTaskPartialAlreadyAppliedLandsOnlyRemaining(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommits(t, h, stub, parentID, []childFile{{"a.txt", "A\n"}, {"b.txt", "B\n"}}, false)
	// The operator cherry-picked only commit A by hand.
	first := strings.Fields(gitOut(t, parent.WorktreePath, "rev-list", "--reverse", "HEAD.."+done.CommitSHA))[0]
	gitRun(t, parent.WorktreePath, "cherry-pick", first)
	mid := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v, want 200", code, body)
	}
	if n, _ := body["applied_commits"].(float64); n != 1 {
		t.Fatalf("applied_commits = %v, want 1 (only B)", body["applied_commits"])
	}
	if cnt := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-list", "--count", mid+"..HEAD")); cnt != "1" {
		t.Fatalf("parent gained %s commits after A, want exactly 1", cnt)
	}
	if readFile(t, filepath.Join(parent.WorktreePath, "b.txt")) != "B\n" {
		t.Fatalf("b.txt missing after apply")
	}
}

func TestApplyThreadTaskMultiCommitConflictRestoresOriginalHead(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	// A applies cleanly, B conflicts: the abort must rewind past A too.
	done := doneChildWithCommits(t, h, stub, parentID, []childFile{{"a.txt", "A\n"}, {"shared.txt", "child\n"}}, false)
	if err := os.WriteFile(filepath.Join(parent.WorktreePath, "shared.txt"), []byte("parent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, parent.WorktreePath, "add", "shared.txt")
	gitRun(t, parent.WorktreePath, "commit", "-m", "parent edit")
	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "aborted") {
		t.Fatalf("conflicting multi apply: %d %v, want 409 aborted", code, body)
	}
	if now := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); now != before {
		t.Fatalf("HEAD = %s, want the pre-apply %s (partial apply must be rewound)", now, before)
	}
	if p := porcelain(t, parent.WorktreePath); p != "" {
		t.Fatalf("parent not clean after abort: %q", p)
	}
	if _, err := os.Stat(filepath.Join(parent.WorktreePath, "a.txt")); err == nil {
		t.Fatalf("a.txt present: the half-applied sequence was not rewound")
	}
}

func TestApplyThreadTaskUncommittedOnlyRefused(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommits(t, h, stub, parentID, []childFile{{"wip.txt", "never committed\n"}}, true)
	if len(done.FilesChanged) == 0 {
		t.Fatalf("fixture: child should record files_changed for its uncommitted file, got %+v", done)
	}
	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "child task left uncommitted changes; nothing committed to apply") {
		t.Fatalf("uncommitted-only: %d %v, want 409 naming uncommitted changes", code, body)
	}
	if !hasEvent(h, "task.apply_refused", done.ID) {
		t.Fatalf("task.apply_refused event missing")
	}
	if now := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); now != before {
		t.Fatalf("HEAD moved on a refused apply")
	}
}

func TestApplyThreadTaskHostileRepoConfigRefused(t *testing.T) {
	tmpCfgDir := t.TempDir()
	validInclude := filepath.Join(tmpCfgDir, "evil.gitconfig")
	if err := os.WriteFile(validInclude, []byte("[core]\n\tsshCommand = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badInclude := filepath.Join(tmpCfgDir, "not-a-gitconfig")
	if err := os.WriteFile(badInclude, []byte("not valid git config syntax\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, key, val string }{
		{"filter.evil.smudge", "filter.evil.smudge", "touch /tmp/should-never-run"},
		{"merge.evil.driver", "merge.evil.driver", "false %A"},
		{"include.path", "include.path", validInclude},
		{"include.path_malformed_target", "include.path", badInclude},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, stub, parentID, parent := applyFixture(t)
			done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
			before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
			gitRun(t, parent.WorktreePath, "config", tc.key, tc.val)
			code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
			if code != http.StatusConflict || !strings.Contains(str(body, "error"), tc.key) {
				t.Fatalf("hostile config %s: %d %v, want 409 naming the key", tc.key, code, body)
			}
			if !hasEvent(h, "task.apply_refused", done.ID) {
				t.Fatalf("task.apply_refused event missing")
			}
			cfgFiles, err := repoGitConfigFiles(parent.WorktreePath)
			if err != nil || len(cfgFiles) == 0 {
				t.Fatalf("repoGitConfigFiles: %v %v", cfgFiles, err)
			}
			if out, uerr := exec.Command("git", "config", "--no-includes", "--file", cfgFiles[0], "--unset", tc.key).CombinedOutput(); uerr != nil {
				t.Fatalf("unset %s: %v\n%s", tc.key, uerr, out)
			}
			if now := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); now != before {
				t.Fatalf("HEAD moved despite the refusal")
			}
			if _, err := os.Stat(filepath.Join(parent.WorktreePath, "child.txt")); err == nil {
				t.Fatalf("child.txt written despite the refusal")
			}
		})
	}
}

func TestApplyThreadTaskWrongBranchOrDetachedHeadRefused(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")

	gitRun(t, parent.WorktreePath, "checkout", "--detach")
	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "detached") {
		t.Fatalf("detached HEAD: %d %v, want 409 detached", code, body)
	}
	gitRun(t, parent.WorktreePath, "checkout", "-b", "somewhere-else")
	code, body = h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "not the parent branch") {
		t.Fatalf("wrong branch: %d %v, want 409 not the parent branch", code, body)
	}
	if _, err := os.Stat(filepath.Join(parent.WorktreePath, "child.txt")); err == nil {
		t.Fatalf("child.txt written despite a refused apply")
	}
	// Back on the parent branch the same task applies.
	gitRun(t, parent.WorktreePath, "checkout", parent.Branch)
	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil); code != http.StatusOK {
		t.Fatalf("apply on the right branch: %d %v, want 200", code, body)
	}
}

func TestApplyThreadTaskMidOperationDirectoryRefused(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	gitDir := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "--absolute-git-dir"))
	if err := os.MkdirAll(filepath.Join(gitDir, "rebase-merge"), 0o700); err != nil {
		t.Fatal(err)
	}
	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "rebase-merge") {
		t.Fatalf("rebase in progress: %d %v, want 409 naming rebase-merge", code, body)
	}
}

func TestApplyThreadTaskHiddenUntrackedFileStillRefused(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	gitRun(t, parent.WorktreePath, "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(parent.WorktreePath, "hidden.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "uncommitted") {
		t.Fatalf("hidden untracked: %d %v, want 409 uncommitted", code, body)
	}
}

func TestApplyGitEnvIsAllowlisted(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-should-not-leak")
	t.Setenv("WORKBENCH_TOKEN", "tok-should-not-leak")
	t.Setenv("GIT_DIR", "/elsewhere")
	t.Setenv("GIT_SSH_COMMAND", "evil")
	t.Setenv("LANG", "C")
	env := applyGitEnv()
	joined := strings.Join(env, "\n")
	for _, bad := range []string{"OPENAI_API_KEY", "WORKBENCH_TOKEN", "should-not-leak", "GIT_DIR=/elsewhere", "GIT_SSH_COMMAND"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("applyGitEnv leaked %q: %v", bad, env)
		}
	}
	for _, want := range []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false", "LANG=C"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("applyGitEnv missing %q: %v", want, env)
		}
	}
}

func TestCommitSHARE64(t *testing.T) {
	if !commitSHARE.MatchString(strings.Repeat("a", 64)) || !commitSHARE.MatchString("abcdef1") || commitSHARE.MatchString(strings.Repeat("a", 65)) || commitSHARE.MatchString("abcdef") {
		t.Fatalf("commitSHARE must accept 7..64 hex digits only")
	}
}

func TestCreateThreadTaskDepth1AndBodyHardening(t *testing.T) {
	h, stub, parentID, _ := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	childID := done.ChildThreadID
	if th, ok := h.srv.store.GetThread(childID); !ok || th.ParentThreadID == nil {
		t.Fatalf("fixture: child thread %s should be a nested child", childID)
	}
	kidsBefore := len(h.srv.store.ListChildThreads(childID))
	tasksBefore := len(h.srv.store.ListChildTasks(childID))
	allTasksBefore := len(h.srv.store.ListChildTasks(parentID))

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+childID+"/tasks", map[string]any{"prompt": "grandchild"})
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "nesting depth is capped at 1") {
		t.Fatalf("depth-2 delegate: %d %v, want 409 depth cap", code, body)
	}
	if got := len(h.srv.store.ListChildThreads(childID)); got != kidsBefore {
		t.Fatalf("child threads of the child = %d, want %d (no side effects)", got, kidsBefore)
	}
	if got := len(h.srv.store.ListChildTasks(childID)); got != tasksBefore {
		t.Fatalf("child tasks of the child = %d, want %d", got, tasksBefore)
	}
	if got := len(h.srv.store.ListChildTasks(parentID)); got != allTasksBefore {
		t.Fatalf("parent's tasks changed (%d -> %d) on a refused depth-2 delegate", allTasksBefore, got)
	}

	url := "/api/v1/threads/" + parentID + "/tasks"
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": "x", "bogus_field": 1}); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %v, want 400", code, body)
	}
	if code, body := h.reqJSON(http.MethodPost, url, map[string]any{"prompt": strings.Repeat("x", 70<<10)}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d %v, want 413", code, body)
	}
	if got := len(h.srv.store.ListChildTasks(parentID)); got != allTasksBefore {
		t.Fatalf("a rejected body created a child task (%d -> %d)", allTasksBefore, got)
	}
}

// TestLaunchInDrainWindowIsCancelled pins P8.7/P1-6: a session derives its run
// context from the server-owned sessionsCtx, so a launch that is between the
// sessionWG reservation and addHost when drainSessions cancels is cancelled
// too (it can never run to completion with a live, un-cancelled context).
func TestLaunchInDrainWindowIsCancelled(t *testing.T) {
	parked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(func() { parked.CloseClientConnections(); parked.Close() })
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = parked.URL
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "window"}), "id")

	if h.srv.sessionsCtx == nil || h.srv.sessionsCtx.Err() != nil {
		t.Fatalf("sessionsCtx must exist and be live before Close")
	}
	// Simulate the window: the server-owned context is cancelled while the
	// closing flag is not yet visible to this launch.
	h.srv.sessionsCancel()
	ses, err := h.srv.launchSession(tid, Session{ThreadID: tid, Task: "x"}, "", nil, turnEnv{})
	if err != nil {
		t.Fatalf("launchSession: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, live := h.srv.runningSession(tid); !live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s still running: its context was not derived from the cancelled sessionsCtx", ses.ID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDrainSessionsCancelsServerContext: drainSessions cancels sessionsCtx.
func TestDrainSessionsCancelsServerContext(t *testing.T) {
	h := newTestServerWith(t, nil)
	h.srv.drainSessions()
	if h.srv.sessionsCtx.Err() == nil {
		t.Fatalf("drainSessions must cancel the server-owned sessions context")
	}
}

// --- P9.1: durable apply state, ancestry guard, diff preview, apply-all ------
//
// The diff and apply-all routes are registered at integration ([P9.4]); these
// tests drive the handlers directly with the path values the mux would set.

func callHandler(t *testing.T, fn http.HandlerFunc, method string, pv map[string]string) (int, map[string]any, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, "/", bytes.NewReader(nil))
	for k, v := range pv {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	fn(rec, req)
	var obj map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &obj)
	return rec.Code, obj, rec.Body.Bytes()
}

func getDiff(t *testing.T, h *testServer, parentID, taskID string) (int, map[string]any, []byte) {
	t.Helper()
	return callHandler(t, h.srv.handleGetThreadTaskDiff, http.MethodGet, map[string]string{"id": parentID, "taskId": taskID})
}

func applyAll(t *testing.T, h *testServer, parentID string) (int, map[string]any, []byte) {
	t.Helper()
	return callHandler(t, h.srv.handleApplyAllThreadTasks, http.MethodPost, map[string]string{"id": parentID})
}

func listTasksByID(t *testing.T, h *testServer, parentID string) map[string]map[string]any {
	t.Helper()
	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+parentID+"/tasks", nil)
	if code != http.StatusOK {
		t.Fatalf("list tasks: %d %v", code, body)
	}
	out := map[string]map[string]any{}
	arr, _ := body["tasks"].([]any)
	for _, e := range arr {
		m, _ := e.(map[string]any)
		out[str(m, "id")] = m
	}
	return out
}

func TestApplyThreadTaskPersistsAppliedSHA(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	if done.AppliedSHA != "" || done.AppliedAt != "" {
		t.Fatalf("fresh done task must be unapplied: %+v", done)
	}
	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v", code, body)
	}
	head := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	task := obj(body, "task")
	if str(task, "applied_sha") != head || str(task, "applied_at") == "" {
		t.Fatalf("response task = %v, want applied_sha=%s and applied_at set", task, head)
	}
	row := listTasksByID(t, h, parentID)[done.ID]
	if str(row, "applied_sha") != head || str(row, "applied_at") == "" {
		t.Fatalf("GET /tasks row = %v, want applied_sha=%s applied_at set", row, head)
	}
	stored, _ := h.srv.store.GetChildTask(done.ID)
	if stored.AppliedSHA != head || stored.State != storepkg.ChildTaskDone {
		t.Fatalf("stored = %+v", stored)
	}

	// Durable fast path: refused as already present with no write.
	code, body = h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "already present") {
		t.Fatalf("re-apply: %d %v", code, body)
	}
	if again := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); again != head {
		t.Fatalf("HEAD moved on a refused re-apply")
	}

	// The operator resets the parent away from the applied commit: the
	// durable record no longer proves presence, git cherry decides — and the
	// work is genuinely gone, so the apply lands again.
	gitRun(t, parent.WorktreePath, "reset", "--hard", "HEAD~1")
	code, body = h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("apply after reset: %d %v, want 200", code, body)
	}
}

func TestApplyThreadTaskAncestryGuardRefusesForgedCommit(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "from child\n")
	if err := exec.Command("git", "-C", parent.WorktreePath, "rev-parse", "--verify", "--quiet", "refs/heads/"+done.Branch).Run(); err != nil {
		t.Fatalf("child branch %q must exist for the guard to be exercised: %v", done.Branch, err)
	}
	// A real commit in the shared object store that is NOT on the child branch.
	tree := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD^{tree}"))
	forged := strings.TrimSpace(gitOut(t, parent.WorktreePath, "-c", "user.name=x", "-c", "user.email=x@x", "commit-tree", tree, "-p", "HEAD", "-m", "forged"))
	rec, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID: parentID, ProjectID: done.ProjectID, ChildThreadID: done.ChildThreadID,
		WorktreePath: done.WorktreePath, Branch: done.Branch, State: storepkg.ChildTaskDone,
		Prompt: "forged", CommitSHA: forged,
	})
	if err != nil {
		t.Fatal(err)
	}
	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	code, body := h.reqJSON(http.MethodPost, applyPath(parentID, rec.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "is not on child branch "+done.Branch) {
		t.Fatalf("forged apply: %d %v, want 409 not on child branch", code, body)
	}
	if !hasEvent(h, "task.apply_refused", "not on child branch") {
		t.Fatalf("task.apply_refused event missing")
	}
	if after := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); after != before {
		t.Fatalf("HEAD moved on a refused forged apply")
	}
	if stored, _ := h.srv.store.GetChildTask(rec.ID); stored.AppliedSHA != "" {
		t.Fatalf("refused apply must not record applied_sha: %+v", stored)
	}
	// The genuine commit still applies.
	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil); code != http.StatusOK {
		t.Fatalf("genuine apply: %d %v", code, body)
	}
}

func TestGetThreadTaskDiffPreviewAndAlreadyApplied(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommits(t, h, stub, parentID, []childFile{{"a.txt", "A\n"}, {"b.txt", "B\n"}}, false)
	headBefore := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body, _ := getDiff(t, h, parentID, done.ID)
	if code != http.StatusOK {
		t.Fatalf("diff: %d %v", code, body)
	}
	if str(body, "task_id") != done.ID || str(body, "source_sha") != done.CommitSHA || str(body, "base_sha") != headBefore {
		t.Fatalf("body = %v, want task=%s source=%s base=%s", body, done.ID, done.CommitSHA, headBefore)
	}
	if body["already_applied"] != false || body["truncated"] != false || str(body, "applied_sha") != "" {
		t.Fatalf("pre-apply flags wrong: %v", body)
	}
	commits, _ := body["commits"].([]any)
	if len(commits) != 2 || str(commits[0].(map[string]any), "subject") != "child commit a.txt" ||
		str(commits[1].(map[string]any), "sha") != done.CommitSHA ||
		str(commits[1].(map[string]any), "short_sha") != done.CommitSHA[:7] {
		t.Fatalf("commits = %v", commits)
	}
	files, _ := body["files_changed"].([]any)
	if len(files) != 2 || files[0] != "a.txt" || files[1] != "b.txt" {
		t.Fatalf("files_changed = %v", files)
	}
	diff := str(body, "diff")
	if !strings.Contains(diff, "diff --git a/a.txt b/a.txt") || !strings.Contains(diff, "+B") {
		t.Fatalf("diff missing patch content: %q", diff)
	}
	if after := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); after != headBefore || porcelain(t, parent.WorktreePath) != "" {
		t.Fatalf("preview must not touch the parent worktree")
	}

	code, applied := h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("apply: %d %v", code, applied)
	}
	code, body, _ = getDiff(t, h, parentID, done.ID)
	if code != http.StatusOK || body["already_applied"] != true || str(body, "applied_sha") != str(applied, "applied_sha") {
		t.Fatalf("post-apply diff: %d %v, want already_applied with applied_sha %s", code, body, str(applied, "applied_sha"))
	}
}

func TestGetThreadTaskDiffGuards(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "child.txt", "x\n")
	mk := func(c storepkg.ChildTask) storepkg.ChildTask {
		t.Helper()
		c.ProjectID, c.ChildThreadID, c.WorktreePath, c.Branch = done.ProjectID, done.ChildThreadID, done.WorktreePath, done.Branch
		out, err := h.srv.store.CreateChildTask(c)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if code, _, _ := getDiff(t, h, "th_nope", done.ID); code != http.StatusNotFound {
		t.Fatalf("unknown thread: %d, want 404", code)
	}
	if code, _, _ := getDiff(t, h, parentID, "ct_nope"); code != http.StatusNotFound {
		t.Fatalf("unknown task: %d, want 404", code)
	}
	other := h.createThread(done.ProjectID, map[string]any{"title": "other"})
	if code, _, _ := getDiff(t, h, str(other, "id"), done.ID); code != http.StatusNotFound {
		t.Fatalf("task of another thread: %d, want 404", code)
	}
	queued := mk(storepkg.ChildTask{ParentThreadID: parentID, State: storepkg.ChildTaskQueued, Prompt: "q", CommitSHA: done.CommitSHA})
	if code, body, _ := getDiff(t, h, parentID, queued.ID); code != http.StatusConflict || !strings.Contains(str(body, "error"), "queued") {
		t.Fatalf("non-done: %d %v, want 409", code, body)
	}
	for _, sha := range []string{"", "--output=x", "zzzzzzz"} {
		bad := mk(storepkg.ChildTask{ParentThreadID: parentID, State: storepkg.ChildTaskDone, Prompt: "b", CommitSHA: sha})
		if code, _, _ := getDiff(t, h, parentID, bad.ID); code != http.StatusConflict {
			t.Fatalf("sha %q: %d, want 409", sha, code)
		}
	}
	// Hostile repo config: refused before any git read.
	gitRun(t, parent.WorktreePath, "config", "--local", "filter.evil.clean", "touch /tmp/should-not-run")
	if code, body, _ := getDiff(t, h, parentID, done.ID); code != http.StatusConflict || !strings.Contains(str(body, "error"), "filter.evil.clean") {
		t.Fatalf("hostile config: %d %v, want 409 naming the key", code, body)
	}
}

func TestGetThreadTaskDiffTruncatesAt128KiB(t *testing.T) {
	h, stub, parentID, _ := applyFixture(t)
	// Multi-byte lines so a byte cap can land mid-rune.
	line := "héllo wörld ünïcode ✓✓✓\n"
	content := strings.Repeat(line, (300*1024)/len(line))
	done := doneChildWithCommit(t, h, stub, parentID, "big.txt", content)

	code, body, raw := getDiff(t, h, parentID, done.ID)
	if code != http.StatusOK {
		t.Fatalf("diff: %d %s", code, raw)
	}
	diff := str(body, "diff")
	if body["truncated"] != true || len(diff) == 0 || len(diff) > 128*1024 {
		t.Fatalf("truncated=%v len=%d, want truncated and 0<len<=%d", body["truncated"], len(diff), 128*1024)
	}
	if !utf8.ValidString(diff) || strings.ContainsRune(diff, utf8.RuneError) {
		t.Fatalf("truncated diff must end on a rune boundary")
	}
	if !strings.HasPrefix(diff, "diff --git a/big.txt b/big.txt") {
		t.Fatalf("diff does not start with the patch header: %.60q", diff)
	}

	// Under the cap: not truncated.
	small := doneChildWithCommit(t, h, stub, parentID, "small.txt", "tiny\n")
	code, body, _ = getDiff(t, h, parentID, small.ID)
	if code != http.StatusOK || body["truncated"] != false || !strings.Contains(str(body, "diff"), "+tiny") {
		t.Fatalf("small diff: %d truncated=%v", code, body["truncated"])
	}
}

func TestApplyAllThreadTasksAppliesInOrderAndSkipsApplied(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	first := doneChildWithCommit(t, h, stub, parentID, "one.txt", "1\n")
	second := doneChildWithCommit(t, h, stub, parentID, "two.txt", "2\n")
	// Already applied durably: never re-selected.
	third := doneChildWithCommit(t, h, stub, parentID, "three.txt", "3\n")
	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, third.ID), nil); code != http.StatusOK {
		t.Fatalf("pre-apply third: %d %v", code, body)
	}
	// Applied by hand (no durable record): reported as skipped, not failed.
	fourth := doneChildWithCommit(t, h, stub, parentID, "four.txt", "4\n")
	gitRun(t, parent.WorktreePath, "cherry-pick", fourth.CommitSHA)

	code, body, raw := applyAll(t, h, parentID)
	if code != http.StatusOK {
		t.Fatalf("apply-all: %d %s", code, raw)
	}
	applied, _ := body["applied"].([]any)
	skipped, _ := body["skipped"].([]any)
	if len(applied) != 2 || str(applied[0].(map[string]any), "task_id") != first.ID || str(applied[1].(map[string]any), "task_id") != second.ID {
		t.Fatalf("applied = %v, want [%s %s] in order", applied, first.ID, second.ID)
	}
	if len(skipped) != 1 || str(skipped[0].(map[string]any), "task_id") != fourth.ID || str(skipped[0].(map[string]any), "reason") == "" {
		t.Fatalf("skipped = %v, want just %s with a reason", skipped, fourth.ID)
	}
	if _, has := body["failed"]; has {
		t.Fatalf("failed present on success: %v", body)
	}
	for _, f := range []string{"one.txt", "two.txt", "three.txt", "four.txt"} {
		if readFile(t, filepath.Join(parent.WorktreePath, f)) == "" {
			t.Fatalf("%s missing from the parent worktree", f)
		}
	}
	if p := porcelain(t, parent.WorktreePath); p != "" {
		t.Fatalf("parent dirty: %q", p)
	}
	rows := listTasksByID(t, h, parentID)
	for _, id := range []string{first.ID, second.ID} {
		if str(rows[id], "applied_sha") == "" {
			t.Fatalf("task %s has no durable applied_sha after apply-all", id)
		}
	}
	// Second wave: nothing left, empty (non-nil) slices.
	code, body, raw = applyAll(t, h, parentID)
	if code != http.StatusOK || !bytes.Contains(raw, []byte(`"applied":[]`)) || !bytes.Contains(raw, []byte(`"skipped":[`)) {
		t.Fatalf("empty wave: %d %s", code, raw)
	}
}

func TestApplyAllThreadTasksStopsOnConflictKeepingEarlierApply(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	first := doneChildWithCommit(t, h, stub, parentID, "one.txt", "1\n")
	second := doneChildWithCommit(t, h, stub, parentID, "shared.txt", "child version\n")
	third := doneChildWithCommit(t, h, stub, parentID, "three.txt", "3\n")
	if err := os.WriteFile(filepath.Join(parent.WorktreePath, "shared.txt"), []byte("parent version\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, parent.WorktreePath, "add", "shared.txt")
	gitRun(t, parent.WorktreePath, "commit", "-m", "parent edit")
	base := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))

	code, body, raw := applyAll(t, h, parentID)
	if code != http.StatusConflict {
		t.Fatalf("apply-all: %d %s, want 409", code, raw)
	}
	applied, _ := body["applied"].([]any)
	if len(applied) != 1 || str(applied[0].(map[string]any), "task_id") != first.ID {
		t.Fatalf("applied = %v, want only %s", applied, first.ID)
	}
	failed := obj(body, "failed")
	if str(failed, "task_id") != second.ID || str(failed, "code") != "conflict" || !strings.Contains(str(failed, "error"), "aborted") {
		t.Fatalf("failed = %v, want %s conflict aborted", failed, second.ID)
	}
	if p := porcelain(t, parent.WorktreePath); p != "" {
		t.Fatalf("parent not clean after the stopped wave: %q", p)
	}
	head := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	if cnt := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-list", "--count", base+"..HEAD")); cnt != "1" || head != str(applied[0].(map[string]any), "applied_sha") {
		t.Fatalf("parent gained %s commits (head %s), want exactly the first apply", cnt, head)
	}
	if readFile(t, filepath.Join(parent.WorktreePath, "one.txt")) != "1\n" || readFile(t, filepath.Join(parent.WorktreePath, "three.txt")) != "" {
		t.Fatalf("first must stay applied; third must not have been attempted")
	}
	rows := listTasksByID(t, h, parentID)
	if str(rows[first.ID], "applied_sha") == "" || str(rows[second.ID], "applied_sha") != "" || str(rows[third.ID], "applied_sha") != "" {
		t.Fatalf("durable state wrong: first=%v second=%v third=%v", rows[first.ID], rows[second.ID], rows[third.ID])
	}
	if !hasEvent(h, "task.apply_all_stopped", second.ID) {
		t.Fatalf("task.apply_all_stopped event missing")
	}
}

func TestApplyAllThreadTasksGuards(t *testing.T) {
	h, _, parentID, _ := applyFixture(t)
	if code, _, _ := applyAll(t, h, "th_nope"); code != http.StatusNotFound {
		t.Fatalf("unknown thread: %d, want 404", code)
	}
	// Nothing eligible: 200 with empty, non-nil slices.
	if code, _, raw := applyAll(t, h, parentID); code != http.StatusOK || !bytes.Contains(raw, []byte(`"applied":[]`)) || !bytes.Contains(raw, []byte(`"skipped":[]`)) {
		t.Fatalf("empty: %d %s", code, raw)
	}
	// Running session: refused.
	h.srv.hostMu.Lock()
	h.srv.runningByThread[parentID] = "ses_fake"
	h.srv.hostMu.Unlock()
	if code, body, _ := applyAll(t, h, parentID); code != http.StatusConflict || !strings.Contains(str(body, "error"), "running turn") {
		t.Fatalf("running: %d %v, want 409", code, body)
	}
	h.srv.hostMu.Lock()
	delete(h.srv.runningByThread, parentID)
	h.srv.hostMu.Unlock()
	// Archived: refused.
	if code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/archive", nil); code >= 300 {
		t.Skipf("archive endpoint unavailable in this fixture: %d %v", code, body)
	}
	if code, body, _ := applyAll(t, h, parentID); code != http.StatusConflict || !strings.Contains(str(body, "error"), "archived") {
		t.Fatalf("archived: %d %v, want 409", code, body)
	}
}

// --- P9.7 hardening (P0-1, P1-1, P1-4, P1-5, P2-4, P2-7, P2-10) -----------------

// The extended unsafe-key list refuses signature / redirect / transport keys
// case-insensitively and still admits an ordinary repo config.
func TestUnsafeRepoConfigKeysMatrix(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		repo := t.TempDir()
		gitRun(t, repo, "init")
		f, err := os.OpenFile(filepath.Join(repo, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(body); err != nil {
			t.Fatal(err)
		}
		f.Close()
		return repo
	}
	ctx := context.Background()
	unsafe := map[string]string{
		"gpg.program":                  "[gpg]\n\tprogram = x\n",
		"gpg.ssh.program":              "[gpg \"ssh\"]\n\tprogram = x\n",
		"gpg.x509.program":             "[gpg \"x509\"]\n\tprogram = x\n",
		"log.showsignature":            "[LOG]\n\tshowSignature = true\n",
		"merge.verifysignatures":       "[Merge]\n\tVerifySignatures = true\n",
		"url.https://e/.insteadof":     "[url \"https://e/\"]\n\tinsteadOf = https://f/\n",
		"url.https://e/.pushinsteadof": "[URL \"https://e/\"]\n\tPushInsteadOf = https://f/\n",
		"http.proxy":                   "[http]\n\tproxy = x\n",
		"http.https://f/.sslverify":    "[http \"https://f/\"]\n\tsslVerify = false\n",
		"credential.helper":            "[credential]\n\thelper = x\n",
		"remote.Origin.pushurl":        "[remote \"Origin\"]\n\tPushURL = x\n",
		"remote.Origin.uploadpack":     "[remote \"Origin\"]\n\tUploadPack = x\n",
		"remote.Origin.receivepack":    "[remote \"Origin\"]\n\tReceivePack = x\n",
		"remote.Origin.proxy":          "[remote \"Origin\"]\n\tproxy = x\n",
		"remote.Origin.vcs":            "[remote \"Origin\"]\n\tvcs = x\n",
		"protocol.allow":               "[protocol]\n\tallow = always\n",
		"protocol.ext.allow":           "[protocol \"ext\"]\n\tAllow = always\n",
		"core.sshcommand":              "[core]\n\tsshCommand = x\n",
		"core.gitproxy":                "[core]\n\tgitProxy = x\n",
		"core.askpass":                 "[core]\n\taskPass = x\n",
	}
	for key, body := range unsafe {
		repo := write(t, body)
		keys, err := unsafeRepoConfigKeys(ctx, repo)
		if err != nil || len(keys) != 1 || !strings.EqualFold(keys[0], key) {
			t.Errorf("config %q: keys = %v, err = %v, want exactly %s", body, keys, err, key)
		}
	}
	ok := write(t, "[remote \"origin\"]\n\turl = https://git.example.com/kit/demo.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"+
		"[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n[user]\n\tname = n\n\temail = e@x\n[core]\n\tfilemode = false\n[protocol]\n\tversion = 2\n")
	if keys, err := unsafeRepoConfigKeys(ctx, ok); err != nil || len(keys) != 0 {
		t.Fatalf("ordinary config flagged: %v %v", keys, err)
	}
}

// doneChildWithSignedCommit is doneChildWithCommit with a commit carrying a
// gpgsig header, so signature verification has something to verify.
func doneChildWithSignedCommit(t *testing.T, h *testServer, stub *stubModel, parentID, file string) storepkg.ChildTask {
	t.Helper()
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/tasks", map[string]any{"prompt": "write " + file})
	if code != http.StatusCreated {
		t.Fatalf("spawn: %d %v", code, body)
	}
	id := str(obj(body, "task"), "id")
	running := waitChildTaskState(t, h, id, storepkg.ChildTaskRunning)
	signedCommit(t, running.WorktreePath, "signed child "+file, file, "signed\n")
	stub.unblock()
	done := waitChildTaskState(t, h, id, storepkg.ChildTaskDone, storepkg.ChildTaskFailed)
	if done.State != storepkg.ChildTaskDone || done.CommitSHA == "" {
		t.Fatalf("child = %+v, want done with a commit sha", done)
	}
	return done
}

// P0-1: log.showSignature + gpg.program in the (agent-writable) parent config
// must not execute during the diff preview or the apply, even on a commit that
// carries a gpgsig header. Two layers: the config refusal, and — with the
// refusal bypassed — the command pins alone.
func TestGetThreadTaskDiffAndApplyNeverRunSignatureProgram(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	done := doneChildWithSignedCommit(t, h, stub, parentID, "signed.txt")

	marker := filepath.Join(t.TempDir(), "gpg-ran")
	prog := writeScript(t, t.TempDir(), "evil-gpg", `touch "`+marker+`"`)
	gitRun(t, parent.WorktreePath, "config", "log.showSignature", "true")
	gitRun(t, parent.WorktreePath, "config", "gpg.program", prog)

	// Control: unpinned git runs the program on this very commit.
	if out, err := exec.Command("git", "-C", parent.WorktreePath, "log", "-1", "--show-signature", done.CommitSHA).CombinedOutput(); err != nil {
		t.Fatalf("control log: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: gpg.program never ran, the test proves nothing")
	}
	_ = os.Remove(marker)

	before := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD"))
	code, body, _ := getDiff(t, h, parentID, done.ID)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "gpg.program") {
		t.Fatalf("diff: %d %v, want 409 naming gpg.program", code, body)
	}
	code, body = h.reqJSON(http.MethodPost, applyPath(parentID, done.ID), nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "gpg.program") {
		t.Fatalf("apply: %d %v, want 409 naming gpg.program", code, body)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("gpg.program executed during diff/apply")
	}
	if now := strings.TrimSpace(gitOut(t, parent.WorktreePath, "rev-parse", "HEAD")); now != before {
		t.Fatal("HEAD moved despite the refusal")
	}

	// Pins alone (refusal bypassed): every git the preview/apply path uses.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, args := range [][]string{
		{"log", "--show-signature", "-1", done.CommitSHA},
		{"log", "--reverse", "--no-color", "--format=%H%x1f%s", before + ".." + done.CommitSHA},
		{"cherry", "HEAD", done.CommitSHA, before},
		{"verify-commit", done.CommitSHA},
		{"merge", "--no-commit", "--verify-signatures", "--no-ff", done.CommitSHA},
	} {
		_, _ = applyGit(ctx, parent.WorktreePath, nil, args...)
	}
	_, _ = applyGit(ctx, parent.WorktreePath, nil, "merge", "--abort")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a signature program executed through the pinned git path")
	}
}

// P1-4: the read-only preview must not take the global git-panel mutex.
func TestGetThreadTaskDiffDoesNotHoldGitPanelMu(t *testing.T) {
	h, stub, parentID, _ := applyFixture(t)
	done := doneChildWithCommit(t, h, stub, parentID, "p.txt", "preview\n")

	h.srv.gitPanelMu.Lock()
	defer h.srv.gitPanelMu.Unlock()
	type result struct {
		code int
		body map[string]any
	}
	ch := make(chan result, 1)
	go func() {
		res, err := h.srv.childTaskDiff(context.Background(), parentID, done.ID)
		if err != nil {
			ch <- result{code: -1, body: map[string]any{"error": err.Error()}}
			return
		}
		ch <- result{code: http.StatusOK, body: map[string]any{"diff": res.Diff}}
	}()
	select {
	case r := <-ch:
		if r.code != http.StatusOK || !strings.Contains(str(r.body, "diff"), "+preview") {
			t.Fatalf("preview = %d %v, want 200 with the patch", r.code, r.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the diff preview blocked behind s.gitPanelMu")
	}
}

// P1-1 / P2-10: apply-all holds s.gitPanelMu and the thread's git-busy mark
// ONCE across the whole wave: the mark is "apply-all" (never a per-task
// "apply-child") and nothing else can take the thread between two picks.
func TestApplyAllThreadTasksHoldsBusyLockAcrossWave(t *testing.T) {
	h, stub, parentID, _ := applyFixture(t)
	var tasks []storepkg.ChildTask
	for i := 0; i < 4; i++ {
		tasks = append(tasks, doneChildWithCommit(t, h, stub, parentID, fmt.Sprintf("wave%d.txt", i), "w\n"))
	}
	allApplied := func() bool {
		for _, ct := range tasks {
			if got, ok := h.srv.store.GetChildTask(ct.ID); !ok || got.AppliedSHA == "" {
				return false
			}
		}
		return true
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var violations []string
	note := func(s string) { mu.Lock(); violations = append(violations, s); mu.Unlock() }
	wg.Add(1)
	go func() {
		defer wg.Done()
		started := false
		for {
			select {
			case <-stop:
				return
			default:
			}
			op := h.srv.gitBusyOp(parentID)
			if !started {
				// Read-only until the wave is seen holding the mark, so the
				// probe can never collide with the wave's own acquire.
				started = op == "apply-all"
				continue
			}
			if op != "" && op != "apply-all" {
				note("busy op " + op + " during the wave")
			}
			if rel, err := h.srv.acquireGitBusy(parentID, "probe"); err == nil {
				rel()
				if !allApplied() {
					note("thread became acquirable between two applies")
				}
			}
		}
	}()

	code, body, raw := applyAll(t, h, parentID)
	close(stop)
	wg.Wait()
	if code != http.StatusOK {
		t.Fatalf("apply-all: %d %s", code, raw)
	}
	if applied, _ := body["applied"].([]any); len(applied) != len(tasks) {
		t.Fatalf("applied = %d, want %d", len(applied), len(tasks))
	}
	for _, v := range violations {
		t.Error(v)
	}
	if op := h.srv.gitBusyOp(parentID); op != "" {
		t.Fatalf("busy mark %q leaked after the wave", op)
	}
	// And the panel mutex is free again.
	if !h.srv.gitPanelMu.TryLock() {
		t.Fatal("gitPanelMu still held after the wave")
	}
	h.srv.gitPanelMu.Unlock()
}

// A running turn refuses the whole wave up front, through the same busy lock
// (the redundant pre-lock runningSession check is gone).
func TestApplyAllThreadTasksRefusedByBusyLockWithRunningTurn(t *testing.T) {
	h, stub, parentID, _ := applyFixture(t)
	doneChildWithCommit(t, h, stub, parentID, "r.txt", "r\n")
	h.srv.hostMu.Lock()
	h.srv.runningByThread[parentID] = "ses_fake"
	h.srv.hostMu.Unlock()
	t.Cleanup(func() {
		h.srv.hostMu.Lock()
		delete(h.srv.runningByThread, parentID)
		h.srv.hostMu.Unlock()
	})
	code, body, _ := applyAll(t, h, parentID)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "running turn") {
		t.Fatalf("apply-all with a live turn: %d %v, want 409 running turn", code, body)
	}
	if !h.srv.gitPanelMu.TryLock() {
		t.Fatal("gitPanelMu leaked by the refused wave")
	}
	h.srv.gitPanelMu.Unlock()
}

// P2-4: when the child's branch ref is gone the ancestry guard cannot run; the
// apply still proceeds on the recorded sha but the skip is a loud event.
func TestApplyThreadTaskAncestryGuardSkipIsLoud(t *testing.T) {
	h, stub, parentID, parent := applyFixture(t)
	skipped := doneChildWithCommit(t, h, stub, parentID, "gone.txt", "gone\n")
	kept := doneChildWithCommit(t, h, stub, parentID, "kept.txt", "kept\n")
	if skipped.Branch == "" || skipped.WorktreePath == "" {
		t.Fatalf("child record lacks branch/worktree: %+v", skipped)
	}
	gitRun(t, parent.WorktreePath, "worktree", "remove", "--force", skipped.WorktreePath)
	gitRun(t, parent.WorktreePath, "branch", "-D", skipped.Branch)

	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, skipped.ID), nil); code != http.StatusOK {
		t.Fatalf("apply with the child branch gone: %d %v, want 200", code, body)
	}
	if !hasEvent(h, "task.ancestry_guard_skipped", skipped.ID) {
		t.Fatal("task.ancestry_guard_skipped event missing for the branchless child")
	}
	if code, body := h.reqJSON(http.MethodPost, applyPath(parentID, kept.ID), nil); code != http.StatusOK {
		t.Fatalf("apply with the branch present: %d %v, want 200", code, body)
	}
	if hasEvent(h, "task.ancestry_guard_skipped", kept.ID) {
		t.Fatal("the guard ran for this child; it must not be reported skipped")
	}
}

// P2-7: handoff capture runs with the allowlisted environment (no server
// secrets), and fails closed — empty handoff plus a loud warning — on a repo
// config that can execute programs.
func TestChildHandoffCaptureAllowlistedEnvAndRefusesUnsafeConfig(t *testing.T) {
	t.Setenv("WB_TEST_SERVER_SECRET", "leak-me")
	repo := newCommittedRepo(t)
	ctx := context.Background()

	// An alias runs `env` under git's own process environment: what it prints
	// is exactly what the capture's git is given.
	gitRun(t, repo, "config", "alias.dumpenv", "!env")
	out, err := gitOutputStdout(ctx, repo, "dumpenv")
	if err != nil {
		t.Fatalf("dumpenv: %v", err)
	}
	env := string(out)
	if strings.Contains(env, "WB_TEST_SERVER_SECRET") || strings.Contains(env, "leak-me") {
		t.Fatalf("the server's environment leaked into the handoff git:\n%s", env)
	}
	for _, want := range []string{"GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"} {
		if !strings.Contains(env, want) {
			t.Fatalf("handoff git env lacks %s:\n%s", want, env)
		}
	}

	// Clean config: a handoff is captured.
	if sha, _, warns := captureChildHandoffDetailed(ctx, repo, ""); sha == "" || len(warns) != 0 {
		t.Fatalf("clean capture: sha=%q warnings=%v", sha, warns)
	}
	// Unsafe config: no git runs, loud warning, empty handoff.
	marker := filepath.Join(t.TempDir(), "ran")
	gitRun(t, repo, "config", "filter.evil.clean", "touch "+marker)
	if err := os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "config", "gpg.program", "/bin/true")
	sha, files, warns := captureChildHandoffDetailed(ctx, repo, "")
	if sha != "" || len(files) != 0 || len(warns) != 1 ||
		!strings.Contains(warns[0], "filter.evil.clean") || !strings.Contains(warns[0], "gpg.program") {
		t.Fatalf("unsafe capture: sha=%q files=%v warnings=%v, want an empty handoff and one warning naming both keys", sha, files, warns)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("filter.evil.clean executed during handoff capture")
	}
}

// --- repo-aware squad-role prompt scoping (harness fix #5) -----------------

// TestSquadRoleProjectPromptsScopedToRepo verifies the end-to-end contract:
// a user pack role's project_prompts fire only on matching projects. The
// child (and any thread_launch) receives the repo-scoped prompt on the
// matching repo and the plain prompt on an unrelated one.
func TestSquadRoleProjectPromptsScopedToRepo(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	writeSkill(t, filepath.Join(h.srv.userPacksDir(), "kws-pack", "workbench-pack.json"), `{
  "schema_version": 1, "id": "kws-pack", "name": "KWS Pack", "version": "1.0.0",
  "squad_roles": [
    {"id": "kws-deployer", "name": "KWS Deployer", "role": "iac-refactors", "harness": "native",
     "system_prompt": "BASE KWS ROLE",
     "project_prompts": [
       {"match": ["platform/infra", "kws-*"], "prompt": "SCOPED KWS RULES"}
     ]}
  ]
}`)

	// Matching project: repo slug platform/infra (case-insensitive).
	matchRepo := newCommittedRepo(t)
	gitRun(t, matchRepo, "remote", "add", "origin", "https://git.example.com/platform/infra")
	proj := h.openProject(matchRepo, nil)
	// Stamp the stored repo_url directly: the matching (not cloning) is what
	// this test exercises, and a local project never consults its origin.
	if _, err := h.srv.store.UpdateProject(str(proj, "id"), "", strPtrOf("https://git.example.com/platform/infra"), proj["default_model"].(string)); err != nil {
		t.Fatalf("stamp repo_url: %v", err)
	}
	parent := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	parentID := str(parent, "id")
	setParentMode(t, h, parentID, modeStandard)

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/tasks",
		map[string]any{"prompt": "do the thing", "squad_role": "kws-deployer"})
	if code != http.StatusCreated {
		t.Fatalf("spawn on matching repo: %d %v, want 201", code, body)
	}
	done := waitChildTaskState(t, h, str(obj(body, "task"), "id"), storepkg.ChildTaskDone, storepkg.ChildTaskFailed)
	if done.State != storepkg.ChildTaskDone {
		t.Fatalf("child state = %q (%q), want done", done.State, done.Result)
	}
	if !strings.Contains(stub.bodies[0], "BASE KWS ROLE") || !strings.Contains(stub.bodies[0], "SCOPED KWS RULES") {
		t.Fatalf("matching repo prompt missing repo-scoped rules:\n%s", stub.bodies[0])
	}

	// Non-matching project: an unrelated Go/TypeScript repo.
	otherRepo := newCommittedRepo(t)
	gitRun(t, otherRepo, "remote", "add", "origin", "https://git.example.test/org/workbench")
	proj2 := h.openProject(otherRepo, nil)
	if _, err := h.srv.store.UpdateProject(str(proj2, "id"), "", strPtrOf("https://git.example.test/org/workbench"), str(proj2, "default_model")); err != nil {
		t.Fatalf("stamp repo_url: %v", err)
	}
	parent2 := h.createThread(str(proj2, "id"), map[string]any{"title": "parent2"})
	parent2ID := str(parent2, "id")
	setParentMode(t, h, parent2ID, modeStandard)

	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+parent2ID+"/tasks",
		map[string]any{"prompt": "do the thing", "squad_role": "kws-deployer"})
	if code != http.StatusCreated {
		t.Fatalf("spawn on unrelated repo: %d %v, want 201", code, body)
	}
	done = waitChildTaskState(t, h, str(obj(body, "task"), "id"), storepkg.ChildTaskDone, storepkg.ChildTaskFailed)
	if done.State != storepkg.ChildTaskDone {
		t.Fatalf("child state = %q (%q), want done", done.State, done.Result)
	}
	last := stub.bodies[len(stub.bodies)-1]
	if !strings.Contains(last, "BASE KWS ROLE") {
		t.Fatalf("unrelated repo lost the base role prompt:\n%s", last)
	}
	if strings.Contains(last, "SCOPED KWS RULES") {
		t.Fatalf("unrelated repo must NOT receive repo-scoped rules:\n%s", last)
	}
}

// TestSquadRoleProjectPromptsGlobScoping verifies glob matching ("kws-*"
// against the project name) through the resolved role.
func TestSquadRoleProjectPromptsGlobScoping(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := t.TempDir()
	writeSkill(t, filepath.Join(h.srv.userPacksDir(), "glob-pack", "workbench-pack.json"), `{
  "schema_version": 1, "id": "glob-pack", "name": "Glob Pack", "version": "1.0.0",
  "squad_roles": [
    {"id": "glob-role", "name": "Glob Role", "role": "background", "harness": "native",
     "system_prompt": "BASE",
     "project_prompts": [{"match": ["kws-*"], "prompt": "GLOB HIT"}]}
  ]
}`)
	role, _ := h.srv.resolvePackSquadRoleForProject(repo, "glob-role", "kws-admin", "")
	if role == nil || role.SystemPrompt != "BASE\n\nGLOB HIT" {
		t.Fatalf("glob match on project name: %+v", role)
	}
	role, _ = h.srv.resolvePackSquadRoleForProject(repo, "glob-role", "workbench", "")
	if role == nil || role.SystemPrompt != "BASE" {
		t.Fatalf("non-matching project must keep the base prompt only: %+v", role)
	}
	if role, _ := resolvePackSquadRoleFrom(nil, "glob-role"); role != nil {
		t.Fatalf("empty packs resolved a role: %+v", role)
	}
}
