package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// Task 9.7 (stop-and-ask #2 ratified): the git panel's two merges.
//
//   - update-from-base: the worktree gets base_branch. Fast-forward or a
//     merge commit; a conflict is a loud 409 that LEAVES THE WORKTREE AS GIT
//     LEFT IT (mid-merge — the operator resolves or aborts, never the
//     server); uncommitted work in the way is a 409 refusal, not a 500.
//   - merge-to-base: the primary tree gets the thread branch, checked out on
//     base_branch if needed; a conflict ABORTS the merge and restores the
//     tree's original branch (never half-applied); a dirty primary tree and
//     a detached HEAD are loud refusals.
//   - a running turn guards both actions (the loop is mid-flight).

// gitpanelFixture: a project, a thread (worktree cut at the baseline), and a
// tracked file "a.txt" in both trees.
func gitpanelFixture(t *testing.T) (*testServer, map[string]any, string) {
	t.Helper()
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", "add a.txt")
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	return h, th, repo
}

// commitFile writes+commits a file in a tree with test identity.
func commitFile(t *testing.T, dir, name, content, msg string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", msg)
}

func TestGitPanelUpdateFromBaseFastForward(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	commitFile(t, repo, "b.txt", "base-only\n", "base advances")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/update-from-base", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if !strings.Contains(str(res, "output"), "Fast-forward") {
		t.Errorf("output = %q, want a fast-forward", str(res, "output"))
	}
	wt := str(th, "worktree_path")
	if _, err := os.Stat(filepath.Join(wt, "b.txt")); err != nil {
		t.Errorf("base file did not land in the worktree: %v", err)
	}
	// The action is event-logged.
	if !hasEventKind(h.srv, "git.update_from_base") {
		t.Error("git.update_from_base event missing from the durable log")
	}
}

func TestGitPanelUpdateFromBaseMergeCommit(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "t.txt", "thread work\n", "thread commits")
	commitFile(t, repo, "b.txt", "base work\n", "base commits") // histories diverge

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/update-from-base", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	// The worktree HEAD is now a real merge commit (two parents).
	if parents := gitOut(t, wt, "rev-list", "--parents", "-n", "1", "HEAD"); len(strings.Fields(parents)) != 3 {
		t.Errorf("HEAD %q, want a merge commit with two parents", parents)
	}
	if _, err := os.Stat(filepath.Join(wt, "b.txt")); err != nil {
		t.Error("base work did not land in the worktree")
	}
}

func TestGitPanelUpdateFromBaseConflictLeavesWorktreeMidMerge(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "a.txt", "theirs: thread\n", "thread edit")
	commitFile(t, repo, "a.txt", "ours: base\n", "base edit") // same line

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/update-from-base", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%v)", code, res)
	}
	// The spec's rule: loud fail, and the WORKTREE STAYS as git left it —
	// mid-merge, MERGE_HEAD present, for the operator to resolve. The server
	// never auto-resolves, here or anywhere.
	if !mergeInProgress(context.Background(), wt) {
		t.Error("the worktree was NOT left mid-merge (auto-abort would be a silent resolve)")
	}
	if str(res, "code") != "conflict" || !strings.Contains(str(res, "error"), "mid-merge") {
		t.Errorf("error body = %v, want the conflict to name the mid-merge state", res)
	}
	if !hasEventKind(h.srv, "git.update_from_base.conflict") {
		t.Error("git.update_from_base.conflict event missing")
	}
}

func TestGitPanelUpdateFromBaseRefusedByUncommittedWork(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("uncommitted local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitFile(t, repo, "a.txt", "base edit\n", "base edit")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/update-from-base", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%v)", code, res)
	}
	if !strings.Contains(str(res, "error"), "uncommitted") {
		t.Errorf("error = %q, want it to name the uncommitted changes", str(res, "error"))
	}
	// git refused before starting a merge: no mid-merge state exists.
	if mergeInProgress(context.Background(), wt) {
		t.Error("a refused merge must not leave MERGE_HEAD")
	}
}

