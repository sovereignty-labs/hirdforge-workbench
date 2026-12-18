package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// shellCommand: OS-specific shell selection, verified on Linux CI via an
// injectable lookPath and goos.
// ---------------------------------------------------------------------------

func fakeLookPath(present map[string]bool) func(string) (string, error) {
	return func(name string) (string, error) {
		if present[name] {
			return "/usr/local/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}
}

func TestShellCommandUnixKeepsSh(t *testing.T) {
	// Even on "windows"-less GOOS values, sh -c is used unconditionally and
	// lookPath is never consulted.
	called := false
	lookPath := func(name string) (string, error) {
		called = true
		return "", errors.New("should not be called")
	}
	for _, goos := range []string{"linux", "darwin", "freebsd"} {
		cmd := shellCommand(context.Background(), lookPath, goos, "echo hi")
		if cmd.Path == "" || filepath.Base(cmd.Path) != "sh" {
			t.Errorf("goos=%s: expected sh, got %q", goos, cmd.Path)
		}
		if len(cmd.Args) < 2 || cmd.Args[0] != "sh" || cmd.Args[1] != "-c" || cmd.Args[2] != "echo hi" {
			t.Errorf("goos=%s: expected args [sh -c echo hi], got %v", goos, cmd.Args)
		}
	}
	if called {
		t.Error("lookPath must not be called on non-windows GOOS")
	}
}

func TestShellCommandWindowsPrefersPwsh(t *testing.T) {
	lookPath := fakeLookPath(map[string]bool{"pwsh.exe": true, "powershell.exe": true, "cmd.exe": true})
	cmd := shellCommand(context.Background(), lookPath, "windows", "Get-Date")
	if filepath.Base(cmd.Path) != "pwsh.exe" {
		t.Fatalf("expected pwsh.exe, got %q", cmd.Path)
	}
	want := []string{"pwsh.exe", "-NoProfile", "-NonInteractive", "-Command", "Get-Date"}
	if len(cmd.Args) != len(want) {
		t.Fatalf("expected args %v, got %v", want, cmd.Args)
	}
	for i := range want {
		if cmd.Args[i] != want[i] {
			t.Fatalf("expected args %v, got %v", want, cmd.Args)
		}
	}
}

func TestShellCommandWindowsFallsBackToWindowsPowerShell(t *testing.T) {
	lookPath := fakeLookPath(map[string]bool{"powershell.exe": true, "cmd.exe": true})
	cmd := shellCommand(context.Background(), lookPath, "windows", "dir")
	if filepath.Base(cmd.Path) != "powershell.exe" {
		t.Fatalf("expected powershell.exe (no pwsh), got %q", cmd.Path)
	}
	if cmd.Args[1] != "-NoProfile" || cmd.Args[3] != "-Command" || cmd.Args[4] != "dir" {
		t.Fatalf("unexpected powershell args: %v", cmd.Args)
	}
}

func TestShellCommandWindowsFallsBackToCmd(t *testing.T) {
	lookPath := fakeLookPath(map[string]bool{"cmd.exe": true})
	cmd := shellCommand(context.Background(), lookPath, "windows", "echo hello")
	if filepath.Base(cmd.Path) != "cmd.exe" {
		t.Fatalf("expected cmd.exe fallback, got %q", cmd.Path)
	}
	if len(cmd.Args) != 3 || cmd.Args[1] != "/C" || cmd.Args[2] != "echo hello" {
		t.Fatalf("expected [cmd.exe /C echo hello], got %v", cmd.Args)
	}
}

func TestShellCommandWindowsNoShellOnPathStillBuilds(t *testing.T) {
	// Degenerate PATH: still returns a runnable command shape (sh -c), never
	// panics or returns nil.
	cmd := shellCommand(context.Background(), fakeLookPath(nil), "windows", "ls")
	if cmd == nil {
		t.Fatal("shellCommand must never return nil")
	}
	if cmd.Path == "" || cmd.Args == nil {
		t.Fatalf("expected a shaped command, got path=%q args=%v", cmd.Path, cmd.Args)
	}
}

func TestShellCommandShellCommandWrapperMatchesGoos(t *testing.T) {
	// The exported wrapper must at least produce a non-nil command on the real
	// host OS (sh exists in CI; on a real Windows host a PowerShell/cmd path).
	cmd := ShellCommand(context.Background(), "true")
	if cmd == nil {
		t.Fatal("ShellCommand returned nil")
	}
	if len(cmd.Args) < 2 {
		t.Fatalf("expected args, got %v", cmd.Args)
	}
}

// ---------------------------------------------------------------------------
// Pure-Go project-awareness scan (replaces the find/sed/wc/sort/xargs shells).
// ---------------------------------------------------------------------------

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanRepoFilesCountsAndSkips(t *testing.T) {
	root := t.TempDir()
	writeRepoFile(t, root, "main.go", "package main\n\nfunc main() {}\n") // 3 lines
	writeRepoFile(t, root, "internal/util.py", "import os\nprint(os)\n")  // 2 lines
	writeRepoFile(t, root, "README.md", "# hi\n")
	writeRepoFile(t, root, "web/app.js", "let a = 1;\n")
	// .git must be skipped entirely, even with files inside.
	writeRepoFile(t, root, ".git/config", "[core]\n")
	writeRepoFile(t, root, ".git/objects/ab/cdef", "junk")
	// Non-regular entries are not counted.
	if err := os.Symlink(filepath.Join(root, "main.go"), filepath.Join(root, "link.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	total, stats := scanRepoFiles(root)
	if total != 4 {
		t.Fatalf("expected 4 files (skipping .git and symlink), got %d", total)
	}
	if len(stats) != 4 {
		t.Fatalf("expected stats for all 4 files, got %d", len(stats))
	}
	for _, s := range stats {
		if strings.Contains(s.RelPath, ".git") {
			t.Errorf(".git file leaked into stats: %q", s.RelPath)
		}
		if strings.Contains(s.RelPath, "\\") {
			t.Errorf("path not normalized to forward slashes: %q", s.RelPath)
		}
	}

	byPath := map[string]awarenessFileStat{}
	for _, s := range stats {
		byPath[s.RelPath] = s
	}
	if s, ok := byPath["main.go"]; !ok || s.Lines != 3 {
		t.Errorf("main.go: expected 3 lines, got %+v (ok=%v)", s, ok)
	}
	if s, ok := byPath["internal/util.py"]; !ok || s.Lines != 2 {
		t.Errorf("internal/util.py: expected 2 lines, got %+v (ok=%v)", s, ok)
	}
	if s, ok := byPath["README.md"]; !ok || s.Ext != "md" {
		t.Errorf("README.md: expected ext md, got %+v (ok=%v)", s, ok)
	}
}

func TestScanRepoFilesMissingDir(t *testing.T) {
	total, stats := scanRepoFiles(filepath.Join(t.TempDir(), "does-not-exist"))
	if total != 0 || len(stats) != 0 {
		t.Fatalf("expected empty scan for missing dir, got total=%d stats=%d", total, len(stats))
	}
}

func TestTallyFileExtensionsOrdering(t *testing.T) {
	stats := []awarenessFileStat{
		{Ext: "go"}, {Ext: "go"}, {Ext: "go"},
		{Ext: "md"}, {Ext: "md"},
		{Ext: "py"},
	}
	got := tallyFileExtensions(stats)
	want := []extCount{{"go", 3}, {"md", 2}, {"py", 1}}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
	// Tie-break is alphabetical.
	got = tallyFileExtensions([]awarenessFileStat{{Ext: "zeta"}, {Ext: "alpha"}})
	if got[0].ext != "alpha" {
		t.Fatalf("expected alphabetical tie-break, got %v", got)
	}
}

func TestFormatFileSummary(t *testing.T) {
	counts := []extCount{{"go", 3}, {"md", 2}, {"py", 1}, {"js", 1}, {"yaml", 1}}
	got := formatFileSummary(8, counts)
	want := "Files: 8 (3 .go, 2 .md, 1 .py, 1 .js, 1 other)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if formatFileSummary(0, counts) != "" {
		t.Error("zero total must render empty")
	}
}

func TestExtensionlessFilesRollIntoOther(t *testing.T) {
	// Makefile / Dockerfile / LICENSE have Ext == "" and must not render as a
	// bare "."; they roll into the "N other" remainder while still counting
	// toward totalFiles.
	stats := []awarenessFileStat{
		{RelPath: "main.go", Ext: "go"},
		{RelPath: "Makefile", Ext: ""},
		{RelPath: "Dockerfile", Ext: ""},
		{RelPath: "LICENSE", Ext: ""},
	}
	counts := tallyFileExtensions(stats)
	if len(counts) != 1 || counts[0] != (extCount{"go", 1}) {
		t.Fatalf("extensionless files must be excluded from tally, got %v", counts)
	}
	got := formatFileSummary(4, counts)
	want := "Files: 4 (1 .go, 3 other)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if strings.Contains(got, " .,") || strings.HasSuffix(got, " .)") || strings.Contains(got, " .)") {
		t.Fatalf("bare-dot extension rendered in %q", got)
	}
}

