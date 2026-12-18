package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// The OSS CLI harness adapters (Wave 1C): thin subprocess drivers for
// external coding CLIs that speak their own event stream (Codex CLI's NDJSON
// `codex exec --json`, Gemini CLI's `--output-format json`). They follow the
// ACP driver's contract: the thread's worktree is the command's Dir, the
// child environment is scrubbed of the server's own credentials and TLS
// material (tools.ChildEnv), a cancelled context stops the whole process
// group, and a missing binary is a loud "not installed", never a silent
// fall back.
//
// These CLIs run their own tool loops unattended, so every effect they
// perform is reported as unrouted (§6.2): TurnIO.Unrouted flags it and the
// turn records no gate evidence, which is what the Settings guarantee badge
// is measured from.

// ossCLIDriver describes how to launch one external CLI.
type ossCLIDriver struct {
	// ID and Name identify the harness in the registry.
	ID   string
	Name string
	// Binary is the executable looked up on PATH.
	Binary string
	// Homepage is shown on the settings page.
	Homepage string
	// License is shown on the settings page.
	License string
	// BaseArgs are the fixed leading arguments (codex: exec --json).
	BaseArgs []string
	// ModelFlag is the CLI flag used to pass spec.Model (default "--model").
	ModelFlag string
	// VersionArgs fetch the CLI's version for the probe (default: --version).
	VersionArgs []string
	// AuthHint tells the operator how to sign the CLI in.
	AuthHint string
	// ReauthMode advertises how the CLI is authenticated (e.g. "cli") so
	// smartDefaultHarness and Settings distinguish signed-in vs signed-out
	// CLI harnesses when AuthProbe is set.
	ReauthMode string
	// AuthProbe optionally checks whether live credentials are present for
	// the installed CLI binary. Called only when the binary probes ready,
	// under a tight timeout (<= 2s), and cached under probeTTL.
	AuthProbe func(ctx context.Context, binPath string) (configured bool)
	// PromptArgs turns the prompt into trailing argv (the default is a
	// single trailing prompt argument).
	PromptArgs func(prompt string) []string
	// NewStream builds one turn's line consumer. The returned function
	// consumes one line of stdout and reports what to stream; done is set
	// when a line carries the turn's final answer. A fresh consumer per
	// turn lets the parser keep state (a pretty-printed JSON document
	// spans lines). Nil uses the plain-text fallback.
	NewStream func() func(line []byte, text func(string), done func(string))
	// NewStreamWithIO builds one turn's line consumer that can also emit
	// structured tool frames through the turn's TurnIO (command_execution
	// tool_start/tool_end instead of raw "$ cmd" prose). When nil, the
	// harness derives it from NewStream; drivers that want tool frames set
	// it. done is set when a line carries the turn's final answer.
	NewStreamWithIO func(io harness.TurnIO, done func(string)) func(line []byte, text func(string))
	// ModeArgs adapts argv to the turn's mode. mode is spec.Mode; base is
	// the driver's fixed BaseArgs. It returns the mode's extra leading
	// args and the (possibly narrowed) base args: a read-only review mode
	// may drop write-capable flags the driver would otherwise pass (e.g.
	// gemini's --yolo) and add safe ones (codex's --sandbox read-only).
	ModeArgs func(mode string, base []string) (extra, baseOut []string)
	// MCPArgs optionally translates spec.MCPServers into CLI argv flags and
	// extra child-process environment variables ("KEY=VALUE"). Drivers that
	// wire Workbench's per-turn MCP bridge (such as codex-cli) set this hook;
	// secrets such as bearer tokens MUST be passed via extraEnv rather than
	// argv so they never appear in process listings.
	MCPArgs func(mode string, servers []harness.MCPServer) (extraArgs, extraEnv []string)
}

// ossCLIHarness runs one external CLI as a subprocess per turn. Safe for
// concurrent RunTurn calls on different threads.
type ossCLIHarness struct {
	d ossCLIDriver

	mu       sync.Mutex
	probed   harness.Info
	probedAt time.Time
	probeErr error
	probeTTL time.Duration
	lookPath func(string) (string, error)
	// wedgeTimeout is the post-EOF wedge watchdog's patience for a stuck
	// descendant that keeps the stdout pipe open past the CLI's exit.
	// 0 uses defaultWedgeTimeout; tests set it low for a fast watchdog.
	wedgeTimeout time.Duration
}

