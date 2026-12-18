//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

const fixedPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// hardenProcess sets the D57 §2 invariants on opsd itself; any failure is
// fatal. Children inherit them (so `sudo` inside a kit run fails loudly).
func hardenProcess() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("PR_SET_NO_NEW_PRIVS: %w", err)
	}
	syscall.Umask(0o027)
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
		return fmt.Errorf("RLIMIT_CORE: %w", err)
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("PR_SET_DUMPABLE: %w", err)
	}
	return nil
}

// Env is the complete, fixed child environment: nothing is inherited.
func (id *Identity) Env(secrets map[string]string) []string {
	env := []string{
		"HOME=" + id.Home, "USER=" + id.Name, "LOGNAME=" + id.Name, "SHELL=/bin/bash",
		"PATH=" + fixedPath, "LANG=C.UTF-8", "TERM=dumb",
	}
	for _, k := range hostexec.SortedKeys(secrets) {
		env = append(env, k+"="+secrets[k])
	}
	return env
}

// Cgroups manages the delegated cgroup v2 subtree (D57 §3.5).
type Cgroups struct {
	root string // our own cgroup directory

	// Test seams (nil/false in production).
	lenient bool                    // missing cgroup.events counts as unpopulated
	rmdir   func(path string) error // default os.Remove
}

// SetupCgroups creates <own>/supervisor, moves this process there (the
// no-internal-processes rule) and probes that child cgroups can be created.
// It returns an error (opsd refuses to start) if delegation is unavailable.
func SetupCgroups(mount, selfCgroupFile string) (*Cgroups, error) {
	data, err := os.ReadFile(selfCgroupFile)
	if err != nil {
		return nil, fmt.Errorf("cgroup delegation unavailable: %w", err)
	}
	rel := ""
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(ln, "0::") {
			rel = strings.TrimPrefix(ln, "0::")
		}
	}
	if rel == "" {
		return nil, errors.New("cgroup delegation unavailable: not a cgroup v2 host (no 0:: entry)")
	}
	own := filepath.Join(mount, filepath.Clean("/"+rel))
	sup := filepath.Join(own, "supervisor")
	if err := os.MkdirAll(sup, 0o755); err != nil {
		return nil, fmt.Errorf("cgroup delegation unavailable: create %s: %w (is Delegate=yes set?)", sup, err)
	}
	if err := os.WriteFile(filepath.Join(sup, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return nil, fmt.Errorf("cgroup delegation unavailable: move into supervisor: %w", err)
	}
	probe := filepath.Join(own, "exec-probe")
	if err := os.Mkdir(probe, 0o755); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("cgroup delegation unavailable: probe: %w", err)
	}
	if err := os.Remove(probe); err != nil {
		return nil, fmt.Errorf("cgroup delegation unavailable: probe cleanup: %w", err)
	}
	if _, err := os.Stat(filepath.Join(sup, "cgroup.kill")); err != nil {
		return nil, fmt.Errorf("cgroup delegation unavailable: cgroup.kill missing (kernel >= 5.14 required): %w", err)
	}
	return &Cgroups{root: own}, nil
}

func (c *Cgroups) NewRun(id string) (string, *os.File, error) {
	dir := filepath.Join(c.root, "exec-"+id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		os.Remove(dir)
		return "", nil, err
	}
	return dir, f, nil
}

// Kill writes 1 to cgroup.kill.
func (c *Cgroups) Kill(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, "cgroup.kill"), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write([]byte("1"))
	return err
}

