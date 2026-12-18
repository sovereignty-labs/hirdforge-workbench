package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxFileSize = 1024 * 1024

// M4 read budgets (BUILDER_HARNESS §M4). Tool output must never flood the
// context — the 14-function refactor died behind a wall of grep/sed output, and
// long tasks degrade as the original instruction recedes. Reads are line-
// numbered, capped, and paged; every truncation is announced so nothing is
// model-invisible. Budgets are struct fields (config, not constants) so they can
// be tuned from telemetry.
const (
	defaultReadMaxLines   = 2000
	defaultReadMaxBytes   = 50 * 1024
	defaultReadMaxLineLen = 2000
)

// atomicWriteFile writes data to a temp file in the same directory as path and
// then renames it over path, so a crash or kill mid-write leaves either the
// previous contents or the new contents — never a truncated file. The temp
// file is removed if the rename fails.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		// Best-effort cleanup if anything below this point bails out.
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// existingFilePerm returns the permission bits of the file at path, or fallback
// when the file does not exist (a brand-new file keeps the fallback, 0644).
// The mutating write tools use it so atomicWriteFile's temp-file + rename never
// silently strips +x from an executable (100755 -> 100644) or widens a
// restrictive file (0600 -> 0644). os.Stat follows symlinks, so a write/edit
// through an in-workspace symlink preserves the TARGET's mode — matching the
// existing rename-over-symlink behavior — while a dangling symlink falls back.
func existingFilePerm(path string, fallback os.FileMode) os.FileMode {
	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}
	return fallback
}

func resolvePath(workDir, relPath string) (string, error) {
	return resolvePathInRoots(workDir, nil, relPath)
}

// ResolveWorkspaceTarget resolves rawPath against workDir using the exact
// canonical rules of the file read/write/edit tools: no whitespace trimming,
// workspace-basename prefix stripping for relative paths, and filepath.Abs/Clean.
// Shared between pkg/tools/file.go and cmd/workbench-server/trust_leases.go so
// trust-lease containment always validates the exact target path that file tools
// will open.
func ResolveWorkspaceTarget(workDir, rawPath string) (string, error) {
	if rawPath == "" {
		return "", fmt.Errorf("path is required")
	}
	if strings.ContainsRune(rawPath, 0) {
		return "", fmt.Errorf("path contains null byte")
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(rawPath) {
		return filepath.Clean(rawPath), nil
	}
	relPath := rawPath
	base := filepath.Base(absWorkDir)
	if base != "" && base != "." && base != string(os.PathSeparator) && strings.HasPrefix(relPath, base+"/") {
		relPath = strings.TrimPrefix(relPath, base+"/")
	}
	return filepath.Abs(filepath.Join(absWorkDir, relPath))
}

// resolvePathInRoots resolves relPath against the work directory (and any
// extra roots) and enforces containment, including symlink-escape containment
// (P1-4 / Wave 3 FINDING-1): the nearest existing ancestor of the path (the
// path itself when it exists) is resolved through symlinks and must stay inside
// the resolved workDir or one of the resolved extraRoots. A symlink inside a
// worktree pointing at /etc/passwd, ~/.ssh, or a sibling canary is rejected
// cleanly for both reads and writes; a link that stays inside (or an allowed
// extra root) still works. Both the target and the roots are EvalSymlinks-ed,
// so a /tmp -> /private/tmp root or a symlinked work root does not spuriously
// fail containment.
func resolvePathInRoots(workDir string, extraRoots []string, relPath string) (string, error) {
	absPath, err := ResolveWorkspaceTarget(workDir, relPath)
	if err != nil {
		return "", err
	}
	resolved := evalNearestAncestor(absPath)
	roots := append([]string{workDir}, extraRoots...)
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		absRoot, rerr := filepath.Abs(root)
		if rerr != nil {
			continue
		}
		if r, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
			absRoot = r
		}
		if resolved == absRoot || strings.HasPrefix(resolved, absRoot+string(os.PathSeparator)) {
			return absPath, nil
		}
	}
	return "", fmt.Errorf("path escapes workspace")
}

// resolveWritePathInRoots is resolvePathInRoots, kept as a distinct name for
// the mutating tools.
func resolveWritePathInRoots(workDir string, extraRoots []string, relPath string) (string, error) {
	return resolvePathInRoots(workDir, extraRoots, relPath)
}

// evalNearestAncestor resolves symlinks on the longest existing prefix of
// abs and re-appends the not-yet-existing remainder.
func evalNearestAncestor(abs string) string {
	abs = filepath.Clean(abs)
	rest := ""
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			if rest == "" {
				return r
			}
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		if rest == "" {
			rest = filepath.Base(cur)
		} else {
			rest = filepath.Join(filepath.Base(cur), rest)
		}
		cur = parent
	}
}

// looksLikePersonaPath reports true for paths that match common persona-repo
// file conventions (top-level `<agent>/soul.md`, `<agent>/shared-skills.txt`,
// `<agent>/playbook.md`, `<agent>/tools.md`, or anything under `shared/`).
// Used to extend ReadTool's not-found error with a hint pointing at the
// personas repo when the path looks like one of those files. The heuristic
// is intentionally tight — false positives just add a hint paragraph, which
// is cheap, but it shouldn't fire for ordinary workspace paths.
func looksLikePersonaPath(p string) bool {
	if p = strings.TrimSpace(p); p == "" {
		return false
	}
	if strings.HasPrefix(p, "shared/") {
		return true
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) != 2 {
		return false
	}
	switch parts[1] {
	case "soul.md", "shared-skills.txt", "playbook.md", "tools.md":
		return true
	}
	return false
}

