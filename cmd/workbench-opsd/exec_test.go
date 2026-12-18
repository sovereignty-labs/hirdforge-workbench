//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testIdentity() *Identity {
	return &Identity{Name: "kit", Home: "/home/user", skipCredential: true}
}

func TestIdentityEnvIsFixedAndComplete(t *testing.T) {
	id := &Identity{Name: "kit", Home: "/home/user"}
	env := id.Env(map[string]string{"B": "2", "A": "1"})
	want := []string{"HOME=/home/user", "USER=kit", "LOGNAME=kit", "SHELL=/bin/bash", "PATH=" + fixedPath, "LANG=C.UTF-8", "TERM=dumb", "A=1", "B=2"}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%v", env)
	}
}

func TestRunnerEnvIsolatedStdinNullOutputBounded(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_TOKEN", "leak-me")
	t.Setenv("INHERITED_VAR", "leak-me")
	r := &ExecRunner{}
	res, err := r.Run(context.Background(), RunSpec{ID: "t1", Command: `env | sort; cat; echo done`, Cwd: t.TempDir(), Identity: testIdentity(), Timeout: 10 * time.Second, Secrets: map[string]string{"S": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "leak-me") || strings.Contains(res.Stdout, "INHERITED_VAR") {
		t.Fatalf("environment inherited:\n%s", res.Stdout)
	}
	for _, w := range []string{"HOME=/home/user", "S=v", "TERM=dumb", "done"} {
		if !strings.Contains(res.Stdout, w) {
			t.Fatalf("missing %s in\n%s", w, res.Stdout)
		}
	}
	res, err = r.Run(context.Background(), RunSpec{ID: "t2", Command: `head -c 200000 /dev/zero | tr '\0' x; echo oops >&2; exit 7`, Cwd: t.TempDir(), Identity: testIdentity(), Timeout: 10 * time.Second})
	if err != nil || res.ExitCode != 7 || !res.Truncated || len(res.Stdout) != 64*1024 || !strings.Contains(res.Stderr, "oops") {
		t.Fatalf("%+v %v", res.ExitCode, err)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestRunnerTimeoutKillsProcessGroup(t *testing.T) {
	r := &ExecRunner{}
	pidFile := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	res, err := r.Run(context.Background(), RunSpec{ID: "t3", Command: `sleep 1000 & echo $! > ` + pidFile + `; wait`, Cwd: t.TempDir(), Identity: testIdentity(), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || time.Since(start) > 8*time.Second {
		t.Fatalf("%+v", res)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	time.Sleep(200 * time.Millisecond)
	if pid == 0 || alive(pid) && !zombie(pid) {
		t.Fatalf("background child %d survived", pid)
	}
}

func TestRunnerNormalExitKillsBackgroundChild(t *testing.T) {
	r := &ExecRunner{}
	pidFile := filepath.Join(t.TempDir(), "pid")
	res, err := r.Run(context.Background(), RunSpec{ID: "t4", Command: `sleep 1000 >/dev/null 2>&1 & echo $! > ` + pidFile, Cwd: t.TempDir(), Identity: testIdentity(), Timeout: 10 * time.Second})
	if err != nil || res.ExitCode != 0 {
		t.Fatal(res, err)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	time.Sleep(200 * time.Millisecond)
	if pid == 0 || alive(pid) && !zombie(pid) {
		t.Fatalf("child %d outlived the approved call", pid)
	}
}

func zombie(pid int) bool {
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	i := strings.LastIndexByte(string(b), ')')
	return i > 0 && len(b) > i+2 && b[i+2] == 'Z'
}

func TestRunnerShutdownKills(t *testing.T) {
	r := &ExecRunner{}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start := time.Now()
	res, err := r.Run(ctx, RunSpec{ID: "t5", Command: `sleep 1000`, Cwd: t.TempDir(), Identity: testIdentity(), Timeout: time.Minute})
	if err != nil || res.TimedOut || time.Since(start) > 5*time.Second {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRunnerStartFailureIsReported(t *testing.T) {
	r := &ExecRunner{}
	_, err := r.Run(context.Background(), RunSpec{ID: "t6", Command: "true", Cwd: "/definitely/not/here", Identity: testIdentity(), Timeout: time.Second})
	if err == nil {
		t.Fatal("expected start error")
	}
}

// Injectable cgroup dir: teardown logic without root or a real cgroupfs.
func TestCgroupTeardownWritesKillAndRemoves(t *testing.T) {
	root := t.TempDir()
	cg := &Cgroups{root: root, lenient: true, rmdir: os.RemoveAll}
	dir, f, err := cg.NewRun("opr_x")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if filepath.Base(dir) != "exec-opr_x" {
		t.Fatal(dir)
	}
	// real cgroupfs shows populated 0 once everything is dead; emulate it
	os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 0\nfrozen 0\n"), 0o644)
	killed := false
	cg.rmdir = func(p string) error {
		b, _ := os.ReadFile(filepath.Join(p, "cgroup.kill"))
		killed = string(b) == "1"
		return os.RemoveAll(p)
	}
	if err := cg.Teardown(dir); err != nil || !killed {
		t.Fatalf("%v killed=%v", err, killed)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("cgroup dir not removed")
	}
}

func TestCgroupTeardownTimesOutLoudlyWhenPopulated(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 5s")
	}
	root := t.TempDir()
	cg := &Cgroups{root: root}
	dir, f, _ := cg.NewRun("opr_y")
	f.Close()
	os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\n"), 0o644)
	if err := cg.Teardown(dir); err == nil {
		t.Fatal("populated cgroup reported clean")
	}
}

func TestSetupCgroupsRefusesWithoutDelegation(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "self")
	// v1-style file: no 0:: line
	os.WriteFile(self, []byte("12:cpu:/foo\n"), 0o644)
	if _, err := SetupCgroups(dir, self); err == nil {
		t.Fatal("cgroup v1 accepted")
	}
	// missing file
	if _, err := SetupCgroups(dir, filepath.Join(dir, "none")); err == nil {
		t.Fatal("missing /proc/self/cgroup accepted")
	}
	// v2 path whose parent cannot be written (mount is a file)
	os.WriteFile(self, []byte("0::/system.slice/workbench-opsd.service\n"), 0o644)
	bad := filepath.Join(dir, "afile")
	os.WriteFile(bad, nil, 0o644)
	_, err := SetupCgroups(bad, self)
	if err == nil || !strings.Contains(err.Error(), "delegation unavailable") {
		t.Fatalf("%v", err)
	}
}

// ---- root-only: real credential switch, NNP and cgroup.kill ----

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root (run by the root CI job)")
	}
}

func TestRootKitIdentityUIDAndGroups(t *testing.T) {
	requireRoot(t)
	c := &Config{}
	c.RunAs = map[string]RunAsConfig{"kit": {User: "kit", UID: 1000, GID: 1000, ExtraGroups: []string{"docker"}}, "root": {User: "root"}}
	ids, err := PinIdentities(c, sysLookup())
	if err != nil {
		t.Skip("kit/docker not provisioned on this runner: ", err)
	}
	k := ids["kit"]
	res, err := (&ExecRunner{}).Run(context.Background(), RunSpec{ID: "r1", Command: `id -u; id -G`, Cwd: "/", Identity: k, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(res.Stdout)
	if f[0] != "1000" || len(f) != 3 || f[1] != "1000" || f[2] != strconv.Itoa(int(k.Groups[1])) {
		t.Fatalf("uid/groups %q", res.Stdout)
	}
}

func TestRootNoNewPrivsAndSudoFails(t *testing.T) {
	requireRoot(t)
	if err := hardenProcess(); err != nil {
		t.Fatal(err)
	}
	id := &Identity{Name: "root", Home: "/root", Groups: []uint32{0}}
	res, err := (&ExecRunner{}).Run(context.Background(), RunSpec{ID: "r2", Command: `grep NoNewPrivs /proc/self/status; sudo -n true; echo rc=$?`, Cwd: "/", Identity: id, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, "NoNewPrivs:\t1") {
		t.Fatalf("NNP not inherited: %s", res.Stdout)
	}
	if strings.Contains(res.Stdout, "rc=0") {
		t.Fatalf("sudo succeeded under NNP: %s %s", res.Stdout, res.Stderr)
	}
}

func TestRootCgroupKillReapsSetsidGrandchild(t *testing.T) {
	requireRoot(t)
	cg, err := SetupCgroups("/sys/fs/cgroup", "/proc/self/cgroup")
	if err != nil {
		t.Skip("cgroup delegation unavailable on this runner: ", err)
	}
	id := &Identity{Name: "root", Home: "/root", Groups: []uint32{0}}
	for name, timeout := range map[string]time.Duration{"normal exit": 10 * time.Second, "timeout": time.Second} {
		pidFile := filepath.Join(t.TempDir(), "pid")
		cmd := `setsid sleep 1000 >/dev/null 2>&1 & echo $! > ` + pidFile
		if name == "timeout" {
			cmd += `; sleep 1000`
		}
		res, err := (&ExecRunner{cg: cg}).Run(context.Background(), RunSpec{ID: "r3" + strings.ReplaceAll(name, " ", ""), Command: cmd, Cwd: "/", Identity: id, Timeout: timeout})
		if err != nil {
			t.Fatal(name, err)
		}
		if res.TeardownErr != "" {
			t.Fatal(name, res.TeardownErr)
		}
		b, _ := os.ReadFile(pidFile)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		time.Sleep(200 * time.Millisecond)
		if pid == 0 || alive(pid) && !zombie(pid) {
			t.Fatalf("%s: setsid grandchild %d survived cgroup.kill", name, pid)
		}
		if _, err := os.Stat(res.CgroupPath); !os.IsNotExist(err) {
			t.Fatalf("%s: cgroup %s not removed", name, res.CgroupPath)
		}
	}
}