func TestFormatLargeFilesSection(t *testing.T) {
	stats := []awarenessFileStat{
		{RelPath: "small.go", Lines: 2},
		{RelPath: "big.py", Lines: 100},
		{RelPath: "mid.js", Lines: 50},
		{RelPath: "noext", Lines: 0}, // not a source ext; no lines counted
	}
	got := formatLargeFilesSection(stats)
	want := "    big.py (100 lines)\n    mid.js (50 lines)\n    small.go (2 lines)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Top-10 cap.
	many := make([]awarenessFileStat, 0, 15)
	for i := 0; i < 15; i++ {
		many = append(many, awarenessFileStat{RelPath: strings.Repeat("x", i) + "f.go", Lines: i + 1})
	}
	sorted := strings.Split(formatLargeFilesSection(many), "\n")
	if len(sorted) != 10 {
		t.Fatalf("expected 10 lines, got %d", len(sorted))
	}
	if !strings.Contains(sorted[0], "(15 lines)") {
		t.Fatalf("expected highest line count first, got %q", sorted[0])
	}
	// Line-count ties break deterministically by RelPath ascending.
	tie := []awarenessFileStat{
		{RelPath: "b.go", Lines: 5},
		{RelPath: "a.go", Lines: 5},
		{RelPath: "c.go", Lines: 5},
	}
	wantTie := "    a.go (5 lines)\n    b.go (5 lines)\n    c.go (5 lines)"
	if got := formatLargeFilesSection(tie); got != wantTie {
		t.Fatalf("tie ordering: got %q, want %q", got, wantTie)
	}
}

