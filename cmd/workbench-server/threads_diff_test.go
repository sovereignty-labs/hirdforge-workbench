package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestThreadDiffScopedAllAndUncommitted(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	// 1. Advance base branch by 1 commit so worktree is 1 behind main.
	commitFile(t, repo, "base-only.txt", "upstream change\n", "advance base")

	// 2. Agent commits a change on the worktree branch (2 commits ahead).
	commitFile(t, wt, "math.js", "export function add(a, b) {\n  return a + b;\n}\n", "add math.js")
	commitFile(t, wt, "math.test.js", "import { add } from './math.js';\nconsole.assert(add(1, 2) === 3);\n", "add math.test.js")

	// 3. Also add staged, unstaged, and untracked changes.
	if err := os.WriteFile(filepath.Join(wt, "staged.txt"), []byte("staged line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "staged.txt")

	if err := os.WriteFile(filepath.Join(wt, "math.js"), []byte("export function add(a, b) {\n  return a + b + 0;\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "notes.md"), []byte("# Notes\nhello untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// scope=all must include committed math.js + math.test.js AND staged.txt AND notes.md,
	// with ahead=2, behind=1, and accurate counts.
	code, res := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=all", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /diff?scope=all status=%d body=%v", code, res)
	}
	if str(res, "scope") != "all" {
		t.Fatalf("scope = %q, want all", str(res, "scope"))
	}
	if got := int(res["ahead"].(float64)); got != 2 {
		t.Fatalf("ahead = %d, want 2", got)
	}
	if got := int(res["behind"].(float64)); got != 1 {
		t.Fatalf("behind = %d, want 1", got)
	}
	if got := int(res["ahead_commits"].(float64)); got != 2 {
		t.Fatalf("ahead_commits = %d, want 2", got)
	}
	if str(res, "base_ref") == "" {
		t.Fatalf("base_ref should be populated, got %v", res["base_ref"])
	}

	filesRaw, ok := res["files"].([]any)
	if !ok {
		t.Fatalf("files not array: %T %v", res["files"], res["files"])
	}
	byPath := make(map[string]map[string]any)
	for _, raw := range filesRaw {
		m := raw.(map[string]any)
		byPath[str(m, "path")] = m
	}
	for _, want := range []string{"math.js", "math.test.js", "staged.txt", "notes.md"} {
		if _, ok := byPath[want]; !ok {
			t.Fatalf("scope=all missing %q; got keys %v", want, byPath)
		}
	}
	if !strings.Contains(str(byPath["math.js"], "diff"), "+  return a + b + 0;") {
		t.Fatalf("scope=all math.js diff should reflect working tree net change: %q", str(byPath["math.js"], "diff"))
	}
	if str(byPath["notes.md"], "status") != "?" || !strings.Contains(str(byPath["notes.md"], "diff"), "+hello untracked") {
		t.Fatalf("scope=all notes.md untracked preview invalid: %v", byPath["notes.md"])
	}
	if int(res["all_count"].(float64)) != 4 {
		t.Fatalf("all_count = %v, want 4", res["all_count"])
	}
	if int(res["uncommitted_count"].(float64)) != 3 {
		t.Fatalf("uncommitted_count = %v, want 3 (staged.txt, math.js unstaged, notes.md untracked)", res["uncommitted_count"])
	}

	// scope=uncommitted must preserve staged/unstaged/untracked sections and omit committed-only math.test.js.
	uCode, uRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=uncommitted", nil)
	if uCode != http.StatusOK {
		t.Fatalf("GET /diff?scope=uncommitted status=%d body=%v", uCode, uRes)
	}
	if str(uRes, "scope") != "uncommitted" {
		t.Fatalf("scope = %q, want uncommitted", str(uRes, "scope"))
	}
	uFiles := uRes["files"].([]any)
	sections := make(map[string]string)
	for _, raw := range uFiles {
		m := raw.(map[string]any)
		sections[str(m, "path")] = str(m, "section")
	}
	if sections["staged.txt"] != "staged" {
		t.Fatalf("staged.txt section = %q, want staged", sections["staged.txt"])
	}
	if sections["math.js"] != "unstaged" {
		t.Fatalf("math.js section = %q, want unstaged", sections["math.js"])
	}
	if sections["notes.md"] != "untracked" {
		t.Fatalf("notes.md section = %q, want untracked", sections["notes.md"])
	}
	if _, leaked := sections["math.test.js"]; leaked {
		t.Fatalf("committed-only math.test.js leaked into scope=uncommitted: %v", sections)
	}

	// Invalid scope returns 400.
	bCode, _ := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=invalid", nil)
	if bCode != http.StatusBadRequest {
		t.Fatalf("invalid scope status = %d, want 400", bCode)
	}
}

func TestThreadDiffRenamesBinaryLargeTruncationAndSymlink(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	// Seed a file, commit on base? We can rename an existing file committed in fixture ("a.txt" or seed+commit).
	// Fixture has initial commit with README.md or similar; let's check or create + commit a file on base?
	// Even better: rename a file that already exists in HEAD of the fixture!
	entries, err := os.ReadDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	var existingFile string
	for _, e := range entries {
		if !e.IsDir() && e.Name() != ".git" {
			existingFile = e.Name()
			break
		}
	}
	if existingFile == "" {
		t.Fatal("fixture worktree has no tracked file")
	}
	gitRun(t, wt, "mv", existingFile, "renamed-"+existingFile)
	gitRun(t, wt, "commit", "-m", "rename tracked file")

	// Binary committed file.
	if err := os.WriteFile(filepath.Join(wt, "logo.bin"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "logo.bin")
	gitRun(t, wt, "commit", "-m", "add binary")

	// Large generated file (> 128 KiB per-file cap) alongside a small normal file.
	var big strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&big, "export const generatedLine_%04d = 'abcdefghijklmnopqrstuvwxyz0123456789';\n", i)
	}
	if err := os.WriteFile(filepath.Join(wt, "huge.generated.js"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "small.js"), []byte("export const ok = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "huge.generated.js", "small.js")
	gitRun(t, wt, "commit", "-m", "add huge and small")

	// Untracked symlink pointing outside worktree must NOT leak external file contents.
	outsideDir := t.TempDir()
	secretPath := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP_SECRET_OUTSIDE_CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, filepath.Join(wt, "sneaky-link")); err != nil {
		t.Fatal(err)
	}

	code, res := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=all", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /diff?scope=all status=%d body=%v", code, res)
	}
	byPath := make(map[string]map[string]any)
	for _, raw := range res["files"].([]any) {
		m := raw.(map[string]any)
		byPath[str(m, "path")] = m
	}

	// Rename
	ren, ok := byPath["renamed-"+existingFile]
	if !ok {
		t.Fatalf("renamed file missing; got %v", byPath)
	}
	if str(ren, "status") != "R" || str(ren, "old_path") != existingFile {
		t.Fatalf("rename metadata mismatch: %v", ren)
	}

	// Binary
	bin := byPath["logo.bin"]
	if bin == nil || bin["binary"] != true || str(bin, "diff") != "" {
		t.Fatalf("binary file mismatch: %v", bin)
	}

	// Large file truncated cleanly while sibling small.js still gets full patch
	huge := byPath["huge.generated.js"]
	if huge == nil || huge["truncated"] != true {
		t.Fatalf("huge.generated.js should be marked truncated=true, got %v", huge)
	}
	if len(str(huge, "diff")) > diffMaxPerFileBytes {
		t.Fatalf("huge.generated.js diff exceeded cap: %d > %d", len(str(huge, "diff")), diffMaxPerFileBytes)
	}
	small := byPath["small.js"]
	if small == nil || !strings.Contains(str(small, "diff"), "+export const ok = true;") {
		t.Fatalf("sibling small.js should retain full diff even when huge file is truncated: %v", small)
	}

	// Untracked symlink does not leak external content
	link := byPath["sneaky-link"]
	if link == nil {
		t.Fatalf("untracked symlink missing from files")
	}
	if strings.Contains(str(link, "diff"), "TOP_SECRET_OUTSIDE_CONTENT") {
		t.Fatalf("untracked symlink leaked outside file contents: %q", str(link, "diff"))
	}
}

