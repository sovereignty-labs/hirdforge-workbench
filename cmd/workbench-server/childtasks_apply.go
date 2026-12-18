package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// P8.2 — operator-driven delegation and one-click handoff apply.
//
//   - POST /api/v1/threads/{id}/tasks spawns a child task from the operator
//     (the same spawn path the agent's `task` tool uses, so every Phase 7
//     check — squad-role resolution, project-pack root/harness blocks,
//     non-widening access mode, the concurrency cap, the shutdown refusal —
//     applies unchanged).
//     The delegating thread must itself be a top-level thread: a child thread
//     cannot delegate (depth is capped at 1), refused with 409 before any row
//     is written.
//   - POST /api/v1/threads/{id}/tasks/{taskId}/apply cherry-picks the child's
//     commits (every commit the child's branch holds beyond its base, in
//     order; commits whose patch the parent already holds are skipped) into
//     the parent thread's worktree. The click is the decision (same rule as
//     the git panel's merges); it never pushes. Every refusal is a loud,
//     typed 409/404 and a conflicted or empty pick is aborted so the parent
//     worktree is never left half-applied.

// applyGitTimeout bounds the whole locked apply section.
const applyGitTimeout = 15 * time.Second

// applyPostTimeout bounds the post-cherry-pick probe, abort and HEAD read.
// They run on a fresh context (never the pick's, which may have expired) so a
// timed-out pick can still be detected and aborted.
const applyPostTimeout = 10 * time.Second

// applyMaxCommits caps how many commits one apply will cherry-pick (argv and
// lock-hold bound); a larger child range is refused loudly.
const applyMaxCommits = 256

// commitSHARE is the strict shape of a recordable commit id. It is checked
// before the value reaches a git argv so a recorded string can never be read
// as a flag or a revision expression. 64 hex digits admits SHA-256 repos.
var commitSHARE = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// payloadTaskApplied is the WS frame the UI uses to refresh the git panel and
// the task list after an apply.
type payloadTaskApplied struct {
	TaskID        string `json:"task_id"`
	ChildThreadID string `json:"child_thread_id"`
	SourceSHA     string `json:"source_sha"`
	AppliedSHA    string `json:"applied_sha"`
	Branch        string `json:"branch"`
}

type createThreadTaskRequest struct {
	Prompt    string `json:"prompt"`
	Title     string `json:"title"`
	SquadRole string `json:"squad_role"`
}

// handleCreateThreadTask serves POST /api/v1/threads/{id}/tasks.
func (s *Server) handleCreateThreadTask(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	var req createThreadTaskRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, apiError{Error: "request body exceeds 65536 bytes", Code: "too_large"})
			return
		}
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		mapAPIError(w, errInvalid("prompt is required"))
		return
	}
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	if th.ArchivedAt != nil {
		mapAPIError(w, errConflict("thread "+threadID+" is archived: no child tasks"))
		return
	}
	// Depth-1 invariant (the agent's task tool enforces it structurally; the
	// operator endpoint must too): refused before any row is written.
	if th.ParentThreadID != nil && *th.ParentThreadID != "" {
		mapAPIError(w, errConflict("cannot delegate from a child thread; nesting depth is capped at 1"))
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title, _, _ = strings.Cut(prompt, "\n")
		title = strings.TrimSpace(title)
	}
	parentMode := th.AccessMode
	if parentMode == "" {
		parentMode = modeStandard
	}
	ct, err := s.spawnChildTaskWithOpts(s.bgContext(), threadID, "", parentMode,
		req.Prompt, title, strings.TrimSpace(req.SquadRole), false)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": ct})
}

// applyGitEnv is the allowlisted environment for every git subprocess the
// apply path starts. The server process holds provider API keys and other
// secrets, so nothing is inherited except the keys git needs to find its
// binary, a home/identity and locale; global and system git config are
// switched off, prompts and askpass are disabled. Every git subprocess on an
// agent-writable repo — the read-only handoff capture included (P2-7) — runs
// with this allowlist, never the ambient environment.
func applyGitEnv() []string {
	env := make([]string, 0, 16)
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=/bin/false",
	)
}

func applyGitCmd(ctx context.Context, dir string, extra []string, args ...string) *exec.Cmd {
	argv := append([]string{"-C", dir}, handoffGitConfig...)
	argv = append(argv, extra...)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = applyGitEnv()
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd
}

// applyGit runs one pinned git command in dir and returns combined output.
// The parent worktree is agent-writable (its .git/config included), so every
// config key that executes a program is pinned off (handoffGitConfig) and the
// environment is the allowlisted applyGitEnv. The caller additionally refuses
// to run the write step when the repo config declares filter/merge drivers or
// includes (see unsafeRepoConfigKeys).
func applyGit(ctx context.Context, dir string, extra []string, args ...string) (string, error) {
	out, err := applyGitCmd(ctx, dir, extra, args...).CombinedOutput()
	return string(out), err
}

// applyGitStdout is applyGit returning stdout only, for machine-parsed output.
func applyGitStdout(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return applyGitCmd(ctx, dir, nil, args...).Output()
}

// applyGitOK reports whether the pinned git command exited 0.
func applyGitOK(ctx context.Context, dir string, args ...string) bool {
	_, err := applyGit(ctx, dir, nil, args...)
	return err == nil
}

