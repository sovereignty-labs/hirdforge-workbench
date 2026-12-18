package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	diffMaxFiles            = 200
	diffMaxPerFileBytes     = 128 * 1024
	diffMaxTotalBytes       = 1024 * 1024
	diffMaxLegacyBytes      = 1024 * 1024
	diffMaxUntrackedBytes   = 64 * 1024
	diffMaxUntrackedLines   = 400
	diffMaxContextLines     = 200
	diffMaxContextFileBytes = 4 * 1024 * 1024
	diffBinaryProbeBytes    = 8192
)

type diffFileItem struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Status    string `json:"status"`            // "M" | "A" | "D" | "R" | "?"
	Section   string `json:"section,omitempty"` // "staged" | "unstaged" | "untracked" (scope=uncommitted)
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Diff      string `json:"diff"`
}

type diffScopedResponse struct {
	ThreadID          string         `json:"thread_id"`
	Branch            string         `json:"branch"`
	BaseBranch        string         `json:"base_branch"`
	Staged            string         `json:"staged"`
	Unstaged          string         `json:"unstaged"`
	Untracked         string         `json:"untracked"`
	AheadCommits      int            `json:"ahead_commits"`
	Scope             string         `json:"scope"`
	BaseRef           string         `json:"base_ref"`
	Ahead             int            `json:"ahead"`
	Behind            int            `json:"behind"`
	Files             []diffFileItem `json:"files"`
	TotalFiles        int            `json:"total_files"`
	AllCount          int            `json:"all_count"`
	UncommittedCount  int            `json:"uncommitted_count"`
	Truncated         bool           `json:"truncated,omitempty"`
	BaseUnavailable   bool           `json:"base_unavailable,omitempty"`
	ComparisonWarning string         `json:"comparison_warning,omitempty"`
	WorktreeHead      string         `json:"worktree_head,omitempty"`
}

type diffContextLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type diffContextResponse struct {
	File       string            `json:"file"`
	Start      int               `json:"start"`
	End        int               `json:"end"`
	TotalLines *int              `json:"total_lines,omitempty"`
	Lines      []diffContextLine `json:"lines"`
	Truncated  bool              `json:"truncated,omitempty"`
}