func TestGitPanelMergeToBase(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "work.txt", "the thread's work\n", "thread work")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	// The commits are ON BASE IN THE PRIMARY TREE (not a push — push stays
	// denied). Fast-forward here: base advanced to the thread's tip.
	if _, err := os.Stat(filepath.Join(repo, "work.txt")); err != nil {
		t.Errorf("merged work missing from the primary tree: %v", err)
	}
	if out := gitOut(t, repo, "merge-base", "--is-ancestor", str(th, "branch"), "HEAD"); out != "" {
		t.Error("HEAD of the primary tree does not include the thread branch")
	}
	if !hasEventKind(h.srv, "git.merge_to_base") {
		t.Error("git.merge_to_base event missing")
	}
}

func TestGitPanelMergeToBaseFromAnotherBranch(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	commitFile(t, str(th, "worktree_path"), "work.txt", "x\n", "thread work")
	// The primary tree sits on a different (clean) branch: the action
	// switches to base_branch and STAYS there with the merge landed.
	gitRun(t, repo, "checkout", "-b", "side")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if gitOut(t, repo, "branch", "--show-current") != str(th, "base_branch") {
		t.Errorf("primary tree branch = %q, want base_branch", gitOut(t, repo, "branch", "--show-current"))
	}
}

func TestGitPanelMergeToBaseConflictAbortsAndRestores(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "a.txt", "theirs: thread\n", "thread edit")
	commitFile(t, repo, "a.txt", "ours: base\n", "base edit")
	headBefore := gitOut(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "checkout", "-b", "side") // the tree now sits elsewhere
	branchBefore := "side"

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%v)", code, res)
	}
	ctx := context.Background()
	// Never half-applied: no merge left in the tree, HEAD exactly where it
	// was, and the original branch restored.
	if mergeInProgress(ctx, repo) {
		t.Error("a conflicting merge-to-base must ABORT — the primary tree was left mid-merge")
	}
	if gitOut(t, repo, "rev-parse", "HEAD") != headBefore {
		t.Error("HEAD moved on a conflicted (refused) merge-to-base")
	}
	if gitOut(t, repo, "branch", "--show-current") != branchBefore {
		t.Errorf("branch = %q, want the original %q restored", gitOut(t, repo, "branch", "--show-current"), branchBefore)
	}
	if b := readStr(t, filepath.Join(repo, "a.txt")); b != "ours: base\n" {
		t.Errorf("file a.txt = %q, want the base content untouched", b)
	}
	if !hasEventKind(h.srv, "git.merge_to_base.conflict") {
		t.Error("git.merge_to_base.conflict event missing")
	}
}

func TestGitPanelMergeToBaseRefusedOnDirtyPrimaryTree(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	commitFile(t, str(th, "worktree_path"), "work.txt", "x\n", "thread work")
	if err := os.WriteFile(filepath.Join(repo, "operator.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%v)", code, res)
	}
	if !strings.Contains(str(res, "error"), "uncommitted changes") {
		t.Errorf("error = %q, want the dirty-tree refusal spelled out", str(res, "error"))
	}
	// Nothing moved: the thread's work never reached the primary tree.
	if _, err := os.Stat(filepath.Join(repo, "work.txt")); !os.IsNotExist(err) {
		t.Error("a refused merge must not touch the primary tree")
	}
}

func TestGitPanelMergeToBaseRefusedOnDetachedHead(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	commitFile(t, str(th, "worktree_path"), "work.txt", "x\n", "thread work")
	gitRun(t, repo, "checkout", "--detach")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%v)", code, res)
	}
	if !strings.Contains(str(res, "error"), "detached") {
		t.Errorf("error = %q, want the detached-HEAD refusal", str(res, "error"))
	}
}

func TestGitPanelRefusedWhileTurnRuns(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	// Whitebox the running-slot guard (same package): a live session on the
	// thread makes both merges 409 — the loop is mid-flight in the worktree.
	sid := "s_test_running"
	h.srv.hostMu.Lock()
	h.srv.runningByThread[str(th, "id")] = sid
	h.srv.hostMu.Unlock()
	t.Cleanup(func() {
		h.srv.hostMu.Lock()
		delete(h.srv.runningByThread, str(th, "id"))
		h.srv.hostMu.Unlock()
	})
	for _, action := range []string{"update-from-base", "merge-to-base"} {
		code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/"+action, nil)
		if code != http.StatusConflict || !strings.Contains(str(res, "error"), "running turn") {
			t.Errorf("%s: status = %d body = %v, want 409 naming the running turn", action, code, res)
		}
	}
}

