package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// [P9.2] GitPanel security parity (Opus P1-4 follow-up): the Phase 8 apply-path
// hardening applies to the panel's own git writes. The worktree and its
// .git/config are agent-writable, so a repo config that declares filter/merge
// drivers or includes must refuse the action loudly (409 + git.action_refused,
// git never run), program-executing config is pinned off, the environment is
// the allowlisted one, and status.showUntrackedFiles=no cannot hide untracked
// files from the dirty-tree guard.

// refusedEvents returns the payloads of every git.action_refused event.
func refusedEvents(srv *Server) []map[string]any {
	var out []map[string]any
	for _, e := range srv.store.ListEvents() {
		if e.Kind != "git.action_refused" {
			continue
		}
		m := map[string]any{}
		_ = json.Unmarshal(e.Payload, &m)
		out = append(out, m)
	}
	return out
}

// hostileConfigs: how each hostile repo config is planted. plant runs LAST in a
// test (an include.path to a malformed file would break the test's own later
// git calls); it returns the key the refusal must name and a marker path that
// must never appear (the program the config would run).
type hostileConfig struct {
	name  string
	key   string
	plant func(t *testing.T, repo, marker string)
}

func hostileConfigs() []hostileConfig {
	return []hostileConfig{
		{"filter-smudge", "filter.evil.smudge", func(t *testing.T, repo, marker string) {
			gitRun(t, repo, "config", "filter.evil.smudge", "touch "+marker)
		}},
		{"merge-driver", "merge.evil.driver", func(t *testing.T, repo, marker string) {
			gitRun(t, repo, "config", "merge.evil.driver", "touch "+marker+"; false")
		}},
		{"include-path", "include.path", func(t *testing.T, repo, marker string) {
			bad := filepath.Join(t.TempDir(), "malformed.cfg")
			if err := os.WriteFile(bad, []byte("[[[ not a git config\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitRun(t, repo, "config", "include.path", bad)
		}},
	}
}

func TestGitPanelRefusesHostileRepoConfig(t *testing.T) {
	for _, action := range []string{"update-from-base", "merge-to-base", "commit"} {
		for _, hc := range hostileConfigs() {
			t.Run(action+"/"+hc.name, func(t *testing.T) {
				h, th, repo := gitpanelFixture(t)
				wt := str(th, "worktree_path")
				var body any
				switch action {
				case "update-from-base":
					commitFile(t, repo, "b.txt", "base work\n", "base advances")
				case "merge-to-base":
					commitFile(t, wt, "t.txt", "thread work\n", "thread commits")
				case "commit":
					if err := os.WriteFile(filepath.Join(wt, "dirty.txt"), []byte("x\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					body = map[string]any{"message": "try"}
				}
				baseHead := ""
				if hc.name != "include-path" {
					baseHead = gitOut(t, repo, "rev-parse", "HEAD")
				}
				marker := filepath.Join(t.TempDir(), "ran")
				hc.plant(t, repo, marker)

				code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/"+action, body)
				if code != http.StatusConflict {
					t.Fatalf("status = %d, want 409 (%v)", code, res)
				}
				if msg := str(res, "error"); !strings.Contains(msg, hc.key) {
					t.Errorf("409 message %q must name %q", msg, hc.key)
				}
				evs := refusedEvents(h.srv)
				if len(evs) != 1 || evs[0]["action"] != action {
					t.Fatalf("git.action_refused events = %v, want exactly one for %s", evs, action)
				}
				if keys, _ := evs[0]["keys"].([]any); !eventHasKey(keys, hc.key) {
					t.Errorf("event keys = %v, want to include %q", evs[0]["keys"], hc.key)
				}
				// Absence of side effects: the configured program never ran, and
				// no action event claims success.
				if _, err := os.Stat(marker); err == nil {
					t.Error("the hostile config's program ran (marker exists)")
				}
				for _, k := range []string{"git.update_from_base", "git.merge_to_base", "git.commit"} {
					if hasEventKind(h.srv, k) {
						t.Errorf("event %s recorded for a refused action", k)
					}
				}
				if baseHead != "" {
					if got := gitOut(t, repo, "rev-parse", "HEAD"); got != baseHead {
						t.Errorf("primary HEAD moved %s -> %s on a refused action", baseHead, got)
					}
				}
			})
		}
	}
}

func eventHasKey(vals []any, want string) bool {
	for _, v := range vals {
		if s, _ := v.(string); s == want {
			return true
		}
	}
	return false
}

// status.showUntrackedFiles=no in the (agent-writable) repo config must not
// hide an untracked file from merge-to-base's dirty primary-tree guard.
func TestGitPanelMergeToBaseDirtyGuardIgnoresShowUntrackedFilesNo(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "t.txt", "thread work\n", "thread commits")
	gitRun(t, repo, "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(repo, "operator-scratch.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Premise: plain git status is blind to the file under that config.
	if out := gitOut(t, repo, "status", "--porcelain"); out != "" {
		t.Fatalf("premise broken: plain status = %q, want empty under showUntrackedFiles=no", out)
	}
	baseHead := gitOut(t, repo, "rev-parse", "HEAD")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 dirty-tree refusal (%v)", code, res)
	}
	if !strings.Contains(str(res, "error"), "uncommitted changes") {
		t.Errorf("error = %q, want the dirty-tree refusal", str(res, "error"))
	}
	if got := gitOut(t, repo, "rev-parse", "HEAD"); got != baseHead {
		t.Errorf("primary HEAD moved %s -> %s despite the dirty guard", baseHead, got)
	}
	if _, err := os.Stat(filepath.Join(repo, "t.txt")); err == nil {
		t.Error("thread work landed in a dirty primary tree")
	}
	dirty, err := treeIsDirty(context.Background(), repo)
	if err != nil || !dirty {
		t.Errorf("treeIsDirty = %v, %v; want true under showUntrackedFiles=no", dirty, err)
	}
}

// The operator's repo identity still wins; a bare repo falls back to the
// workbench identity (global config is pinned off — repo config only).
func TestGitPanelCommitIdentity(t *testing.T) {
	t.Run("repo identity kept", func(t *testing.T) {
		h, th, repo := gitpanelFixture(t)
		wt := str(th, "worktree_path")
		gitRun(t, repo, "config", "user.name", "Repo Operator")
		gitRun(t, repo, "config", "user.email", "op@example.test")
		if err := os.WriteFile(filepath.Join(wt, "n.txt"), []byte("n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/commit", map[string]any{"message": "with identity"})
		if code != http.StatusOK {
			t.Fatalf("status = %d (%v)", code, res)
		}
		if got := gitOut(t, wt, "log", "-1", "--format=%an <%ae>"); got != "Repo Operator <op@example.test>" {
			t.Errorf("author = %q, want the repo identity", got)
		}
	})
	t.Run("bare repo falls back", func(t *testing.T) {
		h, th, repo := gitpanelFixture(t)
		wt := str(th, "worktree_path")
		// newCommittedRepo sets no repo identity; unset defensively (exit 5
		// when absent is fine).
		for _, k := range []string{"user.name", "user.email"} {
			_ = exec.Command("git", "-C", repo, "config", "--unset", k).Run()
		}
		if err := os.WriteFile(filepath.Join(wt, "n.txt"), []byte("n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/commit", map[string]any{"message": "no identity"})
		if code != http.StatusOK {
			t.Fatalf("status = %d (%v)", code, res)
		}
		if got := gitOut(t, wt, "log", "-1", "--format=%an <%ae>"); got != "Hirdforge Workbench <workbench@hirdforge.local>" {
			t.Errorf("author = %q, want the workbench fallback", got)
		}
	})
}

// An include.path in the repo config is never followed to resolve identity
// (the action is refused first; the resolver itself also never follows it).
func TestGitConfigValueNeverFollowsIncludes(t *testing.T) {
	repo := newCommittedRepo(t)
	inc := filepath.Join(t.TempDir(), "inc.cfg")
	if err := os.WriteFile(inc, []byte("[user]\n\tname = From Include\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "config", "include.path", inc)
	if got := gitConfigValue(context.Background(), repo, "user.name"); got != "" {
		t.Errorf("gitConfigValue followed an include: %q", got)
	}
	gitRun(t, repo, "config", "user.name", "Direct")
	if got := gitConfigValue(context.Background(), repo, "user.name"); got != "Direct" {
		t.Errorf("gitConfigValue = %q, want Direct", got)
	}
}

// Hooks in the (agent-writable) .git/hooks never run for a panel commit, and
// the server's environment never reaches git: absence-of-side-effect.
func TestGitPanelCommitRunsNoHooksAndLeaksNoEnv(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	t.Setenv("WB_SERVER_SECRET", "hunter2")
	leak := filepath.Join(t.TempDir(), "leak")
	hookDir := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\nprintf '%s' \"$WB_SERVER_SECRET\" > " + leak + "\n"
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "n.txt"), []byte("n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/commit", map[string]any{"message": "hooked"})
	if code != http.StatusOK {
		t.Fatalf("status = %d (%v)", code, res)
	}
	if _, err := os.Stat(leak); err == nil {
		t.Error("a repo hook ran during the panel commit")
	}
	for _, kv := range applyGitEnv() {
		if strings.Contains(kv, "hunter2") || strings.HasPrefix(kv, "WB_SERVER_SECRET=") {
			t.Errorf("applyGitEnv leaks %q", kv)
		}
	}
}

// A second git op on the same thread is refused while one is in flight, and
// the lock is released by every path (idempotent release).
func TestGitPanelBusyLockSerializesPanelOps(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	tid := str(th, "id")
	release, err := h.srv.acquireGitBusy(tid, "merge-to-base")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/git/update-from-base", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), "already has a git operation in progress (merge-to-base)") {
		t.Fatalf("status = %d, body = %v; want the busy 409", code, res)
	}
	release()
	release() // idempotent
	if op := h.srv.gitBusyOp(tid); op != "" {
		t.Errorf("gitBusyOp = %q after release", op)
	}
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/git/update-from-base", nil)
	if code != http.StatusOK {
		t.Fatalf("after release status = %d (%v)", code, res)
	}
	if op := h.srv.gitBusyOp(tid); op != "" {
		t.Errorf("gitBusyOp = %q after a finished panel op (lock leaked)", op)
	}
}

// [P9.8] mergeToBase's checkout/merge runs in repoRoot, which a root-strategy
// thread uses as its own worktree: a live turn there must refuse the merge
// (409) before any branch switch, and every busy mark taken is released.
func TestGitPanelMergeToBaseRefusedWhenRootThreadHasRunningTurn(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	tid := str(th, "id")
	wt := str(th, "worktree_path")
	commitFile(t, wt, "t.txt", "thread work\n", "thread commits")
	sibling, err := h.srv.store.CreateThread(Thread{
		ProjectID: str(th, "project_id"), Title: "root sibling",
		Branch: "main", BaseBranch: "main", WorktreePath: repo + "/",
	})
	if err != nil {
		t.Fatalf("create sibling: %v", err)
	}
	h.srv.hostMu.Lock()
	h.srv.runningByThread[sibling.ID] = "s_fake"
	h.srv.hostMu.Unlock()
	baseHead := gitOut(t, repo, "rev-parse", "HEAD")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/git/merge-to-base", nil)
	if code != http.StatusConflict || !strings.Contains(str(res, "error"), sibling.ID) {
		t.Fatalf("status = %d, body = %v; want 409 naming the sibling %s", code, res, sibling.ID)
	}
	if got := gitOut(t, repo, "rev-parse", "HEAD"); got != baseHead {
		t.Errorf("primary HEAD moved %s -> %s despite the refusal", baseHead, got)
	}
	if _, err := os.Stat(filepath.Join(repo, "t.txt")); err == nil {
		t.Error("thread work landed while a live turn used the primary tree")
	}
	if op := h.srv.gitBusyOp(tid); op != "" {
		t.Errorf("merging thread's busy mark leaked after the refusal: %q", op)
	}
	if op := h.srv.gitBusyOp(sibling.ID); op != "" {
		t.Errorf("sibling busy mark = %q, want none", op)
	}

	// With the sibling idle the merge goes through and takes both marks only
	// for its duration.
	h.srv.hostMu.Lock()
	delete(h.srv.runningByThread, sibling.ID)
	h.srv.hostMu.Unlock()
	code, res = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/git/merge-to-base", nil)
	if code != http.StatusOK {
		t.Fatalf("idle sibling: status = %d (%v), want 200", code, res)
	}
	if op := h.srv.gitBusyOp(sibling.ID); op != "" {
		t.Errorf("sibling busy mark leaked after a finished merge: %q", op)
	}
}

// A failed `git status` in the primary tree is a loud 500, never "clean".
func TestGitPanelMergeToBaseDirtyCheckFailureIs500(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "t.txt", "thread work\n", "thread commits")
	// A corrupt index makes `git status` fail while symbolic-ref still works.
	if err := os.WriteFile(filepath.Join(repo, ".git", "index"), []byte("not an index"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseHead := gitOut(t, repo, "rev-parse", "HEAD")

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d (%v), want 500", code, res)
	}
	if !strings.Contains(str(res, "error"), "git status") {
		t.Errorf("error = %q, want it to name the failed git status", str(res, "error"))
	}
	if got := gitOut(t, repo, "rev-parse", "HEAD"); got != baseHead {
		t.Errorf("primary HEAD moved %s -> %s after a failed dirty check", baseHead, got)
	}
	if _, err := os.Stat(filepath.Join(repo, "t.txt")); err == nil {
		t.Error("thread work landed after a failed dirty check")
	}
	if op := h.srv.gitBusyOp(str(th, "id")); op != "" {
		t.Errorf("busy mark leaked: %q", op)
	}
}

// fakeSignCommit rewrites HEAD of dir's current branch to carry a (bogus)
// gpgsig header, so `merge --verify-signatures` would invoke gpg.program.
func fakeSignCommit(t *testing.T, dir string) {
	t.Helper()
	raw, err := exec.Command("git", "-C", dir, "cat-file", "commit", "HEAD").Output()
	if err != nil {
		t.Fatalf("cat-file: %v", err)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		if strings.HasPrefix(l, "committer ") {
			b.WriteString("gpgsig -----BEGIN PGP SIGNATURE-----\n \n fakefake\n -----END PGP SIGNATURE-----\n")
		}
	}
	cmd := exec.Command("git", "-C", dir, "hash-object", "-t", "commit", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(b.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hash-object: %v", err)
	}
	gitRun(t, dir, "update-ref", "HEAD", strings.TrimSpace(string(out)))
}

// merge.verifySignatures=true + gpg.program in the (agent-writable) repo
// config must never execute the program during a panel merge. The pre-flight
// may refuse the action (409, git never run) or the merge may complete with
// verification forced off; either way the program must not run. The direct
// runGitMerge subtest bypasses the pre-flight to pin the merge's own
// --no-verify-signatures defense-in-depth.
func TestGitPanelMergeNeverRunsGpgProgram(t *testing.T) {
	setup := func(t *testing.T) (*testServer, map[string]any, string, string) {
		h, th, repo := gitpanelFixture(t)
		leak := filepath.Join(t.TempDir(), "gpg-ran")
		prog := filepath.Join(t.TempDir(), "fake-gpg.sh")
		if err := os.WriteFile(prog, []byte("#!/bin/sh\nprintf x > "+leak+"\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "config", "merge.verifySignatures", "true")
		gitRun(t, repo, "config", "gpg.program", prog)
		return h, th, repo, leak
	}
	okOrRefused := func(t *testing.T, code int, res map[string]any) {
		t.Helper()
		if code != http.StatusOK && code != http.StatusConflict {
			t.Fatalf("status = %d (%v), want 200 or a 409 refusal", code, res)
		}
	}
	t.Run("update-from-base", func(t *testing.T) {
		h, th, repo, leak := setup(t)
		commitFile(t, repo, "b.txt", "base-only\n", "base advances")
		fakeSignCommit(t, repo)
		code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/update-from-base", nil)
		okOrRefused(t, code, res)
		if _, err := os.Stat(leak); err == nil {
			t.Error("gpg.program ran during update-from-base")
		}
	})
	t.Run("merge-to-base", func(t *testing.T) {
		h, th, _, leak := setup(t)
		wt := str(th, "worktree_path")
		commitFile(t, wt, "t.txt", "thread work\n", "thread commits")
		fakeSignCommit(t, wt)
		code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/merge-to-base", nil)
		okOrRefused(t, code, res)
		if _, err := os.Stat(leak); err == nil {
			t.Error("gpg.program ran during merge-to-base")
		}
	})
	t.Run("runGitMerge-direct", func(t *testing.T) {
		_, th, repo, leak := setup(t)
		wt := str(th, "worktree_path")
		commitFile(t, repo, "b.txt", "base-only\n", "base advances")
		fakeSignCommit(t, repo)
		out, err := runGitMerge(context.Background(), wt, "merge", str(th, "base_branch"))
		if err != nil {
			t.Fatalf("runGitMerge: %v\n%s", err, out)
		}
		if _, err := os.Stat(leak); err == nil {
			t.Error("gpg.program ran inside runGitMerge")
		}
	})
}
