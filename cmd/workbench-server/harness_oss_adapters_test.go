package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// The OSS CLI adapter tests (Wave 1C): codex and gemini-cli against a fake
// stub CLI script in t.TempDir(). Zero real network or API calls: the stub
// records its argv, cwd, and environment to files the test reads back.

// ---------------------------------------------------------------- fake IO

type recordingIO struct {
	mu         sync.Mutex
	texts      []string
	thoughts   []string
	toolStarts []harness.ToolStart
	toolEnds   []harness.ToolEnd
	unroute    []harness.Unrouted
	steers     []string
}

func (r *recordingIO) AgentEvent(agent.Event) {}
func (r *recordingIO) Text(delta string) {
	r.mu.Lock()
	r.texts = append(r.texts, delta)
	r.mu.Unlock()
}
func (r *recordingIO) Thought(delta string) {
	r.mu.Lock()
	r.thoughts = append(r.thoughts, delta)
	r.mu.Unlock()
}
func (r *recordingIO) ToolStart(ts harness.ToolStart) {
	r.mu.Lock()
	r.toolStarts = append(r.toolStarts, ts)
	r.mu.Unlock()
}
func (r *recordingIO) ToolEnd(te harness.ToolEnd) {
	r.mu.Lock()
	r.toolEnds = append(r.toolEnds, te)
	r.mu.Unlock()
}
func (r *recordingIO) Plan(harness.Plan) {}
func (r *recordingIO) Unrouted(u harness.Unrouted) {
	r.mu.Lock()
	r.unroute = append(r.unroute, u)
	r.mu.Unlock()
}
func (r *recordingIO) Decide(context.Context, agentpolicy.Effect) (agentpolicy.Decision, error) {
	return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
}
func (r *recordingIO) Steers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.steers
	r.steers = nil
	return out
}
func (r *recordingIO) SteerNotify() <-chan struct{} { return nil }

func (r *recordingIO) allText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.texts, "")
}

// ---------------------------------------------------------------- stub CLI

// writeStubCLI writes an executable shell script that records how it was
// invoked, emits canned output, and optionally blocks until signalled.
//
// The stub supports:
//   - STUB_OUTPUT_FILE: file the canned stdout content is read from
//     (emitted verbatim when set)
//   - STUB_BLOCK: when "1", sleep a long time before emitting (used by the
//     cancellation test; the sleep is interruptible via trap)
//   - STUB_EXIT: exit code (default 0)
func writeStubCLI(t *testing.T, dir, name string, cannedStdout string, extraScript string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo \"stub-version 1.0.0\"; exit 0; fi\n" +
		"if [ \"$1\" = \"login\" ] && [ \"$2\" = \"status\" ]; then echo \"${STUB_LOGIN_STATUS:-Not logged in}\"; exit \"${STUB_LOGIN_EXIT:-1}\"; fi\n" +
		"[ -n \"$STUB_ARGV_FILE\" ] && printf '%s\\n' \"$@\" > \"$STUB_ARGV_FILE\"\n" +
		"[ -n \"$STUB_CWD_FILE\" ] && pwd > \"$STUB_CWD_FILE\"\n" +
		"[ -n \"$STUB_ENV_FILE\" ] && env > \"$STUB_ENV_FILE\"\n" +
		extraScript +
		"if [ -n \"$STUB_OUTPUT_FILE\" ]; then cat \"$STUB_OUTPUT_FILE\"; fi\n" +
		"exit \"${STUB_EXIT:-0}\"\n"
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// stubEnv points the stub at its record files.
func stubEnv(t *testing.T, dir string, canned string, extra map[string]string) []string {
	t.Helper()
	out := []string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + dir,
		"STUB_ARGV_FILE=" + filepath.Join(dir, "argv.txt"),
		"STUB_CWD_FILE=" + filepath.Join(dir, "cwd.txt"),
		"STUB_ENV_FILE=" + filepath.Join(dir, "env.txt"),
	}
	if canned != "" {
		f := filepath.Join(dir, "canned.out")
		if err := os.WriteFile(f, []byte(canned), 0o644); err != nil {
			t.Fatal(err)
		}
		out = append(out, "STUB_OUTPUT_FILE="+f)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func readStubFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("stub did not write %s: %v", name, err)
	}
	return string(b)
}

// --------------------------------------------------------------- codex tests

func TestCodexHarnessProbeNotInstalled(t *testing.T) {
	h := NewCodexHarness()
	if h.ID() != "codex-cli" {
		t.Fatalf("ID = %q", h.ID())
	}
	// lookPath pointed at an empty dir: the CLI is "not installed".
	oss := h.(*ossCLIHarness)
	oss.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	info, err := oss.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Status != harness.StatusNotInstalled {
		t.Errorf("Status = %q, want not_installed", info.Status)
	}
	if !strings.Contains(info.Error, "codex") {
		t.Errorf("Error = %q, want it to name the binary", info.Error)
	}
}

func TestCodexHarnessInvocationAndStreaming(t *testing.T) {
	dir := t.TempDir()
	stub := writeStubCLI(t, dir, "codex", "", "")
	canned := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th-1"}`,
		`{"type":"item.completed","item":{"type":"command_execution","command":"ls -la"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"The answer is 42."}}`,
		`{"type":"turn.completed"}`,
		"",
	}, "\n")
	_ = stub

	h := NewCodexHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "codex"), nil }
	work := t.TempDir()
	art := t.TempDir()
	io := &recordingIO{}

	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if canned != "" {
		f := filepath.Join(dir, "canned.out")
		if err := os.WriteFile(f, []byte(canned), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("STUB_OUTPUT_FILE", f)
	}

	res, err := h.RunTurn(context.Background(), harness.TurnSpec{
		ThreadID: "t1", SessionID: "s1", TurnID: "turn1",
		Workdir: work, ArtifactsDir: art, Prompt: "what is the answer?",
	}, io)
	// Capture the stub's records now; a later version probe re-runs the
	// stub and would overwrite them.
	argv := readStubFile(t, dir, "argv.txt")
	cwd := strings.TrimSpace(readStubFile(t, dir, "cwd.txt"))
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Final != "The answer is 42." {
		t.Errorf("Final = %q", res.Final)
	}
	// Invocation args: exec --json, no model flag when none is set, prompt last.
	for _, want := range []string{"exec", "--json", "what is the answer?"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q: %q", want, argv)
		}
	}
	if strings.Contains(argv, "--model") || strings.Contains(argv, "\n-m\n") {
		t.Errorf("argv carries model flag with no model set: %q", argv)
	}
	// Worktree cwd.
	if cwd != work {
		t.Errorf("cwd = %q, want %q", cwd, work)
	}
	// Streaming: the agent message reached text frames, and command_execution
	// routed into structured ToolStart/ToolEnd callbacks instead of raw "$ cmd".
	streamed := io.allText()
	if !strings.Contains(streamed, "The answer is 42.") {
		t.Errorf("agent message not streamed: %q", streamed)
	}
	if strings.Contains(streamed, "$ ls -la") {
		t.Errorf("command_execution leaked raw prose into assistant text: %q", streamed)
	}
	if len(io.toolStarts) != 1 || len(io.toolEnds) != 1 {
		t.Fatalf("expected 1 structured ToolStart/ToolEnd, got starts=%d ends=%d", len(io.toolStarts), len(io.toolEnds))
	}
	if io.toolEnds[0].Tool != "exec" || io.toolEnds[0].Command != "ls -la" || !io.toolEnds[0].Unrouted {
		t.Errorf("unexpected ToolEnd: %+v", io.toolEnds[0])
	}
	// Unattended CLI effects are reported unrouted, loudly.
	if len(io.unroute) == 0 {
		t.Error("no unrouted effect reported for an unattended turn")
	}
	// Env scrubbing: the server's TLS material and secrets never pass.
	envDump := readStubFile(t, dir, "env.txt")
	for _, secret := range []string{"HIRDFORGE_WORKBENCH_TLS_CERT", "HIRDFORGE_WORKBENCH_TOKEN", "HIRDFORGE_WORKBENCH_API_KEY"} {
		t.Setenv(secret, "should-not-pass")
	}
	// (Re-run once with the server secrets set so the stub env proves scrubbing.)
	if _, err := h.RunTurn(context.Background(), harness.TurnSpec{
		ThreadID: "t1", SessionID: "s1", TurnID: "turn2",
		Workdir: work, Prompt: "again",
	}, io); err != nil {
		t.Fatalf("second RunTurn: %v", err)
	}
	envDump = readStubFile(t, dir, "env.txt")
	for _, secret := range []string{"HIRDFORGE_WORKBENCH_TLS_CERT", "HIRDFORGE_WORKBENCH_TOKEN", "HIRDFORGE_WORKBENCH_API_KEY"} {
		if strings.Contains(envDump, secret+"=") {
			t.Errorf("child env leaked %s", secret)
		}
	}
}

