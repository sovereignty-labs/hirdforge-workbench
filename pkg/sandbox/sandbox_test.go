package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// ValidateMountPath
// ---------------------------------------------------------------------------

func TestValidateMountPathRejects(t *testing.T) {
	bad := []string{
		"",
		"relative/path",
		"/var/../etc",
		"/home/user/../..",
		"/",
		"/etc",
		"/etc/passwd",
		"/var/run/docker.sock",
		"/run/docker.sock",
		"/root/.ssh",
		"/root/.ssh/id_rsa",
		"/home/user/.ssh",
		"/home/user/.gnupg",
		"/var/lib/workbench",
		"/var/lib/workbench/wb.db",
	}
	for _, p := range bad {
		if err := ValidateMountPath(p); err == nil {
			t.Errorf("ValidateMountPath(%q) = nil, want error", p)
		}
	}
}

func TestValidateMountPathAccepts(t *testing.T) {
	good := []string{
		"/home/user/worktrees/proj",
		"/srv/data",
		"/opt/toolchain",
	}
	for _, p := range good {
		if err := ValidateMountPath(p); err != nil {
			t.Errorf("ValidateMountPath(%q) = %v, want nil", p, err)
		}
	}
}

// ---------------------------------------------------------------------------
// HostRunner
// ---------------------------------------------------------------------------

func TestHostRunnerBasic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh -c not available")
	}
	r := &HostRunner{}
	if r.Mode() != "host" {
		t.Fatalf("Mode() = %q", r.Mode())
	}
	if err := r.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	res, err := r.Run(context.Background(), ExecSpec{Command: `echo hello-out; echo hello-err >&2`})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(res.Stdout, "hello-out") {
		t.Errorf("stdout = %q", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "hello-err") {
		t.Errorf("stderr = %q", res.Stderr)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d", res.ExitCode)
	}
	if res.Duration <= 0 {
		t.Errorf("Duration = %v", res.Duration)
	}
}

func TestHostRunnerExitCodeAndWorkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh -c not available")
	}
	dir := t.TempDir()
	r := &HostRunner{}
	res, err := r.Run(context.Background(), ExecSpec{
		Command: "pwd",
		WorkDir: dir,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := strings.TrimSpace(res.Stdout)
	want, _ := filepath.EvalSymlinks(dir)
	if want == "" {
		want = dir
	}
	if got != want {
		t.Errorf("pwd = %q, want %q", got, want)
	}

	res, err = r.Run(context.Background(), ExecSpec{Command: "exit 42"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 42 {
		t.Errorf("ExitCode = %d, want 42", res.ExitCode)
	}
}

func TestHostRunnerEnvPassing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh -c not available")
	}
	r := &HostRunner{}
	res, err := r.Run(context.Background(), ExecSpec{
		Command: `echo $WB_TEST_VAR`,
		Env: []string{
			"WB_TEST_VAR=visible",
			"WORKBENCH_SECRET_KEY=leaked?",
			"HIRDFORGE_WORKBENCH_TLS_CERT=x",
			"malformed-no-equals",
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(res.Stdout, "visible") {
		t.Errorf("stdout = %q, want visible", res.Stdout)
	}
	// Sensitive vars must not reach the child.
	res, err = r.Run(context.Background(), ExecSpec{
		Command: `printenv WORKBENCH_SECRET_KEY HIRDFORGE_WORKBENCH_TLS_CERT || true`,
		Env:     []string{"WORKBENCH_SECRET_KEY=leaked?", "HIRDFORGE_WORKBENCH_TLS_CERT=x"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(res.Stdout, "leaked") || strings.Contains(res.Stdout, "=x") {
		t.Errorf("sensitive env leaked to child: %q", res.Stdout)
	}
}

func TestHostRunnerTimeoutKillsProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh -c not available")
	}
	// Use a unique sentinel duration so unrelated sleepers on a shared
	// host/CI runner cannot false-positive the survivor check.
	const sentinel = "sleep 4073"
	r := &HostRunner{DefaultTimeout: 500 * time.Millisecond}
	res, err := r.Run(context.Background(), ExecSpec{
		// child sleeps, parent shell waits; whole tree must die on timeout.
		Command: "sleep 4073 & wait",
	})
	if !errors.Is(err, ErrTimedOut) || !res.TimedOut {
		t.Fatalf("err = %v, timedOut = %v; want ErrTimedOut", err, res.TimedOut)
	}
	// Give the SIGKILL to the process group a moment, then verify no
	// sleeper survives. Match the full cmdline so unrelated sleepers
	// (other tests, CI agents) do not cause a false positive.
	time.Sleep(300 * time.Millisecond)
	out, _ := runQuiet(t, `ps -eo pid=,args= | grep -E '(^|[ /])sleep 4073( |$)' || true`)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid := fields[0]
		data, rerr := os.ReadFile("/proc/" + pid + "/cmdline")
		if rerr != nil {
			continue
		}
		if string(data) == "sleep\x004073\x00" {
			t.Errorf("sleeper survived timeout: pid %s", pid)
		}
	}
}

func TestHostRunnerContextCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh -c not available")
	}
	r := &HostRunner{DefaultTimeout: 30 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	_, err := r.Run(ctx, ExecSpec{Command: "sleep 30"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestHostRunnerOutputBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh -c not available")
	}
	r := &HostRunner{}
	res, err := r.Run(context.Background(), ExecSpec{
		Command: `head -c 9000000 /dev/zero | tr "\\0" "x"`,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Stdout) > maxHostOutput {
		t.Errorf("stdout len = %d, want <= %d", len(res.Stdout), maxHostOutput)
	}
}

func runQuiet(t *testing.T, command string) (string, error) {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", command).Output()
	return string(out), err
}

// ---------------------------------------------------------------------------
// DockerRunner.BuildArgs
// ---------------------------------------------------------------------------

func newDockerRunner() *DockerRunner { return &DockerRunner{} }

func TestDockerBuildArgsSecurityFlags(t *testing.T) {
	d := newDockerRunner()
	spec := ExecSpec{
		Command:     "echo hi",
		WorkDir:     "/home/user/wt/proj",
		NetworkMode: "bridge",
		MemoryMB:    1024,
		CPUs:        1.5,
		PidsLimit:   128,
		Env:         []string{"GOFLAGS=-mod=mod", "WORKBENCH_SECRET_KEY=secret", "HIRDFORGE_WORKBENCH_TLS_KEY=k"},
	}
	args, err := d.BuildArgs(spec, "wb-exec-test-abc")
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
		"--read-only",
		"--tmpfs /tmp:",
		"--user 1000:1000",
		"--pids-limit 128",
		"--memory 1024m",
		"--cpus 1.5",
		"--network bridge",
		"--name wb-exec-test-abc",
		"-v /home/user/wt/proj:/workspace",
		"-w /workspace",
		"-e GOFLAGS=-mod=mod",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in: %s", want, joined)
		}
	}
	// Sensitive env scrubbed.
	if strings.Contains(joined, "WORKBENCH_SECRET_KEY") || strings.Contains(joined, "HIRDFORGE_WORKBENCH_TLS") {
		t.Errorf("sensitive env in args: %s", joined)
	}
	// Defaults applied when spec fields are zero.
	args, err = d.BuildArgs(ExecSpec{Command: "x", WorkDir: "/srv"}, "wb-exec-u-1")
	if err != nil {
		t.Fatalf("BuildArgs defaults: %v", err)
	}
	joined = strings.Join(args, " ")
	for _, want := range []string{
		"--user 1000:1000",
		"--pids-limit 256",
		"--memory 2048m",
		"--cpus 2",
		"--network none",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("default args missing %q in: %s", want, joined)
		}
	}
}

func TestDockerBuildArgsMountRejection(t *testing.T) {
	d := newDockerRunner()
	bad := []string{"/", "/etc", "/var/run/docker.sock", "/root/.ssh", "/etc/passwd"}
	for _, m := range bad {
		if _, err := d.BuildArgs(ExecSpec{Command: "x", WorkDir: "/srv", ExtraReadMounts: []string{m}}, "n"); err == nil {
			t.Errorf("read mount %q accepted", m)
		}
		if _, err := d.BuildArgs(ExecSpec{Command: "x", WorkDir: "/srv", ExtraWriteMounts: []string{m}}, "n"); err == nil {
			t.Errorf("write mount %q accepted", m)
		}
	}
	if _, err := d.BuildArgs(ExecSpec{Command: "x", WorkDir: "../escape"}, "n"); err == nil {
		t.Error("traversal WorkDir accepted")
	}
	if _, err := d.BuildArgs(ExecSpec{Command: "x"}, "n"); err == nil {
		t.Error("empty WorkDir accepted")
	}
	// Root user rejected.
	rootRunner := &DockerRunner{User: "0:0"}
	if _, err := rootRunner.BuildArgs(ExecSpec{Command: "x", WorkDir: "/srv"}, "n"); err == nil {
		t.Error("root user accepted")
	}
	// Invalid network mode rejected.
	if _, err := d.BuildArgs(ExecSpec{Command: "x", WorkDir: "/srv", NetworkMode: "host"}, "n"); err == nil {
		t.Error("network mode host accepted")
	}
}

func TestDockerBuildArgsValidExtraMounts(t *testing.T) {
	d := newDockerRunner()
	args, err := d.BuildArgs(ExecSpec{
		Command:          "x",
		WorkDir:          "/srv",
		ExtraReadMounts:  []string{"/opt/toolchain"},
		ExtraWriteMounts: []string{"/srv/build"},
	}, "n")
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-v /opt/toolchain:ro") || !strings.Contains(joined, "-v /srv/build:rw") {
		t.Errorf("extra mounts wrong: %s", joined)
	}
}

func TestNewContainerName(t *testing.T) {
	n1 := NewContainerName("agent@example.com/../x")
	n2 := NewContainerName("agent@example.com/../x")
	if !strings.HasPrefix(n1, "wb-exec-agent-example-com-") && !strings.HasPrefix(n1, "wb-exec-agent-example") {
		t.Logf("name form: %s", n1)
	}
	if !strings.HasPrefix(n1, "wb-exec-") {
		t.Errorf("name %q missing prefix", n1)
	}
	if n1 == n2 {
		t.Errorf("container names must be unique: %q", n1)
	}
	if strings.ContainsAny(NewContainerName(""), " ") {
		t.Error("bad empty-user name")
	}
}

// ---------------------------------------------------------------------------
// DockerRunner end-to-end against a fake docker stub
// ---------------------------------------------------------------------------

func TestDockerRunEndToEndWithStub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub script is POSIX")
	}
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")
	log := filepath.Join(dir, "docker.log")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + log + "\n" +
		`case "$1" in
  run) shift
       # last three args are: image sh -c <cmd>; emit fake output
       echo "fake-stdout"
       echo "fake-stderr" >&2
       # exercise --user: never root
       for a in "$@"; do case "$a" in 0:0|root) echo "ROOT USER!" >&2; exit 3;; esac; done
       exit 0 ;;
  rm) exit 0 ;;
  version) echo "27.0.0"; exit 0 ;;
esac
exit 0\n`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &DockerRunner{DockerBin: stub}
	if err := d.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	res, err := d.Run(context.Background(), ExecSpec{
		Command: "echo hi",
		WorkDir: "/srv/proj",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(res.Stdout, "fake-stdout") || !strings.Contains(res.Stderr, "fake-stderr") {
		t.Errorf("result = %+v", res)
	}
	logged, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("stub log: %v", err)
	}
	l := string(logged)
	if !strings.Contains(l, "--cap-drop=ALL") || !strings.Contains(l, "--user 1000:1000") {
		t.Errorf("stub did not see hardening flags: %s", l)
	}
	if !strings.Contains(l, "-v /srv/proj:/workspace") {
		t.Errorf("stub did not see workspace mount: %s", l)
	}
}

func TestDockerRunTimeoutForceRemovesContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub script is POSIX")
	}
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")
	log := filepath.Join(dir, "docker.log")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + log + "\n" +
		`case "$1" in
  run) shift
       # extract --name value
       name=""
       while [ $# -gt 0 ]; do
         case "$1" in --name) name="$2"; shift 2;; *) shift;; esac
       done
       sleep 30 &
       bgpid=$!
       wait $bgpid
       exit 0 ;;
  rm) echo "rm $3" >> ` + log + `; kill $(pgrep -f "sleep 30") 2>/dev/null; exit 0 ;;
esac
exit 0\n`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &DockerRunner{DockerBin: stub, DefaultTimeout: 300 * time.Millisecond}
	res, err := d.Run(context.Background(), ExecSpec{Command: "x", WorkDir: "/srv"})
	if !res.TimedOut || !errors.Is(err, ErrTimedOut) {
		t.Fatalf("err = %v timedOut = %v; want timeout", err, res.TimedOut)
	}
	logged, _ := os.ReadFile(log)
	if !strings.Contains(string(logged), "rm wb-exec-") {
		t.Errorf("docker rm -f not invoked on timeout: %s", logged)
	}
}

func TestScrubEnv(t *testing.T) {
	out := scrubEnv([]string{
		"OK=1",
		"WORKBENCH_SECRET_KEY=x",
		"HIRDFORGE_WORKBENCH_TLS_CERT=y",
		"bad",
		"=novalue",
	})
	if len(out) != 1 || out[0] != "OK=1" {
		t.Errorf("scrubEnv = %v", out)
	}
}
