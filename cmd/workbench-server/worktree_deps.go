package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// maxWorktreeDepSubdirs bounds top-level subdir scanning so huge monorepos
// never slow down worktree creation.
const maxWorktreeDepSubdirs = 64

var worktreeExcludeMu sync.Mutex

// linkWorktreeNodeModules symlinks gitignored node_modules directories from
// repoRoot into a freshly created git worktree wtPath so frontend/TS subagents
// get instant typechecks and builds without manual symlinks or dirtying git status.
//
// Safety invariants:
//   - Only real directories in repoRoot are linked (os.Lstat; never follows symlinks).
//   - Never overwrites an existing entry in wtPath.
//   - Only links paths already ignored by git (either exact match or directory
//     match `<rel>/`, recording an untracked local exclude in `.git/info/exclude`
//     when a trailing-slash `.gitignore` rule doesn't cover symlinks).
//   - Verifies `git status --porcelain -- <rel>` is empty after symlinking,
//     removing the symlink if git ever considers it untracked/dirty.
//   - Best-effort: never fails worktree creation, but never silent either: the
//     result reports what was linked, which exclude patterns were newly
//     written, and every candidate skipped with its reason.
//
// Writes through a linked directory are NOT workspace-local: pathInsideWS and
// the pkg/tools write path resolve symlinks and refuse to mutate the base repo.
func linkWorktreeNodeModules(ctx context.Context, repoRoot, wtPath string) WorktreeDepsResult {
	var res WorktreeDepsResult
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(wtPath) == "" {
		return res
	}
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return res
	}
	absWT, err := filepath.Abs(wtPath)
	if err != nil || absRepo == absWT {
		return res
	}

	candidates := []string{"node_modules"}
	entries, err := os.ReadDir(absRepo)
	if err == nil {
		scanned := 0
		for _, e := range entries {
			if scanned >= maxWorktreeDepSubdirs {
				break
			}
			name := e.Name()
			if name == "" || strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" {
				continue
			}
			if !e.IsDir() {
				continue
			}
			scanned++
			if st, err := os.Lstat(filepath.Join(absWT, name)); err != nil || !st.IsDir() {
				continue
			}
			candidates = append(candidates, filepath.ToSlash(filepath.Join(name, "node_modules")))
		}
	}

	for _, rel := range candidates {
		src := filepath.Join(absRepo, filepath.FromSlash(rel))
		srcInfo, err := os.Lstat(src)
		if err != nil {
			// A missing candidate is the normal case (no node_modules there).
			if !os.IsNotExist(err) {
				res.skip(rel, "stat source: "+err.Error())
			}
			continue
		}
		if !srcInfo.IsDir() || srcInfo.Mode()&os.ModeSymlink != 0 {
			res.skip(rel, "source is not a real directory (symlink or file)")
			continue
		}
		dst := filepath.Join(absWT, filepath.FromSlash(rel))
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			res.skip(rel, "destination already exists in worktree")
			continue
		}
		exactIgnored := isGitIgnored(ctx, absWT, rel)
		dirIgnored := exactIgnored || isGitIgnored(ctx, absWT, rel+"/")
		if !dirIgnored {
			res.skip(rel, "not ignored by git")
			continue
		}
		if !exactIgnored {
			pattern := "/" + rel
			added, err := ensureLocalGitExclude(ctx, absRepo, pattern)
			if err != nil {
				res.skip(rel, "write .git/info/exclude: "+err.Error())
				continue
			}
			if added {
				res.Excluded = append(res.Excluded, pattern)
			}
		}
		if err := os.Symlink(src, dst); err != nil {
			res.skip(rel, "symlink: "+err.Error())
			continue
		}
		// Belt-and-suspenders: never leave a dirty git status in the worktree.
		if isPathDirtyInGit(ctx, absWT, rel) {
			_ = os.Remove(dst)
			res.skip(rel, "git status dirty after linking; link removed")
			continue
		}
		res.Linked = append(res.Linked, rel)
	}
	sort.Strings(res.Linked)
	sort.Strings(res.Excluded)
	return res
}

// WorktreeDepSkip records a candidate that was not linked and why.
type WorktreeDepSkip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// WorktreeDepsResult is the structured outcome of linkWorktreeNodeModules.
type WorktreeDepsResult struct {
	Linked   []string          `json:"linked"`
	Excluded []string          `json:"excluded"`
	Skipped  []WorktreeDepSkip `json:"skipped"`
}

func (r *WorktreeDepsResult) skip(path, reason string) {
	r.Skipped = append(r.Skipped, WorktreeDepSkip{Path: path, Reason: reason})
}

// Empty reports whether there is nothing to emit.
func (r WorktreeDepsResult) Empty() bool {
	return len(r.Linked) == 0 && len(r.Excluded) == 0 && len(r.Skipped) == 0
}

// eventPayload is the worktree.deps_linked event body.
func (r WorktreeDepsResult) eventPayload(worktree string) map[string]any {
	linked, excluded := r.Linked, r.Excluded
	skipped := r.Skipped
	if linked == nil {
		linked = []string{}
	}
	if excluded == nil {
		excluded = []string{}
	}
	if skipped == nil {
		skipped = []WorktreeDepSkip{}
	}
	return map[string]any{
		"worktree": worktree,
		"paths":    linked, // retained for existing consumers
		"linked":   linked,
		"excluded": excluded,
		"skipped":  skipped,
	}
}

func isGitIgnored(ctx context.Context, wtPath, rel string) bool {
	cmd := exec.CommandContext(ctx, "git", pinnedGitArgs(wtPath, "check-ignore", "-q", "--", rel)...)
	return cmd.Run() == nil
}

func isPathDirtyInGit(ctx context.Context, wtPath, rel string) bool {
	out, err := exec.CommandContext(ctx, "git", pinnedGitArgs(wtPath, "status", "--porcelain", "--", rel)...).Output()
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(out)) != ""
}

// ensureLocalGitExclude appends pattern (e.g. "/web/node_modules") to the
// repo's untracked .git/info/exclude file if not already present, so a
// symlink to an already-gitignored node_modules/ directory stays invisible
// to `git status` without touching any tracked file.
func ensureLocalGitExclude(ctx context.Context, repoRoot, pattern string) (bool, error) {
	out, err := exec.CommandContext(ctx, "git", pinnedGitArgs(repoRoot, "rev-parse", "--git-path", "info/exclude")...).Output()
	if err != nil {
		return false, err
	}
	excludePath := strings.TrimSpace(string(out))
	if excludePath == "" {
		return false, errors.New("empty exclude path")
	}
	if !filepath.IsAbs(excludePath) {
		excludePath = filepath.Join(repoRoot, excludePath)
	}
	worktreeExcludeMu.Lock()
	defer worktreeExcludeMu.Unlock()

	existing, _ := os.ReadFile(excludePath)
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == pattern {
			return false, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(excludePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	defer f.Close()
	prefix := ""
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		prefix = "\n"
	}
	if _, err := f.WriteString(prefix + pattern + "\n"); err != nil {
		return false, err
	}
	return true, nil
}
