package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestRepoWithWorktree(t *testing.T, baseDir, name string) (repoDir, wtDir string) {
	t.Helper()
	repoDir = filepath.Join(baseDir, name+"-repo")
	wtDir = filepath.Join(baseDir, name+"-wt")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repoDir, "add", "README.md")
	run(repoDir, "commit", "-m", "init")
	run(repoDir, "worktree", "add", wtDir, "-b", "wb/"+name)
	return repoDir, wtDir
}

func TestBuildWithCompanionWorktreesRWAndRO(t *testing.T) {
	tmp := t.TempDir()
	_, primaryWT := initTestRepoWithWorktree(t, tmp, "primary")
	rwRepo, rwWT := initTestRepoWithWorktree(t, tmp, "deploy")
	_, roWT := initTestRepoWithWorktree(t, tmp, "shared-ro")

	pol, err := Build(Request{
		Workdir:  primaryWT,
		StateDir: filepath.Join(tmp, "state"),
		TempDir:  filepath.Join(tmp, "tmp"),
		ExtraWorktrees: []ExtraWorktree{
			{Path: rwWT, Writable: true},
			{Path: roWT, Writable: false},
		},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	has := func(list []string, target string) bool {
		for _, item := range list {
			if item == target {
				return true
			}
		}
		return false
	}

	if !has(pol.Read, rwWT) || !has(pol.Write, rwWT) {
		t.Fatalf("rw companion %s must be in both Read and Write", rwWT)
	}
	if !has(pol.Read, roWT) {
		t.Fatalf("ro companion %s must be in Read", roWT)
	}
	if has(pol.Write, roWT) {
		t.Fatalf("ro companion %s must NOT be in Write", roWT)
	}

	// Writable companion git objects/refs/logs writable; hooks/config NOT writable.
	rwGit := filepath.Join(rwRepo, ".git")
	if !has(pol.Write, filepath.Join(rwGit, "objects")) {
		t.Fatalf("expected rw companion git objects in Write: %v", pol.Write)
	}
	for _, w := range pol.Write {
		if strings.HasSuffix(w, "/hooks") || strings.HasSuffix(w, "/config") || w == rwGit {
			t.Fatalf("forbidden git metadata write granted: %s", w)
		}
	}
}

func TestBuildRefusesWritableCompanionWithDotGitDir(t *testing.T) {
	tmp := t.TempDir()
	_, primaryWT := initTestRepoWithWorktree(t, tmp, "primary")
	rawRepo, _ := initTestRepoWithWorktree(t, tmp, "raw")

	_, err := Build(Request{
		Workdir:  primaryWT,
		StateDir: filepath.Join(tmp, "state"),
		TempDir:  filepath.Join(tmp, "tmp"),
		ExtraWorktrees: []ExtraWorktree{
			{Path: rawRepo, Writable: true},
		},
	})
	if err == nil || !strings.Contains(err.Error(), ".git is a directory") {
		t.Fatalf("expected .git directory refusal, got: %v", err)
	}
}
