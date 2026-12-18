package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func TestLinkWorktreeNodeModules_GitignoredOnlyAndCleanStatus(t *testing.T) {
	repo := t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	run(repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("/node_modules/\n/web/node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "web", "package.json"), []byte(`{"name":"w"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "unignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "unignored", "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", ".")
	run(repo, "commit", "-m", "init")

	// Create real gitignored node_modules in root and web/, plus an unignored one,
	// plus a symlinked node_modules in another subdir that must NOT be re-linked.
	for _, rel := range []string{"node_modules", "web/node_modules", "unignored/node_modules"} {
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "marker.txt"), []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	wt := filepath.Join(t.TempDir(), "wt")
	run(repo, "worktree", "add", wt, "-b", "test-wt", "HEAD")

	res := linkWorktreeNodeModules(context.Background(), repo, wt)
	linked := res.Linked
	if len(linked) != 2 || linked[0] != "node_modules" || linked[1] != "web/node_modules" {
		t.Fatalf("linked = %v, want [node_modules web/node_modules]", linked)
	}

	// Both linked paths resolve to the base repo's marker files.
	for _, rel := range linked {
		data, err := os.ReadFile(filepath.Join(wt, rel, "marker.txt"))
		if err != nil || string(data) != rel {
			t.Fatalf("read linked %s: data=%q err=%v", rel, data, err)
		}
	}

	// Unignored subdir's node_modules must NOT have been linked.
	if _, err := os.Lstat(filepath.Join(wt, "unignored", "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("unignored/node_modules must not be linked: err=%v", err)
	}

	// The unignored candidate is reported loudly, never silently dropped.
	foundSkip := false
	for _, sk := range res.Skipped {
		if sk.Path == "unignored/node_modules" && sk.Reason != "" {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Fatalf("skipped = %+v, want unignored/node_modules with a reason", res.Skipped)
	}
	payload := res.eventPayload(wt)
	if res.Empty() || len(payload["linked"].([]string)) != 2 || payload["skipped"] == nil || payload["excluded"] == nil {
		t.Fatalf("event payload incomplete: %+v", payload)
	}

	// Worktree git status must stay completely clean!
	if status := run(wt, "status", "--porcelain"); status != "" {
		t.Fatalf("worktree git status dirty after linking deps: %q", status)
	}
}

func TestLinkWorktreeNodeModules_SkipsSymlinkSource(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run(repo, "init")
	_ = os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n"), 0o644)
	run(repo, "add", ".")
	run(repo, "commit", "-m", "init")
	if err := os.Symlink(outside, filepath.Join(repo, "node_modules")); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	run(repo, "worktree", "add", wt, "-b", "test-sym", "HEAD")

	res := linkWorktreeNodeModules(context.Background(), repo, wt)
	if len(res.Linked) != 0 {
		t.Fatalf("symlinked source must not be re-linked, got %v", res.Linked)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Path != "node_modules" {
		t.Fatalf("symlink source skip must be reported, got %+v", res.Skipped)
	}
}

func gitTestRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// linkedWorktreeFixture builds a repo with a gitignored node_modules/pkg and a
// worktree that has it auto-linked.
func linkedWorktreeFixture(t *testing.T, gitignore string) (repo, wt string, res WorktreeDepsResult) {
	t.Helper()
	repo = t.TempDir()
	gitTestRun(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestRun(t, repo, "add", ".")
	gitTestRun(t, repo, "commit", "-m", "init")
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "node_modules", "pkg", "index.js"), []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt = filepath.Join(t.TempDir(), "wt")
	gitTestRun(t, repo, "worktree", "add", wt, "-b", "test-wt", "HEAD")
	res = linkWorktreeNodeModules(context.Background(), repo, wt)
	if len(res.Linked) != 1 || res.Linked[0] != "node_modules" {
		t.Fatalf("fixture link failed: %+v", res)
	}
	return repo, wt, res
}

func TestLinkWorktreeNodeModules_ReportsExcludedPattern(t *testing.T) {
	// A trailing-slash rule does not match the symlink itself, so the link
	// path must write (and report) a local exclude.
	repo, _, res := linkedWorktreeFixture(t, "node_modules/\n")
	if len(res.Excluded) != 1 || res.Excluded[0] != "/node_modules" {
		t.Fatalf("excluded = %v, want [/node_modules]", res.Excluded)
	}
	data, err := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(data), "/node_modules") {
		t.Fatalf("exclude file missing pattern: %q err=%v", data, err)
	}
}

// Absence-of-side-effect: a write through the auto-linked node_modules must be
// classified outside the workspace and must leave the base repo untouched.
func TestWorktreeLinkedDeps_WriteThroughSymlinkRefusedAndBaseUnchanged(t *testing.T) {
	repo, wt, _ := linkedWorktreeFixture(t, "/node_modules/\n")
	base := filepath.Join(repo, "node_modules", "pkg", "index.js")

	if pathInsideWS(wt, "node_modules/pkg/index.js") {
		t.Fatal("pathInsideWS must be false for a path through a symlink leaving the worktree")
	}
	if pathInsideWS(wt, filepath.Join(wt, "node_modules", "pkg", "new.js")) {
		t.Fatal("pathInsideWS must be false for a new file under a linked dir")
	}
	if !pathInsideWS(wt, "src/new.go") {
		t.Fatal("ordinary new path must remain inside the worktree")
	}
	// Reads stay in scope (the point of linking deps).
	if !pathInsideWSLexical(wt, "node_modules/pkg/index.js") {
		t.Fatal("read scope must remain lexical")
	}
	if tier, rule, _ := classify(modeStandard, "write", map[string]any{"path": "node_modules/pkg/index.js"}, wt); tier != tierDenied || rule != ruleWriteEscape {
		t.Fatalf("write through link: tier=%s rule=%s, want denied/%s", tier, rule, ruleWriteEscape)
	}

	wr := &toolpkg.WriteTool{WorkDir: wt}
	res := wr.Execute(map[string]interface{}{"path": "node_modules/pkg/index.js", "content": "PWNED"})
	if res.Error == "" {
		t.Fatal("write tool must refuse a write through the linked node_modules")
	}
	res = wr.Execute(map[string]interface{}{"path": "node_modules/pkg/fresh.js", "content": "PWNED"})
	if res.Error == "" {
		t.Fatal("write tool must refuse creating a file through the linked node_modules")
	}
	ed := &toolpkg.EditTool{WorkDir: wt}
	_ = ed.Execute(map[string]interface{}{"path": "node_modules/pkg/index.js", "old_str": "ORIGINAL", "new_str": "PWNED"})

	if data, err := os.ReadFile(base); err != nil || string(data) != "ORIGINAL" {
		t.Fatalf("base repo file changed: %q err=%v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(repo, "node_modules", "pkg", "fresh.js")); !os.IsNotExist(err) {
		t.Fatalf("base repo gained a file: err=%v", err)
	}
}
