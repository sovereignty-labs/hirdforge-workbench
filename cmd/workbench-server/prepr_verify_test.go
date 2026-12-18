package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// execCommand runs git in dir and returns its combined output plus the error
// (unlike gitOut, a non-zero exit is not fatal — used to probe detached HEAD).
func execCommand(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// H1-C: .workbench/verify.yaml pre-PR verification hook.

func writeVerifyYAML(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".workbench"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".workbench", "verify.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPrePRVerifyMissingFilePasses(t *testing.T) {
	dir := t.TempDir()
	if err := runPrePRVerify(context.Background(), dir); err != nil {
		t.Fatalf("missing verify.yaml: err = %v, want nil", err)
	}
}

func TestPrePRVerifyPassingMultiStep(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "steps.txt")
	writeVerifyYAML(t, dir, `steps:
  - name: first
    cmd: echo one >> "`+marker+`"
    timeout_sec: 30
  - name: second
    cmd: echo two >> "`+marker+`"
`)
	if err := runPrePRVerify(context.Background(), dir); err != nil {
		t.Fatalf("passing steps: err = %v, want nil", err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("step marker missing: %v", err)
	}
	if !strings.Contains(string(raw), "one") || !strings.Contains(string(raw), "two") {
		t.Fatalf("steps did not run in order: %q", raw)
	}
}

func TestPrePRVerifyFailingStepBlocks(t *testing.T) {
	dir := t.TempDir()
	writeVerifyYAML(t, dir, "steps:\n  - name: typecheck\n    cmd: echo TS2304-cannot-find-name >&2; exit 2\n")
	err := runPrePRVerify(context.Background(), dir)
	if err == nil {
		t.Fatal("failing step: err = nil, want a blocking error")
	}
	var conflict errConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("failing step error type = %T, want errConflict", err)
	}
	msg := err.Error()
	for _, want := range []string{"typecheck", "exit code 2", "TS2304"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func TestPrePRVerifyTimeoutBlocks(t *testing.T) {
	dir := t.TempDir()
	writeVerifyYAML(t, dir, `steps:
  - name: hang
    cmd: sleep 30
    timeout_sec: 1
`)
	err := runPrePRVerify(context.Background(), dir)
	if err == nil {
		t.Fatal("timed-out step: err = nil, want a blocking error")
	}
	var conflict errConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("timeout error type = %T, want errConflict", err)
	}
	msg := err.Error()
	for _, want := range []string{"hang", "timed out"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func TestPrePRVerifyMalformedYAMLErrors(t *testing.T) {
	dir := t.TempDir()
	writeVerifyYAML(t, dir, "steps: [this is not: valid yaml: {{{")
	err := runPrePRVerify(context.Background(), dir)
	if err == nil {
		t.Fatal("malformed YAML: err = nil, want an error")
	}
	if !strings.Contains(err.Error(), "verify.yaml") {
		t.Errorf("error %q does not name verify.yaml", err.Error())
	}
}

func TestPrePRVerifyEmptyCmdRejected(t *testing.T) {
	dir := t.TempDir()
	writeVerifyYAML(t, dir, `steps:
  - name: noop
    cmd: "   "
`)
	err := runPrePRVerify(context.Background(), dir)
	if err == nil {
		t.Fatal("empty cmd: err = nil, want an error")
	}
	var invalid errInvalid
	if !errors.As(err, &invalid) {
		t.Fatalf("empty cmd error type = %T, want errInvalid", err)
	}
	if !strings.Contains(err.Error(), "noop") {
		t.Errorf("error %q does not name the step", err.Error())
	}
}

func TestPrePRVerifyChildEnvFiltered(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_TLS_CA", "/secret/path")
	t.Setenv("HIRDFORGE_WORKBENCH_TOKEN", "supersecret")
	env := cleanPrePRVerifyEnv()
	for _, kv := range env {
		name, val, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(name), "HIRDFORGE_WORKBENCH_TLS_") {
			t.Errorf("TLS env var leaked into child env: %s", name)
		}
		if name == "HIRDFORGE_WORKBENCH_TOKEN" && val == "supersecret" {
			t.Errorf("server secret leaked into child env")
		}
	}
}

// --- wiring: open-pull-request runs the hook before pushing -------------------

func TestOpenPullRequestRunsVerifyHook(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "feature.txt", "work\n", "Add feature")
	// The hook file is intentionally untracked: the worktree stays clean for
	// the dirty-tree guard while still carrying the verification config.
	writeVerifyYAML(t, wt, "steps:\n  - name: failme\n    cmd: echo verification-failed >&2; exit 1\n")
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/open-pull-request", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%+v)", code, res)
	}
	if !strings.Contains(str(res, "error"), "failme") {
		t.Errorf("error = %q, want the failing step name", str(res, "error"))
	}
}

