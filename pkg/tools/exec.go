package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ExecGitRedirectPrefix marks an exec result that was refused because the model
// reached for shell git to MUTATE a repository. The agent loop keys off this
// prefix to treat the redirect as a wobble signal (M6 re-anchor).
const ExecGitRedirectPrefix = "Not run: use the git-commit tool"

// shellCommand builds the process that runs a shell command on the host OS.
//
// Unix (Linux, macOS, and friends) keeps the historical `sh -c` form. Windows
// has no `sh`: PowerShell (pwsh first, then powershell.exe — both ship with a
// stock Windows 11) takes over, with `cmd.exe /C` as the last resort. Only if
// none of them is on PATH does it fall back to `sh -c` (broken there, but no
// worse than failing outright).
//
// lookPath and goos are parameters so tests can verify every branch on Linux
// CI; production callers should use the exported ShellCommand wrapper.
func shellCommand(ctx context.Context, lookPath func(string) (string, error), goos, command string) *exec.Cmd {
	if goos != "windows" {
		return exec.CommandContext(ctx, "sh", "-c", command)
	}
	for _, candidate := range []struct {
		name string
		args []string
	}{
		{"pwsh.exe", []string{"-NoProfile", "-NonInteractive", "-Command", command}},
		{"powershell.exe", []string{"-NoProfile", "-NonInteractive", "-Command", command}},
		{"cmd.exe", []string{"/C", command}},
	} {
		if _, err := lookPath(candidate.name); err == nil {
			return exec.CommandContext(ctx, candidate.name, candidate.args...)
		}
	}
	// No known shell on PATH: nothing sensible left to try.
	return exec.CommandContext(ctx, "sh", "-c", command)
}

// ShellCommand builds a context-bound command that runs command through a
// native shell on the host OS: `sh -c` on Unix, PowerShell (falling back to
// cmd.exe) on Windows, so exec works on stock Windows without Git Bash.
func ShellCommand(ctx context.Context, command string) *exec.Cmd {
	return shellCommand(ctx, exec.LookPath, runtime.GOOS, command)
}

// execTimeoutBounds is the per-call timeout_sec window. ExecTool.Timeout stays
// the default (30s); a model that needs a longer build or test run passes
// timeout_sec, validated into this range so one call cannot strand the server
// past the turn deadline.
const (
	execMinTimeout = 1
	execMaxTimeout = 600
)

// gitWriteSubcommands are the git subcommands that mutate repository or remote
// state. These must go through the structured git-commit tool, which verifies
// the branch actually reached origin (ground truth over self-assessment) and
// applies the sandbox credential setup. Read-only git — status, diff, log,
// show, rev-parse, branch, add, checkout — stays available through exec, because
// inspecting repository state is exactly how a builder deduces its way out of
// trouble (fail open).
var gitWriteSubcommands = map[string]bool{
	"commit": true,
	"push":   true,
	"remote": true,
}

// gitGlobalFlagsWithValue are `git` global flags that consume the next token, so
// the subcommand scanner can skip past them (e.g. `git -C repo push`).
var gitGlobalFlagsWithValue = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
}

// detectGitWriteCommand returns the mutating git subcommand in cmd, or "".
// It walks each `git` occurrence (handling absolute paths and global flags) and
// inspects the first non-flag token after it.
func detectGitWriteCommand(cmd string) string {
	fields := strings.Fields(cmd)
	for i := 0; i < len(fields); i++ {
		base := fields[i]
		if idx := strings.LastIndex(base, "/"); idx >= 0 {
			base = base[idx+1:]
		}
		if base != "git" {
			continue
		}
		for j := i + 1; j < len(fields); j++ {
			tok := fields[j]
			if strings.HasPrefix(tok, "-") {
				if gitGlobalFlagsWithValue[tok] {
					j++
				}
				continue
			}
			if gitWriteSubcommands[tok] {
				return tok
			}
			break // first non-flag token is the subcommand; not a write op
		}
	}
	return ""
}

// ExecTool executes shell commands.
type ExecTool struct {
	Timeout   time.Duration
	MaxOutput int
	// Ctx, when set, is the turn this tool belongs to. Cancelling it (the
	// operator's Stop, a server shutdown) kills a running command and its
	// process group at once instead of leaving it to run out its timeout.
	// Nil means the command is bounded by Timeout alone.
	Ctx context.Context

	// RedirectGitWrites refuses mutating shell git and coaches toward the
	// git-commit tool. Set only when that tool is actually registered for this
	// agent, so agents without it (e.g. a read-only reviewer) are unaffected.
	RedirectGitWrites bool
	// WorkDir is the agent workspace, used to name the repositories that are
	// actually present when coaching.
	WorkDir string
}