// pathNotFoundMessage coaches a not-found read/edit. When a file with the same
// basename exists elsewhere in the workspace, it names the ACTUAL path — so a
// model that guessed a plausible-but-wrong path (the dominant observed fumble:
// asking for "bench/builder/fixture/metrics.go" when the workspace holds
// "benchfixture/metrics.go") self-corrects on the first failure instead of
// retrying the wrong path until it gives up. Falls back to listing the top-level
// entries. The walk is bounded so a huge workspace can't blow up the message.
func pathNotFoundMessage(workDir, requested string) string {
	base := filepath.Base(requested)
	var matches []string
	scanned := 0
	_ = filepath.WalkDir(workDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		scanned++
		if scanned > 20000 {
			return filepath.SkipAll
		}
		if d.Name() == base {
			if rel, e := filepath.Rel(workDir, p); e == nil {
				matches = append(matches, rel)
			}
			if len(matches) >= 5 {
				return filepath.SkipAll
			}
		}
		return nil
	})

	msg := fmt.Sprintf("Error: %s not found in the workspace.", requested)
	if len(matches) > 0 {
		msg += fmt.Sprintf(" A file named %q exists at: %s — did you mean that path? Retry `read` with the correct path.", base, strings.Join(matches, ", "))
		return msg
	}
	if entries, err := os.ReadDir(workDir); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.Name() == ".git" {
				continue
			}
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
			if len(names) >= 20 {
				break
			}
		}
		if len(names) > 0 {
			msg += " The workspace top level contains: " + strings.Join(names, ", ") + "."
		}
	}
	return msg
}

// ListDirTool lists the contents of a workspace directory — the read-only "sense"
// that lets an agent explore the tree instead of guessing file paths (and lets the
// interlocutor ground itself in real code before proposing work). Read-only by
// construction: it never mutates, and it cannot escape the workspace.
type ListDirTool struct {
	WorkDir    string
	ExtraRoots []string
}

func NewListDirTool(workDir string) *ListDirTool { return &ListDirTool{WorkDir: workDir} }

func (t *ListDirTool) Name() string { return "list-dir" }

func (t *ListDirTool) Description() string {
	return "List files and subdirectories in a workspace directory (read-only). Use this to explore before reading specific files."
}

func (t *ListDirTool) Parameters() map[string]string {
	return map[string]string{"path": "Directory path relative to workspace ('.' or empty = workspace root)"}
}

func (t *ListDirTool) Execute(args map[string]interface{}) ToolResult {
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
	if !info.IsDir() {
		return ToolResult{Error: fmt.Sprintf("%s is a file, not a directory — use `read` for a file, `list-dir` for a directory.", path)}
	}
	entries, err := os.ReadDir(absPath)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	// Directories first, then files, alphabetical within each — the way you'd read a tree.
	sort.Slice(entries, func(i, j int) bool {
		di, dj := entries[i].IsDir(), entries[j].IsDir()
		if di != dj {
			return di
		}
		return entries[i].Name() < entries[j].Name()
	})
	const maxEntries = 300
	var b strings.Builder
	shown, skipped := 0, 0
	for _, e := range entries {
		name := e.Name()
		if name == ".git" { // the git object store is noise, never useful to list
			continue
		}
		if shown >= maxEntries {
			skipped++
			continue
		}
		if e.IsDir() {
			b.WriteString(name + "/\n")
		} else {
			b.WriteString(name + "\n")
		}
		shown++
	}
	if skipped > 0 {
		fmt.Fprintf(&b, "… (%d more entries — narrow with a subdirectory path)\n", skipped)
	}
	out := strings.TrimRight(b.String(), "\n")
	if out == "" {
		out = "(empty directory)"
	}
	return ToolResult{Output: out}
}

// ReadTool reads workspace files.
type ReadTool struct {
	WorkDir    string
	ExtraRoots []string
	// Budgets (config, not constants). Zero falls back to the defaults.
	MaxLines   int
	MaxBytes   int
	MaxLineLen int
	// ReadScope, when non-empty, is the read-before-edit scope key for the
	// whole tool instance (the server sets it to the thread id, so the record
	// survives across turns of the thread). Empty falls back to the per-call
	// _session_id argument — 100% backwards compatible with every non-server
	// caller and existing test.
	ReadScope string
}

func NewReadTool(workDir string) *ReadTool {
	return &ReadTool{
		WorkDir:    workDir,
		MaxLines:   defaultReadMaxLines,
		MaxBytes:   defaultReadMaxBytes,
		MaxLineLen: defaultReadMaxLineLen,
	}
}

func (t *ReadTool) maxLines() int {
	if t.MaxLines > 0 {
		return t.MaxLines
	}
	return defaultReadMaxLines
}

func (t *ReadTool) maxBytes() int {
	if t.MaxBytes > 0 {
		return t.MaxBytes
	}
	return defaultReadMaxBytes
}

func (t *ReadTool) maxLineLen() int {
	if t.MaxLineLen > 0 {
		return t.MaxLineLen
	}
	return defaultReadMaxLineLen
}

func (t *ReadTool) Name() string {
	return "read"
}

func (t *ReadTool) Description() string {
	return "Read a file from the workspace, returned with N: line-number gutters (not part of the file). Read-only. Read a file before you edit it — edit only matches files whose current content you have already read or written."
}

func (t *ReadTool) Parameters() map[string]string {
	return map[string]string{
		"path":   "File path relative to workspace",
		"offset": "Optional: 1-based line number to start from, for paging a large file.",
		"limit":  "Optional: maximum number of lines to return.",
	}
}