func TestGitPanelRefusedOnWorktreelessThread(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newPlainDir(t), map[string]any{"git_init_declined": true})
	th := h.createThread(str(proj, "id"), nil)
	if str(th, "worktree_path") != "" {
		t.Fatal("fixture: read-only threads carry no worktree")
	}
	for _, action := range []string{"update-from-base", "merge-to-base"} {
		code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/"+action, nil)
		if code != http.StatusConflict {
			t.Errorf("%s: status = %d body = %v, want 409", action, code, res)
		}
	}
}

func TestGitPanelUnknownThreadIs404(t *testing.T) {
	h, _, _ := gitpanelFixture(t)
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/t_nope/git/update-from-base", nil)
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}
}

func TestGitPanelNoOpMergeSaysSo(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	// Nothing to merge: the branch equals base. git says so; it is still a
	// 200 (the operator's click succeeded — "already up to date" is a true
	// answer, not an error).
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if !strings.Contains(strings.ToLower(str(res, "output")), "already up to date") {
		t.Errorf("output = %q, want the already-up-to-date line", str(res, "output"))
	}
}

func TestGitPanelCommitStaysInTheWorktree(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	if err := os.WriteFile(filepath.Join(wt, "note.txt"), []byte("from the panel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseHead := gitOut(t, repo, "rev-parse", "HEAD")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/commit",
		map[string]any{"message": "note from the panel"})
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if str(res, "action") != "commit" || str(res, "head") == "" {
		t.Fatalf("result = %v, want action commit and a head", res)
	}
	if msg := strings.TrimSpace(gitOut(t, wt, "log", "-1", "--format=%s")); msg != "note from the panel" {
		t.Errorf("HEAD subject = %q, want the commit message", msg)
	}
	if status := strings.TrimSpace(gitOut(t, wt, "status", "--porcelain")); status != "" {
		t.Errorf("worktree after commit = %q, want clean", status)
	}
	if gitOut(t, repo, "rev-parse", "HEAD") != baseHead {
		t.Error("commit moved the primary tree; it must stay on the worktree branch")
	}
	if !hasEventKind(h.srv, "git.commit") {
		t.Error("git.commit event missing")
	}
}

func TestGitPanelCommitRefusesEmptyAndClean(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	id := str(th, "id")
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/commit", map[string]any{"message": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("blank message: status = %d, want 400 (%v)", code, res)
	}
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/commit", map[string]any{"message": "nothing here"})
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "nothing to commit") {
		t.Fatalf("clean tree: status = %d, body = %v, want 409 nothing to commit", code, res)
	}
}

func TestGitPushArgsAreNotForce(t *testing.T) {
	args := gitPushArgs("/wt", "https://git.example.com/kit/demo", "wb/p/t", "Authorization: token secret")
	for _, a := range args {
		if a == "--force" || a == "--force-with-lease" || strings.HasPrefix(a, "+") {
			t.Fatalf("push args include a force: %q", args)
		}
	}
	if args[len(args)-1] != "wb/p/t:wb/p/t" || args[len(args)-2] != "https://git.example.com/kit/demo" {
		t.Fatalf("args = %q, want a same-name refspec to the https URL", args)
	}
}

// openPRRemote points origin at an https forge URL and routes the push to a
// local bare repo via pushTransportForTest (repo-config url.*.insteadOf is
// refused by P0-2), so the panel's real `git push` never touches the network.
func openPRRemote(t *testing.T, repo string) (bare, forgeURL string) {
	t.Helper()
	bare = t.TempDir()
	gitRun(t, bare, "init", "--bare")
	forgeURL = "https://git.example.com/kit/demo"
	gitRun(t, repo, "remote", "add", "origin", forgeURL+".git")
	prev := pushTransportForTest
	pushTransportForTest = func(u string) (string, []string) {
		if u == forgeURL || u == forgeURL+".git" {
			return bare, []string{"-c", "protocol.file.allow=always"}
		}
		return u, nil
	}
	t.Cleanup(func() { pushTransportForTest = prev })
	return bare, forgeURL
}

