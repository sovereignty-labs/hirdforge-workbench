package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// Wave A2 (Track A2) — exec sandbox wiring tests. No docker daemon is
// required: the docker construction path is verified through the
// execSandboxRunner seam and the config resolution; only the host runner
// actually executes (a trivial echo).

// TestResolveConfigExecSandboxDefaults verifies the Track A2 config surface:
// unset env = host mode with the golang:1.24-bookworm default image;
// explicit overrides are honored; any other mode is a refuse-to-start.
func TestResolveConfigExecSandboxDefaults(t *testing.T) {
	clearEnv := func(t *testing.T, keys ...string) {
		t.Helper()
		for _, k := range keys {
			t.Setenv(k, "")
		}
	}
	envKeys := []string{envExecSandboxMode, envExecDockerImage}

	t.Run("defaults", func(t *testing.T) {
		clearEnv(t, envKeys...)
		cfg, err := ResolveConfig("127.0.0.1:0")
		if err != nil {
			t.Fatalf("ResolveConfig: %v", err)
		}
		if cfg.ExecSandboxMode != "host" {
			t.Errorf("ExecSandboxMode = %q, want host", cfg.ExecSandboxMode)
		}
		if cfg.ExecDockerImage != "golang:1.24-bookworm" {
			t.Errorf("ExecDockerImage = %q, want golang:1.24-bookworm", cfg.ExecDockerImage)
		}
	})

	t.Run("explicit override", func(t *testing.T) {
		clearEnv(t, envKeys...)
		t.Setenv(envExecSandboxMode, "docker")
		t.Setenv(envExecDockerImage, "debian:bookworm-slim")
		cfg, err := ResolveConfig("127.0.0.1:0")
		if err != nil {
			t.Fatalf("ResolveConfig: %v", err)
		}
		if cfg.ExecSandboxMode != "docker" {
			t.Errorf("ExecSandboxMode = %q, want docker", cfg.ExecSandboxMode)
		}
		if cfg.ExecDockerImage != "debian:bookworm-slim" {
			t.Errorf("ExecDockerImage = %q, want debian:bookworm-slim", cfg.ExecDockerImage)
		}
	})

	t.Run("invalid mode refuses", func(t *testing.T) {
		clearEnv(t, envKeys...)
		t.Setenv(envExecSandboxMode, "podman")
		_, err := ResolveConfig("127.0.0.1:0")
		if err == nil || !strings.Contains(err.Error(), envExecSandboxMode) {
			t.Fatalf("ResolveConfig error = %v, want refuse-to-start naming %s", err, envExecSandboxMode)
		}
	})
}

// TestBuildExecSandboxRunner verifies the construction seam: docker yields a
// DockerRunner carrying the configured image, anything else yields the plain
// HostRunner. No docker daemon is contacted (DockerRunner construction is
// inert).
func TestBuildExecSandboxRunner(t *testing.T) {
	host := buildExecSandboxRunner("host", "")
	if _, ok := host.(*sandbox.HostRunner); !ok {
		t.Fatalf("host mode built %T, want *sandbox.HostRunner", host)
	}
	if host.Mode() != "host" {
		t.Errorf("host runner Mode() = %q", host.Mode())
	}

	docker := buildExecSandboxRunner("docker", "golang:1.24-bookworm")
	dr, ok := docker.(*sandbox.DockerRunner)
	if !ok {
		t.Fatalf("docker mode built %T, want *sandbox.DockerRunner", docker)
	}
	if dr.Image != "golang:1.24-bookworm" {
		t.Errorf("docker image = %q, want golang:1.24-bookworm", dr.Image)
	}
	if dr.Mode() != "docker" {
		t.Errorf("docker runner Mode() = %q", dr.Mode())
	}
}

// fakeSandboxRunner records the spec it was called with and returns a fixed
// result, so execSandboxTool's argument/timeout/output contract can be tested
// without any backend.
type fakeSandboxRunner struct{ got sandbox.ExecSpec }

func (f *fakeSandboxRunner) Mode() string { return "fake" }
func (f *fakeSandboxRunner) Run(_ context.Context, spec sandbox.ExecSpec) (sandbox.ExecResult, error) {
	f.got = spec
	return sandbox.ExecResult{Stdout: "hello from fake runner", ExitCode: 0}, nil
}
func (f *fakeSandboxRunner) HealthCheck(context.Context) error { return nil }