func (t *ReadTool) Execute(args map[string]interface{}) ToolResult {
	path, ok := args["path"].(string)
	if !ok || path == "" {
		return ToolResult{Error: "path is required"}
	}

	// Reads enforce symlink-aware containment matching write/edit/grep/glob:
	// an in-worktree symlink pointing inside the workspace (or an explicitly
	// allowed ExtraRoot) still works, while any symlink escaping outside the
	// allowed roots is refused cleanly.
	absPath, err := resolvePathInRoots(t.WorkDir, t.ExtraRoots, path)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			msg := pathNotFoundMessage(t.WorkDir, path)
			if looksLikePersonaPath(path) {
				msg += fmt.Sprintf(" This path looks like a persona file. Persona files live in the personas repo, not the agent workspace — clone it first with `git-clone kit/hirdforge-personas`, then read `hirdforge-personas/%s`.", path)
			}
			return ToolResult{Error: msg}
		}
		return ToolResult{Error: err.Error()}
	}
	if info.Size() > maxFileSize {
		return ToolResult{Error: "file exceeds 1MB limit"}
	}
	// Only a regular file has a size that means anything. A FIFO blocks the
	// open until something writes to it (and this tool cannot be
	// interrupted); a device such as /dev/zero reports size 0 and never
	// ends. Neither is a file to read.
	if !info.IsDir() && !info.Mode().IsRegular() {
		return ToolResult{Error: fmt.Sprintf("%s is not a regular file (%s); read only reads regular files", path, describeFileMode(info.Mode()))}
	}

	data, err := readFileCapped(absPath, maxFileSize)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	if bytesLookBinary(data) {
		return ToolResult{Error: fmt.Sprintf("Error: binary file detected at %s. Use `exec: file %s` to check file type, or `exec: xxd %s | head -20` for hex inspection.", path, path, path)}
	}
	// M4: record that the agent now knows this file's current content, so a
	// later edit can be checked against it (read-before-edit + staleness).
	sessionReads.record(readStateKey(t.ReadScope, args), absPath, contentHash(data))

	offset := intArg(args, "offset")
	limit := intArg(args, "limit")
	return ToolResult{Output: t.formatRead(string(data), offset, limit)}
}

// formatRead renders file content as a line-numbered, paged, budgeted view.
// Every line is prefixed "N: " (1-based absolute line number — NOT part of the
// file; the edit tool matches raw content, so strip the prefix when building
// old_str). Over-long lines are cut with a marker. Output stops at the line or
// byte budget, and any truncation is announced with the offset to continue —
// nothing is silently dropped.
func (t *ReadTool) formatRead(content string, offset, limit int) string {
	lines := strings.Split(content, "\n")
	// A trailing newline yields a final empty element; drop it so line counts match.
	if n := len(lines); n > 0 && lines[n-1] == "" && strings.HasSuffix(content, "\n") {
		lines = lines[:n-1]
	}
	total := len(lines)
	if total == 0 {
		return "(empty file)"
	}

	start := 0
	if offset > 1 {
		start = offset - 1
	}
	if start >= total {
		return fmt.Sprintf("[read: offset %d is past end of file — the file has %d line(s)]", offset, total)
	}

	lineBudget := t.maxLines()
	if limit > 0 && limit < lineBudget {
		lineBudget = limit
	}

	var b strings.Builder
	byteBudget := t.maxBytes()
	maxLL := t.maxLineLen()
	emitted := 0
	truncatedByBytes := false
	i := start
	for ; i < total && emitted < lineBudget; i++ {
		line := lines[i]
		if len(line) > maxLL {
			line = line[:maxLL] + fmt.Sprintf("…[line truncated, %d more chars]", len(lines[i])-maxLL)
		}
		rendered := fmt.Sprintf("%d: %s\n", i+1, line)
		if b.Len() > 0 && b.Len()+len(rendered) > byteBudget {
			truncatedByBytes = true
			break
		}
		b.WriteString(rendered)
		emitted++
	}
	lastShown := start + emitted // 1-based line number of the last shown line == this (0-based next)
	out := strings.TrimRight(b.String(), "\n")

	if i < total {
		reason := "line limit"
		if truncatedByBytes {
			reason = "size limit"
		}
		out += fmt.Sprintf("\n\n[read: showing lines %d-%d of %d (%s reached). Continue with offset=%d]",
			start+1, lastShown, total, reason, lastShown+1)
	}
	return out
}

// WriteTool writes workspace files.
type WriteTool struct {
	WorkDir    string
	ExtraRoots []string
	// ReadScope, when non-empty, is the read-before-edit scope key for the
	// whole tool instance (see ReadTool.ReadScope). Empty falls back to the
	// per-call _session_id argument.
	ReadScope string
}

func NewWriteTool(workDir string) *WriteTool {
	return &WriteTool{WorkDir: workDir}
}

func (t *WriteTool) Name() string {
	return "write"
}

func (t *WriteTool) Description() string {
	return "Create or overwrite a workspace file; establishes ground truth for later edits. To change part of an existing file, prefer edit."
}

func (t *WriteTool) Parameters() map[string]string {
	return map[string]string{
		"path":    "File path relative to workspace",
		"content": "Content to write",
	}
}