// applyGitStdoutBounded executes a pinned git command and reads at most
// maxBytes from stdout, cancelling the subprocess immediately if output
// exceeds maxBytes so large generated files or binaries can never OOM.
func applyGitStdoutBounded(ctx context.Context, dir string, maxBytes int, args ...string) ([]byte, bool, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := applyGitCmd(cmdCtx, dir, nil, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	limit := int64(maxBytes) + 1
	data, readErr := io.ReadAll(io.LimitReader(stdout, limit))
	truncated := len(data) > maxBytes
	if truncated {
		data = data[:maxBytes]
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if truncated {
		return data, true, nil
	}
	if readErr != nil {
		return nil, false, readErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return nil, false, errors.New(msg)
	}
	return data, false, nil
}

func trimToLastNewline(b []byte) []byte {
	if idx := bytes.LastIndexByte(b, '\n'); idx >= 0 {
		return b[:idx+1]
	}
	return b
}

func displayBaseRef(ref string) string {
	r := strings.TrimSpace(ref)
	r = strings.TrimPrefix(r, "refs/remotes/")
	r = strings.TrimPrefix(r, "refs/heads/")
	return r
}

func gitRefExists(ctx context.Context, dir, ref string) bool {
	if strings.TrimSpace(ref) == "" {
		return false
	}
	_, err := applyGitStdout(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

func gitEmptyTreeHash(ctx context.Context, dir string) string {
	// Works for both SHA-1 and SHA-256 repositories.
	out, err := applyGitStdout(ctx, dir, "hash-object", "-t", "tree", "/dev/null")
	if err == nil {
		if h := strings.TrimSpace(string(out)); h != "" {
			return h
		}
	}
	return "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
}

func gitAheadBehind(ctx context.Context, dir, baseRef string, headValid bool) (ahead int, behind int) {
	if !headValid || !gitRefExists(ctx, dir, baseRef) {
		return 0, 0
	}
	out, err := applyGitStdout(ctx, dir, "rev-list", "--left-right", "--count", baseRef+"...HEAD")
	if err != nil {
		// Fall back to one-sided ahead count if symmetric range fails.
		if aOut, aErr := applyGitStdout(ctx, dir, "rev-list", "--count", baseRef+"..HEAD"); aErr == nil {
			fmt.Sscanf(strings.TrimSpace(string(aOut)), "%d", &ahead)
		}
		return ahead, 0
	}
	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) >= 2 {
		behind, _ = strconv.Atoi(parts[0])
		ahead, _ = strconv.Atoi(parts[1])
	}
	return ahead, behind
}

type rawDiffMeta struct {
	path      string
	oldPath   string
	status    string
	additions int
	deletions int
	binary    bool
}

func parseNameStatusZ(raw []byte) []rawDiffMeta {
	if len(raw) == 0 {
		return nil
	}
	tokens := bytes.Split(raw, []byte{0})
	var items []rawDiffMeta
	for i := 0; i < len(tokens); {
		st := string(tokens[i])
		if st == "" {
			i++
			continue
		}
		switch {
		case strings.HasPrefix(st, "R") || strings.HasPrefix(st, "C"):
			if i+2 >= len(tokens) {
				return items
			}
			oldP := string(tokens[i+1])
			newP := string(tokens[i+2])
			norm := "R"
			if strings.HasPrefix(st, "C") {
				norm = "A"
			}
			items = append(items, rawDiffMeta{path: newP, oldPath: oldP, status: norm})
			i += 3
		default:
			if i+1 >= len(tokens) {
				return items
			}
			p := string(tokens[i+1])
			norm := "M"
			switch st[0] {
			case 'A':
				norm = "A"
			case 'D':
				norm = "D"
			case 'M', 'T', 'U':
				norm = "M"
			}
			items = append(items, rawDiffMeta{path: p, status: norm})
			i += 2
		}
	}
	return items
}

type numstatEntry struct {
	additions int
	deletions int
	binary    bool
}

func parseNumstatZ(raw []byte) map[string]numstatEntry {
	res := make(map[string]numstatEntry)
	if len(raw) == 0 {
		return res
	}
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); {
		tok := string(tokens[i])
		if tok == "" {
			i++
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			i++
			continue
		}
		addStr, delStr, pathPart := parts[0], parts[1], parts[2]
		var filePath string
		if pathPart == "" {
			// Rename/copy entry in -z mode: next two NUL-separated tokens are oldPath, newPath.
			if i+2 >= len(tokens) {
				break
			}
			filePath = string(tokens[i+2])
			i += 3
		} else {
			filePath = pathPart
			i++
		}
		if addStr == "-" && delStr == "-" {
			res[filePath] = numstatEntry{binary: true}
		} else {
			a, _ := strconv.Atoi(addStr)
			d, _ := strconv.Atoi(delStr)
			res[filePath] = numstatEntry{additions: a, deletions: d}
		}
	}
	return res
}

func collectTrackedDiffMeta(ctx context.Context, dir string, diffArgs ...string) ([]rawDiffMeta, error) {
	nsArgs := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "-M", "--name-status", "-z"}, diffArgs...)
	nsOut, _, err := applyGitStdoutBounded(ctx, dir, diffMaxTotalBytes, nsArgs...)
	if err != nil {
		return nil, err
	}
	items := parseNameStatusZ(nsOut)
	if len(items) == 0 {
		return nil, nil
	}
	numArgs := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "-M", "--numstat", "-z"}, diffArgs...)
	if numOut, _, numErr := applyGitStdoutBounded(ctx, dir, diffMaxTotalBytes, numArgs...); numErr == nil {
		stats := parseNumstatZ(numOut)
		for i := range items {
			if st, ok := stats[items[i].path]; ok {
				items[i].additions = st.additions
				items[i].deletions = st.deletions
				items[i].binary = st.binary
			}
		}
	}
	return items, nil
}