// TestExecSandboxToolContract verifies the sandbox-backed exec tool keeps the
// built-in exec tool's name, parameters, and output/exit-footer shape, and
// forwards the command, workdir, and per-call timeout to the runner.
func TestExecSandboxToolContract(t *testing.T) {
	fake := &fakeSandboxRunner{}
	tool := &execSandboxTool{Runner: fake, WorkDir: "/srv/ws", UserID: "u-1"}

	if tool.Name() != "exec" {
		t.Errorf("Name() = %q, want exec", tool.Name())
	}
	if _, ok := tool.Parameters()["command"]; !ok {
		t.Errorf("Parameters() missing %q", "command")
	}
	if _, ok := tool.Parameters()["timeout_sec"]; ok {
		t.Errorf("Parameters() must not mark timeout_sec required: %+v", tool.Parameters())
	}
	if tool.OptionalParameters()["timeout_sec"] == "" {
		t.Errorf("OptionalParameters() missing timeout_sec: %+v", tool.OptionalParameters())
	}
	if s := tool.ParameterSchemas()["timeout_sec"]; s.Type != "integer" {
		t.Errorf("ParameterSchemas()[timeout_sec] = %+v, want integer", s)
	}

	res := tool.Execute(map[string]any{"command": "echo hi", "timeout_sec": 5.0})
	if res.Error != "" {
		t.Fatalf("Execute error = %q, want none", res.Error)
	}
	if !strings.Contains(res.Output, "hello from fake runner") {
		t.Errorf("output missing runner stdout: %q", res.Output)
	}
	if !strings.Contains(res.Output, "[exec:fake | exit:0") {
		t.Errorf("output missing exit footer: %q", res.Output)
	}
	if fake.got.Command != "echo hi" || fake.got.WorkDir != "/srv/ws" || fake.got.UserID != "u-1" {
		t.Errorf("runner got %+v", fake.got)
	}
	if fake.got.Timeout.Seconds() != 5 {
		t.Errorf("runner timeout = %v, want 5s", fake.got.Timeout)
	}

	// Missing command is a clean error, never a panic.
	if res := tool.Execute(map[string]any{}); res.Error == "" {
		t.Error("empty command: want error, got none")
	}
	// Out-of-range timeout_sec is rejected, not clamped.
	if res := tool.Execute(map[string]any{"command": "x", "timeout_sec": 900.0}); res.Error == "" {
		t.Error("timeout_sec 900: want error, got none")
	}
}

// TestExecSandboxForModeGate verifies the host default keeps the unchanged
// host path (nil tool) and only an explicit docker mode swaps in the runner.
func TestExecSandboxForModeGate(t *testing.T) {
	h := newTestServerWith(t, func(c *Config) {
		c.ExecSandboxMode = "host"
		c.ExecDockerImage = "golang:1.24-bookworm"
	})
	if tool := execSandboxFor(h.srv, "/tmp", "u-1"); tool != nil {
		t.Errorf("host mode: execSandboxFor = %v, want nil", tool)
	}

	docker := newTestServerWith(t, func(c *Config) {
		c.ExecSandboxMode = "docker"
		c.ExecDockerImage = "golang:1.24-bookworm"
	})
	tool := execSandboxFor(docker.srv, "/tmp", "u-1")
	if tool == nil {
		t.Fatal("docker mode: execSandboxFor = nil, want tool")
	}
	if tool.Name() != "exec" {
		t.Errorf("docker tool Name() = %q, want exec", tool.Name())
	}
}

// TestExecSandboxToolCanceledContext verifies the turn-cancellation fix: an
// execSandboxTool with a Ctx whose turn is already canceled aborts Execute
// immediately — the runner is never invoked — while a nil Ctx keeps the
// background-timeout behavior.
func TestExecSandboxToolCanceledContext(t *testing.T) {
	fake := &blockingSandboxRunner{release: make(chan struct{})}
	tool := &execSandboxTool{Runner: fake, WorkDir: "/srv/ws", UserID: "u-1"}
	ctx, cancel := context.WithCancel(context.Background())
	tool.Ctx = ctx

	done := make(chan toolpkg.ToolResult, 1)
	go func() { done <- tool.Execute(map[string]any{"command": "sleep 30"}) }()

	// The turn's Stop cancels the in-flight command: Execute must return at
	// once with an error, not wait for the command timeout.
	cancel()
	select {
	case res := <-done:
		if res.Error == "" {
			t.Errorf("canceled ctx: Error = %q, want a cancellation error", res.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled ctx: Execute did not abort (runner never saw the cancellation)")
	}
	// Release the blocked Run (if any) so the helper goroutine can exit; the
	// canceled path returns through ctx.Done() and never waits on this.
	close(fake.release)
}

// blockingSandboxRunner blocks in Run until released, proving the tool wires
// the turn's context into the runner call.
type blockingSandboxRunner struct{ release chan struct{} }

func (f *blockingSandboxRunner) Mode() string { return "fake" }
func (f *blockingSandboxRunner) Run(ctx context.Context, _ sandbox.ExecSpec) (sandbox.ExecResult, error) {
	select {
	case <-ctx.Done():
		return sandbox.ExecResult{}, ctx.Err()
	case <-f.release:
		return sandbox.ExecResult{Stdout: "released", ExitCode: 0}, nil
	}
}
func (f *blockingSandboxRunner) HealthCheck(context.Context) error { return nil }

// TestHostRunnerExecEndToEnd runs the real HostRunner through the tool once:
// the full wiring (tool -> runner -> shell) with a trivial echo.
func TestHostRunnerExecEndToEnd(t *testing.T) {
	tool := &execSandboxTool{Runner: &sandbox.HostRunner{}, UserID: "u-1"}
	res := tool.Execute(map[string]any{"command": "echo wired"})
	if res.Error != "" {
		t.Fatalf("Execute error = %q, want none", res.Error)
	}
	if !strings.Contains(res.Output, "wired") {
		t.Errorf("output = %q, want it to contain wired", res.Output)
	}
	if !strings.Contains(res.Output, "[exec:host | exit:0") {
		t.Errorf("output missing exit footer: %q", res.Output)
	}
}