func TestGitPanelOpenPullRequestPushesAndCreates(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "k.txt", "kickoff\n", "Rewrite the kickoff")
	bare, forgeURL := openPRRemote(t, repo)
	const secret = "test-token-value"
	f := &fakeForge{cred: true, header: "Authorization: token " + secret}
	h.srv.forge = f

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/open-pull-request", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if str(res, "action") != "open-pull-request" || str(res, "url") != "https://forge.test/kit/demo/pulls/22" {
		t.Fatalf("result = %v", res)
	}
	if strings.Contains(str(res, "output"), secret) {
		t.Fatal("the result contains the credential")
	}
	branch := str(th, "branch")
	if gitOut(t, bare, "rev-parse", "refs/heads/"+branch) != gitOut(t, wt, "rev-parse", "HEAD") {
		t.Fatal("the bare remote does not have the worktree commit")
	}
	if f.createRepo != forgeURL || len(f.created) != 1 || f.created[0].Head != branch || f.created[0].Base != str(th, "base_branch") {
		t.Fatalf("create = %q %+v", f.createRepo, f.created)
	}
	if f.created[0].Title != "Rewrite the kickoff" {
		t.Errorf("title = %q, want the one commit's subject", f.created[0].Title)
	}
	if eventPayloadsContain(h.srv, secret) {
		t.Fatal("an event payload contains the credential")
	}
	if !hasEventKind(h.srv, "git.open_pull_request") {
		t.Error("git.open_pull_request event missing")
	}
}

func TestOpenPullRequestToolPublishesWhileTheTurnRuns(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "k.txt", "kickoff\n", "Rewrite the kickoff")
	_, forgeURL := openPRRemote(t, repo)
	h.srv.forge = &fakeForge{cred: true}
	id := str(th, "id")
	h.srv.hostMu.Lock()
	h.srv.runningByThread[id] = "s_test_running"
	h.srv.hostMu.Unlock()
	t.Cleanup(func() {
		h.srv.hostMu.Lock()
		delete(h.srv.runningByThread, id)
		h.srv.hostMu.Unlock()
	})

	res := (&openPullRequestTool{server: h.srv, threadID: id}).Execute(nil)
	if res.Error != "" {
		t.Fatalf("tool error = %s", res.Error)
	}
	if !strings.Contains(res.Output, "https://forge.test/kit/demo/pulls/22") {
		t.Fatalf("output = %q, want the pull request URL", res.Output)
	}
	f := h.srv.forge.(*fakeForge)
	if f.createRepo != forgeURL || len(f.created) != 1 || f.created[0].Title != "Rewrite the kickoff" {
		t.Fatalf("create = %q %+v", f.createRepo, f.created)
	}
}

func TestGitPanelOpenPullRequestRefusesDirtyAndEmpty(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")
	if err := os.WriteFile(filepath.Join(wt, "dirty.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "uncommitted") {
		t.Fatalf("dirty: status = %d body = %v", code, res)
	}

	gitRun(t, wt, "checkout", "--", ".")
	if err := os.Remove(filepath.Join(wt, "dirty.txt")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "no commits") {
		t.Fatalf("nothing ahead: status = %d body = %v", code, res)
	}
	_ = repo
}

func TestGitPanelOpenPullRequestRefusesWithoutCredential(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "k.txt", "kickoff\n", "Rewrite the kickoff")
	bare, _ := openPRRemote(t, repo)
	h.srv.forge = &fakeForge{cred: false}

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/open-pull-request", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "no forge credential") {
		t.Fatalf("status = %d body = %v", code, res)
	}
	if _, err := os.Stat(filepath.Join(bare, "refs", "heads", str(th, "branch"))); err == nil {
		t.Fatal("a refused open still pushed the branch")
	}
}

