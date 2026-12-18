package tools

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGlobToolName(t *testing.T) {
	if got := NewGlobTool(t.TempDir()).Name(); got != "glob" {
		t.Fatalf("name = %q, want glob", got)
	}
}

func TestGlobDoubleStarMatchesAnyDepth(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "main.go", "package main\n")
	writeTreeFile(t, ws, "pkg/tools/grep.go", "package tools\n")
	writeTreeFile(t, ws, "pkg/tools/deep/nested/x.go", "package deep\n")
	writeTreeFile(t, ws, "pkg/tools/grep.md", "not go\n")

	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "**/*.go"})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	for _, want := range []string{"main.go", "pkg/tools/grep.go", "pkg/tools/deep/nested/x.go"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("expected %q in output: %q", want, res.Output)
		}
	}
	if strings.Contains(res.Output, "grep.md") {
		t.Errorf("non-.go file should not match: %q", res.Output)
	}
}

func TestGlobSegmentWildcard(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "cmd/agent/main.go", "x\n")
	writeTreeFile(t, ws, "cmd/gateway/main.go", "x\n")
	writeTreeFile(t, ws, "cmd/agent/helper.go", "x\n")

	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "cmd/*/main.go"})
	if !strings.Contains(res.Output, "cmd/agent/main.go") || !strings.Contains(res.Output, "cmd/gateway/main.go") {
		t.Errorf("expected both main.go files: %q", res.Output)
	}
	if strings.Contains(res.Output, "helper.go") {
		t.Errorf("single segment wildcard should not cross a directory: %q", res.Output)
	}
}

func TestGlobNoMatch(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "a.go", "x\n")
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "**/*.rs"})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !strings.Contains(res.Output, "No paths match") {
		t.Errorf("expected no-match message: %q", res.Output)
	}
}

func TestGlobMissingPatternCoaches(t *testing.T) {
	ws := t.TempDir()
	res := NewGlobTool(ws).Execute(map[string]interface{}{})
	if res.Error == "" || !strings.Contains(res.Error, "pattern is required") {
		t.Errorf("missing pattern should coach: %q", res.Error)
	}
}

func TestGlobInvalidPatternCoaches(t *testing.T) {
	ws := t.TempDir()
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "["})
	if res.Error == "" || !strings.Contains(res.Error, "invalid glob") {
		t.Errorf("malformed pattern should coach: %q", res.Error)
	}
}

func TestGlobBudgetTruncatesWithMarker(t *testing.T) {
	ws := t.TempDir()
	tool := NewGlobTool(ws)
	tool.MaxResults = 5
	for i := 0; i < 20; i++ {
		writeTreeFile(t, ws, "files/f"+strconv.Itoa(i)+".txt", "x\n")
	}
	res := tool.Execute(map[string]interface{}{"pattern": "**/*.txt"})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got := strings.Count(res.Output, ".txt")
	// One of the counted ".txt" occurrences is inside the truncation marker text
	// itself ("... matches"), so assert on lines instead for an exact count.
	lines := strings.Split(strings.TrimSpace(res.Output), "\n")
	fileLines := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "files/") {
			fileLines++
		}
	}
	if fileLines != 5 {
		t.Errorf("expected exactly 5 result lines, got %d (raw .txt count %d): %q", fileLines, got, res.Output)
	}
	if !strings.Contains(res.Output, "result cap reached") {
		t.Errorf("truncation must be announced: %q", res.Output)
	}
	if !strings.Contains(res.Output, "of 20 matches") {
		t.Errorf("truncation marker should report the true total: %q", res.Output)
	}
}

func TestGlobResultsAreSorted(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "z.go", "x\n")
	writeTreeFile(t, ws, "a.go", "x\n")
	writeTreeFile(t, ws, "m.go", "x\n")
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "*.go"})
	lines := strings.Split(strings.TrimSpace(res.Output), "\n")
	if len(lines) != 3 || lines[0] != "a.go" || lines[1] != "m.go" || lines[2] != "z.go" {
		t.Errorf("expected sorted output, got %v", lines)
	}
}

func TestGlobPathScopesSearch(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "sub/a.go", "x\n")
	writeTreeFile(t, ws, "other/b.go", "x\n")
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "**/*.go", "path": "sub"})
	if !strings.Contains(res.Output, "sub/a.go") {
		t.Errorf("expected sub/a.go: %q", res.Output)
	}
	if strings.Contains(res.Output, "other/b.go") {
		t.Errorf("path scoping should exclude other/: %q", res.Output)
	}
}

func TestGlobPathOutsideWorkspaceRefused(t *testing.T) {
	ws := t.TempDir()
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "*.go", "path": "../../etc"})
	if res.Error == "" {
		t.Fatal("path escape must be refused")
	}
}

func TestGlobExcludesGitDir(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, ".git/config.go", "x\n")
	writeTreeFile(t, ws, "real.go", "x\n")
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "**/*.go"})
	if strings.Contains(res.Output, ".git") {
		t.Errorf(".git must never be searched: %q", res.Output)
	}
	if !strings.Contains(res.Output, "real.go") {
		t.Errorf("expected real.go: %q", res.Output)
	}
}

func TestGlobFileAsPathRejected(t *testing.T) {
	ws := t.TempDir()
	writeTreeFile(t, ws, "a.go", "x\n")
	res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "*.go", "path": "a.go"})
	if res.Error == "" || !strings.Contains(res.Error, "not a directory") {
		t.Errorf("a file path should be refused with a directory hint: %q", res.Error)
	}
}

// P1-4: a symlink inside the workspace pointing outside it is refused for the
// read-only tools too (list-dir and glob), while a symlink that resolves
// inside the workspace keeps working.
func TestReadOnlyToolsRefuseSymlinkEscape(t *testing.T) {
	outside := t.TempDir()
	writeTreeFile(t, outside, "passwd-like.txt", "root:x:0:0\n")
	ws := t.TempDir()
	writeTreeFile(t, ws, "inside.txt", "ok\n")
	if err := os.Symlink(outside, filepath.Join(ws, "escape")); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(ws, "real")
	writeTreeFile(t, inner, "x.txt", "x\n")
	if err := os.Symlink(inner, filepath.Join(ws, "alias")); err != nil {
		t.Fatal(err)
	}

	if res := NewListDirTool(ws).Execute(map[string]interface{}{"path": "escape"}); res.Error == "" {
		t.Errorf("list-dir through a symlink escape should be refused, got %q", res.Output)
	}
	if res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "*", "path": "escape"}); res.Error == "" {
		t.Errorf("glob through a symlink escape should be refused, got %q", res.Output)
	}
	// The in-workspace alias still works for list-dir; glob's walk does not
	// descend through it, so a match is asserted only for the escape-free root.
	if res := NewListDirTool(ws).Execute(map[string]interface{}{"path": "alias"}); res.Error != "" {
		t.Errorf("list-dir through an in-workspace alias refused: %s", res.Error)
	}
	if res := NewGlobTool(ws).Execute(map[string]interface{}{"pattern": "real/*.txt"}); res.Error != "" || !strings.Contains(res.Output, "x.txt") {
		t.Errorf("glob of an in-workspace dir refused: %s / %q", res.Error, res.Output)
	}
}