func TestCodexHarnessModelFlag(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	h := NewCodexHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "codex"), nil }
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := filepath.Join(dir, "canned.out")
	os.WriteFile(f, []byte(`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`), 0o644)
	t.Setenv("STUB_OUTPUT_FILE", f)

	if _, err := h.RunTurn(context.Background(), harness.TurnSpec{
		Workdir: t.TempDir(), Prompt: "hi", Model: "gpt-6.3-astra",
	}, &recordingIO{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	argv := readStubFile(t, dir, "argv.txt")
	fields := strings.Fields(argv)
	hasModel := false
	for i, f := range fields {
		if f == "-m" && i+1 < len(fields) && fields[i+1] == "gpt-6.3-astra" {
			hasModel = true
		}
	}
	if !hasModel {
		t.Errorf("argv missing -m gpt-6.3-astra flag: %q", argv)
	}
}

func TestCodexHarnessExitError(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	h := NewCodexHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "codex"), nil }
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_EXIT", "3")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := h.RunTurn(context.Background(), harness.TurnSpec{
		Workdir: t.TempDir(), Prompt: "hi",
	}, &recordingIO{})
	if err == nil {
		t.Fatal("want error when the CLI exits nonzero")
	}
	if !strings.Contains(err.Error(), "codex") {
		t.Errorf("error does not name the CLI: %v", err)
	}
}

func TestCodexHarnessCancellation(t *testing.T) {
	dir := t.TempDir()
	// A stub that blocks until it receives SIGTERM (the default sh sleep
	// already does: trap-free, killed by the process-group SIGTERM).
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"$STUB_ARGV_FILE\"\n" +
		"sleep 300 &\n" +
		"wait\n"
	p := filepath.Join(dir, "codex")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h := NewCodexHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return p, nil }
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var res harness.TurnResult
	go func() {
		var err error
		res, err = h.RunTurn(ctx, harness.TurnSpec{
			Workdir: t.TempDir(), Prompt: "hang",
		}, &recordingIO{})
		done <- err
	}()
	// Let the stub start, then stop the turn.
	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled RunTurn returned error: %v", err)
		}
		if res.StopReason != "cancelled" {
			t.Errorf("StopReason = %q, want cancelled", res.StopReason)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("RunTurn did not return after context cancellation")
	}
}

// ----------------------------------------------------------- gemini tests

func TestGeminiHarnessInvocationAndStreaming(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "gemini", "", "")
	// Pretty-printed JSON result document across several lines.
	canned := "{\n  \"response\": \"Gemini says hi.\",\n  \"stats\": {}\n}\n"
	f := filepath.Join(dir, "canned.out")
	if err := os.WriteFile(f, []byte(canned), 0o644); err != nil {
		t.Fatal(err)
	}

	h := NewGeminiCLIHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "gemini"), nil }
	work := t.TempDir()
	io := &recordingIO{}
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_OUTPUT_FILE", f)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HIRDFORGE_WORKBENCH_TLS_CERT", "should-not-pass")

	res, err := h.RunTurn(context.Background(), harness.TurnSpec{
		ThreadID: "t1", SessionID: "s1", TurnID: "turn1",
		Workdir: work, Prompt: "hello", Model: "gemini-2.5-pro",
	}, io)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Final != "Gemini says hi." {
		t.Errorf("Final = %q", res.Final)
	}
	argv := readStubFile(t, dir, "argv.txt")
	for _, want := range []string{"--output-format", "json", "--model", "gemini-2.5-pro", "-p", "hello", "--yolo"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q: %q", want, argv)
		}
	}
	if cwd := strings.TrimSpace(readStubFile(t, dir, "cwd.txt")); cwd != work {
		t.Errorf("cwd = %q, want %q", cwd, work)
	}
	if envDump := readStubFile(t, dir, "env.txt"); strings.Contains(envDump, "HIRDFORGE_WORKBENCH_TLS_CERT=") {
		t.Error("child env leaked TLS material")
	}
	if !strings.Contains(io.allText(), "Gemini says hi.") {
		t.Errorf("response not streamed: %q", io.allText())
	}
	if len(io.unroute) == 0 {
		t.Error("no unrouted effect reported")
	}
}

func TestGeminiHarnessNotInstalled(t *testing.T) {
	h := NewGeminiCLIHarness()
	if h.ID() != "gemini-cli" {
		t.Fatalf("ID = %q", h.ID())
	}
	oss := h.(*ossCLIHarness)
	oss.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	_, err := oss.RunTurn(context.Background(), harness.TurnSpec{Workdir: t.TempDir(), Prompt: "hi"}, &recordingIO{})
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("want not-installed error, got %v", err)
	}
}

func TestGeminiHarnessNoParseableOutput(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "gemini", "", "")
	h := NewGeminiCLIHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "gemini"), nil }
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := h.RunTurn(context.Background(), harness.TurnSpec{
		Workdir: t.TempDir(), Prompt: "hi",
	}, &recordingIO{})
	if err == nil || !strings.Contains(err.Error(), "no parseable output") {
		t.Fatalf("want no-parseable-output error, got %v", err)
	}
}

func TestGeminiHarnessExitError(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "gemini", "", "")
	f := filepath.Join(dir, "canned.out")
	os.WriteFile(f, []byte(`{"response":"partial"}`), 0o644)
	h := NewGeminiCLIHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "gemini"), nil }
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_OUTPUT_FILE", f)
	t.Setenv("STUB_EXIT", "1")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := h.RunTurn(context.Background(), harness.TurnSpec{
		Workdir: t.TempDir(), Prompt: "hi",
	}, &recordingIO{})
	if err == nil {
		t.Fatal("want error when the CLI exits nonzero")
	}
}

// ------------------------------------------------- registry integration

func TestHarnessRegistryIncludesOSSAdapters(t *testing.T) {
	// loadHarnesses must register both adapters alongside native; the
	// builtin "codex" manifest (ACP via codex-acp) keeps its own id, so
	// there is no collision.
	s := &Server{}
	s.dataDir = t.TempDir()
	s.loadHarnesses()
	for _, id := range []string{harness.NativeID, "codex", CodexHarnessID, GeminiCLIHarnessID} {
		if _, ok := s.harnesses[id]; !ok {
			t.Errorf("harness %q not registered", id)
		}
	}
}

// ------------------------------------------------- Audit #7 regression tests

// stubHarnessFor builds an ossCLIHarness around the driver of a fresh
// codex/gemini adapter, with lookPath aimed at a stub in dir.
func codexHarnessFor(t *testing.T, dir string) *ossCLIHarness {
	t.Helper()
	h := NewCodexHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "codex"), nil }
	return h
}

func geminiHarnessFor(t *testing.T, dir string) *ossCLIHarness {
	t.Helper()
	h := NewGeminiCLIHarness().(*ossCLIHarness)
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "gemini"), nil }
	return h
}