// defaultExecMaxOutput bounds exec output so a single command cannot flood the
// context (BUILDER_HARNESS §M4). Retained head+tail, so the model still sees the
// command echo / early errors AND the final lines / exit summary. Config, not a
// constant — tunable from telemetry.
const defaultExecMaxOutput = 30 * 1024

// NewExecTool creates an ExecTool with safe defaults.
func NewExecTool() *ExecTool {
	return &ExecTool{
		Timeout:   30 * time.Second,
		MaxOutput: defaultExecMaxOutput,
	}
}

// headTailElide keeps the first ~60% and last ~40% of the budget, with an
// explicit marker naming how many bytes were dropped from the middle — so the
// start (what ran, early errors) and the end (final lines, failures) both
// survive instead of the tail being cut off entirely. The full untruncated
// output is spilled to a temp log file and the marker names its path, so the
// model can read or grep the middle instead of re-running the command.
func headTailElide(data []byte, budget int) string {
	if len(data) <= budget || budget <= 0 {
		return string(data)
	}
	head := budget * 6 / 10
	tail := budget - head
	elided := len(data) - head - tail
	logPath, spillNote := spillOutputToLog(data)
	return string(data[:head]) +
		fmt.Sprintf("\n\n...[truncated %d bytes — head+tail kept; full output saved to %s%s — read or grep it instead of re-running]...\n\n",
			elided, logPath, spillNote) +
		string(data[len(data)-tail:])
}

// execSpillTTL is how long a spilled exec log stays before the best-effort
// sweep prunes it. The model may follow the marker's path long after the
// command ran, but 24h is well past any plausible re-read.
const execSpillTTL = 24 * time.Hour

// spillSweepEvery throttles the cleanup pass so a burst of elisions does not
// spawn a goroutine per spill.
const spillSweepEvery = 5 * time.Minute

var (
	spillSweepMu   sync.Mutex
	lastSpillSweep time.Time
)

// sweepStaleSpillLogs removes workbench-exec-*.log files in dir whose mtime is
// older than ttl. Best-effort: unreadable or unremovable entries are skipped.
func sweepStaleSpillLogs(dir string, ttl time.Duration) {
	cutoff := time.Now().Add(-ttl)
	matches, err := filepath.Glob(filepath.Join(dir, "workbench-exec-*.log"))
	if err != nil {
		return
	}
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && fi.ModTime().Before(cutoff) {
			os.Remove(m)
		}
	}
}

// maybeSweepSpillLogs launches the TTL sweep off the exec path so spilling
// never blocks the command. Throttled to at most one pass per spillSweepEvery.
func maybeSweepSpillLogs() {
	spillSweepMu.Lock()
	now := time.Now()
	if now.Sub(lastSpillSweep) < spillSweepEvery {
		spillSweepMu.Unlock()
		return
	}
	lastSpillSweep = now
	spillSweepMu.Unlock()
	go sweepStaleSpillLogs(os.TempDir(), execSpillTTL)
}

// spillOutputToLog writes the full output to a private temp file
// (0600, workbench-exec-*.log) and returns its path plus a fallback note for
// when the spill itself fails. A failed spill never fails the command: the
// elision marker degrades to the pre-spill coaching.
func spillOutputToLog(data []byte) (path, spillNote string) {
	f, err := os.CreateTemp("", "workbench-exec-*.log")
	if err != nil {
		return "", " and no temp log could be created (" + err.Error() + "); re-run a narrower command for the middle"
	}
	maybeSweepSpillLogs()
	name := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(name)
		return "", " and the temp log write failed (" + err.Error() + "); re-run a narrower command for the middle"
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", " and the temp log write failed (" + err.Error() + "); re-run a narrower command for the middle"
	}
	return name, ""
}