func TestOpenPullRequestPassesWithVerifyHook(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "feature.txt", "work\n", "Add feature")
	writeVerifyYAML(t, wt, "steps:\n  - name: ok\n    cmd: true\n")
	// No forge credential in the test server: the push would be refused with
	// "no forge credential" — but the verify hook must run BEFORE that and
	// pass, so the refusal is the credential one, not the verification one.
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/open-pull-request", nil)
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 credential refusal (body=%+v)", code, res)
	}
	if strings.Contains(str(res, "error"), "verification") {
		t.Errorf("passing hook blocked the PR: %q", str(res, "error"))
	}
}

// --- review workspace strategy (H1-C) -----------------------------------------

func TestNormalizeWorkspaceStrategyReview(t *testing.T) {
	out, err := normalizeWorkspaceStrategy(&WorkspaceStrategy{Type: "review", PRNumber: 42})
	if err != nil {
		t.Fatalf("normalize review: %v", err)
	}
	if out.Type != "review" || out.PRNumber != 42 {
		t.Fatalf("out = %+v, want review/42", out)
	}
	out, err = normalizeWorkspaceStrategy(&WorkspaceStrategy{Type: "review", BaseRef: "main"})
	if err != nil || out.Type != "review" || out.PRNumber != 0 {
		t.Fatalf("review without pr_number = %+v, %v", out, err)
	}
	if _, err := normalizeWorkspaceStrategy(&WorkspaceStrategy{Type: "review", PRNumber: -1}); err == nil {
		t.Fatal("negative pr_number accepted, want error")
	}
	if _, err := normalizeWorkspaceStrategy(&WorkspaceStrategy{Type: "bogus"}); err == nil {
		t.Fatal("bogus type accepted, want error")
	}
	// The existing strategies still normalize.
	for _, typ := range []string{storepkg.WorkspaceStrategyWorktree, storepkg.WorkspaceStrategyExistingWorktree, storepkg.WorkspaceStrategyRoot} {
		if _, err := normalizeWorkspaceStrategy(&WorkspaceStrategy{Type: typ}); err != nil {
			t.Errorf("normalize %q: %v", typ, err)
		}
	}
}

func TestReviewWorkspaceDetachedWorktree(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	// A distinct commit to review.
	gitRun(t, repo, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "feature.txt")
	gitRun(t, repo, "commit", "-m", "feature commit")
	featureSHA := strings.TrimSpace(gitOut(t, repo, "rev-parse", "HEAD"))
	gitRun(t, repo, "checkout", "-")

	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "Reviewer",
		"workspace_strategy": map[string]any{
			"type":     "review",
			"base_ref": "feature",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("review create: status = %d, body = %+v", code, th)
	}
	if str(th, "workspace_strategy") != "review" || str(th, "workspace_ownership") != "review" {
		t.Fatalf("workspace = %q/%q, want review/review", str(th, "workspace_strategy"), str(th, "workspace_ownership"))
	}
	wt := str(th, "worktree_path")
	head := strings.TrimSpace(gitOut(t, wt, "rev-parse", "HEAD"))
	if head != featureSHA {
		t.Fatalf("review worktree HEAD = %s, want feature SHA %s", head, featureSHA)
	}
	// Detached: no local branch was created for the review thread.
	if out, err := execCommand(t, wt, "symbolic-ref", "-q", "--short", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
		t.Errorf("review worktree is on branch %q, want detached", strings.TrimSpace(out))
	}
	if _, err := os.Stat(filepath.Join(wt, "feature.txt")); err != nil {
		t.Errorf("feature.txt missing from review worktree: %v", err)
	}
}