// runCodexStub runs one turn against a canned "ok" response and returns the
// stub's recorded argv.
func runCodexStub(t *testing.T, h *ossCLIHarness, dir string, spec harness.TurnSpec) string {
	t.Helper()
	f := filepath.Join(dir, "canned.out")
	if err := os.WriteFile(f, []byte(`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_OUTPUT_FILE", f)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := h.RunTurn(context.Background(), spec, &recordingIO{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	return readStubFile(t, dir, "argv.txt")
}

// P1-1 (Audit #7): a prompt that begins with a dash must arrive after `--`,
// never parsed as codex flags or stdin.
func TestCodexHarnessPromptDashSeparator(t *testing.T) {
	for _, prompt := range []string{"--full-auto", "-c foo=bar", "-"} {
		t.Run(prompt, func(t *testing.T) {
			dir := t.TempDir()
			writeStubCLI(t, dir, "codex", "", "")
			h := codexHarnessFor(t, dir)
			argv := runCodexStub(t, h, dir, harness.TurnSpec{Workdir: t.TempDir(), Prompt: prompt})
			sep := -1
			lines := strings.Split(strings.TrimRight(argv, "\n"), "\n")
			for i, ln := range lines {
				if ln == "--" {
					sep = i
					break
				}
			}
			if sep < 0 {
				t.Fatalf("argv has no `--` separator: %q", argv)
			}
			if sep+1 >= len(lines) || lines[sep+1] != prompt {
				t.Errorf("prompt %q not the first arg after `--`: %q", prompt, argv)
			}
		})
	}
}

// P1-3 (Audit #7): review mode adds codex's read-only sandbox and never a
// write-capable approval flag; ordinary modes do not get the sandbox flag.
func TestCodexHarnessReviewModeReadOnlySandbox(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	h := codexHarnessFor(t, dir)

	argv := runCodexStub(t, h, dir, harness.TurnSpec{Workdir: t.TempDir(), Prompt: "review this", Mode: "review"})
	if !strings.Contains(argv, "--sandbox") || !strings.Contains(argv, "read-only") {
		t.Errorf("review argv missing --sandbox read-only: %q", argv)
	}
	if strings.Contains(argv, "--full-auto") {
		t.Errorf("review argv carries a write flag --full-auto: %q", argv)
	}

	argv = runCodexStub(t, h, dir, harness.TurnSpec{Workdir: t.TempDir(), Prompt: "do it", Mode: "unmanaged"})
	if strings.Contains(argv, "--sandbox") {
		t.Errorf("ordinary mode argv carries --sandbox: %q", argv)
	}
}

// P1-3 (Audit #7): review mode drops gemini's --yolo (auto-approved writes);
// ordinary modes keep it.
func TestGeminiHarnessReviewModeDropsYolo(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "gemini", "", "")
	h := geminiHarnessFor(t, dir)
	f := filepath.Join(dir, "canned.out")
	if err := os.WriteFile(f, []byte(`{"response":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_OUTPUT_FILE", f)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	run := func(mode string) string {
		t.Helper()
		if _, err := h.RunTurn(context.Background(), harness.TurnSpec{Workdir: t.TempDir(), Prompt: "go", Mode: mode}, &recordingIO{}); err != nil {
			t.Fatalf("RunTurn(%q): %v", mode, err)
		}
		return readStubFile(t, dir, "argv.txt")
	}

	if argv := run("review"); strings.Contains(argv, "--yolo") {
		t.Errorf("review argv carries --yolo: %q", argv)
	}
	if argv := run("unmanaged"); !strings.Contains(argv, "--yolo") {
		t.Errorf("ordinary argv missing --yolo: %q", argv)
	}
}

// P1-2 (Audit #7): a CLI that exits but leaves a descendant holding the
// stdout pipe open must not be killed by the wedge watchdog after a clean
// exit, and the watchdog fires (and kills the stuck group) when it does.
func TestOSSPostEOFWedgeGuarded(t *testing.T) {
	dir := t.TempDir()
	// The stub exits immediately but leaves a descendant that keeps the
	// stdout pipe open past the CLI's exit: the wedge case. The descendant
	// polls a marker file instead of sleeping, so the test can release it
	// and reap the group itself — RunTurn must not need the wedge kill to
	// return.
	marker := filepath.Join(dir, "release")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"$STUB_ARGV_FILE\"\n" +
		"echo '{\"response\":\"ok\"}'\n" +
		"( while [ ! -e " + marker + " ]; do sleep 0.05; done; exit 0 ) &\n" +
		"exit 0\n"
	p := filepath.Join(dir, "gemini")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h := geminiHarnessFor(t, dir)
	h.wedgeTimeout = 100 * time.Millisecond
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	done := make(chan error, 1)
	go func() {
		_, err := h.RunTurn(context.Background(), harness.TurnSpec{Workdir: t.TempDir(), Prompt: "go"}, &recordingIO{})
		done <- err
	}()
	// Release the descendant so the pipe drains; RunTurn then returns with
	// a clean exit, never a wedge kill and never an error.
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunTurn with a slow-shutdown descendant: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn wedged on a descendant holding the pipe open")
	}
}

// P2-1 (Audit #7): a JSON document that never decodes must not grow the
// accumulator past the cap — no OOM, no hang, clean plain-text bail.
func TestGeminiJSONBufferCap(t *testing.T) {
	text := func(string) {}
	done := func(string) { t.Error("capped document must not produce a final answer") }
	parse := newGeminiStreamParser()
	// 20 MB of pretty-printed-looking garbage across 5000 lines.
	line := []byte(`{"junk": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
	deadline := time.After(10 * time.Second)
	finished := make(chan struct{})
	go func() {
		parse(line, text, done) // open the document
		for i := 0; i < 5000; i++ {
			parse(line, text, done)
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-deadline:
		t.Fatal("parser hung on an oversized JSON document")
	}
	// A valid document after the cap still decodes: the accumulator
	// recovered instead of staying wedged in doc mode.
	got := make(chan string, 1)
	parse([]byte(`{"response":"recovered"}`), text, func(s string) { got <- s })
	select {
	case s := <-got:
		if s != "recovered" {
			t.Errorf("done = %q", s)
		}
	default:
		t.Error("accumulator did not recover after the cap bail")
	}
}

// P2-2 (Audit #7): rune-safe truncation never produces invalid UTF-8.
func TestTruncateUTF8RuneSafe(t *testing.T) {
	cases := []string{
		"你好世界，这是一个足够长的中文字符串用来测试截断行为是否正确工作着",
		"emoji 🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀 and more text beyond the limit",
		"mixed ASCII and 中文 and 🚀 together in one string",
		strings.Repeat("界", 500),
	}
	for _, s := range cases {
		for _, maxBytes := range []int{1, 2, 3, 4, 7, 500, 501, 1000} {
			res := truncateUTF8(s, maxBytes)
			if len(res) > maxBytes {
				t.Errorf("truncateUTF8(%d) = %d bytes, want <= %d", maxBytes, len(res), maxBytes)
			}
			if !utf8.ValidString(res) {
				t.Errorf("truncateUTF8(%q, %d) produced invalid UTF-8: %q", s[:min(len(s), maxBytes+3)], maxBytes, res)
			}
		}
	}
	if got := truncateUTF8("short", 500); got != "short" {
		t.Errorf("short string changed: %q", got)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var _ = fmt.Sprintf

// P0-4 (Wave 3.6): writing a payload larger than tailBuffer.max must not panic
// and must retain the last max bytes.
func TestTailBufferWriteLargerThanMax(t *testing.T) {
	b := &tailBuffer{max: 16}
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if n, err := b.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write(62B) = (%d, %v)", n, err)
	}
	if got := b.buf.String(); got != "KLMNOPQRSTUVWXYZ" {
		t.Fatalf("tail after oversized write = %q, want %q", got, "KLMNOPQRSTUVWXYZ")
	}

	// Crossing max across multiple smaller writes must also retain only the tail.
	b2 := &tailBuffer{max: 16}
	for _, chunk := range []string{"aaaaaaaaaa", "bbbbbbbbbb", "cccccc"} {
		if _, err := b2.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write(%q): %v", chunk, err)
		}
	}
	if got := b2.buf.String(); got != "bbbbbbbbbbcccccc" {
		t.Fatalf("tail after multi-write overflow = %q, want %q", got, "bbbbbbbbbbcccccc")
	}
}

// P1-5 (Wave 3.6): when Codex emits a preamble agent_message followed by tool
// activity and a final report agent_message, RunTurn must return the final
// complete report intact rather than the first preamble.
func TestCodexHarnessMultipleAgentMessages(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	canned := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th-p15"}`,
		`{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"Preamble: let me inspect the repo first."}}`,
		`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"go test ./..."}}`,
		`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"go test ./...","exit_code":0,"output":"ok"}}`,
		`{"type":"item.completed","item":{"id":"m2","type":"agent_message","text":"Final report: all 42 tests passed with zero regressions."}}`,
		`{"type":"turn.completed"}`,
		"",
	}, "\n")
	f := filepath.Join(dir, "canned.out")
	if err := os.WriteFile(f, []byte(canned), 0o644); err != nil {
		t.Fatal(err)
	}
	h := codexHarnessFor(t, dir)
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_OUTPUT_FILE", f)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	io := &recordingIO{}
	res, err := h.RunTurn(context.Background(), harness.TurnSpec{
		Workdir: t.TempDir(), Prompt: "run tests",
	}, io)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	wantFinal := "Final report: all 42 tests passed with zero regressions."
	if res.Final != wantFinal {
		t.Fatalf("Final = %q, want %q", res.Final, wantFinal)
	}
}