func TestGitPanelOpenPullRequestAlreadyExists(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "k.txt", "kickoff\n", "Rewrite the kickoff")
	openPRRemote(t, repo)
	existing := scmPull(9, "https://forge.test/kit/demo/pulls/9")
	h.srv.forge = &fakeForge{cred: true, existing: &existing}

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/open-pull-request", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if str(res, "url") != existing.WebURL || !strings.Contains(str(res, "output"), "already open") {
		t.Fatalf("result = %v, want the existing URL", res)
	}
}

func TestGitPanelOpenPullRequestDoesNotForce(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "k.txt", "kickoff\n", "Rewrite the kickoff")
	bare, _ := openPRRemote(t, repo)
	h.srv.forge = &fakeForge{cred: true}
	id := str(th, "id")
	branch := str(th, "branch")

	if code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", nil); code != http.StatusOK {
		t.Fatalf("first open: status = %d (%v)", code, res)
	}
	gitRun(t, bare, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	other := t.TempDir()
	gitRun(t, other, "clone", bare, ".")
	commitFile(t, other, "remote-only.txt", "ahead\n", "remote moved")
	gitRun(t, other, "push", "origin", branch)
	remote := gitOut(t, bare, "rev-parse", "refs/heads/"+branch)
	commitFile(t, wt, "local-only.txt", "diverge\n", "local moved")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", nil)
	if code != http.StatusConflict || !strings.Contains(strings.ToLower(str(res, "error")), "refused") {
		t.Fatalf("diverged push: status = %d body = %v, want 409 refused", code, res)
	}
	if gitOut(t, bare, "rev-parse", "refs/heads/"+branch) != remote {
		t.Fatal("a non-fast-forward push moved the remote; that is a force")
	}
}

func scmPull(number int, web string) scmspkg.Pull {
	return scmspkg.Pull{Number: number, Title: "existing", State: "open", WebURL: web}
}

func eventPayloadsContain(srv *Server, secret string) bool {
	for _, e := range srv.store.ListEvents() {
		if strings.Contains(string(e.Payload), secret) || strings.Contains(e.Kind, secret) {
			return true
		}
	}
	return false
}

func TestGitPanelCommitRefusedWhileTurnRuns(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	h.srv.hostMu.Lock()
	h.srv.runningByThread[str(th, "id")] = "s_test_running"
	h.srv.hostMu.Unlock()
	t.Cleanup(func() {
		h.srv.hostMu.Lock()
		delete(h.srv.runningByThread, str(th, "id"))
		h.srv.hostMu.Unlock()
	})
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/commit",
		map[string]any{"message": "nope"})
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "running turn") {
		t.Fatalf("status = %d body = %v, want 409 naming the running turn", code, res)
	}
}

func TestThreadBranchesAndBaseSelector(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	id := str(th, "id")
	base := str(th, "base_branch")
	own := str(th, "branch")

	gitRun(t, repo, "branch", "other")

	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/branches", nil)
	if code != http.StatusOK {
		t.Fatalf("list branches: status = %d, body = %v", code, body)
	}
	if str(body, "branch") != own || str(body, "base_branch") != base {
		t.Fatalf("branch row = %v, want branch %s base %s", body, own, base)
	}
	raw, _ := body["branches"].([]any)
	got := map[string]bool{}
	for _, n := range raw {
		if s, ok := n.(string); ok {
			got[s] = true
		}
	}
	if !got[base] || !got[own] || !got["other"] {
		t.Fatalf("branches = %v, want %s, %s, and other", raw, base, own)
	}

	code, patched := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+id, map[string]any{"base_branch": "other"})
	if code != http.StatusOK || str(patched, "base_branch") != "other" {
		t.Fatalf("set base: status = %d, body = %v", code, patched)
	}
	if str(patched, "branch") != own {
		t.Fatalf("setting the base checked out the worktree: branch = %s, want %s", str(patched, "branch"), own)
	}

	code, bad := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+id, map[string]any{"base_branch": "no-such"})
	if code != http.StatusBadRequest || !strings.Contains(str(bad, "error"), "no-such") {
		t.Fatalf("unknown branch: status = %d, body = %v", code, bad)
	}
	code, bad = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+id, map[string]any{"base_branch": "-evil"})
	if code != http.StatusBadRequest {
		t.Fatalf("flag-shaped branch: status = %d, want 400, body = %v", code, bad)
	}
	code, bad = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+id, map[string]any{"base_branch": "a/../../b"})
	if code != http.StatusBadRequest {
		t.Fatalf("traversal branch: status = %d, want 400, body = %v", code, bad)
	}
}