func (t *WriteTool) Execute(args map[string]interface{}) ToolResult {
	path, ok := args["path"].(string)
	if !ok || path == "" {
		return ToolResult{Error: "path is required"}
	}
	content, ok := args["content"].(string)
	if !ok {
		return ToolResult{Error: "content is required"}
	}

	absPath, err := resolveWritePathInRoots(t.WorkDir, t.ExtraRoots, path)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
		return ToolResult{Error: err.Error()}
	}
	// Preserve an existing file's mode (executables keep +x, 0600 stays 0600);
	// only a brand-new file gets the 0644 default.
	if err := atomicWriteFile(absPath, []byte(content), existingFilePerm(absPath, 0644)); err != nil {
		return ToolResult{Error: err.Error()}
	}
	autoStageWrittenFile(absPath)
	// M4: the agent knows what it just wrote — establish that as ground truth so
	// an immediate edit doesn't demand a redundant read.
	sessionReads.record(readStateKey(t.ReadScope, args), absPath, contentHash([]byte(content)))
	output := fmt.Sprintf("wrote %d bytes to %s", len(content), path)
	lineCount := 0
	if content != "" {
		lineCount = strings.Count(content, "\n") + 1
	}
	if lineCount > 200 {
		output = fmt.Sprintf("Warning: wrote %d lines. For files >200 lines, consider `exec: sed` for targeted edits or `exec: python3 -c '...'` for insertions to avoid corruption risk.\n%s", lineCount, output)
	}
	return ToolResult{Output: output}
}

func (t *WriteTool) Verify(args map[string]interface{}, result ToolResult) error {
	if result.Error != "" {
		return nil
	}

	path, ok := args["path"].(string)
	if !ok || path == "" {
		return fmt.Errorf("write verification failed: path is required")
	}

	absPath, err := resolvePathInRoots(t.WorkDir, t.ExtraRoots, path)
	if err != nil {
		return fmt.Errorf("write verification failed: %w", err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return fmt.Errorf("write verification failed: %w", err)
	}
	if info.Size() == 0 {
		return fmt.Errorf("write verification failed: file %s is empty", path)
	}

	return nil
}

// EditRescueMarker tags an edit result that a non-exact replacer strategy
// rescued. The agent loop keys off it to fire an M6 re-anchor (a rescue is a
// wobble signal — the model's precision is slipping).
const EditRescueMarker = "matched via "

// EditTool replaces a string match in a workspace file via the M3 replacer
// cascade (exact → whitespace-normalized → indentation-flexible).
type EditTool struct {
	WorkDir    string
	ExtraRoots []string
	// OnRescue, if set, is called when a non-exact strategy absorbs an imprecise
	// old_str — the M3 rescue-telemetry seam. sample is a short diff-shaped hint.
	OnRescue func(strategy, path, sample string)
	// ReadScope, when non-empty, is the read-before-edit scope key for the
	// whole tool instance (see ReadTool.ReadScope). Empty falls back to the
	// per-call _session_id argument.
	ReadScope string
}

func NewEditTool(workDir string) *EditTool {
	return &EditTool{WorkDir: workDir}
}

func (t *EditTool) Name() string {
	return "edit"
}

func (t *EditTool) Description() string {
	return "Edit a file by replacing exact string matches. Supply either old_str/new_str for a single replacement, or `edits` — an array of {old_str, new_str, replace_all?} objects applied atomically in order (all must succeed or none are written). Each old_str must appear exactly once (or every occurrence with replace_all). Read the file first: an edit is only allowed against a file you have read or written; your own successful edits refresh the record so consecutive edits need no re-read, but an external change is refused. old_str is matched against the raw file content — do NOT include the `N: ` line-number prefixes that `read` shows; those are a gutter, not part of the file."
}

func (t *EditTool) Parameters() map[string]string {
	// Only the genuinely required argument is listed here: toolDefsFor and
	// mcpToolSchemas mark every Parameters() key as required in the model's
	// JSON schema, and old_str/new_str/edits are mutually exclusive shapes —
	// requiring any of them would make EVERY valid call fail schema
	// validation (the PR #160 bug). The shape-specific keys ride
	// OptionalParameters() so they appear as properties but stay out of
	// `required` (required: ["path"] only — OpenAI/vLLM/llama.cpp compatible).
	return map[string]string{
		"path": "File path relative to workspace",
	}
}

// OptionalParameters declares the mutually-exclusive replacement shapes in
// the model's tool schema WITHOUT marking them required (D57 §4.1): supply
// either old_str/new_str for a single replacement, or `edits` for a batch.
// parseEditBatch (the runtime validator both shapes flow through) rejects a
// call missing both, a call supplying both, or an empty edits array.
func (t *EditTool) OptionalParameters() map[string]string {
	return map[string]string{
		"old_str": "Exact string to replace; must appear exactly once. Mutually exclusive with `edits`.",
		"new_str": "Replacement string; if empty, old_str is deleted. Required with old_str.",
		"edits":   "Optional: array of {old_str, new_str, replace_all?} objects applied atomically in order against the evolving buffer; if edit #k fails, nothing is written. Mutually exclusive with old_str/new_str.",
	}
}

// ParameterSchemas declares the typed JSON Schema of the mutually-exclusive
// replacement shapes so local models (Qwen/llama.cpp) serialize `edits` as a
// real JSON array instead of a stringified one. Description stays empty: the
// schema builder keeps each parameter's OptionalParameters() description.
func (t *EditTool) ParameterSchemas() map[string]PropertySchema {
	return map[string]PropertySchema{
		"old_str": {Type: "string"},
		"new_str": {Type: "string"},
		"edits": {
			Type: "array",
			Items: &PropertySchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"old_str":     {Type: "string"},
					"new_str":     {Type: "string"},
					"replace_all": {Type: "boolean"},
				},
				Required: []string{"old_str", "new_str"},
			},
		},
	}
}

// editArg is one element of the batched `edits` array.
type editArg struct {
	OldStr     string `json:"old_str"`
	NewStr     string `json:"new_str"`
	ReplaceAll bool   `json:"replace_all"`
}