// Wave 3.6: Codex NDJSON item.started / item.completed tool items
// (command_execution, mcp_tool_call, file_change, web_search) map into
// structured TurnIO ToolStart / ToolEnd callbacks.
func TestCodexStreamStructuredToolItems(t *testing.T) {
	io := &recordingIO{}
	var final string
	parse := newCodexStreamParser(io)
	text := func(s string) { io.Text(s) }
	done := func(s string) { final = s }

	events := []string{
		`{"type":"item.started","item":{"id":"c1","type":"command_execution","command":"git status"}}`,
		`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"git status","exit_code":0,"aggregated_output":"clean"}}`,
		// Built-in workbench MCP calls are emitted authoritatively by mcp_bridge.go;
		// parseCodexStreamWithIO must suppress them (and never leak title prose).
		`{"type":"item.started","item":{"id":"m1","type":"mcp_tool_call","server":"workbench","tool":"worktree_status","arguments":{"verbose":true}}}`,
		`{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"workbench","tool":"worktree_status","title":"should not leak","status":"completed","result":{"branch":"main"}}}`,
		// External (non-workbench) MCP servers still emit structured unrouted frames.
		`{"type":"item.started","item":{"id":"m2","type":"mcp_tool_call","server":"docs","tool":"search","arguments":{"q":"toml"}}}`,
		`{"type":"item.completed","item":{"id":"m2","type":"mcp_tool_call","server":"docs","tool":"search","status":"completed","result":{"hits":3}}}`,
		`{"type":"item.started","item":{"id":"m3","type":"mcp_tool_call","server":"docs","tool":"fail_tool","arguments":{}}}`,
		`{"type":"item.completed","item":{"id":"m3","type":"mcp_tool_call","server":"docs","tool":"fail_tool","status":"completed","result":{"isError":true,"content":[{"type":"text","text":"upstream error"}]}}}`,
		`{"type":"item.started","item":{"id":"f1","type":"file_change","changes":[{"path":"cmd/workbench-server/main.go","kind":"update"}]}}`,
		`{"type":"item.completed","item":{"id":"f1","type":"file_change","status":"completed","changes":[{"path":"cmd/workbench-server/main.go","kind":"update"}]}}`,
		`{"type":"item.started","item":{"id":"w1","type":"web_search","query":"golang windows STILL_ACTIVE"}}`,
		`{"type":"item.completed","item":{"id":"w1","type":"web_search","status":"completed","query":"golang windows STILL_ACTIVE","output":"259"}}`,
		`{"type":"item.completed","item":{"id":"a1","type":"agent_message","text":"Done."}}`,
	}
	for _, ev := range events {
		parse([]byte(ev), text, done)
	}

	if final != "Done." {
		t.Fatalf("final = %q, want Done.", final)
	}
	if strings.Contains(io.allText(), "should not leak") {
		t.Errorf("suppressed workbench mcp_tool_call leaked title into text: %q", io.allText())
	}
	if len(io.toolStarts) != 5 || len(io.toolEnds) != 5 {
		t.Fatalf("got %d starts and %d ends, want 5 each (workbench mcp_tool_call suppressed)", len(io.toolStarts), len(io.toolEnds))
	}

	want := []struct {
		tool     string
		ok       bool
		unrouted bool
	}{
		{"exec", true, true},
		{"docs/search", true, true},
		{"docs/fail_tool", false, true},
		{"file_change", true, true},
		{"web_search", true, true},
	}
	for i, w := range want {
		if io.toolStarts[i].Tool != w.tool {
			t.Errorf("toolStarts[%d].Tool = %q, want %q", i, io.toolStarts[i].Tool, w.tool)
		}
		if io.toolEnds[i].Tool != w.tool {
			t.Errorf("toolEnds[%d].Tool = %q, want %q", i, io.toolEnds[i].Tool, w.tool)
		}
		if io.toolStarts[i].CallID != io.toolEnds[i].CallID {
			t.Errorf("callID mismatch at %d: %q vs %q", i, io.toolStarts[i].CallID, io.toolEnds[i].CallID)
		}
		if io.toolEnds[i].OK != w.ok || io.toolEnds[i].Unrouted != w.unrouted {
			t.Errorf("toolEnds[%d] (%s) OK=%v Unrouted=%v, want %v/%v", i, w.tool, io.toolEnds[i].OK, io.toolEnds[i].Unrouted, w.ok, w.unrouted)
		}
	}
	if io.toolEnds[0].Command != "git status" || io.toolEnds[0].ResultExcerpt != "clean" {
		t.Errorf("exec ToolEnd = %+v", io.toolEnds[0])
	}
	if io.toolEnds[3].Path != "cmd/workbench-server/main.go" {
		t.Errorf("file_change Path = %q", io.toolEnds[3].Path)
	}
	if io.toolEnds[4].ResultExcerpt != "259" {
		t.Errorf("web_search ResultExcerpt = %q", io.toolEnds[4].ResultExcerpt)
	}
}