func TestThreadDiffUnbornHead(t *testing.T) {
	// Create a freshly initialized git repo with 0 commits (unborn HEAD).
	repo := t.TempDir()
	gitRun(t, repo, "init", "-b", "main")
	gitRun(t, repo, "config", "user.email", "test@example.com")
	gitRun(t, repo, "config", "user.name", "Test")

	if err := os.WriteFile(filepath.Join(repo, "first.txt"), []byte("hello unborn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "first.txt")
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := newTestServerWith(t, nil)
	proj := h.openProject(repo, nil)
	// Use project-root workspace strategy since git worktree add requires a commit.
	th := h.createThread(str(proj, "id"), map[string]any{
		"workspace_strategy": map[string]any{"type": "root"},
	})
	id := str(th, "id")

	// Legacy endpoint must succeed with ahead_commits=0.
	lCode, lRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff", nil)
	if lCode != http.StatusOK {
		t.Fatalf("legacy GET /diff on unborn HEAD: status=%d body=%v", lCode, lRes)
	}
	if int(lRes["ahead_commits"].(float64)) != 0 {
		t.Fatalf("ahead_commits = %v, want 0", lRes["ahead_commits"])
	}

	// Scoped endpoint must also succeed cleanly and return staged + untracked files.
	sCode, sRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=all", nil)
	if sCode != http.StatusOK {
		t.Fatalf("scoped GET /diff?scope=all on unborn HEAD: status=%d body=%v", sCode, sRes)
	}
	if int(sRes["ahead"].(float64)) != 0 || int(sRes["behind"].(float64)) != 0 {
		t.Fatalf("unborn ahead/behind = %v/%v, want 0/0", sRes["ahead"], sRes["behind"])
	}
	files := sRes["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("unborn scope=all files len = %d, want 2 (%v)", len(files), files)
	}
}

func TestThreadDiffContextExpansionAndTraversalRejection(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	// Write a 260-line file inside the worktree.
	var sb strings.Builder
	for i := 1; i <= 260; i++ {
		fmt.Fprintf(&sb, "line %d content\n", i)
	}
	if err := os.WriteFile(filepath.Join(wt, "sample.ts"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create symlinks escaping worktree and targeting .git.
	outside := filepath.Join(t.TempDir(), "escape.txt")
	if err := os.WriteFile(outside, []byte("escaped\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(wt, "escape-link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(wt, ".git"), filepath.Join(wt, "git-link")); err != nil {
		t.Fatal(err)
	}

	// 1. Valid bounded slice.
	code, res := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=sample.ts&start=10&end=12", nil)
	if code != http.StatusOK {
		t.Fatalf("valid context status=%d body=%v", code, res)
	}
	lines := res["lines"].([]any)
	if len(lines) != 3 {
		t.Fatalf("lines len = %d, want 3", len(lines))
	}
	first := lines[0].(map[string]any)
	if int(first["line"].(float64)) != 10 || str(first, "text") != "line 10 content" {
		t.Fatalf("first line mismatch: %v", first)
	}

	// 2. Span > 200 lines is capped to 200 with truncated=true.
	cCode, cRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=sample.ts&start=1&end=250", nil)
	if cCode != http.StatusOK {
		t.Fatalf("capped context status=%d body=%v", cCode, cRes)
	}
	if len(cRes["lines"].([]any)) != diffMaxContextLines || cRes["truncated"] != true {
		t.Fatalf("expected %d lines + truncated=true, got len=%d truncated=%v",
			diffMaxContextLines, len(cRes["lines"].([]any)), cRes["truncated"])
	}

	// 3. Path traversal, absolute path, .git access, symlink escape, binary file must all be rejected.
	badCases := []struct {
		name  string
		query string
	}{
		{"parent-traversal", "file=" + url.QueryEscape("../escape.txt") + "&start=1&end=5"},
		{"nested-traversal", "file=" + url.QueryEscape("a/../../escape.txt") + "&start=1&end=5"},
		{"absolute-path", "file=" + url.QueryEscape(outside) + "&start=1&end=5"},
		{"dot-git-direct", "file=" + url.QueryEscape(".git") + "&start=1&end=5"},
		{"dot-git-config", "file=" + url.QueryEscape(".git/config") + "&start=1&end=5"},
		{"symlink-outside", "file=escape-link.txt&start=1&end=5"},
		{"symlink-git", "file=git-link&start=1&end=5"},
		{"backslash", "file=" + url.QueryEscape(`a\b.ts`) + "&start=1&end=5"},
		{"binary-file", "file=bin.dat&start=1&end=5"},
		{"invalid-range", "file=sample.ts&start=10&end=5"},
		{"zero-start", "file=sample.ts&start=0&end=5"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			bCode, bRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?"+tc.query, nil)
			if bCode != http.StatusBadRequest && bCode != http.StatusForbidden {
				t.Fatalf("%s: status=%d body=%v, want 400 or 403", tc.name, bCode, bRes)
			}
		})
	}
}

func TestThreadDiffContextStagedReadsGitIndex(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	// Commit a 15-line baseline file.
	var base strings.Builder
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&base, "base line %d\n", i)
	}
	commitFile(t, wt, "dual.ts", base.String(), "baseline dual.ts")

	// Stage a change near the bottom of the file (lines 1-3 remain "base line 1..3" in index).
	stagedContent := strings.Replace(base.String(), "base line 14", "staged line 14", 1)
	if err := os.WriteFile(filepath.Join(wt, "dual.ts"), []byte(stagedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "dual.ts")

	// Now insert 2 unstaged lines at the VERY TOP of the working-tree file, shifting working-tree lines!
	unstagedContent := "UNSTAGED_TOP_1\nUNSTAGED_TOP_2\n" + stagedContent
	if err := os.WriteFile(filepath.Join(wt, "dual.ts"), []byte(unstagedContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// section=staged MUST read the git index (:0:dual.ts), NOT the working tree!
	sCode, sRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=dual.ts&start=1&end=3&section=staged", nil)
	if sCode != http.StatusOK {
		t.Fatalf("staged context status=%d body=%v", sCode, sRes)
	}
	sLines := sRes["lines"].([]any)
	if len(sLines) != 3 {
		t.Fatalf("staged lines len = %d, want 3", len(sLines))
	}
	if got := str(sLines[0].(map[string]any), "text"); got != "base line 1" {
		t.Fatalf("staged line 1 = %q, want %q (leaked working tree?)", got, "base line 1")
	}

	// section=unstaged MUST read the working-tree file with the top insertion!
	uCode, uRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=dual.ts&start=1&end=3&section=unstaged", nil)
	if uCode != http.StatusOK {
		t.Fatalf("unstaged context status=%d body=%v", uCode, uRes)
	}
	uLines := uRes["lines"].([]any)
	if got := str(uLines[0].(map[string]any), "text"); got != "UNSTAGED_TOP_1" {
		t.Fatalf("unstaged line 1 = %q, want %q", got, "UNSTAGED_TOP_1")
	}

	// Traversal and invalid section rejected even with section=staged.
	badCode, _ := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=.git/config&start=1&end=2&section=staged", nil)
	if badCode != http.StatusForbidden && badCode != http.StatusBadRequest {
		t.Fatalf("staged .git/config status=%d, want 400/403", badCode)
	}
	badSecCode, _ := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=dual.ts&start=1&end=2&section=bogus", nil)
	if badSecCode != http.StatusBadRequest {
		t.Fatalf("invalid section status=%d, want 400", badSecCode)
	}
}

func TestThreadDiffUnavailableBaseRefReportsWarning(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	// Commit work on the thread branch so the branch actually differs from history.
	commitFile(t, wt, "committed.js", "export const x = 1;\n", "thread commit")

	// Point the thread's base_branch to a ref that does not exist in git.
	rec, ok := h.srv.store.GetThread(id)
	if !ok {
		t.Fatal("thread not found in store")
	}
	rec.BaseBranch = "nonexistent-deleted-base"
	if err := h.srv.store.UpdateThread(rec); err != nil {
		t.Fatal(err)
	}

	code, res := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=all", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /diff?scope=all status=%d body=%v", code, res)
	}
	if res["base_unavailable"] != true {
		t.Fatalf("base_unavailable = %v, want true", res["base_unavailable"])
	}
	if warn := str(res, "comparison_warning"); !strings.Contains(warn, "uncommitted") {
		t.Fatalf("comparison_warning = %q, want clear uncommitted-only warning", warn)
	}
}

func TestThreadDiffLegacyUnscopedNeverTruncatesOver1MiB(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	commitFile(t, wt, "large.txt", "initial\n", "seed large.txt")
	// Build >1.2 MiB unstaged payload with a unique end sentinel.
	chunk := strings.Repeat("abcdefghij0123456789abcdefghij0123456789abcdefghij0123456789\n", 22000)
	const sentinel = "LEGACY_END_SENTINEL_12345"
	if err := os.WriteFile(filepath.Join(wt, "large.txt"), []byte(chunk+sentinel+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unscoped legacy GET /diff must return the full >1 MiB patch intact without silent truncation.
	lCode, lRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff", nil)
	if lCode != http.StatusOK {
		t.Fatalf("legacy GET /diff status=%d body=%v", lCode, lRes)
	}
	unstaged := str(lRes, "unstaged")
	if len(unstaged) <= diffMaxLegacyBytes {
		t.Fatalf("legacy unstaged len = %d, want > %d", len(unstaged), diffMaxLegacyBytes)
	}
	if !strings.Contains(unstaged, sentinel) {
		t.Fatalf("legacy unstaged diff was silently truncated (missing end sentinel)")
	}

	// Opt-in scoped GET /diff?scope=all caps cleanly and signals truncated=true.
	sCode, sRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff?scope=all", nil)
	if sCode != http.StatusOK {
		t.Fatalf("scoped GET /diff?scope=all status=%d body=%v", sCode, sRes)
	}
	if sRes["truncated"] != true {
		t.Fatalf("scoped response should report truncated=true on >1 MiB file, got %v", sRes["truncated"])
	}
}

func TestThreadDiffContextUTF8And4MiBTruncationContract(t *testing.T) {
	h, th, _ := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	// 1. Non-UTF-8 bytes (no NUL byte) must be rejected as non-UTF-8 text.
	if err := os.WriteFile(filepath.Join(wt, "latin1.txt"), []byte{'o', 'k', '\n', 0xff, 0xfe, '\n'}, 0o644); err != nil {
		t.Fatal(err)
	}
	uCode, uRes := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff/context?file=latin1.txt&start=1&end=2", nil)
	if uCode != http.StatusBadRequest {
		t.Fatalf("non-UTF-8 context status=%d body=%v, want 400", uCode, uRes)
	}

	// 2. File > 4 MiB: must set truncated=true, omit total_lines, and never emit a partial final line.
	const lineBody = "0123456789012345678901234567890123456789012345678901234567890123" // 64 bytes + '\n' = 65 bytes
	lineCount := (diffMaxContextFileBytes / (len(lineBody) + 1)) + 200
	var big strings.Builder
	big.Grow(lineCount * (len(lineBody) + 1))
	for i := 0; i < lineCount; i++ {
		big.WriteString(lineBody)
		big.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(wt, "huge4m.txt"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Calculate last complete line index inside the 4 MiB cap.
	completeLines := diffMaxContextFileBytes / (len(lineBody) + 1)
	start := completeLines - 2
	end := completeLines + 5
	cCode, cRes := h.reqJSON(http.MethodGet, fmt.Sprintf("/api/v1/threads/%s/diff/context?file=huge4m.txt&start=%d&end=%d", id, start, end), nil)
	if cCode != http.StatusOK {
		t.Fatalf("4 MiB context status=%d body=%v", cCode, cRes)
	}
	if cRes["truncated"] != true {
		t.Fatalf("expected truncated=true for >4 MiB file, got %v", cRes["truncated"])
	}
	if _, hasTotal := cRes["total_lines"]; hasTotal {
		t.Fatalf("total_lines must be omitted when 4 MiB cap was hit, got %v", cRes["total_lines"])
	}
	lines := cRes["lines"].([]any)
	if len(lines) == 0 {
		t.Fatalf("expected complete lines near boundary, got 0")
	}
	for _, raw := range lines {
		txt := str(raw.(map[string]any), "text")
		if txt != lineBody {
			t.Fatalf("emitted partial/corrupted line at 4 MiB boundary: len=%d text=%q", len(txt), txt)
		}
	}
}
