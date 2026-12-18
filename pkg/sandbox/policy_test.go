package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildGrantsCommitPathsAndNotHooks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git(repo, "init")
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", "README")
	git(repo, "commit", "-m", "init")
	git(repo, "worktree", "add", "-b", "thread", wt)
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(base, "home", ".git-credentials")
	if err := os.MkdirAll(filepath.Dir(secret), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("user:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(base, "no-such-extra")
	pol, err := Build(Request{
		Workdir:    wt,
		StateDir:   filepath.Join(base, "state"),
		TempDir:    filepath.Join(base, "tmp"),
		ExtraRead:  []string{missing, "~/kept"},
		ExtraWrite: []string{"~/kept"},
		Endpoint:   "http://127.0.0.1:4000/v1",
		ProxyURLs:  []string{"http://192.0.2.203:8888"},
		HTTPURLs:   []string{"https://mcp.example/rpc"},
		Home:       filepath.Join(base, "home"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// ~/kept does not exist, so it is not granted. The missing path neither.
	home := filepath.Join(base, "home")
	for _, p := range append(append([]string{}, pol.Read...), pol.Write...) {
		if p == secret || p == home || p == missing || strings.HasPrefix(p, home+string(filepath.Separator)) {
			t.Errorf("policy grants %s", p)
		}
		if gitMetaWrite(p) && contains(pol.Write, p) {
			t.Errorf("write rule on git metadata %s", p)
		}
	}
	common := filepath.Join(repo, ".git")
	for _, rel := range []string{"objects", filepath.Join("refs", "heads"), "logs"} {
		if !contains(pol.Write, filepath.Join(common, rel)) {
			t.Errorf("write rules %v missing %s", pol.Write, rel)
		}
	}
	for _, rel := range []string{"hooks", "config", "info"} {
		if contains(pol.Write, filepath.Join(common, rel)) {
			t.Errorf("write rules include %s", rel)
		}
	}
	gitDir := filepath.Join(common, "worktrees", filepath.Base(wt))
	// git names the worktree directory after the path base.
	if !contains(pol.Write, gitDir) && !hasPrefix(pol.Write, filepath.Join(common, "worktrees")+string(filepath.Separator)) {
		t.Errorf("write rules %v missing the worktree git dir", pol.Write)
	}
	if !contains(pol.Read, common) {
		t.Errorf("read rules do not include the git common dir")
	}
	if !containsU16(pol.Ports, 4000) || !containsU16(pol.Ports, 8888) || !containsU16(pol.Ports, 443) {
		t.Fatalf("ports = %v, want 4000, 8888, and 443", pol.Ports)
	}
	if !HostBlind(pol.Ports) {
		t.Fatal("port 443 should be reported host-blind")
	}
}

func TestBuildRejectsGitDirectoryInsideWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	cmd := exec.Command("git", "-C", repo, "init")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if _, err := Build(Request{Workdir: repo, TempDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "hooks") {
		t.Fatalf("Build = %v, want a hooks refusal", err)
	}
}

func TestBuildRefusesHookExtraWrite(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	hooks := filepath.Join(base, "repo.git", "hooks")
	if err := os.MkdirAll(work, 0o755); err != nil || os.MkdirAll(hooks, 0o755) != nil {
		t.Fatal(err)
	}
	// The path has to look like a .git child. Rename the parent.
	meta := filepath.Join(base, ".git", "hooks")
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Build(Request{Workdir: work, TempDir: filepath.Join(base, "tmp"), ExtraWrite: []string{meta}})
	if err == nil || !strings.Contains(err.Error(), "refusing write") {
		t.Fatalf("Build = %v", err)
	}
}

func TestPortOfProxyWithoutScheme(t *testing.T) {
	p, err := portOf("192.0.2.203:8888")
	if err != nil || p != 8888 {
		t.Fatalf("port = %d, %v", p, err)
	}
	if p, err := portOf("https://api.example"); err != nil || p != 443 {
		t.Fatalf("https port = %d, %v", p, err)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func hasPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func containsU16(list []uint16, want uint16) bool {
	for _, n := range list {
		if n == want {
			return true
		}
	}
	return false
}

func TestBuildExtraPortsAndAllowEphemeralTCP(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	pol, err := Build(Request{
		Workdir:           work,
		StateDir:          filepath.Join(base, "state"),
		TempDir:           filepath.Join(base, "tmp"),
		ExtraPorts:        []uint16{443, 0, 443, 8443},
		AllowEphemeralTCP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pol.AllowEphemeralTCP {
		t.Fatal("AllowEphemeralTCP = false, want true")
	}
	if len(pol.Ports) != 2 || pol.Ports[0] != 443 || pol.Ports[1] != 8443 {
		t.Fatalf("ports = %v, want [443 8443]", pol.Ports)
	}
}

func TestBuildIncludesPTYDevicesWhenPresent(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	pol, err := Build(Request{
		Workdir:  work,
		StateDir: filepath.Join(base, "state"),
		TempDir:  filepath.Join(base, "tmp"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range []string{"/dev/ptmx", "/dev/pts"} {
		if _, err := os.Stat(dev); err == nil && !contains(pol.Write, dev) {
			t.Errorf("write rules %v missing PTY path %s", pol.Write, dev)
		}
	}
	if contains(pol.Write, "/dev") {
		t.Errorf("write rules must not grant all of /dev: %v", pol.Write)
	}
}
