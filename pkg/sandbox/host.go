package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// errGroupKilled is returned from cmd.Cancel after SIGKILLing the child
// process group, so exec.CommandContext surfaces a cancellation error.
var errGroupKilled = errors.New("sandbox: process group killed")

// maxHostOutput bounds captured stdout/stderr so a chatty child cannot
// exhaust the Workbench process's memory.
const maxHostOutput = 4 << 20 // 4 MiB per stream

// HostRunner executes commands directly on the host via sh -c. It is the
// low-trust fallback runner; DockerRunner is the hardened path.
type HostRunner struct {
	// DefaultTimeout applies when spec.Timeout <= 0. Zero means 60s.
	DefaultTimeout time.Duration
	// Shell overrides the shell used to run Command (default "/bin/sh").
	Shell string
}

// Mode implements Runner.
func (h *HostRunner) Mode() string { return "host" }

// HealthCheck implements Runner: verifies the shell exists.
func (h *HostRunner) HealthCheck(ctx context.Context) error {
	shell := h.shell()
	if _, err := exec.LookPath(shell); err != nil {
		return fmt.Errorf("sandbox: host shell %q unavailable: %w", shell, err)
	}
	return nil
}

func (h *HostRunner) shell() string {
	if h.Shell != "" {
		return h.Shell
	}
	return "/bin/sh"
}

// Run implements Runner. The child is placed in its own process group
// (Setpgid) so timeouts and context cancellation kill the entire child
// process tree, not just the shell.
func (h *HostRunner) Run(ctx context.Context, spec ExecSpec) (ExecResult, error) {
	if spec.Command == "" {
		return ExecResult{}, errors.New("sandbox: empty command")
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = h.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, h.shell(), "-c", spec.Command)
	cmd.Dir = spec.WorkDir
	cmd.Env = scrubEnv(spec.Env)
	cmd.SysProcAttr = newSysProcAttr()
	cmd.Cancel = func() error {
		// Kill the whole process tree (negative pid = group leader's pgid on
		// Unix; taskkill /T /F walks descendants on Windows).
		if cmd.Process != nil {
			_ = killProcGroup(cmd.Process.Pid)
		}
		// Returning an error signals exec that cancellation was NOT handled
		// by the default path, so cmd.Run reports a non-nil error.
		return errGroupKilled
	}
	cmd.WaitDelay = 5 * time.Second

	var stdout boundedBuffer
	var stderrBuf boundedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderrBuf

	start := time.Now()
	err := cmd.Run()
	res := ExecResult{
		Stdout:   stdout.String(),
		Stderr:   stderrBuf.String(),
		Duration: time.Since(start),
	}
	if err == nil {
		return res, nil
	}

	// Timeout or external cancellation takes precedence: a killed child
	// surfaces as *exec.ExitError with exit code -1, so check the contexts
	// before interpreting the exit status.
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		return res, fmt.Errorf("%w after %s", ErrTimedOut, res.Duration)
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, fmt.Errorf("sandbox: host run failed: %w", err)
}

// boundedBuffer caps writes at limit bytes, discarding the excess.
type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		b.limit = maxHostOutput
	}
	room := b.limit - b.buf.Len()
	if room <= 0 {
		return len(p), nil // silently drop overflow
	}
	if len(p) > room {
		p = p[:room]
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string { return b.buf.String() }