var _ harness.Harness = (*ossCLIHarness)(nil)

// ossCLILookPath is the PATH lookup used by NewOSSCLIHarness. Tests pin it
// (var hook, mirroring loadBuiltinHarnessManifests) so host-installed
// codex/gemini binaries never leak into smart-default or chat unit tests.
var ossCLILookPath = exec.LookPath

// NewOSSCLIHarness builds the adapter for one driver description.
func NewOSSCLIHarness(d ossCLIDriver) *ossCLIHarness {
	if len(d.VersionArgs) == 0 {
		d.VersionArgs = []string{"--version"}
	}
	if d.PromptArgs == nil {
		d.PromptArgs = func(prompt string) []string { return []string{prompt} }
	}
	if d.NewStream == nil {
		d.NewStream = func() func(line []byte, text func(string), done func(string)) {
			return defaultOSSStreamParse
		}
	}
	if d.NewStreamWithIO == nil {
		d.NewStreamWithIO = func(io harness.TurnIO, done func(string)) func(line []byte, text func(string)) {
			stream := d.NewStream()
			return func(line []byte, text func(string)) {
				stream(line, text, done)
			}
		}
	}
	if d.ModelFlag == "" {
		d.ModelFlag = "--model"
	}
	return &ossCLIHarness{d: d, probeTTL: 60 * time.Second, lookPath: ossCLILookPath, wedgeTimeout: defaultWedgeTimeout}
}

// defaultWedgeTimeout is the post-EOF wedge watchdog's patience for a
// descendant that keeps the stdout pipe open past the CLI's exit. 3s was
// too short: slow-shutdown CLIs got falsely SIGTERMed.
const defaultWedgeTimeout = 30 * time.Second

// ossAuthProbeTimeout bounds optional CLI auth probes during Probe() so a
// slow or hung CLI never stalls /api/v1/harnesses or smartDefaultHarness.
const ossAuthProbeTimeout = 2 * time.Second

func (h *ossCLIHarness) ID() string { return h.d.ID }

// Probe reports whether the CLI is installed and its version. Results are
// cached for probeTTL; a missing binary is not_installed, not an error.
func (h *ossCLIHarness) Probe(ctx context.Context) (harness.Info, error) {
	h.mu.Lock()
	if time.Since(h.probedAt) < h.probeTTL && h.probeErr == nil && h.probed.Status != "" {
		out := h.probed
		h.mu.Unlock()
		return out, nil
	}
	h.mu.Unlock()

	info := harness.Info{ID: h.d.ID, Name: h.d.Name, Driver: "oss-cli", Homepage: h.d.Homepage, License: h.d.License, AuthHint: h.d.AuthHint}
	bin, err := h.lookPath(h.d.Binary)
	if err != nil {
		info.Status = harness.StatusNotInstalled
		info.Error = fmt.Sprintf("%s is not installed (%s not found on PATH)", h.d.Name, h.d.Binary)
	} else {
		vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(vctx, bin, h.d.VersionArgs...)
		cmd.Dir = os.TempDir()
		cmd.Env = tools.ChildEnv()
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = nil
		if err := cmd.Run(); err != nil {
			info.Status = harness.StatusError
			info.Error = fmt.Sprintf("%s --version failed: %s", h.d.Binary, err.Error())
		} else {
			info.Status = harness.StatusReady
			info.Version = firstLine(out.String())
			if h.d.AuthProbe != nil {
				info.ReauthMode = h.d.ReauthMode
				probeCtx, probeCancel := context.WithTimeout(ctx, ossAuthProbeTimeout)
				info.AuthConfigured = h.d.AuthProbe(probeCtx, bin)
				probeCancel()
			}
		}
	}
	h.mu.Lock()
	h.probed, h.probedAt, h.probeErr = info, time.Now(), nil
	h.mu.Unlock()
	return info, nil
}

