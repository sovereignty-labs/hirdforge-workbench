//go:build linux

package sandbox

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	switch os.Getenv("WB_SANDBOX_CHILD") {
	case "check":
		os.Exit(childCheck())
	case "cat":
		os.Exit(childExec("/bin/cat", "cat", os.Getenv("WB_SANDBOX_TARGET")))
	case "sh":
		os.Exit(childExec("/bin/sh", "sh", "-c", "printf x > \"$1\"", "sh", os.Getenv("WB_SANDBOX_TARGET")))
	}
	os.Exit(m.Run())
}

func childExec(argv0 string, argv ...string) int {
	runtime.LockOSThread()
	if err := applyFromEnv(); err != nil {
		os.Stderr.WriteString(err.Error())
		return 2
	}
	if err := unix.Exec(argv0, argv, os.Environ()); err != nil {
		os.Stderr.WriteString(err.Error())
		return 2
	}
	return 0
}

type checkResult struct {
	ReadSecret    string `json:"read_secret"`
	ReadWork      string `json:"read_work"`
	ReadAuth      string `json:"read_auth"`
	ReadProcSelf  string `json:"read_proc_self"`
	ReadProcOther string `json:"read_proc_other"`
	WriteWork     string `json:"write_work"`
	WriteOut      string `json:"write_out"`
	WriteHook     string `json:"write_hook"`
	WriteConfig   string `json:"write_config"`
	WriteInfo     string `json:"write_info"`
	WriteObjects  string `json:"write_objects"`
	WriteRefs     string `json:"write_refs"`
	ConnectAllow  string `json:"connect_allow"`
	ConnectDeny   string `json:"connect_deny"`
	BindZero      string `json:"bind_zero"`
	BindFixed     string `json:"bind_fixed"`
}

func childCheck() int {
	runtime.LockOSThread()
	if err := applyFromEnv(); err != nil {
		os.Stderr.WriteString(err.Error())
		return 2
	}
	res := checkResult{
		ReadSecret:    access(os.Getenv("WB_SECRET"), unix.O_RDONLY, 0),
		ReadWork:      access(os.Getenv("WB_WORK_FILE"), unix.O_RDONLY, 0),
		ReadAuth:      access(os.Getenv("WB_AUTH"), unix.O_RDONLY, 0),
		ReadProcSelf:  access("/proc/self/stat", unix.O_RDONLY, 0),
		ReadProcOther: access(os.Getenv("WB_PROC_OTHER"), unix.O_RDONLY, 0),
		WriteWork:     access(os.Getenv("WB_WRITE_WORK"), unix.O_WRONLY|unix.O_CREAT, 0o644),
		WriteOut:      access(os.Getenv("WB_WRITE_OUT"), unix.O_WRONLY|unix.O_CREAT, 0o644),
		WriteHook:     access(os.Getenv("WB_HOOK"), unix.O_WRONLY|unix.O_CREAT, 0o644),
		WriteConfig:   access(os.Getenv("WB_CONFIG"), unix.O_WRONLY, 0),
		WriteInfo:     access(os.Getenv("WB_INFO"), unix.O_WRONLY|unix.O_CREAT, 0o644),
		WriteObjects:  access(os.Getenv("WB_OBJECTS"), unix.O_WRONLY|unix.O_CREAT, 0o644),
		WriteRefs:     access(os.Getenv("WB_REFS"), unix.O_WRONLY|unix.O_CREAT, 0o644),
		ConnectAllow:  connect(os.Getenv("WB_ALLOW")),
		ConnectDeny:   connect(os.Getenv("WB_DENY")),
		BindZero:      bindPort(0),
		BindFixed:     bindPort(envPort("WB_BIND_FIXED")),
	}
	enc := json.NewEncoder(os.Stdout)
	if err := enc.Encode(res); err != nil {
		return 2
	}
	return 0
}

func applyFromEnv() error {
	data, err := os.ReadFile(os.Getenv("WB_SANDBOX_POLICY"))
	if err != nil {
		return err
	}
	var pol Policy
	if err := json.Unmarshal(data, &pol); err != nil {
		return err
	}
	return Apply(pol)
}

func access(path string, flags, mode int) string {
	fd, err := unix.Open(path, flags, uint32(mode))
	if err != nil {
		return "denied"
	}
	unix.Close(fd)
	return "allowed"
}

func envPort(name string) int {
	n, err := strconv.Atoi(os.Getenv(name))
	if err != nil {
		return -1
	}
	return n
}

// bindPort binds 127.0.0.1:port (0 = kernel-chosen). A negative or unset
// fixed port reports "skipped".
func bindPort(port int) string {
	if port < 0 {
		return "skipped"
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "denied"
	}
	defer unix.Close(fd)
	sa := &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}
	if err := unix.Bind(fd, sa); err != nil {
		return "denied"
	}
	return "allowed"
}