// Teardown kills everything in the cgroup, waits for populated 0, then rmdirs.
func (c *Cgroups) Teardown(dir string) error {
	if err := c.Kill(dir); err != nil {
		return fmt.Errorf("cgroup.kill: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		if err != nil && !(c.lenient && os.IsNotExist(err)) {
			return fmt.Errorf("cgroup.events: %w", err)
		}
		if err != nil || strings.Contains(string(b), "populated 0") {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("cgroup still populated 5s after cgroup.kill")
		}
		time.Sleep(10 * time.Millisecond)
	}
	rm := c.rmdir
	if rm == nil {
		rm = os.Remove
	}
	var err error
	for i := 0; i < 50; i++ {
		if err = rm(dir); err == nil || os.IsNotExist(err) {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("rmdir cgroup: %w", err)
}

// RunSpec / RunResult describe one confirmed execution.
type RunSpec struct {
	ID       string
	Command  string
	Cwd      string
	Identity *Identity
	Timeout  time.Duration
	Secrets  map[string]string
	OnStart  func(pid int, cgroupPath string)
}

type RunResult struct {
	ExitCode    int
	Stdout      string // raw; the caller redacts
	Stderr      string
	Truncated   bool
	TimedOut    bool
	DurationMS  int64
	PID         int
	CgroupPath  string
	TeardownErr string
}

// Runner executes confirmed requests.
type Runner interface {
	Run(ctx context.Context, s RunSpec) (RunResult, error)
}

// ExecRunner is the production Runner. cg may be nil only in unit tests;
// cwd, when set, re-runs the full cwd screen immediately before cmd.Start —
// symlinks are re-resolved then and the resolved path is what cmd.Dir gets,
// closing the swap window between proposal validation and spawn.
type ExecRunner struct {
	cg  *Cgroups
	cwd *cwdChecker
}

func (r *ExecRunner) Run(ctx context.Context, s RunSpec) (RunResult, error) {
	var res RunResult
	var cgDir string
	var cgFile *os.File
	if r.cg != nil {
		var err error
		cgDir, cgFile, err = r.cg.NewRun(s.ID)
		if err != nil {
			return res, fmt.Errorf("create cgroup: %w", err)
		}
		res.CgroupPath = cgDir
	}
	teardown := func() {
		if r.cg != nil && cgDir != "" {
			if err := r.cg.Teardown(cgDir); err != nil {
				res.TeardownErr = err.Error()
			}
			cgDir = ""
		}
	}

	cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", s.Command)
	if r.cwd != nil {
		resolved, why := r.cwd.Check(s.Cwd)
		if why != "" {
			teardown()
			return res, fmt.Errorf("cwd re-check failed: %s", why)
		}
		cmd.Dir = resolved
	} else {
		cmd.Dir = s.Cwd
	}
	cmd.Env = s.Identity.Env(s.Secrets)
	sp := &syscall.SysProcAttr{Setpgid: true}
	if !s.Identity.skipCredential {
		sp.Credential = &syscall.Credential{Uid: s.Identity.UID, Gid: s.Identity.GID, Groups: s.Identity.Groups}
	}
	if cgFile != nil {
		sp.UseCgroupFD = true
		sp.CgroupFD = int(cgFile.Fd())
	}
	cmd.SysProcAttr = sp

	outR, outW, err := os.Pipe()
	if err != nil {
		teardown()
		return res, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		teardown()
		return res, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW

	started := time.Now()
	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		if cgFile != nil {
			cgFile.Close()
		}
		teardown()
		return res, fmt.Errorf("start: %w", err)
	}
	outW.Close()
	errW.Close()
	if cgFile != nil {
		cgFile.Close()
	}
	pid := cmd.Process.Pid
	res.PID = pid
	if s.OnStart != nil {
		s.OnStart(pid, res.CgroupPath)
	}

	stdout := hostexec.NewLimitedBuffer(hostexec.MaxOutputBytes)
	stderr := hostexec.NewLimitedBuffer(hostexec.MaxOutputBytes)
	var cp sync.WaitGroup
	cp.Add(2)
	go func() { defer cp.Done(); io.Copy(stdout, outR) }()
	go func() { defer cp.Done(); io.Copy(stderr, errR) }()

	killAll := func() {
		if r.cg != nil && cgDir != "" {
			_ = r.cg.Kill(cgDir)
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	timer := time.NewTimer(s.Timeout)
	defer timer.Stop()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		res.TimedOut = true
		killAll()
		waitErr = <-waitCh
	case <-ctx.Done(): // opsd shutdown
		killAll()
		waitErr = <-waitCh
	}
	// Normal exit, timeout and shutdown all end with the cgroup torn down and
	// the process group killed, so nothing outlives the approved call.
	teardown()
	// The leader is reaped by now, so its pid may be reused by an unrelated
	// process group: a root kill(-pid) is only a fallback when there is no
	// cgroup, or when cgroup teardown failed (then members, and so the group
	// id, are still alive).
	if r.cg == nil || res.TeardownErr != "" {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}

	done := make(chan struct{})
	go func() { cp.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		outR.Close()
		errR.Close()
		<-done
	}
	outR.Close()
	errR.Close()

	res.DurationMS = time.Since(started).Milliseconds()
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
		}
	}
	if res.TimedOut && res.ExitCode == 0 {
		res.ExitCode = 124
	}
	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	res.Truncated = stdout.Truncated() || stderr.Truncated()
	return res, nil
}