// parseEditBatch validates the edit payload and returns the ordered list of
// replacements to apply. Exactly one shape is accepted: the legacy single edit
// (old_str/new_str) or the batched `edits` array. Supplying both, or neither,
// is a validation error rather than a silent guess.
//
// Belt-and-suspenders for local models that stringify or reshape the batch: a
// JSON-stringified `edits` is decoded, a single edit OBJECT is wrapped as a
// one-element list, and `old_string`/`new_string` alias `old_str`/`new_str`
// (only when the canonical key is absent). `replace_all` accepts a bool or the
// strings "true"/"false". Strictness is kept: both shapes at once, an empty
// batch, or a missing old_str/new_str still error.
func parseEditBatch(args map[string]interface{}) ([]editArg, error) {
	_, hasOld := args["old_str"]
	_, hasAliasOld := args["old_string"]
	_, hasNew := args["new_str"]
	_, hasAliasNew := args["new_string"]
	_, hasRA := args["replace_all"]
	hasSingleShape := hasOld || hasAliasOld || hasNew || hasAliasNew || hasRA

	editsRaw, hasEdits := args["edits"]
	if hasEdits {
		if hasSingleShape {
			return nil, fmt.Errorf("supply either old_str/new_str or `edits`, not both")
		}
		if editsRaw == nil {
			return nil, fmt.Errorf("edits must be an array of {old_str, new_str, replace_all?} objects (got null)")
		}
		list, err := coerceEditList(editsRaw)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("edits must contain at least one edit")
		}
		out := make([]editArg, 0, len(list))
		for i, raw := range list {
			obj, ok := raw.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("edits[%d] must be an object {old_str, new_str, replace_all?}", i)
			}
			ea, err := parseEditEntry(obj, fmt.Sprintf("edits[%d]", i))
			if err != nil {
				return nil, err
			}
			out = append(out, ea)
		}
		return out, nil
	}
	ea, err := parseEditEntry(args, "")
	if err != nil {
		return nil, err
	}
	return []editArg{ea}, nil
}

// coerceEditList normalizes the `edits` argument into a []interface{} of edit
// objects: a real slice passes through, a JSON string is decoded (a decoded
// single object is wrapped), and a bare object is wrapped as a one-element
// list. Anything else — invalid JSON, a scalar, a nested non-object array —
// is a clear error.
func coerceEditList(raw interface{}) ([]interface{}, error) {
	switch v := raw.(type) {
	case []interface{}:
		return v, nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil, fmt.Errorf("edits must be an array of {old_str, new_str, replace_all?} objects (got an empty string)")
		}
		var decoded interface{}
		if err := json.Unmarshal([]byte(s), &decoded); err != nil {
			return nil, fmt.Errorf("edits string is not valid JSON: %v", err)
		}
		// The decoded value is the real wire value now — do NOT re-parse a
		// nested string as JSON ("hello" is valid JSON but wrong type).
		switch d := decoded.(type) {
		case []interface{}:
			return d, nil
		case map[string]interface{}:
			return []interface{}{d}, nil
		default:
			return nil, fmt.Errorf("edits must be an array of {old_str, new_str, replace_all?} objects (string decoded to %T)", decoded)
		}
	case map[string]interface{}:
		return []interface{}{v}, nil
	default:
		return nil, fmt.Errorf("edits must be an array of {old_str, new_str, replace_all?} objects (got %T)", raw)
	}
}

func editFieldPrefix(where string) string {
	if where == "" {
		return ""
	}
	return where + "."
}

// parseEditStringField resolves canonical over alias without falling back when
// the canonical key is explicitly present (even as null or non-string).
func parseEditStringField(obj map[string]interface{}, canonical, alias, where, missingMsg string, allowEmpty bool) (string, error) {
	prefix := editFieldPrefix(where)
	raw, hasCanonical := obj[canonical]
	if !hasCanonical {
		alt, hasAlias := obj[alias]
		if !hasAlias {
			return "", fmt.Errorf("%s%s", prefix, missingMsg)
		}
		raw = alt
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s%s must be a string", prefix, canonical)
	}
	if !allowEmpty && s == "" {
		return "", fmt.Errorf("%s%s must not be empty", prefix, canonical)
	}
	return s, nil
}

// parseEditEntry validates one edit payload (shared by top-level single edits
// and each element of `edits`). old_string and new_string are accepted as
// fallback aliases only when old_str/new_str are absent.
func parseEditEntry(obj map[string]interface{}, where string) (editArg, error) {
	oldMissing := "old_str is required (string)"
	newMissing := "new_str is required (string; empty deletes)"
	if where == "" {
		oldMissing = "old_str is required (or supply an `edits` array)"
		newMissing = "new_str is required"
	}
	os_, err := parseEditStringField(obj, "old_str", "old_string", where, oldMissing, false)
	if err != nil {
		return editArg{}, err
	}
	ns, err := parseEditStringField(obj, "new_str", "new_string", where, newMissing, true)
	if err != nil {
		return editArg{}, err
	}
	var ra bool
	if raRaw, hasRA := obj["replace_all"]; hasRA {
		ra, err = parseReplaceAll(raRaw)
		if err != nil {
			return editArg{}, fmt.Errorf("%sreplace_all must be a bool or the string \"true\"/\"false\": %v", editFieldPrefix(where), err)
		}
	}
	return editArg{OldStr: os_, NewStr: ns, ReplaceAll: ra}, nil
}