// repoGitConfigFiles resolves the repository config file and any per-worktree
// config.worktree file for dir without invoking git repo discovery (which
// would itself parse and follow include.path directives before --no-includes
// takes effect).
func repoGitConfigFiles(dir string) ([]string, error) {
	cur := dir
	var dotGit string
	var info os.FileInfo
	for {
		cand := filepath.Join(cur, ".git")
		fi, err := os.Lstat(cand)
		if err == nil {
			dotGit = cand
			info = fi
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, fmt.Errorf(".git not found for %s", dir)
		}
		cur = parent
	}
	gitDir := dotGit
	commonDir := dotGit
	if info.Mode().IsRegular() {
		raw, err := os.ReadFile(dotGit)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", dotGit, err)
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
		target, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return nil, fmt.Errorf("%s has no gitdir: line", dotGit)
		}
		gitDir = strings.TrimSpace(target)
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(filepath.Dir(dotGit), gitDir)
		}
		commonDir = gitDir
		if cdRaw, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
			cd := strings.TrimSpace(string(cdRaw))
			if cd != "" {
				if !filepath.IsAbs(cd) {
					cd = filepath.Join(gitDir, cd)
				}
				commonDir = cd
			}
		}
	} else if !info.IsDir() {
		return nil, fmt.Errorf("%s has unexpected mode %s", dotGit, info.Mode())
	}
	var out []string
	seen := map[string]bool{}
	for _, cand := range []string{
		filepath.Join(commonDir, "config"),
		filepath.Join(gitDir, "config.worktree"),
	} {
		clean := filepath.Clean(cand)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if fi, err := os.Stat(clean); err == nil && !fi.IsDir() {
			out = append(out, clean)
		}
	}
	return out, nil
}

// unsafeRepoConfigKeyRE matches (case-insensitively) every repo-config key the
// server refuses to run git over. Git canonicalises section and variable names
// to lower case, but the subsection keeps its case, so the match is
// case-insensitive end to end rather than trusting the canonical form.
//
//   - filter.*/merge.* smudge|clean|process|driver: run a program per file.
//   - include*: pulls in a file the agent chose (and git parses it).
//   - gpg.*, log.showSignature, merge.verifySignatures: signature verification
//     shells out to gpg.program (P0-1).
//   - url.*.insteadOf / pushInsteadOf, remote.*.pushurl: redirect where a push
//     (and its auth header) goes (P0-2).
//   - http.*, credential.*: proxy / TLS / helper redirection of the same push.
//   - protocol.allow / protocol.*.allow: re-enables the ext:: transport, whose
//     "remote" is a command line.
//   - core.sshCommand, core.gitProxy, core.askPass: the program git runs to
//     reach (or prompt for) a remote.
//   - remote.*.uploadpack / receivepack / proxy / vcs: the program run on, or
//     the proxy and helper used for, a fetch or push.
//
// Plain remote.<name>.url, branch.* and user.* are deliberately allowed.
var unsafeRepoConfigKeyRE = regexp.MustCompile(`(?i)^(?:(?:filter|merge)\..*\.(?:smudge|clean|process|driver)|include.*|gpg\..*|log\.showsignature|merge\.verifysignatures|url\..*\.(?:insteadof|pushinsteadof)|http\..*|credential\..*|remote\..*\.(?:pushurl|uploadpack|receivepack|proxy|vcs)|protocol\.(?:.*\.)?allow|core\.(?:sshcommand|gitproxy|askpass))$`)

