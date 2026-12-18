//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// read refuses a FIFO instead of blocking on it for ever, refuses a symlink
// escaping to /dev/zero at containment, and refuses /dev/zero as a non-regular
// device even if /dev is explicitly granted via ExtraRoots.
func TestReadRefusesNonRegularFiles(t *testing.T) {
	ws := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(ws, "fifo"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	if err := os.Symlink("/dev/zero", filepath.Join(ws, "zero")); err != nil {
		t.Fatal(err)
	}
	// Symlink to /dev/zero is blocked first by symlink containment.
	if res := (&ReadTool{WorkDir: ws}).Execute(map[string]interface{}{"path": "zero"}); res.Error != "path escapes workspace" {
		t.Errorf("read escaping zero symlink: error = %q, want path escapes workspace", res.Error)
	}
	cases := []struct {
		name string
		tool *ReadTool
	}{
		{name: "fifo", tool: &ReadTool{WorkDir: ws}},
		{name: "zero", tool: &ReadTool{WorkDir: ws, ExtraRoots: []string{"/dev"}}},
	}
	for _, tc := range cases {
		done := make(chan ToolResult, 1)
		go func() { done <- tc.tool.Execute(map[string]interface{}{"path": tc.name}) }()
		select {
		case res := <-done:
			if !strings.Contains(res.Error, "not a regular file") {
				t.Errorf("read %s: error = %q, want a not-a-regular-file refusal", tc.name, res.Error)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("read %s blocked", tc.name)
		}
	}
}

// A bare grep walks the tree; a symlink in it that points out of the
// workspace is not searched, and the result says so.
func TestGrepWalkDoesNotFollowSymlinksOutOfTheWorkspace(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{ws, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("TOPSECRET outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "inside.txt"), []byte("TOPSECRET inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	// A link that stays inside the workspace is still searched.
	if err := os.Symlink(filepath.Join(ws, "inside.txt"), filepath.Join(ws, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	res := (&GrepTool{WorkDir: ws}).Execute(map[string]interface{}{"pattern": "TOPSECRET"})
	if res.Error != "" {
		t.Fatalf("grep: %s", res.Error)
	}
	if strings.Contains(res.Output, "TOPSECRET outside") {
		t.Fatalf("grep printed a file from outside the workspace:\n%s", res.Output)
	}
	for _, want := range []string{"inside.txt:1:", "alias.txt:1:", "1 symlink(s) pointing outside the workspace were not searched"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("grep output missing %q:\n%s", want, res.Output)
		}
	}
}

// The exec timeout bounds the call even when the command leaves a child
// holding the output pipe, and a command that backgrounds a process returns.
func TestExecTimeoutBoundsTheCallAndKillsTheGroup(t *testing.T) {
	ws := t.TempDir()
	marker := filepath.Join(ws, "survived")

	tool := &ExecTool{Timeout: 1 * time.Second, WorkDir: ws}
	start := time.Now()
	res := tool.Execute(map[string]interface{}{"command": "(sleep 6; touch " + marker + ") & sleep 6"})
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a 1s timeout took %s to return", took)
	}
	if !strings.Contains(res.Error, "timed out") {
		t.Fatalf("error = %q, want a timeout", res.Error)
	}
	time.Sleep(6 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the timed-out command's background child was left running")
	}

	// Not a timeout: the command finishes and leaves something running.
	tool = &ExecTool{Timeout: 20 * time.Second, WorkDir: ws}
	start = time.Now()
	res = tool.Execute(map[string]interface{}{"command": "sleep 8 & echo started"})
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("a command that backgrounded a process took %s to return", took)
	}
	if res.Error != "" || !strings.Contains(res.Output, "started") || !strings.Contains(res.Output, "left a process running in the background") {
		t.Fatalf("backgrounding command: error=%q output=%q", res.Error, res.Output)
	}
}

func TestExecOutputIsBounded(t *testing.T) {
	tool := &ExecTool{Timeout: 20 * time.Second, WorkDir: t.TempDir()}
	res := tool.Execute(map[string]interface{}{"command": "head -c 6000000 /dev/zero | tr '\\0' x"})
	if res.Error != "" {
		t.Fatalf("exec: %s", res.Error)
	}
	if !strings.Contains(res.Output, "6000000 bytes") || !strings.Contains(res.Output, "was not kept") {
		t.Fatalf("want the true byte count and a dropped-output note, got tail: %q", res.Output[max(0, len(res.Output)-300):])
	}
}

// Stopping the turn stops a running command at once, and takes what it
// started with it; a command asked for after the stop does not run.
func TestExecStopsWhenTheTurnIsStopped(t *testing.T) {
	ws := t.TempDir()
	marker := filepath.Join(ws, "survived")
	ctx, cancel := context.WithCancel(context.Background())
	tool := &ExecTool{Timeout: 60 * time.Second, WorkDir: ws, Ctx: ctx}

	done := make(chan ToolResult, 1)
	start := time.Now()
	go func() {
		done <- tool.Execute(map[string]interface{}{"command": "(sleep 5; touch " + marker + ") & sleep 30"})
	}()
	time.Sleep(500 * time.Millisecond)
	cancel()
	select {
	case res := <-done:
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("a stopped command took %s to return", took)
		}
		if !strings.Contains(res.Error, "stopped") {
			t.Fatalf("error = %q, want it to say the turn was stopped", res.Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command kept running after the turn was stopped")
	}
	time.Sleep(5500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the stopped command's background child was left running")
	}

	res := tool.Execute(map[string]interface{}{"command": "touch " + filepath.Join(ws, "after-stop")})
	if !strings.Contains(res.Error, "not run") {
		t.Fatalf("a command after the stop: error = %q, want a not-run refusal", res.Error)
	}
	if _, err := os.Stat(filepath.Join(ws, "after-stop")); err == nil {
		t.Fatal("a command ran after the turn was stopped")
	}
}

// A file grep did not search, or stopped searching part-way, must not look
// like a file with no match.
func TestGrepSaysWhatItDidNotSearch(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "small.txt"), []byte("needle here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Larger than grepMaxFileSize.
	big := strings.Repeat("filler line without the word\n", grepMaxFileSize/28+10) + "needle in the big file\n"
	if err := os.WriteFile(filepath.Join(ws, "big.log"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	// A single line longer than the scanner's 1 MB buffer, then a match.
	long := strings.Repeat("x", 1024*1024+16) + "\nneedle after the long line\n"
	if err := os.WriteFile(filepath.Join(ws, "minified.js"), []byte(long), 0o644); err != nil {
		t.Fatal(err)
	}
	res := (&GrepTool{WorkDir: ws}).Execute(map[string]interface{}{"pattern": "needle"})
	if res.Error != "" {
		t.Fatalf("grep: %s", res.Error)
	}
	for _, want := range []string{
		"small.txt:1:",
		"1 file(s) larger than 5 MB were not searched",
		"1 file(s) were only partly searched",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("grep output missing %q:\n%s", want, res.Output[max(0, len(res.Output)-500):])
		}
	}
}