// parseReplaceAll accepts a bool or the strings "true"/"false" (local models
// stringify booleans); explicit null or any other value is an error.
func parseReplaceAll(v interface{}) (bool, error) {
	if v == nil {
		return false, fmt.Errorf("got null")
	}
	switch b := v.(type) {
	case bool:
		return b, nil
	case string:
		switch strings.TrimSpace(strings.ToLower(b)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("%q is not \"true\" or \"false\"", b)
	default:
		return false, fmt.Errorf("got %T", v)
	}
}

func (t *EditTool) Execute(args map[string]interface{}) ToolResult {
	path, ok := args["path"].(string)
	if !ok || path == "" {
		return ToolResult{Error: "path is required"}
	}
	batch, err := parseEditBatch(args)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}

	absPath, err := resolveWritePathInRoots(t.WorkDir, t.ExtraRoots, path)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	data, err := readFileCapped(absPath, maxFileSize)
	if err != nil {
		if os.IsNotExist(err) {
			return ToolResult{Error: pathNotFoundMessage(t.WorkDir, path)}
		}
		return ToolResult{Error: err.Error()}
	}
	if bytesLookBinary(data) {
		return ToolResult{Error: fmt.Sprintf("Error: binary file detected at %s. Use `read` only with text files.", path)}
	}

	// M4 read-before-edit + staleness. Only enforced within a scope (empty
	// scope disables it, keeping non-session callers unchanged). A file this
	// scope read OR wrote passes; a change from outside does not.
	scope := readStateKey(t.ReadScope, args)
	if known, current := sessionReads.status(scope, absPath, contentHash(data)); !known {
		return ToolResult{Error: fmt.Sprintf("read-before-edit: you have not read %s yet. Use `read %s` first, then edit against its current content.", path, path)}
	} else if !current {
		return ToolResult{Error: fmt.Sprintf("read-before-edit: %s changed since you last read it (a previous edit or an external change). Read it again, then edit — this prevents editing against stale content.", path)}
	}

	// Apply every edit in order against the evolving buffer. Nothing touches
	// disk until the whole batch succeeds, so a failing edit #k leaves the file
	// exactly as it was.
	content := string(data)
	totalOld, totalNew := 0, 0
	rescueStrategies := make(map[string]bool)
	for i, e := range batch {
		totalOld += len(e.OldStr)
		totalNew += len(e.NewStr)
		res, matchErr := applyEditEntry(content, e)
		if matchErr != nil {
			return ToolResult{Error: t.editMatchMessage(i, len(batch), e, matchErr, content)}
		}
		if res.Strategy != "exact" {
			rescueStrategies[res.Strategy] = true
		}
		content = res.Updated
	}

	finalBytes := []byte(content)
	// Preserve the file's existing mode: edit must not strip +x from a script
	// or widen a 0600 file to 0644. The file exists here (readFileCapped
	// succeeded above), but keep the 0644 fallback for a file removed between
	// the read and the write.
	if err := atomicWriteFile(absPath, finalBytes, existingFilePerm(absPath, 0644)); err != nil {
		return ToolResult{Error: err.Error()}
	}
	autoStageWrittenFile(absPath)
	// M4: the bytes on disk are exactly what this edit wrote, so the agent's own
	// next edit succeeds without a redundant read; an EXTERNAL change still
	// invalidates (the disk hash will no longer match this record).
	sessionReads.record(scope, absPath, contentHash(finalBytes))

	out := fmt.Sprintf("Edited %s", path)
	if len(batch) == 1 {
		out += fmt.Sprintf(": replaced %d bytes with %d bytes", totalOld, totalNew)
	} else {
		out += fmt.Sprintf(": applied %d edits (%d bytes replaced with %d bytes), %d bytes on disk", len(batch), totalOld, totalNew, len(finalBytes))
	}
	for strat := range rescueStrategies {
		out += fmt.Sprintf(" (%s%s-normalized strategy — an old_str was imprecise but unambiguous)", EditRescueMarker, strat)
	}
	// M3 rescue telemetry: a non-exact strategy absorbed an imprecise old_str.
	if len(rescueStrategies) > 0 && t.OnRescue != nil {
		for _, e := range batch {
			t.OnRescue("whitespace", path, firstLine(e.OldStr))
			break // one sample per edit call is enough telemetry
		}
	}
	return ToolResult{Output: out}
}

// editMatchMessage formats a per-edit failure for a batch, naming the failing
// edit index so the model knows which replacement to fix. content is the
// file's current content (the pre-edit buffer for batched edits), used to give
// actionable hints: exact line numbers for an ambiguous match, and the
// nearest approximate block (with ±3 surrounding lines) for a not-found one —
// so a local model can self-correct in one shot.
func (t *EditTool) editMatchMessage(idx, total int, e editArg, matchErr error, content string) string {
	prefix := ""
	if total > 1 {
		prefix = fmt.Sprintf("edit #%d of %d failed. ", idx+1, total)
	}
	if me, ok := matchErr.(*editMatchError); ok && me.ambiguous {
		msg := prefix + fmt.Sprintf("old_str matches %d places. Add more surrounding context so it matches exactly once — do not shorten it.", me.count)
		if hint := ambiguityLineHint(e.OldStr, content, me.locations); hint != "" {
			msg += " " + hint
		}
		return msg
	}
	msg := prefix + fmt.Sprintf("old_str (%q) not found in file. Re-`read` the file and copy the target text exactly (mind whitespace and indentation).", firstLine(e.OldStr))
	if hint := nearestMatchHint(e.OldStr, content); hint != "" {
		msg += " " + hint
	}
	return msg
}

// truncateUTF8 returns a prefix of s of at most maxBytes bytes without
// splitting a multibyte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for n < len(s) {
		_, size := utf8.DecodeRuneInString(s[n:])
		if n+size > maxBytes {
			break
		}
		n += size
	}
	return s[:n]
}