// --- tiny test helpers ---------------------------------------------------------

func hasEventKind(srv *Server, kind string) bool {
	for _, e := range srv.store.ListEvents() {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func readStr(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func TestGitPanelOpenPullRequestCredentialLookupUnavailableActionable(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "k.txt", "kickoff\n", "Rewrite the kickoff")
	openPRRemote(t, repo)
	h.srv.forge = &fakeForge{err: errors.New("gitea credential store unavailable: dbus-launch missing")}

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/open-pull-request", nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body = %v, want 503", code, res)
	}
	msg := str(res, "error")
	if !strings.Contains(msg, scmspkg.EnvGiteaToken) || !strings.Contains(msg, envKeyringKey) {
		t.Fatalf("error = %q, want both %s and %s guidance", msg, scmspkg.EnvGiteaToken, envKeyringKey)
	}
}

func TestGitPanelPushBranchPushesWithoutOpeningPR(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	bare, _ := openPRRemote(t, repo)
	const secret = "push-only-secret-token"
	f := &fakeForge{cred: true, header: "Authorization: token " + secret}
	h.srv.forge = f

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/push-branch", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%v)", code, res)
	}
	if str(res, "action") != "push-branch" || str(res, "url") != "" {
		t.Fatalf("result = %v", res)
	}
	if strings.Contains(str(res, "output"), secret) {
		t.Fatal("the result contains the credential")
	}
	branch := str(th, "branch")
	if gitOut(t, bare, "rev-parse", "refs/heads/"+branch) != gitOut(t, wt, "rev-parse", "HEAD") {
		t.Fatal("the bare remote does not have the worktree commit")
	}
	if len(f.created) != 0 {
		t.Fatalf("push-branch unexpectedly created PR(s): %+v", f.created)
	}
	if eventPayloadsContain(h.srv, secret) {
		t.Fatal("an event payload contains the credential")
	}
	if !hasEventKind(h.srv, "git.push_branch") {
		t.Error("git.push_branch event missing")
	}
}

func TestPushBranchToolPublishesWhileTheTurnRuns(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	bare, _ := openPRRemote(t, repo)
	f := &fakeForge{cred: true}
	h.srv.forge = f
	id := str(th, "id")
	h.srv.hostMu.Lock()
	h.srv.runningByThread[id] = "s_test_running"
	h.srv.hostMu.Unlock()
	t.Cleanup(func() {
		h.srv.hostMu.Lock()
		delete(h.srv.runningByThread, id)
		h.srv.hostMu.Unlock()
	})

	res := (&pushBranchTool{server: h.srv, threadID: id}).Execute(nil)
	if res.Error != "" {
		t.Fatalf("tool error = %s", res.Error)
	}
	branch := str(th, "branch")
	if !strings.Contains(res.Output, branch) {
		t.Fatalf("output = %q, want branch %s", res.Output, branch)
	}
	if gitOut(t, bare, "rev-parse", "refs/heads/"+branch) != gitOut(t, wt, "rev-parse", "HEAD") {
		t.Fatal("the bare remote does not have the worktree commit")
	}
	if len(f.created) != 0 {
		t.Fatalf("push-branch tool unexpectedly created PR(s): %+v", f.created)
	}

	for _, child := range []bool{false, true} {
		found := false
		for _, name := range h.srv.builtinWorkbenchToolNames(child) {
			if name == "push-branch" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("push-branch missing from builtinWorkbenchToolNames(child=%v)", child)
		}
	}
}