// RunTurn runs one turn: the CLI in the thread's worktree, streaming its
// output frames, stopped cleanly when ctx is cancelled.
func (h *ossCLIHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (res harness.TurnResult, err error) {
	if spec.Workdir == "" {
		return harness.TurnResult{}, errors.New("oss-cli harness: turn has no worktree")
	}
	bin, err := h.lookPath(h.d.Binary)
	if err != nil {
		return harness.TurnResult{}, fmt.Errorf("%s is not installed (%s not found on PATH)", h.d.Name, h.d.Binary)
	}

	argv := append([]string{}, h.d.BaseArgs...)
	if h.d.ModeArgs != nil {
		// A read-only review mode narrows the driver's flags (drop
		// write-capable ones, add safe ones) before the turn runs.
		extra, narrowed := h.d.ModeArgs(spec.Mode, argv)
		argv = append(append([]string{}, narrowed...), extra...)
	}
	if strings.TrimSpace(spec.Model) != "" {
		argv = append(argv, h.d.ModelFlag, strings.TrimSpace(spec.Model))
	}
	var mcpEnv []string
	if h.d.MCPArgs != nil && len(spec.MCPServers) > 0 {
		var mcpArgs []string
		mcpArgs, mcpEnv = h.d.MCPArgs(spec.Mode, spec.MCPServers)
		argv = append(argv, mcpArgs...)
	}
	argv = append(argv, h.d.PromptArgs(spec.Prompt)...)

	cmd := exec.Command(bin, argv...)
	cmd.Dir = spec.Workdir
	cmd.Env = tools.ChildEnv(mcpEnv...)
	// Its own process group, so a stop reaches every process it spawned.
	cmd.SysProcAttr = procGroupSysProcAttr()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return harness.TurnResult{}, err
	}
	stderr := &tailBuffer{max: 8 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return harness.TurnResult{}, fmt.Errorf("start %s: %w", h.d.Binary, err)
	}

	var (
		finalMu sync.Mutex
		final   strings.Builder
		text    = func(s string) { io.Text(s) }
	)
	// P0-4/P1-5: the scanner goroutine is the only writer of `final`, and
	// `waited` closes only after it has finished — so reading `final` after
	// <-waited needs no lock and is race-free. The old code also raced a
	// capacity-1 `done` channel read non-blockingly after the wait, which
	// kept the FIRST agent_message (commentary) instead of the final one.
	parse := h.d.NewStreamWithIO(io, func(s string) {
		finalMu.Lock()
		final.Reset()
		final.WriteString(s)
		finalMu.Unlock()
	})
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 1<<20), 1<<24)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		for scan.Scan() {
			parse(scan.Bytes(), text)
		}
	}()

	// cmd.Wait closes the stdout pipe descriptors, so it must not run while
	// the scanner still reads: the scanner reaches EOF when the CLI exits
	// (or is killed), and cmd.Wait follows it. The wedge watchdog breaks a
	// stuck descendant that keeps the stdout pipe open past the CLI's exit
	// (it never reaps: only cmd.Wait does). It is guarded by an atomic flag
	// set the moment the scan ends, checks that the CLI's own process is
	// really gone (or zombied) before signalling, and is stopped as soon as
	// cmd.Wait finishes, so a slow-shutdown CLI is never falsely SIGTERMed.
	var scanOver atomic.Bool
	wedgeEvery := h.wedgeTimeout
	if wedgeEvery <= 0 {
		wedgeEvery = defaultWedgeTimeout
	}
	// The timer is armed up front (NewTimer fires after wedgeEvery): the
	// watchdog below only Reset()s after a tick, so a timer disarmed here
	// would never fire and a wedged descendant holding stdout open past the
	// CLI's exit would never be reaped.
	wedge := time.NewTimer(wedgeEvery)
	defer wedge.Stop()
	waited := make(chan error, 1)
	go func() {
		<-scanDone
		scanOver.Store(true)
		wedge.Stop()
		waited <- cmd.Wait()
	}()
	wedgeQuit := make(chan struct{})
	defer close(wedgeQuit)
	go func() {
		for {
			select {
			case <-wedgeQuit:
				return
			case <-wedge.C:
				if scanOver.Load() {
					// The CLI is finished; no wedge left to break.
					return
				}
				// Only terminate when the CLI itself has exited (or
				// zombied): a still-running long turn is not a wedge.
				if procExited(cmd) {
					killGroup(cmd, 500*time.Millisecond)
				}
				wedge.Reset(wedgeEvery)
			}
		}
	}()

	var waitErr error
	select {
	case waitErr = <-waited:
	case <-ctx.Done():
		// The operator's stop: terminate the whole group, give it a grace
		// period, then kill. A forced kill is not quiet.
		killGroup(cmd, 2*time.Second)
		<-scanDone
		// scanDone closed: the scanner goroutine (the only writer of
		// `final`) has finished, so this read is race-free.
		finalMu.Lock()
		cancelledOut := final.String()
		finalMu.Unlock()
		return harness.TurnResult{
			Final:      cancelledOut,
			StopReason: "cancelled",
		}, nil
	}

	// However the turn ended, an unattended CLI performed its effects on
	// its own: flag them loudly rather than claiming a gate that never ran.
	io.Unrouted(harness.Unrouted{
		CallID: h.d.ID + "-turn",
		Kind:   "cli-turn",
		Title:  fmt.Sprintf("%s ran an unattended agent turn", h.d.Name),
	})

	if waitErr != nil {
		// The CLI exited nonzero: the turn failed with its stderr, never a
		// silent fall back to a partial answer.
		return harness.TurnResult{}, fmt.Errorf("%s exited: %w%s", h.d.Binary, waitErr, stderr.suffix())
	}
	if scan.Err() != nil {
		return harness.TurnResult{}, fmt.Errorf("read %s output: %w", h.d.Binary, scan.Err())
	}
	// <-waited returned, so <-scanDone has completed and the scanner
	// goroutine (the only writer of `final`) is done: this read is the
	// LAST agent_message the CLI emitted — the final answer, not the
	// first commentary chunk (the old racy done-channel bug).
	finalMu.Lock()
	gotFinal := final.Len() > 0
	out := final.String()
	finalMu.Unlock()
	if !gotFinal {
		// No structured final answer: the whole stdout is the answer.
		return harness.TurnResult{}, fmt.Errorf("%s produced no parseable output%s", h.d.Binary, stderr.suffix())
	}
	return harness.TurnResult{Final: out, Version: h.cachedVersion(context.WithoutCancel(ctx))}, nil
}