func TestCountFileLinesMinifiedJS(t *testing.T) {
	dir := t.TempDir()
	// Minified-style file: one huge line over bufio.Scanner's 64 KiB default
	// token limit, plus two short lines. The old Scanner-based implementation
	// returned 0 on ErrTooLong; the read-loop must count 3.
	minified := dir + "/bundle.js"
	huge := strings.Repeat("x", 100<<10) // 100 KiB, no newline
	if err := os.WriteFile(minified, []byte(huge+"\nline2\nline3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := countFileLines(minified); got != 3 {
		t.Fatalf("minified js: expected 3 lines, got %d", got)
	}
	// Final partial line (no trailing newline) counts as a line.
	partial := dir + "/partial.js"
	if err := os.WriteFile(partial, []byte("a\nb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := countFileLines(partial); got != 2 {
		t.Fatalf("partial final line: expected 2 lines, got %d", got)
	}
	// Empty file counts as 0.
	empty := dir + "/empty.js"
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := countFileLines(empty); got != 0 {
		t.Fatalf("empty file: expected 0 lines, got %d", got)
	}
	// Missing file yields 0, no panic.
	if got := countFileLines(dir + "/nope.js"); got != 0 {
		t.Fatalf("missing file: expected 0 lines, got %d", got)
	}
	// Cap: a file with more newlines than awarenessMaxLineCount is capped.
	// Writing plain newlines (~202 KiB) means a 32 KiB read chunk can push
	// the raw count past the cap mid-chunk, exercising the clamp path.
	capped := dir + "/capped.js"
	err := os.WriteFile(capped, []byte(strings.Repeat("\n", awarenessMaxLineCount+2048)), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if got := countFileLines(capped); got != awarenessMaxLineCount {
		t.Fatalf("capped file: expected %d lines, got %d", awarenessMaxLineCount, got)
	}
}

func TestBuildProjectAwarenessSectionEndToEnd(t *testing.T) {
	root := t.TempDir()
	writeRepoFile(t, root, "main.go", "package main\n")
	writeRepoFile(t, root, "docs/readme.md", "# x\n")
	writeRepoFile(t, root, ".git/config", "[core]\n")

	out := buildProjectAwarenessSection(root)
	if !strings.Contains(out, "Files: 2 (1 .go, 1 .md)") {
		t.Fatalf("expected file summary in output, got:\n%s", out)
	}
	if strings.Contains(out, "config") || strings.Contains(out, ".git") {
		t.Fatalf(".git contents must not appear, got:\n%s", out)
	}
	// Deterministic ordering does not matter here beyond presence of the header.
	if !strings.Contains(out, "Project structure:") {
		t.Fatalf("expected project structure header, got:\n%s", out)
	}
}

func TestBuildProjectAwarenessSectionMissingDir(t *testing.T) {
	out := buildProjectAwarenessSection(filepath.Join(t.TempDir(), "nope"))
	// With no files and no git repo, the section must be empty rather than
	// error or print zeros.
	if out != "" {
		t.Fatalf("expected empty output for missing dir, got:\n%s", out)
	}
}

// TestScanRepoFilesSortedPathsSanity guards the forward-slash normalization:
// walking nested dirs yields the same rel paths regardless of platform
// separators (filepath.ToSlash collapses them).
func TestScanRepoFilesSortedPathsSanity(t *testing.T) {
	root := t.TempDir()
	writeRepoFile(t, root, "a/b/c/deep.go", "package c\n")
	writeRepoFile(t, root, "a/b/top.go", "package b\n")
	_, stats := scanRepoFiles(root)
	paths := make([]string, 0, len(stats))
	for _, s := range stats {
		paths = append(paths, s.RelPath)
	}
	sort.Strings(paths)
	want := []string{"a/b/c/deep.go", "a/b/top.go"}
	if len(paths) != len(want) {
		t.Fatalf("expected %v, got %v", want, paths)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, paths)
		}
	}
}

func TestScanRepoFilesCapsVisitedDirectories(t *testing.T) {
	root := t.TempDir()
	// Create 10 empty directories that sort before "z/target.go".
	// With maxEntries=5 (root + 4 empty dirs), traversal must stop before
	// reaching z/target.go even though zero regular files were seen yet.
	for _, name := range []string{"d01", "d02", "d03", "d04", "d05", "d06", "d07", "d08", "d09", "d10"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeRepoFile(t, root, "z/target.go", "package z\n")

	total, stats := scanRepoFilesBounded(root, 5)
	if total != 0 || len(stats) != 0 {
		t.Fatalf("expected walk to stop at empty-dir entry cap before z/target.go, got total=%d stats=%v", total, stats)
	}

	// With a higher cap covering all entries, z/target.go is discovered.
	total, stats = scanRepoFilesBounded(root, 50)
	if total != 1 || len(stats) != 1 || stats[0].RelPath != "z/target.go" {
		t.Fatalf("expected z/target.go when cap allows full walk, got total=%d stats=%v", total, stats)
	}
}

func TestCountFileLinesHardReadByteCap(t *testing.T) {
	dir := t.TempDir()
	// 200 lines of "abcd\n" = 1000 bytes total.
	p := filepath.Join(dir, "lines.go")
	if err := os.WriteFile(p, []byte(strings.Repeat("abcd\n", 200)), 0o644); err != nil {
		t.Fatal(err)
	}

	// Cap at 100 bytes => exactly 20 lines read; remaining 900 bytes never read.
	if got := countFileLinesBounded(p, 100, awarenessMaxLineCount); got != 20 {
		t.Fatalf("byte-capped count: got %d, want 20", got)
	}

	// Cap mid-line (102 bytes = 20 complete lines + "ab") counts the partial line.
	if got := countFileLinesBounded(p, 102, awarenessMaxLineCount); got != 21 {
		t.Fatalf("mid-line byte-capped count: got %d, want 21", got)
	}

	// Production countFileLines also enforces awarenessMaxLineFile directly
	// (guarding against TOCTOU file growth after d.Info()).
	big := filepath.Join(dir, "oversized.go")
	// 1 MiB + 64 KiB of 64-byte lines (16384 lines in the first 1 MiB + 1024 past it).
	line64 := strings.Repeat("a", 63) + "\n"
	if err := os.WriteFile(big, []byte(strings.Repeat(line64, (awarenessMaxLineFile/64)+1024)), 0o644); err != nil {
		t.Fatal(err)
	}
	wantAtCap := awarenessMaxLineFile / 64
	if got := countFileLines(big); got != wantAtCap {
		t.Fatalf("production countFileLines byte cap: got %d, want %d", got, wantAtCap)
	}
}