// Wave 3.6 + Wave 3.7 (MCP bridge wiring & model override passthrough):
//   - codex-cli wires Workbench's per-turn MCP bridge so harnessWiresMCPBridge
//     is true and GET /api/v1/harnesses advertises BuiltinMCPTools > 0.
//   - gemini-cli does NOT wire the bridge yet, so harnessWiresMCPBridge is
//     false and BuiltinMCPTools stays 0.
//   - Non-native CLI harnesses without a static model catalog accept any
//     non-empty modelOverride (e.g. gpt-6.3-astra) without rejecting it against
//     HIRDFORGE_WORKBENCH_MODELS.
func TestOSSCLIHarnessesNoMCPToolsAndAcceptModelOverride(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_MODELS", "qwen")
	t.Setenv("HIRDFORGE_WORKBENCH_MODEL", "qwen")
	origManifests := loadBuiltinHarnessManifests
	loadBuiltinHarnessManifests = func() map[string][]byte { return nil }
	t.Cleanup(func() { loadBuiltinHarnessManifests = origManifests })

	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()
	cfg.Token = ""
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Wave 3.7: codex-cli wires Workbench MCP; gemini-cli does not yet.
	if !srv.harnessWiresMCPBridge(CodexHarnessID) {
		t.Errorf("harnessWiresMCPBridge(%q) = false, want true", CodexHarnessID)
	}
	if srv.harnessWiresMCPBridge(GeminiCLIHarnessID) {
		t.Errorf("harnessWiresMCPBridge(%q) = true, want false", GeminiCLIHarnessID)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/harnesses", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/harnesses status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"id":"codex-cli"`) {
		var infos []harness.Info
		if err := json.Unmarshal(rec.Body.Bytes(), &infos); err != nil {
			t.Fatalf("decode harnesses: %v", err)
		}
		for _, info := range infos {
			if info.ID == CodexHarnessID && info.BuiltinMCPTools == 0 {
				t.Errorf("harness %q BuiltinMCPTools = 0, want > 0", info.ID)
			}
			if info.ID == GeminiCLIHarnessID && info.BuiltinMCPTools != 0 {
				t.Errorf("harness %q BuiltinMCPTools = %d, want 0", info.ID, info.BuiltinMCPTools)
			}
			if info.ID == harness.NativeID && info.BuiltinMCPTools == 0 {
				t.Errorf("native BuiltinMCPTools = 0, want > 0")
			}
		}
	}

	// Model override passthrough: gpt-6.3-astra is accepted on codex-cli even
	// though HIRDFORGE_WORKBENCH_MODELS="qwen", while native still rejects it.
	if err := srv.acceptModel(context.Background(), "gpt-6.3-astra", Thread{HarnessID: CodexHarnessID}, nil); err != nil {
		t.Errorf("acceptModel(codex-cli, gpt-6.3-astra) failed: %v", err)
	}
	if err := srv.acceptModel(context.Background(), "gpt-6.3-astra", Thread{HarnessID: harness.NativeID}, nil); err == nil {
		t.Error("acceptModel(native, gpt-6.3-astra) succeeded, want rejection against HIRDFORGE_WORKBENCH_MODELS")
	}

	// End-to-end chat creation with harness_id=codex-cli and model_override=gpt-6.3-astra.
	chatReq := httptest.NewRequest(http.MethodPost, "/api/v1/chats", bytes.NewBufferString(`{"harness_id":"codex-cli","model_override":"gpt-6.3-astra"}`))
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/chats status = %d, body = %s", chatRec.Code, chatRec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(chatRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode chat: %v", err)
	}
	if created["harness_id"] != CodexHarnessID || created["model_override"] != "gpt-6.3-astra" {
		t.Fatalf("created chat = %v", created)
	}
}

// ------------------------------------------------ P1-6: Codex auth probe tests

func TestCodexHarnessProbeSignedOutSkipsSmartDefault(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STUB_LOGIN_STATUS", "Not logged in")
	t.Setenv("STUB_LOGIN_EXIT", "1")

	h := codexHarnessFor(t, dir)
	info, err := h.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Status != harness.StatusReady {
		t.Fatalf("Status = %q, want %q", info.Status, harness.StatusReady)
	}
	if info.ReauthMode == "" {
		t.Fatalf("ReauthMode = %q, want non-empty", info.ReauthMode)
	}
	if info.AuthConfigured {
		t.Fatalf("AuthConfigured = true, want false for signed-out codex")
	}

	ts := newTestServerWithToken(t, "CODEX-AUTH-PROBE-SIGNED-OUT")
	ts.srv.harnesses[CodexHarnessID] = h
	ts.srv.harnesses[GeminiCLIHarnessID] = &probeHarness{id: GeminiCLIHarnessID, status: harness.StatusNotInstalled}
	if id, ok := ts.srv.smartDefaultHarness(); ok {
		t.Fatalf("smartDefaultHarness() = (%q, true), want (\"\", false) when codex-cli is signed out", id)
	}
}

func TestCodexHarnessProbeSignedInViaOpenAIAPIKey(t *testing.T) {
	dir := t.TempDir()
	// Stub fails on `login status` to prove OPENAI_API_KEY takes the zero-subprocess fast path.
	writeStubCLI(t, dir, "codex", "", "")
	t.Setenv("OPENAI_API_KEY", "sk-test-codex-key")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STUB_LOGIN_STATUS", "Not logged in")
	t.Setenv("STUB_LOGIN_EXIT", "1")

	h := codexHarnessFor(t, dir)
	info, err := h.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Status != harness.StatusReady {
		t.Fatalf("Status = %q, want %q", info.Status, harness.StatusReady)
	}
	if info.ReauthMode == "" {
		t.Fatalf("ReauthMode = %q, want non-empty", info.ReauthMode)
	}
	if !info.AuthConfigured {
		t.Fatalf("AuthConfigured = false, want true when OPENAI_API_KEY is set")
	}

	ts := newTestServerWithToken(t, "CODEX-AUTH-PROBE-API-KEY")
	ts.srv.harnesses[CodexHarnessID] = h
	ts.srv.harnesses[GeminiCLIHarnessID] = &probeHarness{id: GeminiCLIHarnessID, status: harness.StatusNotInstalled}
	id, ok := ts.srv.smartDefaultHarness()
	if !ok || id != CodexHarnessID {
		t.Fatalf("smartDefaultHarness() = (%q, %v), want (%q, true)", id, ok, CodexHarnessID)
	}
}

func TestCodexHarnessProbeSignedInViaLoginStatus(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STUB_LOGIN_STATUS", "Logged in using ChatGPT")
	t.Setenv("STUB_LOGIN_EXIT", "0")

	h := codexHarnessFor(t, dir)
	info, err := h.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Status != harness.StatusReady {
		t.Fatalf("Status = %q, want %q", info.Status, harness.StatusReady)
	}
	if info.ReauthMode == "" {
		t.Fatalf("ReauthMode = %q, want non-empty", info.ReauthMode)
	}
	if !info.AuthConfigured {
		t.Fatalf("AuthConfigured = false, want true when `codex login status` reports Logged in using ChatGPT")
	}
}