func TestGitPanelPushBranchRefusesDirtyEmptyAndUnavailableCred(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")
	if err := os.WriteFile(filepath.Join(wt, "dirty.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/push-branch", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "uncommitted") {
		t.Fatalf("dirty: status = %d body = %v", code, res)
	}

	if err := os.Remove(filepath.Join(wt, "dirty.txt")); err != nil {
		t.Fatal(err)
	}
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/push-branch", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "no commits") {
		t.Fatalf("nothing ahead: status = %d body = %v", code, res)
	}

	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	openPRRemote(t, repo)
	h.srv.forge = &fakeForge{err: errors.New("gitea credential store unavailable")}
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/push-branch", nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable cred: status = %d body = %v, want 503", code, res)
	}
	msg := str(res, "error")
	if !strings.Contains(msg, scmspkg.EnvGiteaToken) || !strings.Contains(msg, envKeyringKey) {
		t.Fatalf("error = %q, want both %s and %s guidance", msg, scmspkg.EnvGiteaToken, envKeyringKey)
	}
}

func TestOpenPullRequestUsesOriginBaseWhenLocalBaseIsStale(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	baseBranch := str(th, "base_branch")
	id := str(th, "id")

	bare, _ := openPRRemote(t, repo)
	// Push initial baseBranch to bare remote, then advance bare remote by 3 commits
	// from another clone — leaving local <baseBranch> 3 commits stale behind origin/<baseBranch>.
	gitRun(t, repo, "push", bare, baseBranch+":"+baseBranch)
	other := t.TempDir()
	gitRun(t, other, "clone", bare, ".")
	gitRun(t, other, "checkout", baseBranch)
	commitFile(t, other, "m1.txt", "1\n", "already merged commit 1")
	commitFile(t, other, "m2.txt", "2\n", "already merged commit 2")
	commitFile(t, other, "m3.txt", "3\n", "already merged commit 3")
	gitRun(t, other, "push", "origin", baseBranch)

	// Fetch remote tip into refs/remotes/origin/<baseBranch> without touching local <baseBranch>.
	gitRun(t, repo, "fetch", bare, "refs/heads/"+baseBranch+":refs/remotes/origin/"+baseBranch)

	// Cut the thread branch directly from origin/<baseBranch> (0 commits ahead of origin, 3 ahead of stale local main).
	gitRun(t, wt, "reset", "--hard", "refs/remotes/origin/"+baseBranch)

	f := &fakeForge{cred: true}
	h.srv.forge = f

	// 1. With 0 commits ahead of origin/<base>, open-pull-request must refuse even though local <base> is 3 commits behind.
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "no commits") {
		t.Fatalf("0 ahead of origin/<base>: status=%d body=%v, want 409 no commits", code, res)
	}

	// 2. Add 1 real PR commit on top of origin/<base>.
	commitFile(t, wt, "runbook.md", "fix\n", "Fix runbook typo")

	// 3. Diff endpoint must report ahead_commits=1 (not 4).
	dCode, dRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff", nil)
	if dCode != http.StatusOK {
		t.Fatalf("GET /diff status=%d body=%v", dCode, dRes)
	}
	if gotAhead, _ := dRes["ahead_commits"].(float64); int(gotAhead) != 1 {
		t.Fatalf("ahead_commits = %v, want 1 (stale local base leaked?)", dRes["ahead_commits"])
	}

	// 4. open-pull-request must only include the 1 new commit in title and body — never the 3 stale commits.
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", nil)
	if code != http.StatusOK {
		t.Fatalf("open-pull-request status=%d body=%v", code, res)
	}
	if len(f.created) != 1 {
		t.Fatalf("created=%+v, want 1", f.created)
	}
	if f.created[0].Title != "Fix runbook typo" {
		t.Fatalf("PR title = %q, want %q", f.created[0].Title, "Fix runbook typo")
	}
	if f.created[0].Body != "Fix runbook typo" {
		t.Fatalf("PR body = %q, want only %q (stale commits leaked!)", f.created[0].Body, "Fix runbook typo")
	}
}