func collectUntrackedPaths(ctx context.Context, dir string) ([]string, error) {
	out, _, err := applyGitStdoutBounded(ctx, dir, diffMaxTotalBytes, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	raw := bytes.Split(out, []byte{0})
	paths := make([]string, 0, len(raw))
	for _, p := range raw {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	return paths, nil
}

func fetchTrackedFilePatch(ctx context.Context, dir string, item rawDiffMeta, budget int, diffArgs ...string) (string, bool, bool) {
	if item.binary {
		return "", true, false
	}
	if budget <= 0 {
		return "", false, true
	}
	capBytes := diffMaxPerFileBytes
	if budget < capBytes {
		capBytes = budget
	}
	args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "-M"}, diffArgs...)
	args = append(args, "--")
	if item.oldPath != "" && item.oldPath != item.path {
		args = append(args, item.oldPath, item.path)
	} else {
		args = append(args, item.path)
	}
	raw, trunc, err := applyGitStdoutBounded(ctx, dir, capBytes, args...)
	if err != nil {
		return "", false, false
	}
	if trunc {
		raw = trimToLastNewline(raw)
	}
	text := string(raw)
	if !trunc && (strings.Contains(text, "\nBinary files ") || strings.HasPrefix(text, "Binary files ") || strings.Contains(text, "\nGIT binary patch")) {
		return "", true, false
	}
	return text, false, trunc
}

// validateWorktreeRelPath validates that relPath is a clean relative slash path
// with no traversal, absolute prefix, backslash, drive letter, or .git segment.
func validateWorktreeRelPath(relPath string) (string, error) {
	if relPath == "" {
		return "", errInvalid("file path is required")
	}
	if strings.ContainsRune(relPath, 0) {
		return "", errInvalid("file path contains NUL byte")
	}
	if strings.ContainsRune(relPath, '\\') {
		return "", errInvalid("file path must use forward slashes")
	}
	if strings.HasPrefix(relPath, "/") || filepath.IsAbs(relPath) {
		return "", errInvalid("file path must be relative to worktree")
	}
	if len(relPath) >= 2 && relPath[1] == ':' {
		return "", errInvalid("file path must not contain a drive prefix")
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errInvalid("file path must not contain traversal or empty segments")
		}
		if seg == ".git" {
			return "", errForbidden("access to .git is not allowed")
		}
	}
	cleanRel := path.Clean(relPath)
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || cleanRel == ".git" || strings.HasPrefix(cleanRel, ".git/") {
		return "", errInvalid("invalid worktree file path")
	}
	return cleanRel, nil
}

// resolveSafeWorktreePath validates that relPath is a clean relative path
// inside wtDir, never traversing "..", never targeting ".git", and never
// escaping wtDir via symlinks. Returns the resolved worktree root and the
// cleaned relative slash path plus target absolute path.
func resolveSafeWorktreePath(wtDir, relPath string, followFinalSymlink bool) (wtReal, cleanRel, fullPath string, err error) {
	cleanRel, err = validateWorktreeRelPath(relPath)
	if err != nil {
		return "", "", "", err
	}
	wtReal, err = filepath.EvalSymlinks(wtDir)
	if err != nil {
		return "", "", "", errNotFound("worktree root unreadable")
	}
	joined := filepath.Join(wtReal, filepath.FromSlash(cleanRel))
	// Always validate the parent directory doesn't escape the worktree via symlinks.
	parentDir := filepath.Dir(joined)
	parentReal, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		return "", "", "", errNotFound("file not found")
	}
	if !pathWithinRoot(wtReal, parentReal) {
		return "", "", "", errForbidden("file path escapes worktree")
	}
	if containsGitSegment(wtReal, parentReal) {
		return "", "", "", errForbidden("access to .git is not allowed")
	}
	if followFinalSymlink {
		resolved, err := filepath.EvalSymlinks(joined)
		if err != nil {
			return "", "", "", errNotFound("file not found")
		}
		if !pathWithinRoot(wtReal, resolved) {
			return "", "", "", errForbidden("file path escapes worktree")
		}
		if containsGitSegment(wtReal, resolved) {
			return "", "", "", errForbidden("access to .git is not allowed")
		}
		fullPath = resolved
	} else {
		fullPath = filepath.Join(parentReal, filepath.Base(joined))
	}
	return wtReal, cleanRel, fullPath, nil
}

func pathWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func containsGitSegment(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return true
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

func buildUntrackedDiffItem(wtDir, relPath string, budget int) diffFileItem {
	item := diffFileItem{
		Path:   relPath,
		Status: "?",
	}
	_, cleanRel, fullPath, err := resolveSafeWorktreePath(wtDir, relPath, false)
	if err != nil {
		return item
	}
	fi, err := os.Lstat(fullPath)
	if err != nil {
		return item
	}
	// Never follow symlinks on untracked previews; show the link target safely.
	if fi.Mode()&os.ModeSymlink != 0 {
		target, rErr := os.Readlink(fullPath)
		if rErr != nil {
			return item
		}
		item.Additions = 1
		if budget > 0 {
			item.Diff = fmt.Sprintf(
				"diff --git a/%s b/%s\nnew file mode 120000\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,1 @@\n+%s\n",
				cleanRel, cleanRel, cleanRel, target,
			)
		} else {
			item.Truncated = true
		}
		return item
	}
	if !fi.Mode().IsRegular() {
		return item
	}
	if budget <= 0 {
		item.Truncated = true
		return item
	}
	capBytes := diffMaxUntrackedBytes
	if budget < capBytes {
		capBytes = budget
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return item
	}
	defer f.Close()

	buf, err := io.ReadAll(io.LimitReader(f, int64(capBytes)+1))
	if err != nil {
		return item
	}
	probeLen := len(buf)
	if probeLen > diffBinaryProbeBytes {
		probeLen = diffBinaryProbeBytes
	}
	if bytes.IndexByte(buf[:probeLen], 0) >= 0 {
		item.Binary = true
		return item
	}
	truncated := len(buf) > capBytes
	if truncated {
		buf = trimToLastNewline(buf[:capBytes])
	}
	content := strings.ReplaceAll(string(buf), "\r\n", "\n")
	if content == "" {
		item.Diff = fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n", cleanRel, cleanRel, cleanRel)
		return item
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > diffMaxUntrackedLines {
		lines = lines[:diffMaxUntrackedLines]
		truncated = true
	}
	item.Additions = len(lines)
	item.Truncated = truncated

	var sb strings.Builder
	fmt.Fprintf(&sb, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n",
		cleanRel, cleanRel, cleanRel, len(lines))
	for _, ln := range lines {
		sb.WriteByte('+')
		sb.WriteString(ln)
		sb.WriteByte('\n')
	}
	item.Diff = sb.String()
	return item
}

func resolveAllScopeDiffTarget(ctx context.Context, dir, baseRef string, headValid bool) (target string, baseUnavailable bool, warning string) {
	if !headValid {
		// True unborn HEAD (0 commits): diff against empty tree cleanly.
		return gitEmptyTreeHash(ctx, dir), false, ""
	}
	baseLabel := displayBaseRef(baseRef)
	if baseLabel == "" {
		baseLabel = "base"
	}
	if !gitRefExists(ctx, dir, baseRef) {
		return "HEAD", true, fmt.Sprintf("Base branch %q could not be resolved — showing uncommitted changes only.", baseLabel)
	}
	if out, err := applyGitStdout(ctx, dir, "merge-base", "--end-of-options", baseRef, "HEAD"); err == nil {
		if mb := strings.TrimSpace(string(out)); mb != "" {
			return mb, false, ""
		}
	}
	return "HEAD", true, fmt.Sprintf("Could not compute merge-base with %q — showing uncommitted changes only.", baseLabel)
}

func buildScopedDiffResponse(
	ctx context.Context,
	th Thread,
	scope string,
	aheadBase string,
	headValid bool,
	legacyStaged, legacyUnstaged, legacyUntracked string,
) (diffScopedResponse, error) {
	ahead, behind := gitAheadBehind(ctx, th.WorktreePath, aheadBase, headValid)
	untrackedPaths, err := collectUntrackedPaths(ctx, th.WorktreePath)
	if err != nil {
		return diffScopedResponse{}, err
	}

	allTarget, baseUnavailable, comparisonWarning := resolveAllScopeDiffTarget(ctx, th.WorktreePath, aheadBase, headValid)
	allTrackedMeta, err := collectTrackedDiffMeta(ctx, th.WorktreePath, allTarget)
	if err != nil {
		return diffScopedResponse{}, err
	}
	stagedMeta, err := collectTrackedDiffMeta(ctx, th.WorktreePath, "--cached")
	if err != nil {
		return diffScopedResponse{}, err
	}
	unstagedMeta, err := collectTrackedDiffMeta(ctx, th.WorktreePath)
	if err != nil {
		return diffScopedResponse{}, err
	}

	// Deduplicate untracked paths that might already appear in allTrackedMeta.
	allTrackedSet := make(map[string]struct{}, len(allTrackedMeta))
	for _, m := range allTrackedMeta {
		allTrackedSet[m.path] = struct{}{}
	}
	var allUntracked []string
	for _, p := range untrackedPaths {
		if _, exists := allTrackedSet[p]; !exists {
			allUntracked = append(allUntracked, p)
		}
	}

	allCount := len(allTrackedMeta) + len(allUntracked)
	uncommittedCount := len(stagedMeta) + len(unstagedMeta) + len(untrackedPaths)

	files := make([]diffFileItem, 0)
	totalFiles := 0
	respTruncated := false
	budget := diffMaxTotalBytes

	appendTracked := func(metas []rawDiffMeta, section string, diffArgs ...string) {
		for _, m := range metas {
			if len(files) >= diffMaxFiles {
				respTruncated = true
				return
			}
			patch, isBin, isTrunc := fetchTrackedFilePatch(ctx, th.WorktreePath, m, budget, diffArgs...)
			budget -= len(patch)
			if isTrunc {
				respTruncated = true
			}
			files = append(files, diffFileItem{
				Path:      m.path,
				OldPath:   m.oldPath,
				Status:    m.status,
				Section:   section,
				Additions: m.additions,
				Deletions: m.deletions,
				Binary:    isBin || m.binary,
				Truncated: isTrunc,
				Diff:      patch,
			})
		}
	}

	appendUntracked := func(paths []string, section string) {
		for _, p := range paths {
			if len(files) >= diffMaxFiles {
				respTruncated = true
				return
			}
			item := buildUntrackedDiffItem(th.WorktreePath, p, budget)
			item.Section = section
			budget -= len(item.Diff)
			if item.Truncated {
				respTruncated = true
			}
			files = append(files, item)
		}
	}

	if scope == "uncommitted" {
		totalFiles = uncommittedCount
		appendTracked(stagedMeta, "staged", "--cached")
		appendTracked(unstagedMeta, "unstaged")
		appendUntracked(untrackedPaths, "untracked")
	} else {
		totalFiles = allCount
		appendTracked(allTrackedMeta, "", allTarget)
		appendUntracked(allUntracked, "")
	}

	baseDisplay := displayBaseRef(aheadBase)
	if baseDisplay == "" {
		baseDisplay = th.BaseBranch
	}

	return diffScopedResponse{
		ThreadID:          th.ID,
		Branch:            th.Branch,
		BaseBranch:        th.BaseBranch,
		Staged:            legacyStaged,
		Unstaged:          legacyUnstaged,
		Untracked:         legacyUntracked,
		AheadCommits:      ahead,
		Scope:             scope,
		BaseRef:           baseDisplay,
		Ahead:             ahead,
		Behind:            behind,
		Files:             files,
		TotalFiles:        totalFiles,
		AllCount:          allCount,
		UncommittedCount:  uncommittedCount,
		Truncated:         respTruncated,
		BaseUnavailable:   baseUnavailable,
		ComparisonWarning: comparisonWarning,
		WorktreeHead:      captureWorktreeRevision(ctx, th.WorktreePath),
	}, nil
}

// sliceContextLines validates binary/UTF-8 content and extracts 1-based lines
// [start..end]. When byteCapped is true (the 4 MiB read cap was hit), any
// partial trailing line is dropped, truncated is reported true, and totalLines
// is nil so callers never mistake the scanned prefix for full file length.
func sliceContextLines(raw []byte, byteCapped bool, start, end int) ([]diffContextLine, int, *int, bool, error) {
	probeLen := len(raw)
	if probeLen > diffBinaryProbeBytes {
		probeLen = diffBinaryProbeBytes
	}
	if bytes.IndexByte(raw[:probeLen], 0) >= 0 {
		return nil, start - 1, nil, false, errInvalid("cannot expand context for binary file")
	}

	truncated := false
	if byteCapped {
		if len(raw) > diffMaxContextFileBytes {
			raw = raw[:diffMaxContextFileBytes]
		}
		if lastNL := bytes.LastIndexByte(raw, '\n'); lastNL >= 0 {
			raw = raw[:lastNL+1]
		} else {
			// Single >4 MiB line with no newline: drop partial line cleanly.
			raw = nil
		}
		truncated = true
	}

	if !utf8.Valid(raw) {
		return nil, start - 1, nil, false, errInvalid("cannot expand context for non-UTF-8 file")
	}

	lines := make([]diffContextLine, 0, min(end-start+1, diffMaxContextLines))
	lineNum := 0
	for len(raw) > 0 {
		var lineBytes []byte
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			lineBytes = raw[:nl]
			raw = raw[nl+1:]
		} else {
			lineBytes = raw
			raw = nil
		}
		lineNum++
		if lineNum >= start && lineNum <= end {
			clean := strings.TrimSuffix(string(lineBytes), "\r")
			lines = append(lines, diffContextLine{Line: lineNum, Text: clean})
		}
	}

	actualEnd := start - 1
	if len(lines) > 0 {
		actualEnd = lines[len(lines)-1].Line
	}

	var totalLines *int
	if !byteCapped {
		total := lineNum
		totalLines = &total
	}
	return lines, actualEnd, totalLines, truncated, nil
}

// handleThreadDiffContext serves GET /api/v1/threads/{id}/diff/context?file=...&start=...&end=...&section=...
// returning bounded unchanged source lines strictly from inside the thread's worktree
// (or from the git index via `git show :0:<path>` when section=staged).
func (s *Server) handleThreadDiffContext(w http.ResponseWriter, r *http.Request) {
	th, ok := s.store.GetThread(r.PathValue("id"))
	if !ok {
		mapAPIError(w, errNotFound("thread "+r.PathValue("id")))
		return
	}
	if th.WorktreePath == "" {
		mapAPIError(w, errNotFound("thread "+th.ID+" has no worktree (non-git project)"))
		return
	}
	if _, err := os.Stat(th.WorktreePath); err != nil {
		mapAPIError(w, errNotFound("worktree missing for thread "+th.ID))
		return
	}

	q := r.URL.Query()
	rawFile := q.Get("file")
	startStr := q.Get("start")
	endStr := q.Get("end")
	section := strings.TrimSpace(q.Get("section"))
	if rawFile == "" || startStr == "" || endStr == "" {
		mapAPIError(w, errInvalid("file, start, and end query parameters are required"))
		return
	}
	if section != "" && section != "all" && section != "staged" && section != "unstaged" && section != "untracked" {
		mapAPIError(w, errInvalid("section must be staged, unstaged, untracked, or all"))
		return
	}
	start, err := strconv.Atoi(startStr)
	if err != nil || start < 1 {
		mapAPIError(w, errInvalid("start must be a positive integer"))
		return
	}
	end, err := strconv.Atoi(endStr)
	if err != nil || end < start {
		mapAPIError(w, errInvalid("end must be an integer >= start"))
		return
	}
	rangeTruncated := false
	if end-start+1 > diffMaxContextLines {
		end = start + diffMaxContextLines - 1
		rangeTruncated = true
	}

	var (
		cleanRel   string
		raw        []byte
		byteCapped bool
	)

	if section == "staged" {
		cleanRel, err = validateWorktreeRelPath(rawFile)
		if err != nil {
			mapAPIError(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), applyGitTimeout)
		defer cancel()
		if err := s.refuseUnsafeConfigAt(ctx, th.ID, th.WorktreePath, "thread-diff-context"); err != nil {
			mapAPIError(w, err)
			return
		}
		raw, byteCapped, err = applyGitStdoutBounded(ctx, th.WorktreePath, diffMaxContextFileBytes, "show", ":0:"+cleanRel)
		if err != nil {
			mapAPIError(w, errNotFound("staged file not found in index"))
			return
		}
	} else {
		var fullPath string
		_, cleanRel, fullPath, err = resolveSafeWorktreePath(th.WorktreePath, rawFile, true)
		if err != nil {
			mapAPIError(w, err)
			return
		}
		fi, statErr := os.Stat(fullPath)
		if statErr != nil {
			mapAPIError(w, errNotFound("file not found"))
			return
		}
		if !fi.Mode().IsRegular() {
			mapAPIError(w, errInvalid("target is not a regular file"))
			return
		}
		f, openErr := os.Open(fullPath)
		if openErr != nil {
			mapAPIError(w, errNotFound("file not readable"))
			return
		}
		defer f.Close()

		raw, err = io.ReadAll(io.LimitReader(f, int64(diffMaxContextFileBytes)+1))
		if err != nil {
			mapAPIError(w, errInternal("read file failed"))
			return
		}
		byteCapped = len(raw) > diffMaxContextFileBytes
	}

	lines, actualEnd, totalLines, fileTruncated, err := sliceContextLines(raw, byteCapped, start, end)
	if err != nil {
		mapAPIError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, diffContextResponse{
		File:       cleanRel,
		Start:      start,
		End:        actualEnd,
		TotalLines: totalLines,
		Lines:      lines,
		Truncated:  rangeTruncated || fileTruncated,
	})
}
