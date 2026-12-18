package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Task 9.7 — the git panel (stop-and-ask #2 ratified as written): quick git
// access on the thread's worktree, not an IDE. Two operator-clicked merges,
// each with the click as the decision (no second held card), each
// event-logged, each conflict-loud and never auto-resolved:
//
//   - update-from-base merges base_branch INTO the worktree. On conflict the
//     worktree is left exactly as git left it (mid-merge, for the operator to
//     resolve or abort in the worktree itself).
//   - merge-to-base merges the thread branch into base_branch in the
//     project's PRIMARY tree (the operator path for a local project, the
//     canonical clone for an SCM project). That writes outside the worktree,
//     which is why it is an explicit click. On conflict the merge is ABORTED:
//     the primary tree is never left half-applied. It is not a push.
//   - push-branch pushes the thread branch to origin (never --force)
//     without opening a pull request. The panel click and the agent's
//     push-branch tool are that decision.
//   - open-pull-request pushes the thread branch to origin (never --force)
//     and opens a forge pull request into base_branch. The panel click and
//     the agent's open-pull-request tool are that decision. Shell git push
//     stays held. The panel buttons still refuse a running turn; the tools
//     do not, because the call is that turn.
//
// Guards beyond the spec text, both loud: a running turn on the thread
// refuses either merge (the loop is mid-flight in the worktree), and a dirty
// primary tree refuses merge-to-base (the branch switch it may need would
// carry or clobber operator state).

// gitPanelResult is the 200 body of both actions.
type gitPanelResult struct {
	Action string `json:"action"`
	Output string `json:"output"`
	Head   string `json:"head"`
	// URL is the pull request, when the action opened one or found it
	// already open. Empty for commit and the merges.
	URL string `json:"url,omitempty"`
}

// runGitMerge runs one git merge, appending the tree's merge identity when
// git itself would refuse for want of one (the server must never rely on
// ambient operator config on another machine — the fallback is explicit and
// recorded). Returns git's combined output and the command error, if any.
//
// Security parity with the child-apply path (Phase 8 hardening): the worktree
// and its .git/config are agent-writable, so every program-executing config
// key is pinned off (handoffGitConfig), signing is off, and the environment is
// the allowlisted applyGitEnv (no server secrets, no global/system config).
// Callers refuse a repo whose config declares filter/merge drivers or
// includes BEFORE this runs (refuseUnsafeRepoConfig).
func runGitMerge(ctx context.Context, dir string, args ...string) (string, error) {
	idArgs, err := mergeIdentityArgs(ctx, dir)
	if err != nil {
		return "", err
	}
	extra := append([]string{"-c", "commit.gpgSign=false"}, idArgs...)
	return applyGit(ctx, dir, extra, append([]string{args[0], "--no-gpg-sign", "--no-verify-signatures"}, args[1:]...)...)
}

// mergeIdentityArgs returns the -c overrides supplying the workbench
// committer identity, but only when the tree's own repo config resolves
// neither user.name nor user.email. An operator who configured an identity in
// the repo keeps it; a bare repo still completes the merge, with a named
// author instead of a failure that reads like a broken panel. Global and
// system config are pinned off (applyGitEnv), so only repo config counts.
func mergeIdentityArgs(ctx context.Context, dir string) ([]string, error) {
	name := gitConfigValue(ctx, dir, "user.name")
	email := gitConfigValue(ctx, dir, "user.email")
	if name != "" && email != "" {
		return nil, nil
	}
	return []string{
		"-c", "user.name=Hirdforge Workbench",
		"-c", "user.email=workbench@hirdforge.local",
	}, nil
}

// gitConfigValue resolves one config key from the tree's repo config files
// (empty when unset or unresolvable — a failed lookup is "not set" here, never
// a fault: the caller supplies the fallback). Each file is read directly with
// `--file --no-includes`, never through repo discovery, so a hostile
// include.path or core setting in the agent-writable config is never followed.
// A later file (config.worktree) overrides an earlier one, as git does.
func gitConfigValue(ctx context.Context, dir, key string) string {
	files, err := repoGitConfigFiles(dir)
	if err != nil {
		return ""
	}
	val := ""
	for _, cfgPath := range files {
		cmd := exec.CommandContext(ctx, "git", "config", "--no-includes", "--file", cfgPath, "--get", key)
		cmd.Env = applyGitEnv()
		cmd.WaitDelay = 500 * time.Millisecond
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		if v := strings.TrimSpace(string(out)); v != "" {
			val = v
		}
	}
	return val
}

// refuseUnsafeRepoConfig is the panel's pre-flight for every git write: when
// the repo config at dir declares settings that can execute a program
// (filter.*.smudge/clean/process, merge.*.driver) or include another file, the
// action is refused loudly — 409 naming the keys, plus a git.action_refused
// event — and git is never run. An unreadable config is a loud 500, never
// "clean".
func (s *Server) refuseUnsafeRepoConfig(ctx context.Context, th Thread, dir, action string) error {
	keys, err := unsafeRepoConfigKeys(ctx, dir)
	if err != nil {
		s.event("git.action_refused", eventRefs{threadID: th.ID},
			map[string]any{"action": action, "dir": dir, "reason": "repo config unreadable: " + clipGitOutput(err.Error())})
		return errInternal("reading the repo config for " + action + ": " + clipGitOutput(err.Error()))
	}
	if len(keys) == 0 {
		return nil
	}
	s.event("git.action_refused", eventRefs{threadID: th.ID},
		map[string]any{"action": action, "dir": dir, "reason": "unsafe repo config", "keys": keys})
	return errConflict(action + " refused: the repository config at " + dir + " declares settings that can execute programs or read other files (" +
		strings.Join(keys, ", ") + "); remove them before using the git panel")
}

// mergeInProgress reports whether dir has an unresolved merge parked mid
// flight (MERGE_HEAD present). It is how a failed `git merge` is classified:
// conflict (loud 409, tree as git left it) vs another error (loud 500).
func mergeInProgress(ctx context.Context, dir string) bool {
	return applyGitOK(ctx, dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
}

// gitHeadShort names HEAD for the result payload (best effort; an
// unresolvable HEAD is reported as "" — the output carries the detail).
func gitHeadShort(ctx context.Context, dir string) string {
	out, err := applyGitStdout(ctx, dir, "rev-parse", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// panelGit runs one pinned git command and returns an error carrying git's
// combined output, the shape runGit gave the panel before the hardening.
func panelGit(ctx context.Context, dir string, args ...string) error {
	out, err := applyGit(ctx, dir, nil, args...)
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// validGitBranch reports whether name is safe to pass as one git ref
// argument. It allows the slash form (feat/thing) and rejects flags,
// traversal, and whitespace.
func validGitBranch(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.' || r == '/':
		default:
			return false
		}
	}
	return true
}

// clipGitOutput keeps a 409's message bounded without dropping the tail
// silently: the cut is marked.
func clipGitOutput(s string) string {
	const max = 4000
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n… (output truncated at 4000 chars)"
}

// branchList is the composer's branch row: the worktree's own branch, the
// base the merges use, and the local branch names the base selector offers.
type branchList struct {
	Branch     string   `json:"branch"`
	BaseBranch string   `json:"base_branch"`
	Branches   []string `json:"branches"`
}

// handleThreadBranches serves GET /api/v1/threads/{id}/branches. The list is
// refs/heads in the worktree (the same refs as the project repo). A running
// turn does not block the read.
func (s *Server) handleThreadBranches(w http.ResponseWriter, r *http.Request) {
	th, ok := s.store.GetThread(r.PathValue("id"))
	if !ok {
		mapAPIError(w, errNotFound("thread "+r.PathValue("id")))
		return
	}
	if th.WorktreePath == "" {
		mapAPIError(w, errConflict("thread "+th.ID+" has no worktree: no branches"))
		return
	}
	if _, err := os.Stat(th.WorktreePath); err != nil {
		mapAPIError(w, errNotFound("worktree missing for thread "+th.ID+": "+th.WorktreePath))
		return
	}
	out, err := runGitOutput(r.Context(), th.WorktreePath, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err != nil {
		mapAPIError(w, errInternal("git for-each-ref: "+err.Error()))
		return
	}
	names := []string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			names = append(names, line)
		}
	}
	sort.Strings(names)
	writeJSON(w, http.StatusOK, branchList{
		Branch: th.Branch, BaseBranch: th.BaseBranch, Branches: names,
	})
}

// panelThread resolves the thread a git-panel action runs against, or the
// typed error the handler maps: no thread → 404; no worktree (non-git
// project) → 409; worktree gone → 404 + event (same shape as the diff
// handler); a running turn → 409 (the loop is mid-flight in the worktree).
func (s *Server) panelThread(id string) (Thread, error) {
	th, ok := s.store.GetThread(id)
	if !ok {
		return Thread{}, errNotFound("thread " + id)
	}
	if th.WorktreePath == "" || th.Branch == "" {
		return Thread{}, errConflict("thread " + id + " has no worktree/branch (read-only project): the git panel needs one")
	}
	if _, err := os.Stat(th.WorktreePath); err != nil {
		s.event("git.worktree_missing", eventRefs{threadID: th.ID}, map[string]any{"path": th.WorktreePath})
		return Thread{}, errNotFound("worktree missing for thread " + th.ID + ": " + th.WorktreePath)
	}
	if runningID, live := s.runningSession(th.ID); live {
		return Thread{}, errConflict("thread " + th.ID + " has a running turn (session " + runningID + "): stop it before using the git panel")
	}
	return th, nil
}

type gitPathLock struct {
	mu   sync.Mutex
	refs int
}

// lockGitPath acquires a per-path mutex so worktree-local git operations on
// different threads execute concurrently without stalling on a global lock.
// Entries are deleted when the last holder unlocks so the map stays bounded.
func (s *Server) lockGitPath(key string) func() {
	s.gitPathMu.Lock()
	if s.gitPathLocks == nil {
		s.gitPathLocks = map[string]*gitPathLock{}
	}
	l, ok := s.gitPathLocks[key]
	if !ok {
		l = &gitPathLock{}
		s.gitPathLocks[key] = l
	}
	l.refs++
	s.gitPathMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.gitPathMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(s.gitPathLocks, key)
		}
		s.gitPathMu.Unlock()
	}
}