// unsafeRepoConfigKeys lists repo-config keys that can make git execute a
// program or read/redirect to a path or host the agent chose (see
// unsafeRepoConfigKeyRE). Each config file is inspected directly with `--file`
// and `--no-includes` (no `-C dir` repo discovery), so git never opens or
// parses attacker-controlled include targets.
func unsafeRepoConfigKeys(ctx context.Context, dir string) ([]string, error) {
	cfgFiles, err := repoGitConfigFiles(dir)
	if err != nil {
		return nil, err
	}
	var keys []string
	seen := map[string]bool{}
	for _, cfgPath := range cfgFiles {
		cmd := exec.CommandContext(ctx, "git", "config", "--no-includes", "--file", cfgPath, "--list", "--name-only")
		cmd.Env = applyGitEnv()
		cmd.WaitDelay = 500 * time.Millisecond
		out, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(out), "\n") {
			k := strings.TrimSpace(line)
			if k != "" && !seen[k] && unsafeRepoConfigKeyRE.MatchString(k) {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	return keys, nil
}

// refuseUnsafeConfigAt is the pre-flight for every git run on an agent-writable
// repo outside the git panel's own (Thread-carrying) refusal: when the repo
// config at dir declares an unsafe key, git is never run, a git.action_refused
// event records it, and the caller gets a loud 409 (500 if the config cannot
// be read — never "clean").
func (s *Server) refuseUnsafeConfigAt(ctx context.Context, threadID, dir, action string) error {
	keys, err := unsafeRepoConfigKeys(ctx, dir)
	if err != nil {
		s.event("git.action_refused", eventRefs{threadID: threadID},
			map[string]any{"action": action, "dir": dir, "reason": "repo config unreadable: " + clipGitOutput(err.Error())})
		return errInternal("reading the repo config for " + action + ": " + clipGitOutput(err.Error()))
	}
	if len(keys) == 0 {
		return nil
	}
	s.event("git.action_refused", eventRefs{threadID: threadID},
		map[string]any{"action": action, "dir": dir, "reason": "unsafe repo config", "keys": keys})
	return errConflict(action + " refused: the repository config at " + dir + " declares settings that can execute programs, redirect git or read other files (" +
		strings.Join(keys, ", ") + "); remove them first")
}

// midOperationMarker reports the first in-progress-operation marker present in
// dir's git dir (per-worktree paths resolved by git itself), or "".
func midOperationMarker(ctx context.Context, dir string) (string, error) {
	for _, name := range []string{"CHERRY_PICK_HEAD", "MERGE_HEAD", "REVERT_HEAD", "BISECT_LOG", "rebase-merge", "rebase-apply", "sequencer"} {
		present, err := midOperationMarkerNamed(ctx, dir, name)
		if err != nil {
			return "", err
		}
		if present {
			return name, nil
		}
	}
	return "", nil
}

// midOperationMarkerNamed reports whether one git-dir marker (a file or a
// directory) exists, resolved through `git rev-parse --git-path` so linked
// worktrees look in their own git dir.
func midOperationMarkerNamed(ctx context.Context, dir, name string) (bool, error) {
	out, err := applyGitStdout(ctx, dir, "rev-parse", "--git-path", name)
	if err != nil {
		return false, err
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	_, statErr := os.Lstat(p)
	return statErr == nil, nil
}

// applyIdentityArgs supplies the workbench committer identity only when the
// tree resolves neither user.name nor user.email (the runGitMerge
// convention). Global config is pinned off here, so only repo config counts.
func applyIdentityArgs(ctx context.Context, dir string) []string {
	get := func(key string) string {
		out, err := applyGitStdout(ctx, dir, "config", "--get", key)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if get("user.name") != "" && get("user.email") != "" {
		return nil
	}
	return []string{
		"-c", "user.name=Hirdforge Workbench",
		"-c", "user.email=workbench@hirdforge.local",
	}
}

// childApplyRange resolves the child's commit range: everything in
// <mergeBase>..<sha>, oldest first, where the base is the child thread's
// BaseBranch when it resolves and the parent's branch otherwise.
func (s *Server) childApplyRange(ctx context.Context, dir string, ct storepkg.ChildTask, parentBranch, sha string) (mergeBase string, commits []string, err error) {
	bases := []string{}
	if child, ok := s.store.GetThread(ct.ChildThreadID); ok && child.BaseBranch != "" {
		bases = append(bases, child.BaseBranch)
	}
	bases = append(bases, parentBranch)
	for _, b := range bases {
		if b == "" || strings.HasPrefix(b, "-") {
			continue
		}
		if !applyGitOK(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", b+"^{commit}") {
			continue
		}
		out, mbErr := applyGitStdout(ctx, dir, "merge-base", "--end-of-options", b, sha)
		if mbErr != nil {
			continue
		}
		mergeBase = strings.TrimSpace(string(out))
		break
	}
	if mergeBase == "" {
		return "", nil, errors.New("no common base between the child's commit and the parent branch")
	}
	out, err := applyGitStdout(ctx, dir, "rev-list", "--reverse", mergeBase+".."+sha)
	if err != nil {
		return "", nil, err
	}
	return mergeBase, strings.Fields(string(out)), nil
}

// handleApplyThreadTask serves POST /api/v1/threads/{id}/tasks/{taskId}/apply.
func (s *Server) handleApplyThreadTask(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	taskID := r.PathValue("taskId")
	res, err := s.applyChildTask(r.Context(), threadID, taskID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// applyChildTaskResult is the apply wire shape (the P8.2 keys, unchanged) with
// the persisted record (applied_sha / applied_at populated, P9.1) in Task.
type applyChildTaskResult struct {
	Task           storepkg.ChildTask `json:"task"`
	TaskID         string             `json:"task_id"`
	CommitSHA      string             `json:"commit_sha"`
	SourceSHA      string             `json:"source_sha"`
	AppliedSHA     string             `json:"applied_sha"`
	Branch         string             `json:"branch"`
	FilesChanged   []string           `json:"files_changed"`
	AppliedCommits int                `json:"applied_commits"`
}

// alreadyPresentMarker is the phrase every "this child's work is already on
// the parent branch" refusal carries; the batch apply keys its skip on it.
const alreadyPresentMarker = "already present on parent branch"

func isAlreadyPresent(err error) bool {
	var c errConflict
	return errors.As(err, &c) && strings.Contains(c.Error(), alreadyPresentMarker)
}

// acquireApplyLocks takes the global git-panel mutex and marks threadID busy
// for op, atomically refusing when a turn is running or launching. The returned
// release drops both. Every apply entry point (single and wave) holds exactly
// this pair, once, around everything it does to the parent worktree.
func (s *Server) acquireApplyLocks(threadID, op string) (func(), error) {
	s.gitPanelMu.Lock()
	releaseBusy, err := s.acquireGitBusy(threadID, op)
	if err != nil {
		s.gitPanelMu.Unlock()
		return nil, err
	}
	return func() {
		releaseBusy()
		s.gitPanelMu.Unlock()
	}, nil
}

// applyChildTask applies one task: it validates the cheap 404 preconditions
// without any lock, then holds s.gitPanelMu + the thread's git-busy mark for
// the whole of applyChildTaskLocked. The section is detached from the request:
// a client that disconnects mid cherry-pick must not leave the worktree
// mid-operation.
func (s *Server) applyChildTask(reqCtx context.Context, threadID, taskID string) (applyChildTaskResult, error) {
	if _, err := s.panelThread(threadID); err != nil {
		return applyChildTaskResult{}, err
	}
	if ct, ok := s.store.GetChildTask(taskID); !ok || ct.ParentThreadID != threadID {
		return applyChildTaskResult{}, errNotFound("child task " + taskID)
	}
	release, err := s.acquireApplyLocks(threadID, "apply-child")
	if err != nil {
		return applyChildTaskResult{}, err
	}
	defer release()
	return s.applyChildTaskLocked(context.WithoutCancel(reqCtx), threadID, taskID)
}

// applyChildTaskLocked is the apply body. The CALLER must already hold
// s.gitPanelMu and acquireGitBusy(threadID, ...): the batch wave holds both
// once across its whole loop so no turn or follow-up can start between two
// picks. ctx bounds the work (each task further capped at applyGitTimeout).
func (s *Server) applyChildTaskLocked(parentCtx context.Context, threadID, taskID string) (applyChildTaskResult, error) {
	parent, err := s.panelThread(threadID)
	if err != nil {
		return applyChildTaskResult{}, err
	}
	if parent.ArchivedAt != nil {
		return applyChildTaskResult{}, errConflict("thread " + threadID + " is archived: no applying child tasks")
	}
	ct, ok := s.store.GetChildTask(taskID)
	if !ok || ct.ParentThreadID != threadID {
		return applyChildTaskResult{}, errNotFound("child task " + taskID)
	}
	if ct.State != storepkg.ChildTaskDone {
		return applyChildTaskResult{}, errConflict("child task " + taskID + " is " + ct.State + ", not done: only a finished child can be applied")
	}
	if !commitSHARE.MatchString(ct.CommitSHA) {
		return applyChildTaskResult{}, errConflict("child task " + taskID + " has no commit SHA to apply (the child committed nothing the handoff could record)")
	}
	sha := ct.CommitSHA
	short := sha
	if len(short) > 12 {
		short = short[:12]
	}
	if child, ok := s.store.GetThread(ct.ChildThreadID); (ok && child.WorktreePath == parent.WorktreePath) || ct.WorktreePath == parent.WorktreePath {
		return applyChildTaskResult{}, errConflict("child task " + taskID + " shares the parent's checkout; nothing to cherry-pick")
	}

	ctx, cancel := context.WithTimeout(parentCtx, applyGitTimeout)
	defer cancel()

	if parent.WorkspaceStrategy == "" || parent.WorkspaceStrategy == storepkg.WorkspaceStrategyWorktree {
		var repoRoot string
		if proj, ok := s.store.GetProject(parent.ProjectID); ok {
			repoRoot = proj.Path
		}
		if err := verifyOwnedWorktree(parent.WorktreePath, repoRoot); err != nil {
			s.event("task.apply_refused", eventRefs{projectID: ct.ProjectID, threadID: threadID},
				map[string]any{"task_id": ct.ID, "reason": "worktree verification: " + err.Error()})
			return applyChildTaskResult{}, errConflict("parent worktree failed verification, git not run: " + err.Error())
		}
	}

	dir := parent.WorktreePath
	if parent.Branch == "" {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent thread has no recorded branch; cannot verify the worktree is on it")
	}
	if keys, kerr := unsafeRepoConfigKeys(ctx, dir); kerr != nil {
		return applyChildTaskResult{}, errInternal("reading the parent repo config: " + kerr.Error())
	} else if len(keys) > 0 {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent repository config declares settings that can execute programs during a cherry-pick ("+strings.Join(keys, ", ")+"); remove them before applying a child task")
	}
	// The worktree must be ON the parent's branch: a detached HEAD or a branch
	// the agent switched to would land the commits somewhere unrecorded.
	headRef, symErr := applyGitStdout(ctx, dir, "symbolic-ref", "-q", "HEAD")
	if symErr != nil {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent worktree HEAD is detached (expected branch "+parent.Branch+"): check it out before applying a child task")
	}
	if got := strings.TrimSpace(string(headRef)); got != "refs/heads/"+parent.Branch {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent worktree is on "+got+", not the parent branch "+parent.Branch+": switch back before applying a child task")
	}
	marker, mErr := midOperationMarker(ctx, dir)
	if mErr != nil {
		return applyChildTaskResult{}, errInternal("probing the parent worktree for a mid-operation state: " + mErr.Error())
	}
	if marker != "" {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent worktree is mid-operation ("+marker+" present): finish or abort it before applying a child task")
	}
	// --untracked-files=normal: an agent-writable status.showUntrackedFiles=no
	// must not be able to hide untracked files from this check.
	status, err := applyGitStdout(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	if err != nil {
		return applyChildTaskResult{}, errInternal("git status in parent worktree: " + err.Error())
	}
	if len(status) > 0 {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent worktree has uncommitted changes; commit or stash before applying child task")
	}
	if out, err := applyGit(ctx, dir, nil, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err != nil {
		return applyChildTaskResult{}, s.applyRefused(ct, "commit "+short+" is not present in the repository: "+clipGitOutput(out))
	}

	// P9.1 child-branch ancestry guard: when the child's branch still exists,
	// the recorded commit must be reachable from it. A sha that merely exists
	// in the shared object store (forged record, another branch, a dangling
	// commit) is never cherry-picked as "the child's work".
	switch {
	case ct.Branch == "" || strings.HasPrefix(ct.Branch, "-"):
		s.ancestryGuardSkipped(ct, sha, "child task has no usable recorded branch")
	case !applyGitOK(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+ct.Branch):
		// P2-4: the guard cannot run once the child's branch ref is gone (merged
		// and deleted, cleaned up). Skipping it is a degrade, so it is loud.
		s.ancestryGuardSkipped(ct, sha, "child branch "+ct.Branch+" no longer exists")
	case !applyGitOK(ctx, dir, "merge-base", "--is-ancestor", sha, "refs/heads/"+ct.Branch):
		return applyChildTaskResult{}, s.applyRefused(ct, "commit "+short+" is not on child branch "+ct.Branch)
	}
	// P9.1 durable fast path: an earlier apply recorded the parent HEAD it
	// produced; while that commit is still in HEAD's history the work is on
	// the branch. (If the operator has since reset the branch it is not an
	// ancestor, and the git cherry truth check below decides.)
	if ct.AppliedSHA != "" && commitSHARE.MatchString(ct.AppliedSHA) &&
		applyGitOK(ctx, dir, "merge-base", "--is-ancestor", ct.AppliedSHA, "HEAD") {
		return applyChildTaskResult{}, s.applyRefused(ct, "commit "+short+" is "+alreadyPresentMarker+" "+parent.Branch+" (applied as "+ct.AppliedSHA[:min(12, len(ct.AppliedSHA))]+")")
	}

	mergeBase, rng, rerr := s.childApplyRange(ctx, dir, ct, parent.Branch, sha)
	if rerr != nil {
		return applyChildTaskResult{}, s.applyRefused(ct, "cannot determine the child's commit range for "+short+": "+rerr.Error())
	}
	if len(rng) == 0 {
		if len(ct.FilesChanged) > 0 {
			return applyChildTaskResult{}, s.applyRefused(ct, "child task left uncommitted changes; nothing committed to apply")
		}
		return applyChildTaskResult{}, s.applyRefused(ct, "commit "+short+" is already present on parent branch "+parent.Branch)
	}
	if len(rng) > applyMaxCommits {
		return applyChildTaskResult{}, s.applyRefused(ct, "child task holds "+strconv.Itoa(len(rng))+" commits, more than the "+strconv.Itoa(applyMaxCommits)+" one apply will take")
	}

	// A cherry-pick lands as a NEW commit, so the source sha never becomes an
	// ancestor of HEAD: an earlier apply is recognised by patch-id instead.
	// `git cherry HEAD <sha> <mergeBase>` prints one "+ <commit>" (not yet
	// applied) or "- <commit>" (HEAD's history holds an equivalent patch) line
	// per non-merge commit; only the "+" commits are picked, in order.
	chOut, chErr := applyGit(ctx, dir, nil, "cherry", "HEAD", sha, mergeBase)
	if chErr != nil {
		return applyChildTaskResult{}, errInternal("git cherry for " + short + " failed: " + clipGitOutput(chOut))
	}
	var pick []string
	sawLine := false
	for _, line := range strings.Split(chOut, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || (f[0] != "+" && f[0] != "-") {
			continue
		}
		sawLine = true
		if f[0] == "+" {
			pick = append(pick, f[1])
		}
	}
	if !sawLine {
		return applyChildTaskResult{}, s.applyRefused(ct, "child task commits up to "+short+" contain nothing cherry-pickable (merge commits only)")
	}
	if len(pick) == 0 {
		return applyChildTaskResult{}, s.applyRefused(ct, "commit "+short+" is already present on parent branch "+parent.Branch+" (equivalent patch already applied)")
	}

	// P1-5: the parent worktree is agent-writable and a sibling session may have
	// run since the pre-flight config check above (the range/cherry probes take
	// real time). Re-read the config immediately before the write step so a
	// config planted in that window still refuses the pick.
	if keys, kerr := unsafeRepoConfigKeys(ctx, dir); kerr != nil {
		return applyChildTaskResult{}, errInternal("re-reading the parent repo config before the cherry-pick: " + kerr.Error())
	} else if len(keys) > 0 {
		return applyChildTaskResult{}, s.applyRefused(ct, "parent repository config changed during the apply and now declares settings that can execute programs ("+strings.Join(keys, ", ")+"); nothing was applied")
	}

	pickArgs := append([]string{"cherry-pick", "--no-edit", "--no-gpg-sign"}, pick...)
	out, pickErr := applyGit(ctx, dir, append(applyIdentityArgs(ctx, dir), "-c", "commit.gpgSign=false"), pickArgs...)

	// Everything after the pick runs on a FRESH bounded context: the pick's
	// ctx may have expired (that is exactly when a pick is left half-done),
	// and an expired ctx would skip the probe, the abort and the HEAD read.
	postCtx, postCancel := context.WithTimeout(context.Background(), applyPostTimeout)
	defer postCancel()

	if pickErr != nil {
		inProgress := false
		for _, name := range []string{"CHERRY_PICK_HEAD", "sequencer"} {
			if marker, _ := midOperationMarkerNamed(postCtx, dir, name); marker {
				inProgress = true
				break
			}
		}
		aborted := false
		if inProgress {
			// Never leave the parent half-applied.
			if aout, aerr := applyGit(postCtx, dir, nil, "cherry-pick", "--abort"); aerr != nil {
				s.event("task.apply_abort_failed", eventRefs{projectID: ct.ProjectID, threadID: threadID},
					map[string]any{"task_id": ct.ID, "commit_sha": sha, "error": clipGitOutput(aout)})
				return applyChildTaskResult{}, errInternal("cherry-pick of " + short + " failed AND the abort failed in " + dir + " — operator attention needed: " + clipGitOutput(out))
			}
			aborted = true
		}
		if strings.Contains(out, "previous cherry-pick is now empty") || strings.Contains(out, "nothing to commit") {
			// An equivalent change is already in the tree: not a conflict.
			s.event("task.apply_refused", eventRefs{projectID: ct.ProjectID, threadID: threadID},
				map[string]any{"task_id": ct.ID, "commit_sha": sha, "reason": "empty cherry-pick (already present)", "aborted": aborted})
			note := "the cherry-pick came out empty"
			if aborted {
				note += " and was aborted"
			}
			return applyChildTaskResult{}, errConflict("commit " + short + " is already present on parent branch " + parent.Branch + " (" + note + ")")
		}
		evKind := "task.apply_failed"
		if inProgress {
			evKind = "task.apply_conflict"
		}
		s.event(evKind, eventRefs{projectID: ct.ProjectID, threadID: threadID},
			map[string]any{"task_id": ct.ID, "commit_sha": sha, "error": clipGitOutput(out), "aborted": aborted})
		if aborted {
			return applyChildTaskResult{}, errConflict("cherry-pick of " + short + " onto " + parent.Branch + " conflicted; the cherry-pick was aborted and the parent worktree left clean:\n" + clipGitOutput(out))
		}
		return applyChildTaskResult{}, errConflict("cherry-pick of " + short + " onto " + parent.Branch + " was refused by git; nothing was applied:\n" + clipGitOutput(out))
	}

	headOut, err := applyGitStdout(postCtx, dir, "rev-parse", "HEAD")
	if err != nil {
		return applyChildTaskResult{}, errInternal("cherry-pick succeeded but reading HEAD failed: " + err.Error())
	}
	newHead := strings.TrimSpace(string(headOut))
	s.event("task.applied", eventRefs{projectID: ct.ProjectID, threadID: threadID}, map[string]any{
		"task_id": ct.ID, "child_thread": ct.ChildThreadID, "source_sha": sha,
		"applied_sha": newHead, "branch": parent.Branch, "applied_commits": len(pick),
	})
	s.emitThreadEvent(threadID, nil, "task_applied", payloadTaskApplied{
		TaskID: ct.ID, ChildThreadID: ct.ChildThreadID, SourceSHA: sha, AppliedSHA: newHead, Branch: parent.Branch,
	})
	// Persist the landing (P9.1). The cherry-pick already happened, so a
	// failed write cannot undo it: it is reported loudly (log + event) and
	// the response still carries the truth, with the in-memory record.
	recorded := ct
	if upd, perr := s.store.MarkChildTaskApplied(ct.ID, newHead); perr != nil {
		s.logf("persist.fault op=mark_child_task_applied task=%s: %v", ct.ID, perr)
		s.event("persist.fault", eventRefs{projectID: ct.ProjectID, threadID: threadID}, map[string]any{
			"op": "mark_child_task_applied", "task_id": ct.ID, "applied_sha": newHead, "error": perr.Error(),
		})
		recorded.AppliedSHA = newHead
	} else {
		recorded = upd
	}
	return applyChildTaskResult{
		Task: recorded, TaskID: ct.ID, CommitSHA: sha, SourceSHA: sha, AppliedSHA: newHead,
		Branch: parent.Branch, FilesChanged: ct.FilesChanged, AppliedCommits: len(pick),
	}, nil
}

// ancestryGuardSkipped records, loudly, that the P9.1 child-branch ancestry
// guard did not run for this apply (P2-4): the apply proceeds on the recorded
// sha alone, which is a weaker check an operator should be able to see.
func (s *Server) ancestryGuardSkipped(ct storepkg.ChildTask, sha, reason string) {
	s.logf("task %s: child-branch ancestry guard skipped: %s", ct.ID, reason)
	s.event("task.ancestry_guard_skipped", eventRefs{projectID: ct.ProjectID, threadID: ct.ParentThreadID},
		map[string]any{"task_id": ct.ID, "commit_sha": sha, "branch": ct.Branch, "reason": reason})
}

// applyRefused records a loud pre-flight refusal and returns the 409.
func (s *Server) applyRefused(ct storepkg.ChildTask, reason string) error {
	s.event("task.apply_refused", eventRefs{projectID: ct.ProjectID, threadID: ct.ParentThreadID},
		map[string]any{"task_id": ct.ID, "commit_sha": ct.CommitSHA, "reason": reason})
	return errConflict(reason)
}

// childTaskDiffMaxBytes caps the unified patch the preview returns.
const childTaskDiffMaxBytes = 128 * 1024

type childTaskDiffCommit struct {
	SHA      string `json:"sha"`
	ShortSHA string `json:"short_sha"`
	Subject  string `json:"subject"`
}

type childTaskDiffResult struct {
	TaskID         string                `json:"task_id"`
	SourceSHA      string                `json:"source_sha"`
	BaseSHA        string                `json:"base_sha,omitempty"`
	AppliedSHA     string                `json:"applied_sha,omitempty"`
	AlreadyApplied bool                  `json:"already_applied"`
	Commits        []childTaskDiffCommit `json:"commits"`
	FilesChanged   []string              `json:"files_changed"`
	Diff           string                `json:"diff"`
	Truncated      bool                  `json:"truncated"`
}

// handleGetThreadTaskDiff serves GET /api/v1/threads/{id}/tasks/{taskId}/diff:
// a read-only preview of what applying the child would land.
func (s *Server) handleGetThreadTaskDiff(w http.ResponseWriter, r *http.Request) {
	res, err := s.childTaskDiff(r.Context(), r.PathValue("id"), r.PathValue("taskId"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) childTaskDiff(reqCtx context.Context, threadID, taskID string) (childTaskDiffResult, error) {
	parent, ok := s.store.GetThread(threadID)
	if !ok {
		return childTaskDiffResult{}, errNotFound("thread " + threadID)
	}
	ct, ok := s.store.GetChildTask(taskID)
	if !ok || ct.ParentThreadID != threadID {
		return childTaskDiffResult{}, errNotFound("child task " + taskID)
	}
	if ct.State != storepkg.ChildTaskDone {
		return childTaskDiffResult{}, errConflict("child task " + taskID + " is " + ct.State + ", not done: only a finished child can be previewed")
	}
	if !commitSHARE.MatchString(ct.CommitSHA) {
		return childTaskDiffResult{}, errConflict("child task " + taskID + " has no commit SHA to preview (the child committed nothing the handoff could record)")
	}
	if parent.WorktreePath == "" || parent.Branch == "" {
		return childTaskDiffResult{}, errConflict("thread " + threadID + " has no worktree/branch (read-only project): nothing to preview against")
	}
	if _, err := os.Stat(parent.WorktreePath); err != nil {
		return childTaskDiffResult{}, errNotFound("worktree missing for thread " + threadID + ": " + parent.WorktreePath)
	}
	sha := ct.CommitSHA
	short := sha[:min(12, len(sha))]

	ctx, cancel := context.WithTimeout(reqCtx, applyGitTimeout)
	defer cancel()

	if parent.WorkspaceStrategy == "" || parent.WorkspaceStrategy == storepkg.WorkspaceStrategyWorktree {
		var repoRoot string
		if proj, ok := s.store.GetProject(parent.ProjectID); ok {
			repoRoot = proj.Path
		}
		if err := verifyOwnedWorktree(parent.WorktreePath, repoRoot); err != nil {
			return childTaskDiffResult{}, errConflict("parent worktree failed verification, git not run: " + err.Error())
		}
	}
	dir := parent.WorktreePath
	// Config inspection first: no git read touches the agent-writable repo
	// until its config is known not to run programs.
	if keys, kerr := unsafeRepoConfigKeys(ctx, dir); kerr != nil {
		return childTaskDiffResult{}, errInternal("reading the parent repo config: " + kerr.Error())
	} else if len(keys) > 0 {
		return childTaskDiffResult{}, errConflict("parent repository config declares settings that can execute programs (" + strings.Join(keys, ", ") + "); remove them before previewing a child task")
	}

	// P1-4: no s.gitPanelMu here. The preview is read-only, and holding the
	// global panel mutex across up to applyGitTimeout of git would stall every
	// thread's apply/commit/merge behind a GET. What keeps the reads safe is
	// the command pins (handoffGitConfig, allowlisted applyGitEnv, --no-ext-diff
	// --no-textconv --no-show-signature) and the config check just above.

	if out, err := applyGit(ctx, dir, nil, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err != nil {
		return childTaskDiffResult{}, errConflict("commit " + short + " is not present in the repository: " + clipGitOutput(out))
	}
	mergeBase, rng, rerr := s.childApplyRange(ctx, dir, ct, parent.Branch, sha)
	if rerr != nil {
		return childTaskDiffResult{}, errConflict("cannot determine the child's commit range for " + short + ": " + rerr.Error())
	}

	res := childTaskDiffResult{
		TaskID: ct.ID, SourceSHA: sha, BaseSHA: mergeBase, AppliedSHA: ct.AppliedSHA,
		Commits: []childTaskDiffCommit{}, FilesChanged: []string{},
	}

	logOut, err := applyGitStdout(ctx, dir, "log", "--no-show-signature", "--reverse", "--no-color", "--format=%H%x1f%s", mergeBase+".."+sha)
	if err != nil {
		return childTaskDiffResult{}, errInternal("git log for " + short + " failed: " + err.Error())
	}
	for _, line := range strings.Split(string(logOut), "\n") {
		h, subj, ok := strings.Cut(line, "\x1f")
		h = strings.TrimSpace(h)
		if !ok || h == "" {
			continue
		}
		res.Commits = append(res.Commits, childTaskDiffCommit{SHA: h, ShortSHA: h[:min(7, len(h))], Subject: subj})
	}

	namesOut, err := applyGitStdout(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z", mergeBase+".."+sha)
	if err != nil {
		return childTaskDiffResult{}, errInternal("git diff --name-only for " + short + " failed: " + err.Error())
	}
	for _, f := range strings.Split(string(namesOut), "\x00") {
		if f != "" {
			res.FilesChanged = append(res.FilesChanged, f)
		}
	}

	// already_applied: every non-merge commit in the range has an equivalent
	// patch in HEAD's history (git cherry "-"), or there is nothing in the
	// range and nothing uncommitted left behind.
	if len(rng) == 0 {
		res.AlreadyApplied = len(ct.FilesChanged) == 0
	} else {
		chOut, chErr := applyGit(ctx, dir, nil, "cherry", "HEAD", sha, mergeBase)
		if chErr != nil {
			return childTaskDiffResult{}, errInternal("git cherry for " + short + " failed: " + clipGitOutput(chOut))
		}
		sawLine, anyPending := false, false
		for _, line := range strings.Split(chOut, "\n") {
			f := strings.Fields(line)
			if len(f) != 2 || (f[0] != "+" && f[0] != "-") {
				continue
			}
			sawLine = true
			if f[0] == "+" {
				anyPending = true
			}
		}
		res.AlreadyApplied = sawLine && !anyPending
	}
	if !res.AlreadyApplied && ct.AppliedSHA != "" && commitSHARE.MatchString(ct.AppliedSHA) &&
		applyGitOK(ctx, dir, "merge-base", "--is-ancestor", ct.AppliedSHA, "HEAD") {
		res.AlreadyApplied = true
	}

	// The patch: bounded read, then the process is stopped.
	dctx, dcancel := context.WithCancel(ctx)
	defer dcancel()
	cmd := applyGitCmd(dctx, dir, nil, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--patch", mergeBase+".."+sha)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return childTaskDiffResult{}, errInternal("git diff for " + short + " failed: " + err.Error())
	}
	if err := cmd.Start(); err != nil {
		return childTaskDiffResult{}, errInternal("git diff for " + short + " failed: " + err.Error())
	}
	buf := make([]byte, childTaskDiffMaxBytes+1)
	n, rerr2 := io.ReadFull(pipe, buf)
	truncated := false
	switch {
	case rerr2 == nil: // filled the buffer: more than the cap exists
		truncated = true
		dcancel()
	case errors.Is(rerr2, io.EOF) || errors.Is(rerr2, io.ErrUnexpectedEOF):
	default:
		dcancel()
		_ = cmd.Wait()
		return childTaskDiffResult{}, errInternal("reading git diff for " + short + ": " + rerr2.Error())
	}
	waitErr := cmd.Wait()
	if !truncated && waitErr != nil {
		return childTaskDiffResult{}, errInternal("git diff for " + short + " failed: " + waitErr.Error())
	}
	patch := buf[:n]
	if len(patch) > childTaskDiffMaxBytes {
		patch = patch[:childTaskDiffMaxBytes]
		truncated = true
	}
	if truncated {
		// Back off to a rune boundary so a multi-byte character is never cut.
		for len(patch) > 0 && !utf8.Valid(patch) && !utf8.RuneStart(patch[len(patch)-1]) {
			patch = patch[:len(patch)-1]
		}
		if len(patch) > 0 && !utf8.Valid(patch) {
			if r, size := utf8.DecodeLastRune(patch); r == utf8.RuneError && size <= 1 {
				patch = patch[:len(patch)-1]
			}
		}
	}
	res.Diff = string(patch)
	res.Truncated = truncated
	return res, nil
}

type applyAllSkipped struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

type applyAllFailure struct {
	TaskID string `json:"task_id"`
	Error  string `json:"error"`
	Code   string `json:"code"`
}

type applyAllResult struct {
	Applied []applyChildTaskResult `json:"applied"`
	Skipped []applyAllSkipped      `json:"skipped"`
	Failed  *applyAllFailure       `json:"failed,omitempty"`
}

// errorCode is mapAPIError's code vocabulary for an error embedded in a body.
func errorCode(err error) string {
	var invalid errInvalid
	var notFound errNotFound
	var conflict errConflict
	var forbidden errForbidden
	var unavailable errUnavailable
	var storeConflict storepkg.Conflict
	var storeNotFound storepkg.NotFound
	switch {
	case errors.As(err, &invalid):
		return "invalid"
	case errors.As(err, &forbidden):
		return "forbidden"
	case errors.As(err, &notFound) || errors.As(err, &storeNotFound):
		return "not_found"
	case errors.As(err, &conflict) || errors.As(err, &storeConflict):
		return "conflict"
	case errors.As(err, &unavailable):
		return "unavailable"
	}
	return "internal"
}

// applyAllTimeout bounds the whole apply-all wave (each task is additionally
// capped at applyGitTimeout). The wave holds the panel mutex and the thread's
// git-busy mark throughout, so it must not be able to hold them unboundedly.
const applyAllTimeout = 60 * time.Second

// handleApplyAllThreadTasks serves POST /api/v1/threads/{id}/tasks/apply-all:
// every done, unapplied child with a commit lands in creation order. The first
// refusal or conflict stops the wave (each apply aborts its own conflict, so
// the parent worktree is clean) and is reported alongside what already landed.
//
// The wave is atomic with respect to turns: s.gitPanelMu and the thread's
// git-busy mark are taken ONCE and held across every pick, so no turn or
// follow-up can start between task 1 and task 2.
func (s *Server) handleApplyAllThreadTasks(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	if th.ArchivedAt != nil {
		mapAPIError(w, errConflict("thread "+threadID+" is archived: no applying child tasks"))
		return
	}
	release, lockErr := s.acquireApplyLocks(threadID, "apply-all")
	if lockErr != nil {
		mapAPIError(w, lockErr)
		return
	}
	defer release()
	// Detached from the request (a disconnect must not strand a half-done
	// pick) but bounded as a whole.
	waveCtx, cancelWave := context.WithTimeout(context.WithoutCancel(r.Context()), applyAllTimeout)
	defer cancelWave()

	tasks, errs := s.store.ListChildTasksByParentSafe(threadID)
	for _, err := range errs {
		s.logf("persist.fault op=apply_all_list thread=%s: %v", threadID, err)
		s.event("persist.fault", eventRefs{threadID: threadID}, map[string]any{
			"op": "apply_all_list", "thread_id": threadID, "error": err.Error(),
		})
	}
	var eligible []storepkg.ChildTask
	for _, ct := range tasks {
		if ct.State == storepkg.ChildTaskDone && ct.CommitSHA != "" && ct.AppliedSHA == "" {
			eligible = append(eligible, ct)
		}
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].CreatedAt != eligible[j].CreatedAt {
			return eligible[i].CreatedAt < eligible[j].CreatedAt
		}
		return eligible[i].ID < eligible[j].ID
	})

	out := applyAllResult{Applied: []applyChildTaskResult{}, Skipped: []applyAllSkipped{}}
	for _, ct := range eligible {
		if err := r.Context().Err(); err != nil {
			// The client left mid-wave: stop between applies, loudly.
			s.event("task.apply_all_interrupted", eventRefs{projectID: ct.ProjectID, threadID: threadID},
				map[string]any{"next_task_id": ct.ID, "applied": len(out.Applied), "error": err.Error()})
			return
		}
		if err := waveCtx.Err(); err != nil {
			// The overall deadline passed between picks: stop here, loudly,
			// with what already landed.
			msg := "apply-all exceeded its " + applyAllTimeout.String() + " deadline before this task; re-run to continue"
			out.Failed = &applyAllFailure{TaskID: ct.ID, Error: msg, Code: "timeout"}
			s.event("task.apply_all_stopped", eventRefs{projectID: ct.ProjectID, threadID: threadID},
				map[string]any{"task_id": ct.ID, "applied": len(out.Applied), "skipped": len(out.Skipped), "error": msg})
			writeJSON(w, http.StatusConflict, out)
			return
		}
		res, err := s.applyChildTaskLocked(waveCtx, threadID, ct.ID)
		if err == nil {
			out.Applied = append(out.Applied, res)
			continue
		}
		if isAlreadyPresent(err) {
			out.Skipped = append(out.Skipped, applyAllSkipped{TaskID: ct.ID, Reason: err.Error()})
			continue
		}
		out.Failed = &applyAllFailure{TaskID: ct.ID, Error: err.Error(), Code: errorCode(err)}
		s.event("task.apply_all_stopped", eventRefs{projectID: ct.ProjectID, threadID: threadID},
			map[string]any{"task_id": ct.ID, "applied": len(out.Applied), "skipped": len(out.Skipped), "error": err.Error()})
		writeJSON(w, http.StatusConflict, out)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