// cachedVersion is the probe's version when one is known, for the turn's
// record; "" otherwise.
func (h *ossCLIHarness) cachedVersion(ctx context.Context) string {
	info, err := h.Probe(ctx)
	if err != nil {
		return ""
	}
	return info.Version
}

// defaultOSSStreamParse handles a plain-text stream: everything is streamed
// as text and the last non-empty chunk becomes the final answer.
func defaultOSSStreamParse(line []byte, text func(string), done func(string)) {
	s := string(line)
	if strings.TrimSpace(s) == "" {
		return
	}
	text(s + "\n")
	done(s)
}

// jsonField parses one JSON object and returns the value of key when it is a
// string. Non-JSON lines are ignored, never fatal.
func jsonField(line []byte, key string) (string, bool) {
	if len(bytes.TrimSpace(line)) == 0 {
		return "", false
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok && s != ""
}

// killGroup signals the command's process tree: SIGTERM first, then SIGKILL
// after grace. It never calls cmd.Wait — only the dedicated waited goroutine
// does — so concurrent waits cannot deadlock the turn.
func killGroup(cmd *exec.Cmd, grace time.Duration) {
	if cmd.Process == nil {
		return
	}
	killProcGroup(cmd.Process.Pid, func() { time.Sleep(grace) })
}

// procExited reports whether cmd's process is gone or exited-but-unreaped.
func procExited(cmd *exec.Cmd) bool {
	if cmd.Process == nil {
		return true
	}
	return !procExists(cmd.Process.Pid)
}

// tailBuffer keeps the last max bytes of a child's stderr for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.max <= 0 {
		return len(p), nil
	}
	if len(p) >= t.max {
		// A single write at or beyond the cap: only its tail matters.
		t.buf.Reset()
		t.buf.Write(p[len(p)-t.max:])
		return len(p), nil
	}
	t.buf.Write(p)
	if t.buf.Len() > t.max {
		// Crossing the cap across writes: keep the trailing max bytes, not
		// the head. The old code indexed p with a post-reset t.buf.Len()
		// (0), producing a negative index panic on every >8 KiB stderr.
		tail := append([]byte(nil), t.buf.Bytes()[t.buf.Len()-t.max:]...)
		t.buf.Reset()
		t.buf.Write(tail)
	}
	return len(p), nil
}

func (t *tailBuffer) suffix() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.TrimSpace(t.buf.String())
	if s == "" {
		return ""
	}
	if len(s) > 400 {
		s = s[len(s)-400:]
	}
	return ": " + s
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
