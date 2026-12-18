package tools

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// M4 grep budgets (BUILDER_HARNESS §M4) — mirror the read tool's budget style:
// bounded match count, bounded output bytes, per-line truncation, every cap
// announced so a model narrows its search instead of assuming completeness.
const (
	defaultGrepMaxMatches = 200
	defaultGrepMaxBytes   = 30 * 1024
	defaultGrepMaxLineLen = 500
	// grepMaxFileSize bounds a single file's scan; files larger than this are
	// skipped (silently — a huge generated file is never what a pattern search
	// wants, and .git is already excluded by name).
	grepMaxFileSize = 5 * 1024 * 1024
)

// grepSkipDirs are directory names never worth descending into for a content
// search: the git object store and vendored/generated dependency trees.
var grepSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
}

// peekLooksBinary is a cheap binary sniff for a short read-ahead buffer (a
// PREFIX of the file, not the whole content). It deliberately does not call
// utf8.Valid — a valid UTF-8 file can have a multi-byte rune split across the
// peek boundary, which would false-positive as binary. The NUL-byte heuristic
// (what git and GNU grep use) is boundary-safe.
func peekLooksBinary(peek []byte) bool {
	for _, b := range peek {
		if b == 0 {
			return true
		}
	}
	return false
}

// GrepTool searches workspace file contents by Go regexp (RE2 syntax),
// M4-budgeted output. Read-only by construction: it only opens files for
// reading and never escapes the workspace (resolvePath, shared with read/edit).
type GrepTool struct {
	WorkDir    string
	ExtraRoots []string
	// Budgets (config, not constants). Zero falls back to the defaults.
	MaxMatches int
	MaxBytes   int
	MaxLineLen int
}

func NewGrepTool(workDir string) *GrepTool {
	return &GrepTool{
		WorkDir:    workDir,
		MaxMatches: defaultGrepMaxMatches,
		MaxBytes:   defaultGrepMaxBytes,
		MaxLineLen: defaultGrepMaxLineLen,
	}
}

func (t *GrepTool) maxMatches() int {
	if t.MaxMatches > 0 {
		return t.MaxMatches
	}
	return defaultGrepMaxMatches
}

func (t *GrepTool) maxBytes() int {
	if t.MaxBytes > 0 {
		return t.MaxBytes
	}
	return defaultGrepMaxBytes
}

func (t *GrepTool) maxLineLen() int {
	if t.MaxLineLen > 0 {
		return t.MaxLineLen
	}
	return defaultGrepMaxLineLen
}

func (t *GrepTool) Name() string { return "grep" }

func (t *GrepTool) Description() string {
	return "Search file contents in the workspace by regular expression (Go RE2 syntax, e.g. `func\\s+Handle\\w*` or `TODO|FIXME`). Read-only. Returns `path:line: matched line`, sorted, capped, and truncation-announced — use `path` and `glob` to narrow a search that hits the cap."
}

func (t *GrepTool) Parameters() map[string]string {
	return map[string]string{
		"pattern": "Go regexp (RE2 syntax) to search for, e.g. `func\\s+\\w+Handler` or `TODO|FIXME`",
		"path":    "Optional: file or directory to search, relative to workspace ('.' or empty = whole workspace)",
		"glob":    "Optional: only search files whose base name matches this shell glob, e.g. `*.go`",
	}
}

// grepMatch is one matched line, kept until the whole tree is scanned so
// output can be sorted deterministically (path, then line) before budgets
// are applied.
type grepMatch struct {
	relPath string
	line    int
	text    string
}

