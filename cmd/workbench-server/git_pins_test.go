package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// hostileRepo is a repo whose config makes git run a program on checkout
// (core.hooksPath post-checkout) and on status (core.fsmonitor). Each
// program touches its own marker file. Any project repo is agent-writable,
// so this is the config the server must assume.
func hostileRepo(t *testing.T) (repo, hookMarker, fsmonMarker string) {
	t.Helper()
	repo = t.TempDir()
	gitRun(t, repo, "init")
	gitRun(t, repo, "config", "user.email", "t@example.com")
	gitRun(t, repo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "a.txt")
	gitRun(t, repo, "commit", "-m", "init")

	scripts := t.TempDir()
	hookMarker = filepath.Join(scripts, "hook-ran")
	fsmonMarker = filepath.Join(scripts, "fsmonitor-ran")
	hooks := filepath.Join(scripts, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\ntouch "+hookMarker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fsmon := filepath.Join(scripts, "fsmon.sh")
	if err := os.WriteFile(fsmon, []byte("#!/bin/sh\ntouch "+fsmonMarker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "config", "core.hooksPath", hooks)
	gitRun(t, repo, "config", "core.fsmonitor", fsmon)
	return repo, hookMarker, fsmonMarker
}

func assertNotRun(t *testing.T, what, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("%s: the repo-config program ran (%s exists)", what, marker)
	}
}

// The markers are only meaningful if the hostile config really does fire
// under an unpinned git: prove the fixture before trusting its silence.
func TestHostileRepoFixtureFiresUnpinned(t *testing.T) {
	repo, hookMarker, fsmonMarker := hostileRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", wt, "-b", "probe").CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v: %s", err, out)
	}
	if _, err := os.Stat(hookMarker); err != nil {
		t.Skip("this git does not run a hooksPath post-checkout hook on worktree add; the pinned assertions below would be vacuous")
	}
	if out, err := exec.Command("git", "-C", repo, "status", "--porcelain").CombinedOutput(); err != nil {
		t.Fatalf("status: %v: %s", err, out)
	}
	if _, err := os.Stat(fsmonMarker); err != nil {
		t.Skip("this git does not run core.fsmonitor on status; the pinned assertions below would be vacuous")
	}
}

// Every server-side git helper pins program-executing config off, so cutting
// a thread worktree or inspecting a repo never runs a program the repo
// config names (D55 item 8: "the git paths run under the pins").
func TestServerGitHelpersNeverRunRepoConfigPrograms(t *testing.T) {
	repo, hookMarker, fsmonMarker := hostileRepo(t)
	ctx := context.Background()

	wt := filepath.Join(t.TempDir(), "wt")
	if err := runGit(ctx, repo, "worktree", "add", wt, "-b", "wb/pinned", "HEAD"); err != nil {
		t.Fatalf("runGit worktree add: %v", err)
	}
	assertNotRun(t, "runGit worktree add", hookMarker)

	if _, err := runGitOutput(ctx, repo, "status", "--porcelain"); err != nil {
		t.Fatalf("runGitOutput status: %v", err)
	}
	assertNotRun(t, "runGitOutput status", fsmonMarker)

	if _, err := runGitCapture(ctx, repo, "status", "--porcelain"); err != nil {
		t.Fatalf("runGitCapture status: %v", err)
	}
	assertNotRun(t, "runGitCapture status", fsmonMarker)

	if ok, err := isGitRepo(repo); err != nil || !ok {
		t.Fatalf("isGitRepo = %v, %v", ok, err)
	}
	_ = isPathDirtyInGit(ctx, wt, "a.txt")
	assertNotRun(t, "isPathDirtyInGit", fsmonMarker)
	assertNotRun(t, "after all helpers", hookMarker)
}
