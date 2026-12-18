package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// Wave A2 (Track A2): exec sandbox wiring. The native loop keeps its host
// exec path byte-for-byte when ExecSandboxMode is "host" (the default);
// only an explicit "docker" swaps the exec tool for a pkg/sandbox-backed
// runner (hardened, per-call container).

const (
	// execSandboxDefaultTimeout mirrors the built-in exec tool's 30s default.
	execSandboxDefaultTimeout = 30 * time.Second
	// execSandboxOutputCap bounds what the model sees per call (the runner
	// itself caps raw capture; this keeps the context budget sane).
	execSandboxOutputCap = 30 * 1024
	// execSandboxMaxTimeout is the per-call timeout ceiling (mirrors
	// pkg/tools exec's 600s bound).
	execSandboxMaxTimeout = 600
)

// execSandboxRunner is the construction seam: tests swap it to inject a fake
// runner without a docker daemon. Production always uses buildExecSandboxRunner.
var execSandboxRunner = buildExecSandboxRunner

// buildExecSandboxRunner constructs the configured runner. "docker" yields a
// DockerRunner with the configured image; anything else (the default "host")
// yields the plain HostRunner. Mode validation happens in ResolveConfig; this
// is the construction point only.
func buildExecSandboxRunner(mode, image string) sandbox.Runner {
	if mode == "docker" {
		return &sandbox.DockerRunner{Image: image}
	}
	return &sandbox.HostRunner{}
}

// execSandboxFor returns the sandbox-backed exec tool for a session when the
// config opts into docker exec, or nil to keep the unchanged host path.
func execSandboxFor(s *Server, workDir, userID string) toolpkg.Tool {
	if s.cfg.ExecSandboxMode != "docker" {
		return nil
	}
	return &execSandboxTool{
		Runner:  execSandboxRunner(s.cfg.ExecSandboxMode, s.cfg.ExecDockerImage),
		WorkDir: workDir,
		UserID:  userID,
		Timeout: execSandboxDefaultTimeout,
	}
}

// execSandboxTool is the exec tool shape (same name, parameters, and
// output/exit contract as pkg/tools.ExecTool) executing through a
// sandbox.Runner instead of a bare host shell.
type execSandboxTool struct {
	Runner  sandbox.Runner
	WorkDir string
	UserID  string
	Timeout time.Duration
	// Ctx is the turn's context (set by the native harness): cancelling the
	// turn cancels the in-flight sandbox exec immediately. Nil falls back to
	// context.Background (non-turn callers, tests).
	Ctx context.Context
}

func (t *execSandboxTool) Name() string { return "exec" }

func (t *execSandboxTool) Description() string {
	return "Run a shell command in the workspace inside the sandboxed exec backend (" + t.Runner.Mode() + "); returns stdout+stderr with an exit footer. An optional timeout_sec argument (1-600 seconds) extends the default 30s timeout. Use for builds, tests, formatters."
}

func (t *execSandboxTool) Parameters() map[string]string {
	return map[string]string{
		"command": "The shell command to execute",
	}
}

func (t *execSandboxTool) OptionalParameters() map[string]string {
	return toolpkg.ExecOptionalParameters()
}

func (t *execSandboxTool) ParameterSchemas() map[string]toolpkg.PropertySchema {
	return toolpkg.ExecParameterSchemas()
}

// execSandboxTimeout parses the optional per-call timeout_sec argument,
// validated into 1..600 seconds (out of range is an error, never clamped —
// the same convention as the host exec tool).
func execSandboxTimeout(args map[string]interface{}) (time.Duration, bool, error) {
	v, ok := args["timeout_sec"]
	if !ok || v == nil {
		return 0, false, nil
	}
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int:
		f = float64(n)
	default:
		return 0, false, fmt.Errorf("timeout_sec must be a number of seconds")
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 1 || f > execSandboxMaxTimeout {
		return 0, false, fmt.Errorf("timeout_sec must be between 1 and %d seconds", execSandboxMaxTimeout)
	}
	return time.Duration(f * float64(time.Second)), true, nil
}

// Execute implements toolpkg.Tool: same argument surface and result shape as
// the built-in exec tool, executed through the sandbox runner.
func (t *execSandboxTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	command, ok := args["command"].(string)
	if !ok || command == "" {
		return toolpkg.ToolResult{Error: "command is required"}
	}
	override, hasOverride, err := execSandboxTimeout(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	timeout := t.Timeout
	if hasOverride {
		timeout = override
	}
	if timeout <= 0 {
		timeout = execSandboxDefaultTimeout
	}

	// The command timeout derives from the turn's context so a Stop cancels
	// the Docker sandbox exec immediately (nil Ctx: engine/tests use
	// context.Background, matching the previous behavior exactly).
	parent := context.Background()
	if t.Ctx != nil {
		parent = t.Ctx
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	start := time.Now()
	res, runErr := t.Runner.Run(ctx, sandbox.ExecSpec{
		Command: command,
		WorkDir: t.WorkDir,
		UserID:  t.UserID,
		Timeout: timeout,
	})

	out := res.Stdout
	if res.Stderr != "" {
		out = strings.TrimSpace(out + "\n" + res.Stderr)
	}
	if len(out) > execSandboxOutputCap {
		head := execSandboxOutputCap * 6 / 10
		tail := execSandboxOutputCap - head
		out = out[:head] +
			fmt.Sprintf("\n\n...[truncated %d bytes — head+tail kept]...\n\n", len(out)-execSandboxOutputCap) +
			out[len(out)-tail:]
	}
	footer := fmt.Sprintf("[exec:%s | exit:%d | %.1fs]", t.Runner.Mode(), res.ExitCode, time.Since(start).Seconds())
	if res.TimedOut {
		footer += " | timed out"
	}
	output := out + "\n" + footer

	if ctx.Err() == context.DeadlineExceeded {
		return toolpkg.ToolResult{Output: output, Error: fmt.Sprintf("command timed out after %s (pass timeout_sec up to %d for longer builds/tests)", timeout, execSandboxMaxTimeout)}
	}
	if runErr != nil {
		return toolpkg.ToolResult{Output: output, Error: strings.TrimSpace(runErr.Error())}
	}
	return toolpkg.ToolResult{Output: output}
}