// updateFromBase merges base_branch into the thread's worktree.
func (s *Server) updateFromBase(ctx context.Context, th Thread) (gitPanelResult, error) {
	unlock := s.lockGitPath(filepath.Clean(th.WorktreePath))
	defer unlock()
	release, err := s.acquireGitBusy(th.ID, "update-from-base")
	if err != nil {
		return gitPanelResult{}, err
	}
	defer release()
	if err := s.refuseUnsafeRepoConfig(ctx, th, th.WorktreePath, "update-from-base"); err != nil {
		return gitPanelResult{}, err
	}
	out, err := runGitMerge(ctx, th.WorktreePath, "merge", th.BaseBranch)
	head := gitHeadShort(ctx, th.WorktreePath)
	if err != nil {
		if mergeInProgress(ctx, th.WorktreePath) {
			// The operator asked for this merge; git stopped for their hand.
			// The worktree stays exactly as git left it (mid-merge) — the
			// resolve or abort is theirs, never ours (spec: never auto-
			// resolve). Loud, event-logged, 409.
			s.event("git.update_from_base.conflict", eventRefs{threadID: th.ID},
				map[string]any{"base": th.BaseBranch, "worktree": th.WorktreePath})
			return gitPanelResult{}, errConflict("merge of " + th.BaseBranch + " into " + th.Branch + " conflicted; the worktree is left mid-merge for you to resolve:\n" + clipGitOutput(out))
		}
		if strings.Contains(strings.ToLower(out), "would be overwritten") ||
			strings.Contains(strings.ToLower(out), "local changes") {
			// Uncommitted worktree edits block the merge (git refused before
			// starting one): operator state, so 409 — never a 500 that reads
			// like a broken panel, and never an auto-stash.
			s.event("git.update_from_base.refused", eventRefs{threadID: th.ID},
				map[string]any{"reason": clipGitOutput(out)})
			return gitPanelResult{}, errConflict("merge of " + th.BaseBranch + " refused: the worktree has uncommitted changes in the way:\n" + clipGitOutput(out))
		}
		s.event("git.update_from_base.failed", eventRefs{threadID: th.ID},
			map[string]any{"error": clipGitOutput(out)})
		return gitPanelResult{}, errInternal("git merge " + th.BaseBranch + ": " + clipGitOutput(out))
	}
	s.event("git.update_from_base", eventRefs{threadID: th.ID},
		map[string]any{"base": th.BaseBranch, "head": head, "output": clipGitOutput(out)})
	return gitPanelResult{Action: "update-from-base", Output: clipGitOutput(out), Head: head}, nil
}

