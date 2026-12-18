package tools

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func writeTreeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGrepToolName(t *testing.T) {
	if got := NewGrepTool(t.TempDir()).Name(); got != "grep" {
		t.Fatalf("name = %q, want grep", got)
	}
}

func TestGrepFindsMatchAcrossFiles(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "a.go", "package a\n\nfunc Handle() {}\n")
	writeTreeFile(t, ws, "sub/b.go", "package b\n\nfunc HandleOther() {}\n")
	writeTreeFile(t, ws, "c.go", "package c\n\nfunc NoMatch() {}\n")

	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": `func Handle\w*`})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !strings.Contains(res.Output, "a.go:3: func Handle() {}") {
		t.Errorf("missing a.go match: %q", res.Output)
	}
	if !strings.Contains(res.Output, "sub/b.go:3: func HandleOther() {}") {
		t.Errorf("missing sub/b.go match: %q", res.Output)
	}
	if strings.Contains(res.Output, "NoMatch") {
		t.Errorf("should not match unrelated line: %q", res.Output)
	}
}

func TestGrepNoMatch(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "a.go", "package a\n")
	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": `NeverThere`})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !strings.Contains(res.Output, "No matches") {
		t.Errorf("expected no-match message, got: %q", res.Output)
	}
}

func TestGrepInvalidRegexCoaches(t *testing.T) {
	ws := t.TempDir()
	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": `(unclosed`})
	if res.Error == "" {
		t.Fatal("expected coaching error for invalid regex")
	}
	if !strings.Contains(res.Error, "invalid regex") || !strings.Contains(res.Error, "Example") {
		t.Errorf("coaching error should explain and give an example: %q", res.Error)
	}
	// M2: a bad tool call is a coaching ToolResult.Error, never something that
	// would abort the loop — the caller's contract is the same shape as any
	// other tool error (checked structurally by the absence of a panic/os.Exit,
	// which this test's normal return already proves).
}

func TestGrepMissingPatternCoaches(t *testing.T) {
	ws := t.TempDir()
	res := NewGrepTool(ws).Execute(map[string]interface{}{})
	if res.Error == "" || !strings.Contains(res.Error, "pattern is required") {
		t.Errorf("missing pattern should coach: %q", res.Error)
	}
}

func TestGrepBudgetTruncatesMatchCount(t *testing.T) {
	ws := t.TempDir()
	tool := NewGrepTool(ws)
	tool.MaxMatches = 5
	var b strings.Builder
	for i := 0; i < 50; i++ {
		b.WriteString("needle line " + strconv.Itoa(i) + "\n")
	}
	writeTreeFile(t, ws, "big.txt", b.String())

	res := tool.Execute(map[string]interface{}{"pattern": "needle"})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got := strings.Count(res.Output, "needle line")
	if got != 5 {
		t.Errorf("expected exactly 5 matches emitted, got %d: %q", got, res.Output)
	}
	if !strings.Contains(res.Output, "match cap") {
		t.Errorf("truncation must be announced: %q", res.Output)
	}
}

func TestGrepBudgetTruncatesByBytes(t *testing.T) {
	ws := t.TempDir()
	tool := NewGrepTool(ws)
	tool.MaxBytes = 60 // tiny: forces a size-limit stop well before the match cap
	var b strings.Builder
	for i := 0; i < 50; i++ {
		b.WriteString("needle line " + strconv.Itoa(i) + "\n")
	}
	writeTreeFile(t, ws, "big.txt", b.String())

	res := tool.Execute(map[string]interface{}{"pattern": "needle"})
	if !strings.Contains(res.Output, "output size cap") {
		t.Errorf("byte-budget stop must be announced: %q", res.Output)
	}
}

func TestGrepTruncatesLongMatchedLine(t *testing.T) {
	ws := t.TempDir()
	tool := NewGrepTool(ws)
	tool.MaxLineLen = 20
	long := strings.Repeat("x", 100)
	writeTreeFile(t, ws, "l.txt", "needle "+long+"\n")

	res := tool.Execute(map[string]interface{}{"pattern": "needle"})
	if !strings.Contains(res.Output, "truncated") {
		t.Errorf("over-long matched line should be marked truncated: %q", res.Output)
	}
	if strings.Contains(res.Output, strings.Repeat("x", 100)) {
		t.Error("full over-long line must not be emitted")
	}
}

func TestGrepPathOutsideWorkspaceRefused(t *testing.T) {
	ws := t.TempDir()
	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": "x", "path": "../../etc"})
	if res.Error == "" {
		t.Fatal("path escape must be refused")
	}
}

func TestGrepScopedToSubdir(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "sub/a.go", "needle\n")
	writeTreeFile(t, ws, "other/b.go", "needle\n")

	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": "needle", "path": "sub"})
	if !strings.Contains(res.Output, "sub/a.go") {
		t.Errorf("expected match under sub/: %q", res.Output)
	}
	if strings.Contains(res.Output, "other/b.go") {
		t.Errorf("path scoping should exclude other/: %q", res.Output)
	}
}

func TestGrepGlobFilter(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "a.go", "needle\n")
	writeTreeFile(t, ws, "a.txt", "needle\n")

	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": "needle", "glob": "*.go"})
	if !strings.Contains(res.Output, "a.go") {
		t.Errorf("expected a.go match: %q", res.Output)
	}
	if strings.Contains(res.Output, "a.txt") {
		t.Errorf("glob filter should exclude a.txt: %q", res.Output)
	}
}

func TestGrepInvalidGlobCoaches(t *testing.T) {
	ws := t.TempDir()
	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": "x", "glob": "["})
	if res.Error == "" || !strings.Contains(res.Error, "invalid glob") {
		t.Errorf("malformed glob should coach: %q", res.Error)
	}
}

func TestGrepSkipsBinaryAndGitFiles(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, ".git/config", "needle\n")
	binPath := filepath.Join(ws, "bin.dat")
	if err := os.WriteFile(binPath, []byte("needle\x00binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTreeFile(t, ws, "ok.txt", "needle\n")

	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": "needle"})
	if strings.Contains(res.Output, ".git") {
		t.Errorf(".git must never be searched: %q", res.Output)
	}
	if strings.Contains(res.Output, "bin.dat") {
		t.Errorf("binary file must be skipped: %q", res.Output)
	}
	if !strings.Contains(res.Output, "ok.txt") {
		t.Errorf("expected the text file to match: %q", res.Output)
	}
}

func TestGrepSingleFilePath(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "a.go", "line one\nneedle here\nline three\n")
	res := NewGrepTool(ws).Execute(map[string]interface{}{"pattern": "needle", "path": "a.go"})
	if !strings.Contains(res.Output, "a.go:2: needle here") {
		t.Errorf("single-file grep should report the match: %q", res.Output)
	}
}