// gitRedirectMessage coaches the model onto the verified path, naming the repos
// that actually exist so a wrong repo guess is corrected in the same breath.
func (t *ExecTool) gitRedirectMessage(sub string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s for `git %s`.\n\n", ExecGitRedirectPrefix, sub)
	b.WriteString("Shell git bypasses the harness's push verification (which confirms the branch actually reached origin) and the sandbox credential setup, so it will not reliably work here.\n\n")
	if repos := workspaceRepoDirs(t.WorkDir); len(repos) == 1 {
		fmt.Fprintf(&b, "Do this instead: call the `git-commit` tool with repo: %q, a message, and a branch. ", repos[0])
	} else if len(repos) > 1 {
		fmt.Fprintf(&b, "Do this instead: call the `git-commit` tool with one of these repos: %s, a message, and a branch. ", strings.Join(quoteAll(repos), ", "))
	} else {
		b.WriteString("Do this instead: call the `git-commit` tool with the repo directory, a message, and a branch. ")
	}
	b.WriteString("Then read its output for the pushed branch name and pass that exact name as `create-pr`'s `head`.\n\n")
	b.WriteString("Read-only git (status, diff, log, show, rev-parse) still works through exec — use it to inspect state.")
	return b.String()
}

func (t *ExecTool) Name() string {
	return "exec"
}

func (t *ExecTool) Description() string {
	return "Run a shell command in the workspace; returns stdout+stderr (head+tail elided at the output budget). An optional timeout_sec argument (1-600 seconds) extends the default 30s timeout for long builds and test runs. Use for builds, tests, formatters. For file changes and git, prefer the dedicated tools — they are matched and coached; raw shell is not."
}

func (t *ExecTool) Parameters() map[string]string {
	return map[string]string{
		"command": "The shell command to execute",
	}
}

// ExecOptionalParameters returns the shared optional parameter descriptions for
// both ExecTool and execSandboxTool so timeout_sec stays out of `required`.
func ExecOptionalParameters() map[string]string {
	return map[string]string{
		"timeout_sec": "Optional per-call timeout in seconds (1-600); defaults to the tool's 30s timeout when omitted",
	}
}

func (t *ExecTool) OptionalParameters() map[string]string {
	return ExecOptionalParameters()
}

// ExecParameterSchemas returns the shared typed JSON Schema for ExecTool and
// execSandboxTool so local models send timeout_sec as an integer, not a string.
func ExecParameterSchemas() map[string]PropertySchema {
	return map[string]PropertySchema{
		"timeout_sec": {Type: "integer"},
	}
}

// ParameterSchemas declares the typed JSON Schema so local models send
// timeout_sec as a number, not a stringified one.
func (t *ExecTool) ParameterSchemas() map[string]PropertySchema {
	return ExecParameterSchemas()
}

// execTimeoutKeys are the accepted spellings of the per-call timeout argument.
// Models write tool arguments inconsistently; all three resolve the same way.
var execTimeoutKeys = []string{"timeout_sec", "timeoutSec", "timeout_s"}