// mergeToBase merges the thread's branch into base_branch in the project's
// primary tree (proj.Path — the operator path locally, the clone for SCM
// projects; ensureRepoRoot keeps that mapping honest, and the clone lives at
// the same path). The primary tree is shared operator state, so the rules
// are stricter: it must be clean, it ends on base_branch with the merge
// landed, and any conflict aborts the merge and restores the branch the tree
// was on. A detached HEAD is refused — nothing to put commits "on".
func (s *Server) mergeToBase(ctx context.Context, th Thread) (gitPanelResult, error) {
	s.gitPanelMu.Lock()
	defer s.gitPanelMu.Unlock()
	proj, ok := s.store.GetProject(th.ProjectID)
	if !ok {
		return gitPanelResult{}, errNotFound("project " + th.ProjectID)
	}
	repoRoot, err := s.ensureRepoRoot(ctx, proj)
	if err != nil {
		return gitPanelResult{}, err
	}
	// The checkout/merge runs in repoRoot, which a root-strategy thread uses
	// as its own worktree: busy-lock the merging thread AND every live thread
	// working in repoRoot, so no turn can run (or start) while the branch
	// switches under it. IDs are sorted so concurrent acquirers never
	// deadlock; a refusal releases whatever was already taken.
	release, err := s.acquireMergeBusy(th, repoRoot)
	if err != nil {
		return gitPanelResult{}, err
	}
	defer release()
	// The merge runs in the primary tree but the thread's agent-writable
	// config (shared common dir + its config.worktree) governs the branch being
	// merged in: refuse either carrying program-executing settings.
	for _, dir := range []string{repoRoot, th.WorktreePath} {
		if err := s.refuseUnsafeRepoConfig(ctx, th, dir, "merge-to-base"); err != nil {
			return gitPanelResult{}, err
		}
	}

	origBranch, err := currentBranch(ctx, repoRoot)
	if err != nil {
		s.event("git.merge_to_base.refused", eventRefs{threadID: th.ID},
			map[string]any{"reason": clipGitOutput(err.Error())})
		return gitPanelResult{}, errConflict("primary tree at " + repoRoot + ": " + err.Error())
	}
	dirty, err := treeIsDirty(ctx, repoRoot)
	if err != nil {
		s.event("git.merge_to_base.failed", eventRefs{threadID: th.ID},
			map[string]any{"error": "git status: " + clipGitOutput(err.Error())})
		return gitPanelResult{}, errInternal("git status in the primary tree (" + repoRoot + "): " + clipGitOutput(err.Error()))
	}
	if dirty {
		s.event("git.merge_to_base.refused", eventRefs{threadID: th.ID},
			map[string]any{"reason": "primary tree dirty"})
		return gitPanelResult{}, errConflict("the primary tree (" + repoRoot + ") has uncommitted changes: commit or stash them before merging to base")
	}

	// Switch to base_branch when the tree sits elsewhere; remember the
	// original so a failure can restore it.
	switched := origBranch != th.BaseBranch
	if switched {
		if err := panelGit(ctx, repoRoot, "checkout", th.BaseBranch); err != nil {
			s.event("git.merge_to_base.failed", eventRefs{threadID: th.ID},
				map[string]any{"error": "checkout " + th.BaseBranch + ": " + err.Error()})
			return gitPanelResult{}, errInternal("checkout of " + th.BaseBranch + " in the primary tree failed: " + err.Error())
		}
	}
	restore := func() {
		if switched {
			if err := panelGit(ctx, repoRoot, "checkout", origBranch); err != nil {
				// Loud: the tree was left on base_branch after a failure.
				s.event("git.merge_to_base.restore_failed", eventRefs{threadID: th.ID},
					map[string]any{"error": "checkout " + origBranch + ": " + err.Error()})
			}
		}
	}

	out, err := runGitMerge(ctx, repoRoot, "merge", th.Branch)
	if err != nil {
		// Classify on the pre-abort state: MERGE_HEAD means git stopped at a
		// conflict. The primary tree is shared operator state, so a conflict
		// is always aborted away (never half-applied) and the original branch
		// restored. Anything else is a plain failure.
		conflicted := mergeInProgress(ctx, repoRoot)
		if conflicted {
			if abortErr := panelGit(ctx, repoRoot, "merge", "--abort"); abortErr != nil {
				s.event("git.merge_to_base.abort_failed", eventRefs{threadID: th.ID},
					map[string]any{"error": abortErr.Error()})
				return gitPanelResult{}, errInternal("merge conflicted AND the abort failed in " + repoRoot + " — operator attention needed: " + clipGitOutput(out))
			}
		}
		restore()
		if conflicted {
			s.event("git.merge_to_base.conflict", eventRefs{threadID: th.ID},
				map[string]any{"base": th.BaseBranch, "branch": th.Branch})
			return gitPanelResult{}, errConflict("merge of " + th.Branch + " into " + th.BaseBranch + " conflicted; the merge was aborted and the primary tree restored:\n" + clipGitOutput(out))
		}
		s.event("git.merge_to_base.failed", eventRefs{threadID: th.ID},
			map[string]any{"error": clipGitOutput(out)})
		return gitPanelResult{}, errInternal("git merge " + th.Branch + ": " + clipGitOutput(out))
	}
	head := gitHeadShort(ctx, repoRoot)
	s.event("git.merge_to_base", eventRefs{projectID: proj.ID, threadID: th.ID},
		map[string]any{"base": th.BaseBranch, "branch": th.Branch, "head": head, "output": clipGitOutput(out)})
	return gitPanelResult{Action: "merge-to-base", Output: clipGitOutput(out), Head: head}, nil
}