// ambiguityLineHint formats up to 5 authoritative match locations captured by
// the matcher with a short UTF-8-safe snippet (stripping trailing \r on CRLF
// lines and showing the first non-empty line when a multiline match starts on a
// blank line).
func ambiguityLineHint(oldStr, content string, locs []matchLocation) string {
	if len(locs) == 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	oldLineCount := strings.Count(strings.TrimSuffix(oldStr, "\n"), "\n") + 1
	lineHits := make(map[int]int, len(locs))
	for _, loc := range locs {
		lineHits[loc.line]++
	}
	parts := make([]string, 0, len(locs))
	for _, loc := range locs {
		idx := loc.line - 1
		if idx < 0 || idx >= len(lines) {
			continue
		}
		snip := strings.TrimSpace(strings.TrimRight(lines[idx], "\r"))
		if snip == "" {
			for j := 1; j < oldLineCount && idx+j < len(lines); j++ {
				if next := strings.TrimSpace(strings.TrimRight(lines[idx+j], "\r")); next != "" {
					snip = "<blank> / " + next
					break
				}
			}
			if snip == "" {
				snip = "<blank>"
			}
		}
		if len(snip) > 60 {
			snip = truncateUTF8(snip, 60) + "…"
		}
		if lineHits[loc.line] > 1 {
			parts = append(parts, fmt.Sprintf("L%d:%d (%s)", loc.line, loc.col, snip))
		} else {
			parts = append(parts, fmt.Sprintf("L%d (%s)", loc.line, snip))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Matches at lines: " + strings.Join(parts, ", ") + "."
}

const (
	maxNearestMatchTargets   = 6
	maxNearestMatchScanLines = 20000
	maxNearestMatchEvals     = 60000
	maxNearestMatchHintBytes = 600
)

type targetLineInfo struct {
	norm        string
	nonSpaceLen int
	tokens      map[string]struct{}
}

// nearestMatchHint scores content lines against up to maxNearestMatchTargets
// precomputed representative informative lines from oldStr (true word-token
// Jaccard plus length-guarded containment) under a strict work budget so huge
// files never stall. When a plausible candidate is found, it returns the
// nearest 1-based line number plus ±3 surrounding lines, strictly <= 600 bytes.
func nearestMatchHint(oldStr, content string) string {
	targets, combinedTokens := prepareTargetLines(oldStr, maxNearestMatchTargets)
	if len(targets) == 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > maxNearestMatchScanLines {
		return ""
	}
	bestLine, bestScore := -1, 0.0
	const threshold = 0.35
	evals := 0
	candToks := make([]string, 0, 16)
	candSeen := make(map[string]struct{}, 16)
	for i, ln := range lines {
		evals += len(targets)
		if evals > maxNearestMatchEvals {
			return ""
		}
		candToks, candSeen = collectWordTokens(ln, candToks[:0], candSeen)
		if len(candToks) == 0 {
			continue
		}
		hasSharedToken := false
		for _, tok := range candToks {
			if _, ok := combinedTokens[tok]; ok {
				hasSharedToken = true
				break
			}
		}
		candNorm, candNonSpace := normalizeLineSpaces(ln)
		if !hasSharedToken && candNonSpace < 4 {
			continue
		}
		for _, t := range targets {
			if s := scoreTargetCandidate(t, candNorm, candNonSpace, candToks); s > bestScore {
				bestScore, bestLine = s, i
			}
		}
	}
	if bestLine < 0 || bestScore < threshold {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Nearest match: L%d (similarity %.0f%%) — did you mean the block at", bestLine+1, bestScore*100)
	start := bestLine - 3
	if start < 0 {
		start = 0
	}
	end := bestLine + 3
	if end >= len(lines) {
		end = len(lines) - 1
	}
	const omissionMarker = "\n…"
	for i := start; i <= end; i++ {
		ln := strings.TrimRight(lines[i], " \t\r")
		if len(ln) > 100 {
			ln = truncateUTF8(ln, 100) + "…"
		}
		entry := fmt.Sprintf("\nL%d: %s", i+1, ln)
		reserve := 0
		if i < end {
			reserve = len(omissionMarker)
		}
		if b.Len()+len(entry)+reserve > maxNearestMatchHintBytes {
			if b.Len()+len(omissionMarker) <= maxNearestMatchHintBytes {
				b.WriteString(omissionMarker)
			}
			break
		}
		b.WriteString(entry)
	}
	return b.String()
}

// prepareTargetLines extracts up to maxTargets unique informative lines from
// oldStr (ignoring blank and punctuation-only lines) and precomputes their
// token sets and the combined union token set.
func prepareTargetLines(oldStr string, maxTargets int) ([]targetLineInfo, map[string]struct{}) {
	rawLines := strings.Split(oldStr, "\n")
	if len(rawLines) > 200 {
		// Sample head + tail on huge multiline targets so target prep stays O(1).
		sampled := make([]string, 0, 200)
		sampled = append(sampled, rawLines[:100]...)
		sampled = append(sampled, rawLines[len(rawLines)-100:]...)
		rawLines = sampled
	}
	seenNorm := make(map[string]struct{}, len(rawLines))
	var candidates []targetLineInfo
	tokBuf := make([]string, 0, 16)
	tokSeen := make(map[string]struct{}, 16)
	for _, ln := range rawLines {
		tokBuf, tokSeen = collectWordTokens(ln, tokBuf[:0], tokSeen)
		if len(tokBuf) == 0 {
			continue
		}
		norm, nonSpace := normalizeLineSpaces(ln)
		if _, dup := seenNorm[norm]; dup {
			continue
		}
		seenNorm[norm] = struct{}{}
		tset := make(map[string]struct{}, len(tokBuf))
		for _, tok := range tokBuf {
			tset[tok] = struct{}{}
		}
		candidates = append(candidates, targetLineInfo{
			norm:        norm,
			nonSpaceLen: nonSpace,
			tokens:      tset,
		})
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if len(candidates) > maxTargets {
		// Prefer richer lines (more tokens, then more non-space chars), keeping
		// relative order among ties.
		sort.SliceStable(candidates, func(i, j int) bool {
			if len(candidates[i].tokens) != len(candidates[j].tokens) {
				return len(candidates[i].tokens) > len(candidates[j].tokens)
			}
			return candidates[i].nonSpaceLen > candidates[j].nonSpaceLen
		})
		candidates = candidates[:maxTargets]
	}
	combined := make(map[string]struct{})
	for _, c := range candidates {
		for tok := range c.tokens {
			combined[tok] = struct{}{}
		}
	}
	return candidates, combined
}

// collectWordTokens extracts unique word/identifier tokens (Unicode letters,
// digits, and underscores) into dst/seen without allocating when reused.
func collectWordTokens(s string, dst []string, seen map[string]struct{}) ([]string, map[string]struct{}) {
	clear(seen)
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			tok := s[start:i]
			if _, dup := seen[tok]; !dup {
				seen[tok] = struct{}{}
				dst = append(dst, tok)
			}
			start = -1
		}
	}
	if start >= 0 {
		tok := s[start:]
		if _, dup := seen[tok]; !dup {
			seen[tok] = struct{}{}
			dst = append(dst, tok)
		}
	}
	return dst, seen
}

// normalizeLineSpaces collapses whitespace runs to a single space and returns
// the normalized line along with its non-whitespace byte count.
func normalizeLineSpaces(s string) (string, int) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", 0
	}
	nonSpace := 0
	for _, f := range fields {
		nonSpace += len(f)
	}
	return strings.Join(fields, " "), nonSpace
}