func (t *GrepTool) Execute(args map[string]interface{}) ToolResult {
	patternStr, _ := args["pattern"].(string)
	if strings.TrimSpace(patternStr) == "" {
		return ToolResult{Error: "pattern is required — a Go regexp (RE2 syntax), e.g. `func\\s+Handle\\w*` or `TODO|FIXME`."}
	}
	re, err := regexp.Compile(patternStr)
	if err != nil {
		return ToolResult{Error: fmt.Sprintf(
			"invalid regex %q: %v. This tool uses Go's RE2 syntax (no backreferences/lookaround). "+
				"To search literal text containing regex metacharacters, escape it — e.g. a literal `.` is `\\.`, "+
				"a literal `(` is `\\(`. Example valid pattern: `func\\s+Handle\\w*`.",
			patternStr, err)}
	}

	globPat, _ := args["glob"].(string)
	if globPat != "" {
		if _, err := filepath.Match(globPat, "x"); err != nil {
			return ToolResult{Error: fmt.Sprintf("invalid glob %q: %v. Use a shell-style glob, e.g. `*.go` or `test_*.py`.", globPat, err)}
		}
	}

	path, _ := args["path"].(string)
	if strings.TrimSpace(path) == "" {
		path = "."
	}
	absPath, err := resolvePathInRoots(t.WorkDir, t.ExtraRoots, path)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ToolResult{Error: pathNotFoundMessage(t.WorkDir, path)}
		}
		return ToolResult{Error: err.Error()}
	}

	var matches []grepMatch
	matchCount := 0
	capped := false
	// What the search passed over. Reported with the result: an unsearched
	// file must not look like a file with no match.
	tooLarge, cutShort := 0, 0

	scanFile := func(p string) {
		if capped {
			return
		}
		if globPat != "" {
			if ok, _ := filepath.Match(globPat, filepath.Base(p)); !ok {
				return
			}
		}
		fi, statErr := os.Stat(p)
		// Regular files only: opening a FIFO blocks until something writes.
		if statErr != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			return
		}
		if fi.Size() > grepMaxFileSize {
			// Not searched — and a result that does not say so reads as
			// "no match in this file".
			tooLarge++
			return
		}
		f, openErr := os.Open(p)
		if openErr != nil {
			return
		}
		defer f.Close()

		peek := make([]byte, 4096)
		n, _ := f.Read(peek)
		if peekLooksBinary(peek[:n]) {
			return
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return
		}

		rel, relErr := filepath.Rel(t.WorkDir, p)
		if relErr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if !re.MatchString(line) {
				continue
			}
			matchCount++
			if matchCount > t.maxMatches() {
				capped = true
				return
			}
			disp := line
			if len(disp) > t.maxLineLen() {
				disp = disp[:t.maxLineLen()] + fmt.Sprintf("…[truncated, %d more chars]", len(line)-t.maxLineLen())
			}
			matches = append(matches, grepMatch{relPath: rel, line: lineNo, text: disp})
		}
		if scanner.Err() != nil {
			// A line longer than the scanner's buffer ends this file's scan:
			// everything after it went unsearched.
			cutShort++
		}
	}

	// A walk reaches files nobody named. A symlink among them that points
	// out of the workspace (committed to the repo, shipped in a dependency)
	// would make a bare `grep` print a file from anywhere on disk, with no
	// path for the policy to judge. Such links are not searched, and the
	// result says how many were passed over. A file named explicitly is
	// the policy's call, not this walk's.
	outsideLinks := 0
	wsRoot, wsRootErr := filepath.EvalSymlinks(t.WorkDir)
	leavesWorkspace := func(p string) bool {
		if wsRootErr != nil {
			return false
		}
		target, err := filepath.EvalSymlinks(p)
		if err != nil {
			return true // dangling or unreadable: nothing to search
		}
		return target != wsRoot && !strings.HasPrefix(target, wsRoot+string(os.PathSeparator))
	}
	if info.IsDir() {
		_ = filepath.WalkDir(absPath, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if capped {
				return filepath.SkipAll
			}
			if d.IsDir() {
				if p != absPath && grepSkipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 && leavesWorkspace(p) {
				outsideLinks++
				return nil
			}
			scanFile(p)
			return nil
		})
	} else {
		scanFile(absPath)
	}
	linkNote := ""
	if outsideLinks > 0 {
		linkNote = fmt.Sprintf("\n\n[grep: %d symlink(s) pointing outside the workspace were not searched]", outsideLinks)
	}
	if tooLarge > 0 {
		linkNote += fmt.Sprintf("\n\n[grep: %d file(s) larger than %d MB were not searched]", tooLarge, grepMaxFileSize/(1024*1024))
	}
	if cutShort > 0 {
		linkNote += fmt.Sprintf("\n\n[grep: %d file(s) were only partly searched — a line longer than 1 MB ended the scan]", cutShort)
	}

	if len(matches) == 0 {
		if globPat != "" {
			return ToolResult{Output: fmt.Sprintf("No matches for %q under %s (glob %q).", patternStr, path, globPat) + linkNote}
		}
		return ToolResult{Output: fmt.Sprintf("No matches for %q under %s.", patternStr, path) + linkNote}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].relPath != matches[j].relPath {
			return matches[i].relPath < matches[j].relPath
		}
		return matches[i].line < matches[j].line
	})

	var b strings.Builder
	emitted := 0
	byteCapped := false
	for _, m := range matches {
		rendered := fmt.Sprintf("%s:%d: %s\n", m.relPath, m.line, m.text)
		if b.Len() > 0 && b.Len()+len(rendered) > t.maxBytes() {
			byteCapped = true
			break
		}
		b.WriteString(rendered)
		emitted++
	}
	out := strings.TrimRight(b.String(), "\n")
	if capped || byteCapped || emitted < len(matches) {
		reason := "match cap"
		if byteCapped {
			reason = "output size cap"
		}
		out += fmt.Sprintf("\n\n[grep: showing %d match(es) (%s reached) — narrow the pattern, path, or glob to see the rest]", emitted, reason)
	}
	return ToolResult{Output: out + linkNote}
}