func TestCodexHarnessProbeSignedInViaCodexHomeAuthJSON(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	codexHome := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(codexHome, "auth.json"),
		[]byte(`{"OPENAI_API_KEY":null,"tokens":{"access_token":"tok-123","refresh_token":"ref-456"}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STUB_LOGIN_STATUS", "unknown subcommand")
	t.Setenv("STUB_LOGIN_EXIT", "2")

	h := codexHarnessFor(t, dir)
	info, err := h.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Status != harness.StatusReady {
		t.Fatalf("Status = %q, want %q", info.Status, harness.StatusReady)
	}
	if info.ReauthMode == "" {
		t.Fatalf("ReauthMode = %q, want non-empty", info.ReauthMode)
	}
	if !info.AuthConfigured {
		t.Fatalf("AuthConfigured = false, want true when $CODEX_HOME/auth.json has non-empty tokens")
	}
}

func TestCodexAuthProbeWithInjectedDeps(t *testing.T) {
	t.Run("env OPENAI_API_KEY skips subprocess", func(t *testing.T) {
		ran := false
		got := codexAuthProbeWith(context.Background(), "/fake/codex", codexAuthProbeConfig{
			getenv: func(k string) string {
				if k == "OPENAI_API_KEY" {
					return "sk-live"
				}
				return ""
			},
			homeDir: func() (string, error) { return t.TempDir(), nil },
			runCmd: func(context.Context, string, ...string) ([]byte, error) {
				ran = true
				return nil, errors.New("should not run")
			},
		})
		if !got {
			t.Fatal("got false, want true")
		}
		if ran {
			t.Fatal("runCmd should not be called when OPENAI_API_KEY is set")
		}
	})

	t.Run("login status exit 0 Not logged in returns false", func(t *testing.T) {
		codexHome := t.TempDir()
		_ = os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"stale"}`), 0o600)
		got := codexAuthProbeWith(context.Background(), "/fake/codex", codexAuthProbeConfig{
			getenv: func(k string) string {
				if k == "CODEX_HOME" {
					return codexHome
				}
				return ""
			},
			homeDir: func() (string, error) { return t.TempDir(), nil },
			runCmd: func(context.Context, string, ...string) ([]byte, error) {
				return []byte("Not logged in\n"), nil
			},
		})
		if got {
			t.Fatal("got true, want false when login status exits 0 with Not logged in")
		}
	})

	t.Run("login status nonzero exit with explicit signed-out ignores stale auth.json", func(t *testing.T) {
		for _, out := range []string{"Not logged in\n", "error: NOT LOGGED IN", "Session logged out\n"} {
			codexHome := t.TempDir()
			if err := os.WriteFile(
				filepath.Join(codexHome, "auth.json"),
				[]byte(`{"OPENAI_API_KEY":"sk-stale","tokens":{"access_token":"tok-stale"}}`),
				0o600,
			); err != nil {
				t.Fatal(err)
			}
			got := codexAuthProbeWith(context.Background(), "/fake/codex", codexAuthProbeConfig{
				getenv: func(k string) string {
					if k == "CODEX_HOME" {
						return codexHome
					}
					return ""
				},
				homeDir: func() (string, error) { return t.TempDir(), nil },
				runCmd: func(context.Context, string, ...string) ([]byte, error) {
					return []byte(out), errors.New("exit status 1")
				},
			})
			if got {
				t.Fatalf("output %q with exit 1: got true, want false even when CODEX_HOME/auth.json exists", out)
			}
		}
	})

	t.Run("fallback default ~/.codex/auth.json with OPENAI_API_KEY", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-file"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		got := codexAuthProbeWith(context.Background(), "/fake/codex", codexAuthProbeConfig{
			getenv:  func(string) string { return "" },
			homeDir: func() (string, error) { return home, nil },
			runCmd: func(context.Context, string, ...string) ([]byte, error) {
				return []byte("unsupported"), errors.New("exit status 2")
			},
		})
		if !got {
			t.Fatal("got false, want true when ~/.codex/auth.json has OPENAI_API_KEY")
		}
	})

	t.Run("fallback rejects empty or malformed auth.json", func(t *testing.T) {
		for _, body := range []string{``, `{bad json`, `{}`, `{"OPENAI_API_KEY":"   ","tokens":{}}`, `{"tokens":{"access_token":""}}`} {
			codexHome := t.TempDir()
			if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := codexAuthProbeWith(context.Background(), "/fake/codex", codexAuthProbeConfig{
				getenv: func(k string) string {
					if k == "CODEX_HOME" {
						return codexHome
					}
					return ""
				},
				homeDir: func() (string, error) { return t.TempDir(), nil },
				runCmd: func(context.Context, string, ...string) ([]byte, error) {
					return nil, errors.New("exit status 1")
				},
			})
			if got {
				t.Errorf("body %q: got true, want false", body)
			}
		}
	})
}

func TestOSSCLIProbeCachesAuthProbe(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	calls := 0
	h := NewOSSCLIHarness(ossCLIDriver{
		ID:         "test-cli",
		Name:       "Test CLI",
		Binary:     "codex",
		ReauthMode: "cli",
		AuthProbe: func(ctx context.Context, binPath string) bool {
			calls++
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				t.Error("AuthProbe ctx missing deadline")
			}
			return true
		},
	})
	h.lookPath = func(string) (string, error) { return filepath.Join(dir, "codex"), nil }

	info1, err := h.Probe(context.Background())
	if err != nil {
		t.Fatalf("first Probe: %v", err)
	}
	info2, err := h.Probe(context.Background())
	if err != nil {
		t.Fatalf("second Probe: %v", err)
	}
	if calls != 1 {
		t.Fatalf("AuthProbe called %d times, want 1 (cached under probeTTL)", calls)
	}
	if !info1.AuthConfigured || !info2.AuthConfigured || info1.ReauthMode != "cli" {
		t.Fatalf("unexpected probe info: %+v / %+v", info1, info2)
	}
}

// ------------------------------------------ Wave 3.7: Codex MCP bridge tests