// scoreTargetCandidate computes true word-token Jaccard |A ∩ B| / |A ∪ B|
// between a precomputed target line and a candidate line, with a containment
// bonus only when both normalized lines are meaningful (>= 4 non-space chars
// and comparable length).
func scoreTargetCandidate(t targetLineInfo, candNorm string, candNonSpace int, candToks []string) float64 {
	inter := 0
	for _, tok := range candToks {
		if _, ok := t.tokens[tok]; ok {
			inter++
		}
	}
	union := len(t.tokens) + len(candToks) - inter
	score := 0.0
	if union > 0 {
		score = float64(inter) / float64(union)
	}
	if t.nonSpaceLen >= 4 && candNonSpace >= 4 && len(t.norm) >= 4 && len(candNorm) >= 4 {
		shorter, longer := len(t.norm), len(candNorm)
		if shorter > longer {
			shorter, longer = longer, shorter
		}
		if shorter*2 >= longer && (strings.Contains(t.norm, candNorm) || strings.Contains(candNorm, t.norm)) {
			if 0.6 > score {
				score = 0.6
			}
		}
	}
	return score
}

// applyEditEntry applies one replacement, honoring replace_all with exact
// semantics; the cascade handles single-occurrence (default) edits.
func applyEditEntry(content string, e editArg) (editResult, error) {
	if e.OldStr == "" {
		return editResult{}, &editMatchError{}
	}
	if !e.ReplaceAll {
		return applyReplacerCascade(content, e.OldStr, e.NewStr)
	}
	c := strings.Count(content, e.OldStr)
	if c == 0 {
		return editResult{}, &editMatchError{}
	}
	return editResult{Updated: strings.ReplaceAll(content, e.OldStr, e.NewStr), Strategy: "exact"}, nil
}

// firstLine returns the first line of s, trimmed and UTF-8-safely capped, for a
// compact rescue-telemetry sample and error summary.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(strings.TrimRight(s, "\r"))
	if len(s) > 120 {
		s = truncateUTF8(s, 120)
	}
	return s
}

func autoStageWrittenFile(absPath string) {
	repoRoot := findGitRepoRoot(filepath.Dir(absPath))
	if repoRoot == "" {
		return
	}
	relPath, err := filepath.Rel(repoRoot, absPath)
	if err != nil {
		log.Printf("write tool auto-stage: failed to compute relative path for %q: %v", absPath, err)
		return
	}
	cmd := exec.Command("git", "add", relPath)
	cmd.Dir = repoRoot
	cmd.Env = ChildEnv("GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("write tool auto-stage: git add failed for %q: %v: %s", absPath, err, strings.TrimSpace(string(out)))
	}
}

func findGitRepoRoot(startDir string) string {
	dir := startDir
	for {
		if fi, err := os.Stat(filepath.Join(dir, ".git")); err == nil && fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func bytesLookBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if !utf8.Valid(data) {
		return true
	}
	checkLen := len(data)
	if checkLen > 4096 {
		checkLen = 4096
	}
	for _, b := range data[:checkLen] {
		if b == 0 {
			return true
		}
	}
	return false
}

// readFileCapped reads at most limit bytes of a file, and errors if there
// are more. The stat-then-read above is a check, not a guarantee: a file can
// grow between the two.
func readFileCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds 1MB limit")
	}
	return data, nil
}

func describeFileMode(m os.FileMode) string {
	switch {
	case m&os.ModeNamedPipe != 0:
		return "a named pipe"
	case m&os.ModeSocket != 0:
		return "a socket"
	case m&os.ModeDevice != 0:
		return "a device"
	}
	return "a special file"
}