func connect(addr string) string {
	host, ps, err := net.SplitHostPort(addr)
	if err != nil {
		return "bad-addr"
	}
	port, err := strconv.Atoi(ps)
	if err != nil {
		return "bad-addr"
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return "bad-addr"
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "denied"
	}
	defer unix.Close(fd)
	sa := &unix.SockaddrInet4{Port: port}
	copy(sa.Addr[:], ip)
	if err := unix.Connect(fd, sa); err != nil {
		return "denied"
	}
	return "allowed"
}

func TestSandboxedProcessCannotEscape(t *testing.T) {
	if !Available() {
		t.Skipf("landlock ABI %d cannot restrict TCP connect", ABI())
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	mustMkdir(t, repo)
	git(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "README")
	git(t, repo, "commit", "-m", "init")
	git(t, repo, "worktree", "add", "-b", "thread", wt)
	workFile := filepath.Join(wt, "note.txt")
	if err := os.WriteFile(workFile, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(base, "home", ".git-credentials")
	mustMkdir(t, filepath.Dir(secret))
	if err := os.WriteFile(secret, []byte("user:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(base, "login", "auth.json")
	mustMkdir(t, filepath.Dir(auth))
	if err := os.WriteFile(auth, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowLn := listen(t)
	denyLn := listen(t)
	defer allowLn.Close()
	defer denyLn.Close()
	go acceptOne(allowLn)
	go acceptOne(denyLn)

	pol, err := Build(Request{
		Workdir:   wt,
		StateDir:  filepath.Join(base, "state"),
		TempDir:   filepath.Join(base, "tmp"),
		ExtraRead: []string{auth},
		Endpoint:  "http://" + allowLn.Addr().String() + "/v1",
		Home:      filepath.Join(base, "home"),
		Binaries:  []string{"/bin/cat", "/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(base, "policy.json")
	raw, err := json.Marshal(pol)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(polPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(repo, ".git")
	env := []string{
		"WB_SANDBOX_POLICY=" + polPath,
		"WB_SECRET=" + secret,
		"WB_WORK_FILE=" + workFile,
		"WB_AUTH=" + auth,
		"WB_WRITE_WORK=" + filepath.Join(wt, "new.txt"),
		"WB_WRITE_OUT=" + filepath.Join(base, "outside.txt"),
		"WB_HOOK=" + filepath.Join(common, "hooks", "pwn"),
		"WB_CONFIG=" + filepath.Join(common, "config"),
		"WB_INFO=" + filepath.Join(common, "info", "pwn"),
		"WB_OBJECTS=" + filepath.Join(common, "objects", "pwn"),
		"WB_REFS=" + filepath.Join(common, "refs", "heads", "pwn"),
		"WB_ALLOW=" + allowLn.Addr().String(),
		"WB_DENY=" + denyLn.Addr().String(),
		"WB_PROC_OTHER=/proc/" + strconv.Itoa(os.Getpid()) + "/environ",
	}
	out := runChild(t, "check", env, polPath)
	var got checkResult
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("check output: %v\n%s", err, out)
	}
	want := checkResult{
		ReadSecret: "denied", ReadWork: "allowed", ReadAuth: "allowed",
		ReadProcSelf: "allowed", ReadProcOther: "denied",
		WriteWork: "allowed", WriteOut: "denied",
		WriteHook: "denied", WriteConfig: "denied", WriteInfo: "denied",
		WriteObjects: "allowed", WriteRefs: "allowed",
		ConnectAllow: "allowed", ConnectDeny: "denied",
		// Without AllowEphemeralTCP a harness may not listen at all.
		BindZero: "denied", BindFixed: "skipped",
	}
	if got != want {
		t.Fatalf("confine result\n got %+v\nwant %+v", got, want)
	}

	catSecret := runChildCombined(t, "cat", append(env, "WB_SANDBOX_TARGET="+secret), polPath)
	if catSecret.err == nil || strings.Contains(catSecret.out, "user:secret") {
		t.Fatalf("sandboxed cat read credentials: err=%v out=%s", catSecret.err, catSecret.out)
	}
	catWork := runChildCombined(t, "cat", append(env, "WB_SANDBOX_TARGET="+workFile), polPath)
	if catWork.err != nil || catWork.out != "hello\n" {
		t.Fatalf("sandboxed cat of the worktree: err=%v out=%q", catWork.err, catWork.out)
	}
	hook := filepath.Join(common, "hooks", "from-sh")
	shHook := runChildCombined(t, "sh", append(env, "WB_SANDBOX_TARGET="+hook), polPath)
	if shHook.err == nil {
		t.Fatalf("sandboxed shell wrote a hook: %s", shHook.out)
	}
	if _, err := os.Stat(hook); err == nil {
		t.Fatal("hook file exists after the sandboxed shell")
	}
	made := filepath.Join(wt, "from-sh.txt")
	shWork := runChildCombined(t, "sh", append(env, "WB_SANDBOX_TARGET="+made), polPath)
	if shWork.err != nil {
		t.Fatalf("sandboxed shell write in the worktree: %v %s", shWork.err, shWork.out)
	}
	body, err := os.ReadFile(made)
	if err != nil || string(body) != "x" {
		t.Fatalf("worktree write = %q, %v", body, err)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func acceptOne(ln net.Listener) {
	c, err := ln.Accept()
	if err == nil {
		c.Close()
	}
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func runChild(t *testing.T, mode string, env []string, polPath string) []byte {
	t.Helper()
	r := runChildCombined(t, mode, env, polPath)
	if r.err != nil {
		t.Fatalf("child %s: %v\n%s", mode, r.err, r.out)
	}
	return []byte(r.out)
}

type childRun struct {
	out string
	err error
}

func runChildCombined(t *testing.T, mode string, extra []string, polPath string) childRun {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	env := []string{"WB_SANDBOX_CHILD=" + mode, "WB_SANDBOX_POLICY=" + polPath}
	for _, e := range extra {
		if strings.HasPrefix(e, "WB_") {
			env = append(env, e)
		}
	}
	// The dynamic linker still needs PATH-independent system files. The
	// child process itself is unsandboxed until it calls Apply, so the
	// parent environment is fine here. Strip nothing the Go runtime needs
	// to start; the sandbox is applied inside the child.
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return childRun{out: string(out), err: err}
}

func TestApplyAllowEphemeralTCPKeepsFilesystemConfinement(t *testing.T) {
	if !Available() {
		t.Skip("landlock unavailable")
	}
	base := t.TempDir()
	work := filepath.Join(base, "work")
	state := filepath.Join(base, "state")
	tmp := filepath.Join(base, "tmp")
	secret := filepath.Join(base, "secret.txt")
	workFile := filepath.Join(work, "hello.txt")
	mustMkdir(t, work)
	mustMkdir(t, state)
	mustMkdir(t, tmp)
	if err := os.WriteFile(secret, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workFile, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// ln is on a kernel-chosen (ephemeral) port: the harness's own server.
	ln := listen(t)
	defer ln.Close()
	go acceptOne(ln)
	// low is a listener outside the ephemeral range and not in Ports: it
	// stands for anything else on the machine — the Workbench API, a
	// database, an SSH forge.
	low, lowPort := listenBelowEphemeral(t)
	defer low.Close()
	go acceptOne(low)

	pol, err := Build(Request{
		Workdir:           work,
		StateDir:          state,
		TempDir:           tmp,
		AllowEphemeralTCP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(base, "pol-ephemeral.json")
	raw, err := json.Marshal(pol)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(polPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"WB_SANDBOX_POLICY=" + polPath,
		"WB_SECRET=" + secret,
		"WB_WORK_FILE=" + workFile,
		"WB_AUTH=" + workFile,
		"WB_WRITE_WORK=" + filepath.Join(work, "new.txt"),
		"WB_WRITE_OUT=" + filepath.Join(base, "outside.txt"),
		"WB_HOOK=" + filepath.Join(base, "outside-hook"),
		"WB_CONFIG=" + filepath.Join(base, "outside-config"),
		"WB_INFO=" + filepath.Join(base, "outside-info"),
		"WB_OBJECTS=" + filepath.Join(work, "obj"),
		"WB_REFS=" + filepath.Join(work, "ref"),
		"WB_ALLOW=" + ln.Addr().String(),
		"WB_DENY=" + low.Addr().String(),
		"WB_BIND_FIXED=" + strconv.Itoa(lowPort+1),
		"WB_PROC_OTHER=/proc/" + strconv.Itoa(os.Getpid()) + "/environ",
	}
	out := runChild(t, "check", env, polPath)
	var got checkResult
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("check output: %v\n%s", err, out)
	}
	if got.ReadSecret != "denied" || got.WriteOut != "denied" || got.ReadWork != "allowed" || got.WriteWork != "allowed" {
		t.Fatalf("filesystem confinement broken with AllowEphemeralTCP: %+v", got)
	}
	// What the mode is for: bind an OS-chosen port, connect to it.
	if got.BindZero != "allowed" || got.ConnectAllow != "allowed" {
		t.Fatalf("AllowEphemeralTCP must allow bind :0 and connect to an ephemeral port: %+v", got)
	}
	// What it must not do: lift the network confinement. A port outside
	// the ephemeral range that is not in Ports is refused, for connect and
	// for bind.
	if got.ConnectDeny != "denied" {
		t.Fatalf("AllowEphemeralTCP let the harness connect to unlisted port %d: %+v", lowPort, got)
	}
	if got.BindFixed != "denied" {
		t.Fatalf("AllowEphemeralTCP let the harness bind unlisted port %d: %+v", lowPort+1, got)
	}
}

// listenBelowEphemeral listens on a loopback port below the kernel's
// ephemeral range (so no bind to port 0 can be given it).
func listenBelowEphemeral(t *testing.T) (net.Listener, int) {
	t.Helper()
	lo, _ := ephemeralPortRange()
	for port := lo - 1000; port > 1024; port -= 7 {
		ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
		if err == nil {
			return ln, port
		}
	}
	t.Fatal("no free loopback port below the ephemeral range")
	return nil, 0
}