func TestReviewWorkspacePushRefused(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title":              "Reviewer",
		"workspace_strategy": map[string]any{"type": "review"},
	})
	if code != http.StatusCreated {
		t.Fatalf("review create: status = %d, body = %+v", code, th)
	}
	threadID := str(th, "id")

	// push-branch via the agent tool refuses cleanly.
	pushTool := &pushBranchTool{server: ts.srv, threadID: threadID}
	res := pushTool.Execute(map[string]interface{}{})
	if res.Error == "" || !strings.Contains(res.Error, "review workspaces are read-only") {
		t.Fatalf("push-branch error = %q, want the read-only refusal", res.Error)
	}
	// open-pull-request via the agent tool refuses cleanly.
	prTool := &openPullRequestTool{server: ts.srv, threadID: threadID}
	res = prTool.Execute(map[string]interface{}{})
	if res.Error == "" || !strings.Contains(res.Error, "review workspaces are read-only") {
		t.Fatalf("open-pull-request error = %q, want the read-only refusal", res.Error)
	}
	// The operator panel path refuses too.
	code, panelRes := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+threadID+"/git/push-branch", nil)
	if code != http.StatusConflict || !strings.Contains(str(panelRes, "error"), "read-only") {
		t.Fatalf("panel push-branch: status = %d, body = %+v", code, panelRes)
	}
	code, panelRes = ts.reqJSON(http.MethodPost, "/api/v1/threads/"+threadID+"/git/open-pull-request", nil)
	if code != http.StatusConflict || !strings.Contains(str(panelRes, "error"), "read-only") {
		t.Fatalf("panel open-pull-request: status = %d, body = %+v", code, panelRes)
	}
}

func TestReviewWorkspacePRHeadCheckout(t *testing.T) {
	// Simulate a forge pull ref: origin has refs/pull/7/head pointing at a
	// commit the review worktree must land on.
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	origin := t.TempDir()
	gitRun(t, origin, "init", "--bare")
	gitRun(t, repo, "remote", "add", "origin", origin)
	defaultBranch := strings.TrimSpace(gitOut(t, repo, "symbolic-ref", "--short", "HEAD"))
	gitRun(t, repo, "push", "origin", defaultBranch)

	// A "PR" commit in a side clone, pushed to refs/pull/7/head.
	clone := filepath.Join(t.TempDir(), "clone")
	gitRun(t, filepath.Dir(clone), "clone", origin, clone)
	gitRun(t, clone, "config", "user.email", "pr@test.local")
	gitRun(t, clone, "config", "user.name", "PR")
	if err := os.WriteFile(filepath.Join(clone, "pr.txt"), []byte("pr head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, clone, "add", "pr.txt")
	gitRun(t, clone, "commit", "-m", "PR head commit")
	prSHA := strings.TrimSpace(gitOut(t, clone, "rev-parse", "HEAD"))
	gitRun(t, clone, "push", "origin", "HEAD:refs/pull/7/head")

	proj := ts.openProject(repo, nil)
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title": "PR Reviewer",
		"workspace_strategy": map[string]any{
			"type":      "review",
			"prNumber":  7,
			"pr_number": 7,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("review create: status = %d, body = %+v", code, th)
	}
	wt := str(th, "worktree_path")
	head := strings.TrimSpace(gitOut(t, wt, "rev-parse", "HEAD"))
	if head != prSHA {
		t.Fatalf("review worktree HEAD = %s, want PR head %s", head, prSHA)
	}
	if _, err := os.Stat(filepath.Join(wt, "pr.txt")); err != nil {
		t.Errorf("pr.txt missing: %v", err)
	}
	if str(th, "branch") != "pull/7" {
		t.Errorf("branch label = %q, want pull/7", str(th, "branch"))
	}
}

func TestParseWorkspaceStrategyArgPRNumber(t *testing.T) {
	ws, err := parseWorkspaceStrategyArg(map[string]any{"type": "review", "prNumber": 9})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ws == nil || ws.Type != "review" || ws.PRNumber != 9 {
		t.Fatalf("ws = %+v, want review/9", ws)
	}
	ws, err = parseWorkspaceStrategyArg(`{"type":"review","pr_number":3}`)
	if err != nil {
		t.Fatalf("parse snake: %v", err)
	}
	if ws == nil || ws.PRNumber != 3 {
		t.Fatalf("ws = %+v, want pr_number 3", ws)
	}
	if _, err := parseWorkspaceStrategyArg(map[string]any{"type": "review", "prNumber": "abc"}); err == nil {
		t.Fatal("non-integer prNumber accepted, want error")
	}
}