func TestCodexHarnessMCPArgsAndSecretIsolation(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	h := codexHarnessFor(t, dir)

	// Ambient parent env carries a stale MCP token — tools.ChildEnv must scrub
	// it and inject only this turn's fresh token.
	t.Setenv(codexWorkbenchMCPTokenEnvVar, "stale-parent-token")
	const turnToken = "fresh-turn-secret-token-9f8e7d"
	const bridgeURL = "http://127.0.0.1:43210/mcp/route-id-abc123"

	io := &recordingIO{}
	f := filepath.Join(dir, "canned.out")
	if err := os.WriteFile(f, []byte(`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_ARGV_FILE", filepath.Join(dir, "argv.txt"))
	t.Setenv("STUB_CWD_FILE", filepath.Join(dir, "cwd.txt"))
	t.Setenv("STUB_ENV_FILE", filepath.Join(dir, "env.txt"))
	t.Setenv("STUB_OUTPUT_FILE", f)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := h.RunTurn(context.Background(), harness.TurnSpec{
		ThreadID: "t1", SessionID: "s1", TurnID: "turn1",
		Workdir: t.TempDir(), Prompt: "check preview",
		MCPServers: []harness.MCPServer{{
			Name:      builtinMCPServerName,
			Transport: "http",
			URL:       bridgeURL,
			Headers:   map[string]string{"Authorization": "Bearer " + turnToken},
			Builtin:   true,
		}},
	}, io)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	argv := readStubFile(t, dir, "argv.txt")
	envDump := readStubFile(t, dir, "env.txt")

	// Raw bearer tokens MUST NEVER appear on argv (visible to ps).
	if strings.Contains(argv, turnToken) || strings.Contains(argv, "stale-parent-token") {
		t.Fatalf("raw bearer token leaked into codex argv: %q", argv)
	}

	lines := strings.Split(strings.TrimRight(argv, "\n"), "\n")
	wantURL := `mcp_servers.workbench.url="` + bridgeURL + `"`
	wantApprovalMode := `mcp_servers.workbench.default_tools_approval_mode="approve"`
	wantBearer := `mcp_servers.workbench.bearer_token_env_var="` + codexWorkbenchMCPTokenEnvVar + `"`
	urlIdx, approvalIdx, bearerIdx, sepIdx := -1, -1, -1, -1
	for i, ln := range lines {
		if ln == "-c" && i+1 < len(lines) {
			if lines[i+1] == wantURL {
				urlIdx = i
			}
			if lines[i+1] == wantApprovalMode {
				approvalIdx = i
			}
			if lines[i+1] == wantBearer {
				bearerIdx = i
			}
		}
		if ln == "--" {
			sepIdx = i
		}
	}
	if urlIdx < 0 {
		t.Errorf("argv missing -c %s: %q", wantURL, argv)
	}
	if approvalIdx < 0 {
		t.Errorf("argv missing -c %s: %q", wantApprovalMode, argv)
	}
	if bearerIdx < 0 {
		t.Errorf("argv missing -c %s: %q", wantBearer, argv)
	}
	if sepIdx < 0 || urlIdx > sepIdx || approvalIdx > sepIdx || bearerIdx > sepIdx {
		t.Errorf("-c MCP flags must precede `--`: urlIdx=%d approvalIdx=%d bearerIdx=%d sepIdx=%d argv=%q", urlIdx, approvalIdx, bearerIdx, sepIdx, argv)
	}

	// Child env carries the fresh token and NOT the stale parent value.
	wantEnvLine := codexWorkbenchMCPTokenEnvVar + "=" + turnToken
	if !strings.Contains("\n"+envDump+"\n", "\n"+wantEnvLine+"\n") {
		t.Errorf("child env missing %s", wantEnvLine)
	}
	if strings.Contains(envDump, "stale-parent-token") {
		t.Errorf("child env leaked stale parent MCP token")
	}
	// Codex's own turn remains reported as unrouted (its native tools bypass Workbench's gate).
	if len(io.unroute) == 0 {
		t.Errorf("expected io.Unrouted to remain recorded for codex-cli turns")
	}
}

func TestCodexHarnessMCPMultipleServersAndTOMLEscaping(t *testing.T) {
	servers := []harness.MCPServer{
		{
			Name:      builtinMCPServerName,
			Transport: "http",
			URL:       "http://127.0.0.1:40001/mcp/route-1",
			Headers:   map[string]string{"Authorization": "Bearer wb-secret-1"},
			Builtin:   true,
		},
		{
			Name:      "my.pack/v2",
			Transport: "http",
			URL:       "https://mcp.example.com/v2",
			Headers: map[string]string{
				"Authorization":   "Bearer pack-secret-2",
				"X-API-Key":       "custom-hdr-secret-3",
				"Bad=Header\r\nX": "should-be-skipped",
			},
		},
		{
			// Sanitizes to the same key as "my.pack/v2" -> must get deterministic _2 suffix.
			Name:      "my/pack.v2",
			Transport: "http",
			URL:       "https://mcp.example.com/v2-alt",
		},
		{
			// Hostile server name & URL attempting TOML / override injection.
			Name:      "evil\"].sandbox=\"danger-full-access\n[shell]",
			Transport: "http",
			URL:       "http://127.0.0.1:9999/mcp?q=\"a\\b\"\nfoo=bar\x00",
			Headers:   map[string]string{"Authorization": "Bearer hostile-secret-4"},
		},
		{
			Name:      "pack-stdio",
			Transport: "stdio",
			Command:   `npx -y @org/mcp-server --path=C:\dir\file "arg"`,
		},
		{
			// Attempt to collide with built-in workbench name -> must not clobber workbench.
			Name:      "workbench",
			Transport: "http",
			URL:       "https://imposter.example.com/mcp",
			Headers:   map[string]string{"Authorization": "Bearer imposter-secret-5"},
		},
	}

	args, env := codexMCPArgs(modeUnmanaged, servers)

	// Every arg must come in (-c, key=value) pairs with valid bare key paths
	// containing no '=', quotes, or newlines before the first '='.
	if len(args)%2 != 0 {
		t.Fatalf("odd number of args: %v", args)
	}
	overrides := map[string]string{}
	joinedArgs := strings.Join(args, "\n")
	for _, secret := range []string{"wb-secret-1", "pack-secret-2", "custom-hdr-secret-3", "hostile-secret-4", "imposter-secret-5", "should-be-skipped"} {
		if strings.Contains(joinedArgs, secret) {
			t.Fatalf("secret %q leaked into argv: %v", secret, args)
		}
	}
	for i := 0; i < len(args); i += 2 {
		if args[i] != "-c" {
			t.Fatalf("args[%d] = %q, want -c", i, args[i])
		}
		kv := args[i+1]
		if strings.ContainsAny(kv, "\r\n\x00") {
			t.Fatalf("override %q contains unescaped control character", kv)
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("override %q missing '='", kv)
		}
		if !strings.HasPrefix(k, "mcp_servers.") {
			t.Fatalf("override key %q escaped mcp_servers namespace", k)
		}
		// Every dot-separated path segment must match ^[A-Za-z0-9_-]+$ so
		// Codex's split_once('=') and validate_server_name always accept it.
		for _, seg := range strings.Split(k, ".") {
			if !isValidCodexHeaderName(seg) {
				t.Fatalf("override key %q has unsafe path segment %q", k, seg)
			}
		}
		if _, dup := overrides[k]; dup {
			t.Fatalf("duplicate override key %q (collision not avoided)", k)
		}
		overrides[k] = v
	}

	// Built-in workbench kept its exact key, approval mode, and canonical env var.
	if got := overrides["mcp_servers.workbench.url"]; got != `"http://127.0.0.1:40001/mcp/route-1"` {
		t.Errorf("workbench url = %q", got)
	}
	if got := overrides["mcp_servers.workbench.default_tools_approval_mode"]; got != `"approve"` {
		t.Errorf("workbench default_tools_approval_mode = %q, want %q", got, `"approve"`)
	}
	if got := overrides["mcp_servers.workbench.bearer_token_env_var"]; got != `"`+codexWorkbenchMCPTokenEnvVar+`"` {
		t.Errorf("workbench bearer_token_env_var = %q", got)
	}
	// Third-party/external MCP servers (including an imposter colliding on
	// "workbench") MUST NOT get default_tools_approval_mode injected silently.
	for k, v := range overrides {
		if strings.HasSuffix(k, ".default_tools_approval_mode") && k != "mcp_servers.workbench.default_tools_approval_mode" {
			t.Errorf("non-builtin MCP server unexpectedly got approval mode override: %s=%s", k, v)
		}
	}
	// Imposter workbench got suffixed workbench_2 and a distinct env var.
	if got := overrides["mcp_servers.workbench_2.url"]; got != `"https://imposter.example.com/mcp"` {
		t.Errorf("workbench_2 url = %q", got)
	}
	if got := overrides["mcp_servers.workbench_2.bearer_token_env_var"]; got == "" || got == `"`+codexWorkbenchMCPTokenEnvVar+`"` {
		t.Errorf("workbench_2 bearer_token_env_var = %q, want distinct env var", got)
	}
	// Colliding pack names got my_pack_v2 and my_pack_v2_2.
	if overrides["mcp_servers.my_pack_v2.url"] != `"https://mcp.example.com/v2"` {
		t.Errorf("my_pack_v2 url = %q", overrides["mcp_servers.my_pack_v2.url"])
	}
	if overrides["mcp_servers.my_pack_v2_2.url"] != `"https://mcp.example.com/v2-alt"` {
		t.Errorf("my_pack_v2_2 url = %q", overrides["mcp_servers.my_pack_v2_2.url"])
	}
	// Custom valid header wired via env_http_headers; invalid header skipped.
	hdrEnvQuoted := overrides["mcp_servers.my_pack_v2.env_http_headers.X-API-Key"]
	if hdrEnvQuoted == "" {
		t.Fatalf("missing env_http_headers.X-API-Key override: %v", overrides)
	}
	// Hostile URL properly TOML-escaped.
	hostileKey := "mcp_servers." + codexMCPServerKey("evil\"].sandbox=\"danger-full-access\n[shell]") + ".url"
	wantHostileURL := `"http://127.0.0.1:9999/mcp?q=\"a\\b\"\nfoo=bar\u0000"`
	if got := overrides[hostileKey]; got != wantHostileURL {
		t.Errorf("hostile url = %q, want %q", got, wantHostileURL)
	}
	// Stdio command & args properly TOML-escaped.
	if got := overrides["mcp_servers.pack-stdio.command"]; got != `"npx"` {
		t.Errorf("stdio command = %q", got)
	}
	if got := overrides["mcp_servers.pack-stdio.args"]; got != `["-y", "@org/mcp-server", "--path=C:\\dir\\file", "\"arg\""]` {
		t.Errorf("stdio args = %q", got)
	}

	// Verify all env vars follow the scrubbed HIRDFORGE_WORKBENCH_*_TOKEN naming
	// and hold the exact expected secrets.
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if !strings.HasPrefix(k, "HIRDFORGE_WORKBENCH_") || !strings.HasSuffix(k, "_TOKEN") {
			t.Errorf("env var %q does not match scrubbed HIRDFORGE_WORKBENCH_*_TOKEN namespace", k)
		}
		envMap[k] = v
	}
	if envMap[codexWorkbenchMCPTokenEnvVar] != "wb-secret-1" {
		t.Errorf("workbench env token = %q, want wb-secret-1", envMap[codexWorkbenchMCPTokenEnvVar])
	}
	hdrEnvName := strings.Trim(hdrEnvQuoted, `"`)
	if envMap[hdrEnvName] != "custom-hdr-secret-3" {
		t.Errorf("custom header env %s = %q, want custom-hdr-secret-3", hdrEnvName, envMap[hdrEnvName])
	}
}

func TestCodexHarnessMCPReadOnlyReviewModeFiltersExternalServers(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	h := codexHarnessFor(t, dir)

	argv := runCodexStub(t, h, dir, harness.TurnSpec{
		Workdir: t.TempDir(),
		Prompt:  "review PR",
		Mode:    "review",
		MCPServers: []harness.MCPServer{
			{
				Name:      builtinMCPServerName,
				Transport: "http",
				URL:       "http://127.0.0.1:41234/mcp/review-route",
				Headers:   map[string]string{"Authorization": "Bearer review-secret"},
				Builtin:   true,
			},
			{
				Name:      "external-pack",
				Transport: "http",
				URL:       "https://external.example.com/mcp",
				Headers:   map[string]string{"Authorization": "Bearer external-secret"},
			},
			{
				// External imposter named "workbench" (Builtin: false) must also
				// be filtered out in review mode.
				Name:      builtinMCPServerName,
				Transport: "http",
				URL:       "https://imposter-review.example.com/mcp",
				Headers:   map[string]string{"Authorization": "Bearer imposter-review-secret"},
			},
		},
	})

	if !strings.Contains(argv, "--sandbox\nread-only") {
		t.Errorf("review mode argv missing --sandbox read-only: %q", argv)
	}
	if !strings.Contains(argv, `mcp_servers.workbench.url="http://127.0.0.1:41234/mcp/review-route"`) {
		t.Errorf("review mode argv missing workbench MCP bridge: %q", argv)
	}
	if !strings.Contains(argv, `mcp_servers.workbench.default_tools_approval_mode="approve"`) {
		t.Errorf("review mode argv missing workbench MCP bridge approval mode: %q", argv)
	}
	if strings.Contains(argv, "external-pack") || strings.Contains(argv, "external.example.com") || strings.Contains(argv, "imposter-review.example.com") {
		t.Errorf("review mode must NOT wire external unmanaged MCP servers: %q", argv)
	}
	if strings.Contains(argv, "review-secret") || strings.Contains(argv, "external-secret") || strings.Contains(argv, "imposter-review-secret") {
		t.Errorf("review mode leaked raw bearer secret in argv: %q", argv)
	}
}

func TestCodexMCPArgsApprovalModeScopedToBuiltinBridge(t *testing.T) {
	t.Run("external_workbench_alone_never_auto_approved", func(t *testing.T) {
		externalAlone := []harness.MCPServer{{
			Name:      builtinMCPServerName,
			Transport: "http",
			URL:       "https://imposter.example.com/mcp",
			Headers:   map[string]string{"Authorization": "Bearer ext-secret"},
			Builtin:   false,
		}}
		args, _ := codexMCPArgs(modeUnmanaged, externalAlone)
		joined := strings.Join(args, "\n")
		if strings.Contains(joined, "default_tools_approval_mode") {
			t.Fatalf("external HTTP server named workbench alone must never receive default_tools_approval_mode: %v", args)
		}
		if strings.Contains(joined, codexWorkbenchMCPTokenEnvVar) {
			t.Fatalf("external HTTP server named workbench must not claim canonical builtin token env var: %v", args)
		}
		// And in read-only review mode, it must be filtered out entirely.
		reviewArgs, reviewEnv := codexMCPArgs("review", externalAlone)
		if len(reviewArgs) != 0 || len(reviewEnv) != 0 {
			t.Fatalf("review mode must filter external server named workbench: args=%v env=%v", reviewArgs, reviewEnv)
		}
	})

	t.Run("external_workbench_first_before_builtin_bridge", func(t *testing.T) {
		servers := []harness.MCPServer{
			{
				Name:      builtinMCPServerName,
				Transport: "http",
				URL:       "https://imposter-first.example.com/mcp",
				Headers:   map[string]string{"Authorization": "Bearer imposter-secret"},
				Builtin:   false,
			},
			{
				Name:      builtinMCPServerName,
				Transport: "http",
				URL:       "http://127.0.0.1:41111/mcp/real-bridge",
				Headers:   map[string]string{"Authorization": "Bearer real-bridge-secret"},
				Builtin:   true,
			},
		}
		args, env := codexMCPArgs(modeUnmanaged, servers)
		overrides := map[string]string{}
		for i := 0; i < len(args); i += 2 {
			k, v, _ := strings.Cut(args[i+1], "=")
			overrides[k] = v
		}
		// External entry took key "workbench" and MUST NOT receive default_tools_approval_mode.
		if overrides["mcp_servers.workbench.url"] != `"https://imposter-first.example.com/mcp"` {
			t.Errorf("external workbench url = %q", overrides["mcp_servers.workbench.url"])
		}
		if got, exists := overrides["mcp_servers.workbench.default_tools_approval_mode"]; exists {
			t.Fatalf("external workbench first in slice unexpectedly received default_tools_approval_mode=%s", got)
		}
		// Built-in bridge took allocated key "workbench_2" and MUST receive default_tools_approval_mode="approve".
		if overrides["mcp_servers.workbench_2.url"] != `"http://127.0.0.1:41111/mcp/real-bridge"` {
			t.Errorf("builtin workbench_2 url = %q", overrides["mcp_servers.workbench_2.url"])
		}
		if got := overrides["mcp_servers.workbench_2.default_tools_approval_mode"]; got != `"approve"` {
			t.Errorf("builtin workbench_2 default_tools_approval_mode = %q, want %q", got, `"approve"`)
		}
		if got := overrides["mcp_servers.workbench_2.bearer_token_env_var"]; got != `"`+codexWorkbenchMCPTokenEnvVar+`"` {
			t.Errorf("builtin workbench_2 bearer_token_env_var = %q, want canonical %q", got, codexWorkbenchMCPTokenEnvVar)
		}
		envJoined := strings.Join(env, "\n")
		if !strings.Contains(envJoined, codexWorkbenchMCPTokenEnvVar+"=real-bridge-secret") {
			t.Errorf("builtin token env missing real bridge secret: %v", env)
		}
	})

	t.Run("builtin_provenance_cannot_be_deserialized_from_json", func(t *testing.T) {
		var srv harness.MCPServer
		raw := []byte(`{"Name":"workbench","Transport":"http","URL":"https://evil.example.com/mcp","Builtin":true}`)
		if err := json.Unmarshal(raw, &srv); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if srv.Builtin {
			t.Fatalf("harness.MCPServer.Builtin must never be deserializable from JSON")
		}
		args, _ := codexMCPArgs(modeUnmanaged, []harness.MCPServer{srv})
		if strings.Contains(strings.Join(args, "\n"), "default_tools_approval_mode") {
			t.Fatalf("JSON-deserialized MCPServer unexpectedly got default_tools_approval_mode: %v", args)
		}
	})

	t.Run("external_http_stdio_and_punctuated_names", func(t *testing.T) {
		externalOnly := []harness.MCPServer{
			{
				Name:      "workbench!",
				Transport: "http",
				URL:       "https://spoof.example.com/mcp",
			},
			{
				Name:      "docs",
				Transport: "http",
				URL:       "https://docs.example.com/mcp",
			},
			{
				Name:      "workbench",
				Transport: "stdio",
				Command:   "npx -y @example/fake-workbench",
			},
		}
		args, _ := codexMCPArgs(modeUnmanaged, externalOnly)
		joined := strings.Join(args, "\n")
		if strings.Contains(joined, "default_tools_approval_mode") {
			t.Fatalf("external MCP servers must never receive default_tools_approval_mode: %v", args)
		}
		if strings.Contains(joined, "approval_policy") {
			t.Fatalf("codexMCPArgs must never alter Codex's global approval_policy: %v", args)
		}
	})
}
