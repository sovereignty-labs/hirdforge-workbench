package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// M4 glob budgets — same style as read/grep: bounded result count, every cap
// announced. There is also a bounded scan (maxGlobFilesScanned) so a
// pathological pattern over a huge tree fails predictably rather than hanging.
const (
	defaultGlobMaxResults = 500
	maxGlobFilesScanned   = 50000
)

// GlobTool finds workspace paths matching a glob pattern. Go's stdlib
// filepath.Match/filepath.Glob has no `**` (match any number of path
// segments), which is the pattern shape that actually matters for "find this
// file somewhere under the tree" — so this implements doublestar segment
// matching directly over a directory walk. Deliberately stdlib-only: adding a
// doublestar dependency for this is a new-dependency call (CLAUDE.md
// stop-and-ask trigger #4), and a ~20-line matcher does not clear that bar.
type GlobTool struct {
	WorkDir    string
	ExtraRoots []string
	MaxResults int
}

func NewGlobTool(workDir string) *GlobTool {
	return &GlobTool{WorkDir: workDir, MaxResults: defaultGlobMaxResults}
}

func (t *GlobTool) maxResults() int {
	if t.MaxResults > 0 {
		return t.MaxResults
	}
	return defaultGlobMaxResults
}

func (t *GlobTool) Name() string { return "glob" }

func (t *GlobTool) Description() string {
	return "Find workspace paths matching a glob pattern: shell-style `*`/`?`/`[...]` per path segment, plus `**` to match any number of directories (e.g. `**/*.go`, `pkg/**/main.go`, `cmd/*/main.go`). Read-only. Returns matching paths, sorted, capped, and truncation-announced."
}

func (t *GlobTool) Parameters() map[string]string {
	return map[string]string{
		"pattern": "Glob pattern matched against workspace-relative paths, e.g. `**/*.go` or `pkg/tools/*_test.go`",
		"path":    "Optional: restrict the search to this workspace-relative subdirectory ('.' or empty = whole workspace)",
	}
}

// splitGlobPattern normalizes a pattern into `/`-separated segments and
// validates each non-`**` segment as a filepath.Match pattern up front, so a
// malformed pattern (e.g. an unterminated `[` class) is coached immediately
// instead of failing silently mid-walk.
func splitGlobPattern(pattern string) ([]string, error) {
	p := strings.TrimSpace(pattern)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil, fmt.Errorf("empty pattern")
	}
	segs := strings.Split(p, "/")
	for _, s := range segs {
		if s == "**" || s == "" {
			continue
		}
		if _, err := filepath.Match(s, ""); err != nil {
			return nil, err
		}
	}
	return segs, nil
}

// matchGlobSegments implements doublestar semantics: `**` matches zero or
// more whole path segments, everything else matches exactly one segment via
// filepath.Match. Standard two-way recursion (try consuming the `**`, try
// leaving it to absorb one more segment); pattern depth in practice is a
// handful of segments, so this never approaches pathological blowup.
func matchGlobSegments(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		if matchGlobSegments(pat[1:], name) {
			return true
		}
		return len(name) > 0 && matchGlobSegments(pat, name[1:])
	}
	if len(name) == 0 {
		return false
	}
	ok, err := filepath.Match(pat[0], name[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobSegments(pat[1:], name[1:])
}

func (t *GlobTool) Execute(args map[string]interface{}) ToolResult {
	pattern, _ := args["pattern"].(string)
	if strings.TrimSpace(pattern) == "" {
		return ToolResult{Error: "pattern is required — a glob, e.g. `**/*.go` or `pkg/tools/*_test.go`."}
	}
	patSegs, err := splitGlobPattern(pattern)
	if err != nil {
		return ToolResult{Error: fmt.Sprintf(
			"invalid glob %q: %v. Use `/`-separated segments with shell-style `*`/`?`/`[...]` per segment, and `**` to "+
				"match any number of directories. Example valid patterns: `**/*.go`, `pkg/**/main.go`, `cmd/*/main.go`.",
			pattern, err)}
	}

	path, _ := args["path"].(string)
	if strings.TrimSpace(path) == "" {
		path = "."
	}
	absRoot, err := resolvePathInRoots(t.WorkDir, t.ExtraRoots, path)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return ToolResult{Error: pathNotFoundMessage(t.WorkDir, path)}
		}
		return ToolResult{Error: err.Error()}
	}
	if !info.IsDir() {
		return ToolResult{Error: fmt.Sprintf("%s is a file, not a directory — glob searches a directory tree; use `read` for a single file.", path)}
	}

	var results []string
	scanned := 0
	scanLimitHit := false
	_ = filepath.WalkDir(absRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != absRoot && grepSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		scanned++
		if scanned > maxGlobFilesScanned {
			scanLimitHit = true
			return filepath.SkipAll
		}
		rel, relErr := filepath.Rel(t.WorkDir, p)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if matchGlobSegments(patSegs, strings.Split(rel, "/")) {
			results = append(results, rel)
		}
		return nil
	})

	if len(results) == 0 {
		msg := fmt.Sprintf("No paths match %q under %s.", pattern, path)
		if scanLimitHit {
			msg += fmt.Sprintf(" (search stopped after scanning %d files — narrow `path` to search a smaller subtree.)", maxGlobFilesScanned)
		}
		return ToolResult{Output: msg}
	}

	sort.Strings(results)
	total := len(results)
	resultCap := t.maxResults()
	truncated := total > resultCap
	if truncated {
		results = results[:resultCap]
	}
	out := strings.Join(results, "\n")
	if truncated {
		out += fmt.Sprintf("\n\n[glob: showing %d of %d matches (result cap reached) — narrow the pattern or path to see the rest]", resultCap, total)
	} else if scanLimitHit {
		out += fmt.Sprintf("\n\n[glob: search stopped after scanning %d files — results above may be incomplete; narrow `path` to search a smaller subtree]", maxGlobFilesScanned)
	}
	return ToolResult{Output: out}
}