// execTimeoutOverride parses the optional timeout_sec argument. Absent (or a
// JSON null) means the caller keeps the tool default; present must be a number
// in execMinTimeout..execMaxTimeout seconds — out of range is a validation
// error, never silently clamped (matching the host_exec timeout_ms pattern).
func execTimeoutOverride(args map[string]interface{}) (time.Duration, bool, error) {
	for _, key := range execTimeoutKeys {
		v, ok := args[key]
		if !ok || v == nil {
			continue
		}
		var f float64
		switch n := v.(type) {
		case float64:
			f = n
		case int:
			f = float64(n)
		case int64:
			f = float64(n)
		case json.Number:
			var err error
			f, err = n.Float64()
			if err != nil {
				return 0, false, fmt.Errorf("%s is not a valid number: %q", key, n.String())
			}
		case string:
			var err error
			f, err = strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err != nil {
				return 0, false, fmt.Errorf("%s is not a valid number: %q", key, n)
			}
		default:
			return 0, false, fmt.Errorf("%s must be a number of seconds", key)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f < execMinTimeout || f > execMaxTimeout {
			return 0, false, fmt.Errorf("%s must be between %d and %d seconds", key, execMinTimeout, execMaxTimeout)
		}
		return time.Duration(f * float64(time.Second)), true, nil
	}
	return 0, false, nil
}

func (t *ExecTool) Execute(args map[string]interface{}) ToolResult {
	command, ok := args["command"].(string)
	if !ok || command == "" {
		return ToolResult{Error: "command is required"}
	}

	// Coached redirect, not a silent block: the command is reported as not run,
	// with the correct tool call spelled out. Returned as Output (not Error) so
	// it is not retried three times; the loop treats the prefix as a wobble.
	if t.RedirectGitWrites {
		if sub := detectGitWriteCommand(command); sub != "" {
			return ToolResult{Output: t.gitRedirectMessage(sub)}
		}
	}

	override, hasOverride, err := execTimeoutOverride(args)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	timeout := t.Timeout
	if hasOverride {
		timeout = override
	}

	parent := t.Ctx
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return ToolResult{Error: "command not run: the turn was stopped"}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	start := time.Now()
	cmd := ShellCommand(ctx, command)
	// Root exec in the workspace, consistent with read/write/edit. Without this,
	// exec runs in the agent process's cwd — which is the workspace only in the
	// production sandbox (WORKDIR=/workspace); under the benchmark harness the
	// process cwd is elsewhere, so every relative ls/cat/sed/git the model runs
	// fails and it can never find or change the repo. Empty WorkDir preserves the
	// old default-cwd behavior for non-workspace callers.
	if t.WorkDir != "" {
		cmd.Dir = t.WorkDir
	}
	cmd.Env = ChildEnv()
	// The timeout has to bound the call, not just the shell. On timeout the
	// whole process group is killed; and once the shell is gone (finished or
	// killed) the output pipes are given execWaitDelay before they are
	// closed, so a process the command left in the background cannot hold
	// the call open by holding the pipe.
	ownProcessGroup(cmd)
	cmd.WaitDelay = execWaitDelay
	// Output is captured into a bounded buffer: `yes` must not be able to
	// grow the server's memory until the timeout fires.
	capture := &boundedBuffer{max: execCaptureLimit}
	cmd.Stdout = capture
	cmd.Stderr = capture
	runErr := cmd.Run()
	leftBackground := errors.Is(runErr, exec.ErrWaitDelay)
	if leftBackground {
		// The command itself finished; something it started is still
		// running. That is not a failure of the command.
		runErr = nil
	}
	out := capture.Bytes()
	duration := time.Since(start)
	byteCount := capture.Total()
	exitCode := 0
	if runErr != nil {
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	if ctx.Err() == context.DeadlineExceeded && exitCode < 0 {
		exitCode = 124
	}

	output := headTailElide(out, t.MaxOutput)
	footer := fmt.Sprintf("[exit:%d | %.1fs | %d bytes]", exitCode, duration.Seconds(), byteCount)
	if capture.Dropped() > 0 {
		footer += fmt.Sprintf("\n[exec: output past the first %d bytes was not kept (%d bytes dropped)]", execCaptureLimit, capture.Dropped())
	}
	if leftBackground {
		footer += "\n[exec: the command returned but left a process running in the background; its later output is not captured]"
	}
	output = output + "\n" + footer

	if parent.Err() != nil {
		return ToolResult{
			Output: output,
			Error:  "command stopped: the turn was stopped while it was running",
		}
	}
	if ctx.Err() == context.DeadlineExceeded {
		// Coach the override instead of a bare timeout: a model stuck at the
		// 30s default can raise the bound itself up to 600s for a real
		// build/test run rather than falling into nohup+sleep loops.
		hint := fmt.Sprintf(" (pass timeout_sec up to %d for longer builds/tests)", execMaxTimeout)
		return ToolResult{
			Output: output,
			Error:  fmt.Sprintf("command timed out after %s%s", timeout, hint),
		}
	}
	if runErr != nil {
		return ToolResult{
			Output: output,
			Error:  strings.TrimSpace(runErr.Error()),
		}
	}
	return ToolResult{Output: output}
}

// execWaitDelay is how long the output pipes stay open after the shell has
// exited or been killed.
const execWaitDelay = 2 * time.Second

// execCaptureLimit bounds the output kept in memory for one command. The
// model sees far less (headTailElide); this is the ceiling on what the
// server will hold while the command runs.
const execCaptureLimit = 4 << 20

// boundedBuffer keeps the first max bytes written and counts the rest.
type boundedBuffer struct {
	mu    sync.Mutex
	buf   []byte
	max   int
	total int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += len(p)
	if room := b.max - len(b.buf); room > 0 {
		if len(p) > room {
			b.buf = append(b.buf, p[:room]...)
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}

func (b *boundedBuffer) Total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

func (b *boundedBuffer) Dropped() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total - len(b.buf)
}