// acquireMergeBusy takes the git-busy mark for th and for every other
// non-archived thread of the project whose worktree is repoRoot itself (a
// root-strategy thread), in sorted ID order. Any refusal releases the marks
// already taken and is returned as-is (a 409).
func (s *Server) acquireMergeBusy(th Thread, repoRoot string) (func(), error) {
	root := filepath.Clean(repoRoot)
	seen := map[string]bool{th.ID: true}
	ids := []string{th.ID}
	for _, o := range s.store.ListThreads(th.ProjectID) {
		if o.ArchivedAt != nil || o.WorktreePath == "" || seen[o.ID] {
			continue
		}
		if filepath.Clean(o.WorktreePath) == root {
			seen[o.ID] = true
			ids = append(ids, o.ID)
		}
	}
	sort.Strings(ids)
	var releases []func()
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, id := range ids {
		rel, err := s.acquireGitBusy(id, "merge-to-base")
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, rel)
	}
	return releaseAll, nil
}

// currentBranch names the branch the tree's HEAD points at. A detached HEAD
// is an error (the caller refuses the action) — never a guess.
func currentBranch(ctx context.Context, dir string) (string, error) {
	out, err := applyGitStdout(ctx, dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("HEAD is detached (no branch to merge onto): %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// treeIsDirty reports uncommitted state (tracked modifications, staged, or
// untracked files — the full porcelain answer). The error is a git failure,
// distinct from "dirty": callers treat a git error as loud, not as clean.
func treeIsDirty(ctx context.Context, dir string) (bool, error) {
	// --untracked-files=normal: an agent-writable status.showUntrackedFiles=no
	// must not hide untracked files from the dirty-tree guard. The pinned
	// config (fsmonitor/untrackedCache off) and allowlisted env come from
	// applyGit.
	out, err := applyGitStdout(ctx, dir, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// commitWorktree commits every change in the thread's worktree. The click
// is the decision, same as the merges. It does not push: a remote write
// stays the held exec gate (policy contract). An empty message is 400. A
// clean worktree is 409 — there is nothing to commit, and the server does
// not invent an empty commit. Git's own refusal is returned with its output.
func (s *Server) commitWorktree(ctx context.Context, th Thread, message string) (gitPanelResult, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return gitPanelResult{}, errInvalid("commit message is required")
	}
	unlock := s.lockGitPath(filepath.Clean(th.WorktreePath))
	defer unlock()
	release, err := s.acquireGitBusy(th.ID, "commit")
	if err != nil {
		return gitPanelResult{}, err
	}
	defer release()
	if err := s.refuseUnsafeRepoConfig(ctx, th, th.WorktreePath, "commit"); err != nil {
		return gitPanelResult{}, err
	}

	dirty, err := treeIsDirty(ctx, th.WorktreePath)
	if err != nil {
		s.event("git.commit.failed", eventRefs{threadID: th.ID}, map[string]any{"error": clipGitOutput(err.Error())})
		return gitPanelResult{}, errInternal("git status: " + clipGitOutput(err.Error()))
	}
	if !dirty {
		s.event("git.commit.refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "nothing to commit"})
		return gitPanelResult{}, errConflict("nothing to commit in " + th.WorktreePath)
	}
	if err := panelGit(ctx, th.WorktreePath, "add", "-A"); err != nil {
		s.event("git.commit.failed", eventRefs{threadID: th.ID}, map[string]any{"error": clipGitOutput(err.Error())})
		return gitPanelResult{}, errInternal("git add: " + clipGitOutput(err.Error()))
	}
	out, err := runGitCommit(ctx, th.WorktreePath, message)
	if err != nil {
		if gitCommitEmpty(out) || gitCommitEmpty(err.Error()) {
			s.event("git.commit.refused", eventRefs{threadID: th.ID}, map[string]any{"reason": clipGitOutput(out)})
			return gitPanelResult{}, errConflict("nothing to commit:\n" + clipGitOutput(out))
		}
		s.event("git.commit.failed", eventRefs{threadID: th.ID}, map[string]any{"error": clipGitOutput(out + err.Error())})
		return gitPanelResult{}, errInternal("git commit: " + clipGitOutput(out))
	}
	head := gitHeadShort(ctx, th.WorktreePath)
	s.event("git.commit", eventRefs{threadID: th.ID},
		map[string]any{"message": clipGitOutput(message), "head": head, "output": clipGitOutput(out)})
	return gitPanelResult{Action: "commit", Output: clipGitOutput(out), Head: head}, nil
}

// runGitCommit commits with the workbench identity only when the tree has
// none (same rule as a merge). The message is an argv element, not a shell
// string. There is no push.
func runGitCommit(ctx context.Context, dir, message string) (string, error) {
	idArgs, err := mergeIdentityArgs(ctx, dir)
	if err != nil {
		return "", err
	}
	extra := append([]string{"-c", "commit.gpgSign=false"}, idArgs...)
	// Same pins as runGitMerge: program-executing config off, no signing,
	// allowlisted env. Hooks are off too (core.hooksPath=/dev/null).
	return applyGit(ctx, dir, extra, "commit", "--no-gpg-sign", "-m", message)
}

func gitCommitEmpty(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "nothing to commit") || strings.Contains(low, "nothing added to commit")
}

// --- HTTP handlers -----------------------------------------------------------

// gitPanelWriteTimeout bounds one panel write (commit, update-from-base,
// merge-to-base). gitPanelMu is held for the whole operation, so an
// unbounded git would block every other panel action on the server.
const gitPanelWriteTimeout = 2 * time.Minute

// gitPanelWriteContext is the context a panel write runs under: detached
// from the request, bounded by gitPanelWriteTimeout. A commit or merge is a
// multi-step change to a worktree (merge-to-base to the project's shared
// primary tree); the operator's browser tab closing, or the HTTP drain at
// shutdown, must not kill git between steps and then cancel the very
// checkout that restores the tree. The apply path detaches the same way.
func gitPanelWriteContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), gitPanelWriteTimeout)
}

func (s *Server) handleCommitWorktree(w http.ResponseWriter, r *http.Request) {
	th, err := s.panelThread(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	ctx, cancel := gitPanelWriteContext(r)
	defer cancel()
	res, err := s.commitWorktree(ctx, th, req.Message)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateFromBase(w http.ResponseWriter, r *http.Request) {
	th, err := s.panelThread(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	ctx, cancel := gitPanelWriteContext(r)
	defer cancel()
	res, err := s.updateFromBase(ctx, th)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMergeToBase(w http.ResponseWriter, r *http.Request) {
	th, err := s.panelThread(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	ctx, cancel := gitPanelWriteContext(r)
	defer cancel()
	res, err := s.mergeToBase(ctx, th)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