func TestOpenPullRequestCustomTitleAndBodyAndSchema(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")
	commitFile(t, wt, "doc.md", "v1\n", "raw commit subject")
	openPRRemote(t, repo)

	// 1. Tool call with custom title + body.
	f := &fakeForge{cred: true}
	h.srv.forge = f
	res := (&openPullRequestTool{server: h.srv, threadID: id}).Execute(map[string]any{
		"title": "docs: clean PR title\nwith newline",
		"body":  "## Summary\n\nClean agent-authored description.",
	})
	if res.Error != "" {
		t.Fatalf("tool error: %s", res.Error)
	}
	if len(f.created) != 1 {
		t.Fatalf("created=%+v, want 1", f.created)
	}
	if f.created[0].Title != "docs: clean PR title with newline" {
		t.Fatalf("title = %q", f.created[0].Title)
	}
	if f.created[0].Body != "## Summary\n\nClean agent-authored description." {
		t.Fatalf("body = %q", f.created[0].Body)
	}

	// 2. Tool call with body only -> title falls back to commit subject.
	f2 := &fakeForge{cred: true}
	h.srv.forge = f2
	res = (&openPullRequestTool{server: h.srv, threadID: id}).Execute(map[string]any{
		"body": "Only custom body",
	})
	if res.Error != "" {
		t.Fatalf("tool error (body only): %s", res.Error)
	}
	if len(f2.created) != 1 || f2.created[0].Title != "raw commit subject" || f2.created[0].Body != "Only custom body" {
		t.Fatalf("body-only created = %+v", f2.created)
	}

	// 3. REST endpoint accepts optional JSON {title, body}.
	f3 := &fakeForge{cred: true}
	h.srv.forge = f3
	code, resp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+id+"/git/open-pull-request", map[string]any{
		"title": "REST custom title",
		"body":  "REST custom body",
	})
	if code != http.StatusOK {
		t.Fatalf("REST status=%d body=%v", code, resp)
	}
	if len(f3.created) != 1 || f3.created[0].Title != "REST custom title" || f3.created[0].Body != "REST custom body" {
		t.Fatalf("REST created = %+v", f3.created)
	}

	// 4. Schema exposure: both mcpToolSchemas and toolDefsFor advertise title, body, repo
	// as optional properties without making any of them required.
	reg := toolpkg.NewRegistry()
	reg.Register(&openPullRequestTool{server: h.srv, threadID: id})

	schemas := mcpToolSchemas(reg)
	if len(schemas) != 1 {
		t.Fatalf("mcpToolSchemas len=%d, want 1", len(schemas))
	}
	inputSchema := schemas[0]["inputSchema"].(map[string]any)
	props := inputSchema["properties"].(map[string]any)
	for _, k := range []string{"title", "body", "repo"} {
		if _, ok := props[k]; !ok {
			t.Fatalf("mcpToolSchemas missing optional property %q: %+v", k, props)
		}
	}
	if _, hasReq := inputSchema["required"]; hasReq {
		t.Fatalf("mcpToolSchemas open-pull-request should have no required fields, got %v", inputSchema["required"])
	}

	defs := toolDefsFor(reg)
	if len(defs) != 1 {
		t.Fatalf("toolDefsFor len=%d, want 1", len(defs))
	}
	for _, k := range []string{"title", "body", "repo"} {
		if _, ok := defs[0].Function.Parameters.Properties[k]; !ok {
			t.Fatalf("toolDefsFor missing optional property %q", k)
		}
	}
	if len(defs[0].Function.Parameters.Required) != 0 {
		t.Fatalf("toolDefsFor open-pull-request required=%v, want empty", defs[0].Function.Parameters.Required)
	}
}

// A panel write is detached from its request: a client that has already
// gone away (its context cancelled) still gets a whole merge, not a git
// killed between steps with the restore checkout cancelled alongside it.
func TestGitPanelMergeToBaseSurvivesClientDisconnect(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "work.txt", "the thread's work\n", "thread work")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client is gone before the handler runs
	req := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil).WithContext(ctx)
	req.SetPathValue("id", str(th, "id"))
	rec := httptest.NewRecorder()
	h.srv.handleMergeToBase(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "work.txt")); err != nil {
		t.Fatalf("the merge did not land in the primary tree: %v", err)
	}
	if mergeInProgress(context.Background(), repo) {
		t.Fatal("the primary tree was left mid-merge")
	}
}
