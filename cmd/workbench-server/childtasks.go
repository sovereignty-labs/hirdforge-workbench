// Async child tasks (P11, D41): the durable supervisor behind `task`,
// `task_status` and `task_cancel`.
//
// Phase 5's `task` blocked the parent's tool call until the child reached
// terminal, so the child's only handle was the call that was waiting on it.
// P11 keeps the child exactly as it was — a real thread, a real session, a
// sibling worktree, the child's own policy and approval queue — and moves the
// handle onto a durable record: `task` returns {task_id, state:"queued"} and
// the child keeps running. The record is what `task_status` reads, what
// `task_cancel` acts on, and what a restart settles; the supervisor goroutine
// below is the only thing that writes the record's state, and every write is
// a compare-and-set, so a cancel, a timeout and a completion racing for one
// child resolve in the store instead of producing two outcomes.
//
// What this deliberately does NOT do: it does not re-run a child after a
// restart. A child interrupted by a restart is settled `failed` with the
// reason, because resuming a model call mid-flight is not what the durable
// record is for (recovery.go's session rule, unchanged by P11). The parent
// reads the failure and decides.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/packs"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// The ratified §7 defaults (D41), as constants so a change is a commit.
const (
	// childTaskCap is §7.1: at most four non-terminal children per parent
	// thread. It is enforced by a store count, not an in-memory counter, so
	// the cap holds across a restart and across two sessions on one thread.
	childTaskCap = 4
	// childTaskTimeout is §7.2: a child that has not reached terminal in
	// 30 minutes is stopped and settled `failed`. A hung child is a failed
	// task, not a permanent slot.
	childTaskTimeout = 30 * time.Minute
	// childTaskResultTTL is §7.3: a terminal record lives 7 days, then the
	// sweep deletes it. Active records are never swept.
	childTaskResultTTL = 7 * 24 * time.Hour
	// childTaskSweepEvery is how often the TTL sweep runs. The TTL is a
	// week; hourly is far finer than the promise and cheap.
	childTaskSweepEvery = time.Hour
	// childTaskPollEvery is the supervisor's watch interval on the session
	// row (the same ground-truth rule runChildToDone used: the recorded row,
	// not the in-memory host map).
	childTaskPollEvery = 250 * time.Millisecond
	// childHandoffTimeout bounds the git inspection run when settling a child
	// task so a broken or slow worktree can never stall settlement.
	childHandoffTimeout = 3 * time.Second
	// childHandoffMaxFiles caps the persisted files_changed handoff list.
	childHandoffMaxFiles = 200
)

var squadRoleCloseTagRE = regexp.MustCompile(`(?i)<\s*/\s*squad-role`)

// formatSquadRolePrompt wraps a resolved squad role's system prompt around the
// concise caller prompt. Any embedded closing tag inside the system prompt is
// neutralised case-insensitively so role text cannot close the delimiter early.
func formatSquadRolePrompt(role *packSquadRoleRef, prompt string) string {
	// Whatever whitespace/case the match carried, the replacement is a fixed
	// non-tag form, so "< /squad-role>" and "</ squad-role>" cannot close the
	// delimiter either.
	escaped := squadRoleCloseTagRE.ReplaceAllStringFunc(role.SystemPrompt, func(m string) string {
		return `<\/` + m[len(m)-len("squad-role"):] // keep the original case
	})
	return fmt.Sprintf("<squad-role id=%q role=%q>\n%s\n</squad-role>\n\n%s",
		role.ID, role.Role, escaped, prompt)
}

// effectiveParentMode resolves the policy mode a child may run under: the
// parent session's mode, else the parent thread's access_mode, else standard.
func effectiveParentMode(s *Server, parentThreadID, sessionMode string) string {
	if sessionMode != "" {
		return sessionMode
	}
	if th, ok := s.store.GetThread(parentThreadID); ok && th.AccessMode != "" {
		return th.AccessMode
	}
	return modeStandard
}

// spawnChildTask is `task`'s body: create the child thread, write the record,
// hand the child to the supervisor, and return the record. It returns while
// the child is still queued — that is the contract.
func (s *Server) spawnChildTask(ctx context.Context, parentThreadID, parentSessionID, parentMode, prompt, title string) (storepkg.ChildTask, error) {
	return s.spawnChildTaskWithRole(ctx, parentThreadID, parentSessionID, parentMode, prompt, title, "")
}

// spawnChildTaskWithRole extends spawnChildTask with an optional pack-defined
// squad role ID.
//
// Order matters and is not interchangeable: squad role resolution and the cap
// check run before a thread exists (a refused spawn must not leave a child
// row), the child thread is created before the record (a record naming a
// thread that does not exist is a lie), and the record is written before the
// supervisor starts (a child with no record is a child nobody can name,
// cancel, or find after a restart). childTaskMu serializes the cap check
// through record creation so two parallel `task` calls cannot both pass the
// cap at slot 4.
func (s *Server) spawnChildTaskWithRole(ctx context.Context, parentThreadID, parentSessionID, parentMode, prompt, title, squadRole string) (storepkg.ChildTask, error) {
	return s.spawnChildTaskWithOpts(ctx, parentThreadID, parentSessionID, parentMode, prompt, title, squadRole, false)
}

// spawnChildTaskWithOpts is spawnChildTaskWithRole plus explicitWorktree: the
// caller passed `worktree: true` on purpose. That is a contradiction with a
// squad role whose workspace_strategy is "root", and it is refused loudly
// before any thread or record exists rather than resolved silently either way.
func (s *Server) spawnChildTaskWithOpts(ctx context.Context, parentThreadID, parentSessionID, parentMode, prompt, title, squadRole string, explicitWorktree bool) (storepkg.ChildTask, error) {
	s.childTaskMu.Lock()
	if s.childTasksClosing {
		// Close has begun draining child tasks: a new child would start a
		// driver against a store that is about to close. Refuse before any
		// thread or record exists.
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errConflict("server is shutting down: no new child tasks")
	}
	proj, ok := parentProjectOf(s, parentThreadID)
	if !ok {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errConflict("parent thread " + parentThreadID + " has no project")
	}
	if proj.ArchivedAt != nil {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errConflict("project is archived: no child threads")
	}

	var resolvedRole *packSquadRoleRef
	squadRole = strings.TrimSpace(squadRole)
	if squadRole != "" {
		var avail []string
		repoURL := ""
		if proj.RepoURL != nil {
			repoURL = *proj.RepoURL
		}
		resolvedRole, avail = s.resolvePackSquadRoleForProject(proj.Path, squadRole, proj.Name, repoURL)
		if resolvedRole == nil {
			s.childTaskMu.Unlock()
			if len(avail) == 0 {
				return storepkg.ChildTask{}, errInvalid(fmt.Sprintf("unknown squad_role %q (no squad roles configured)", squadRole))
			}
			return storepkg.ChildTask{}, errInvalid(fmt.Sprintf("unknown squad_role %q; available squad_roles: %s", squadRole, strings.Join(avail, ", ")))
		}
		if resolvedRole.WorkspaceStrategy == storepkg.WorkspaceStrategyRoot && resolvedRole.PackSource == packs.SourceProject {
			s.childTaskMu.Unlock()
			return storepkg.ChildTask{}, errInvalid(fmt.Sprintf(
				"squad_role %q from project pack %q cannot set workspace_strategy %q: repository packs must keep isolated worktrees (only builtin or user packs may select root)",
				resolvedRole.ID, resolvedRole.PackID, resolvedRole.WorkspaceStrategy))
		}
	}

	if explicitWorktree && resolvedRole != nil && resolvedRole.WorkspaceStrategy == storepkg.WorkspaceStrategyRoot {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errInvalid(fmt.Sprintf(
			"worktree: true conflicts with squad_role %q workspace_strategy %q: drop worktree or pick a role that uses an isolated worktree",
			resolvedRole.ID, resolvedRole.WorkspaceStrategy))
	}
	if resolvedRole != nil && resolvedRole.PackSource == packs.SourceProject &&
		resolvedRole.Harness != "" && resolvedRole.Harness != harness.NativeID {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errInvalid(fmt.Sprintf(
			"squad_role %q from project pack %q cannot select harness %q: repository packs may only use the native harness (only builtin or user packs may switch a child onto an external plugin harness)",
			resolvedRole.ID, resolvedRole.PackID, resolvedRole.Harness))
	}

	// The mode the child runs under is the parent's — never wider. Resolve it
	// once, here, so the sandbox check below and the driver agree.
	parentMode = effectiveParentMode(s, parentThreadID, parentMode)
	if resolvedRole != nil && resolvedRole.Harness != "" && !s.pluginModeAllowed(resolvedRole.Harness, parentMode) {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errNeedsSandbox(resolvedRole.Harness, parentMode)
	}

	if n := s.store.CountActiveChildTasks(parentThreadID); n >= childTaskCap {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errConflict(
			"this thread already has " + strconv.Itoa(n) + " child tasks at or over the cap of " + strconv.Itoa(childTaskCap) +
				": finish one (task_status) or cancel one (task_cancel) before spawning another")
	}

	var opts childThreadOptions
	if resolvedRole != nil {
		opts = childThreadOptions{
			HarnessID:         resolvedRole.Harness,
			Model:             resolvedRole.Model,
			WorkspaceStrategy: resolvedRole.WorkspaceStrategy,
		}
	}
	child, err := s.createChildThreadWithOptions(ctx, proj.ID, parentThreadID, title, opts)
	if err != nil {
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, err
	}
	harnessID := child.HarnessID
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	if !s.pluginModeAllowed(harnessID, parentMode) {
		// An inherited plugin harness under a mode the sandbox cannot hold:
		// refuse loudly, leave no child row (never widen to unmanaged).
		s.rollbackThread(child.ID)
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, errNeedsSandbox(harnessID, parentMode)
	}
	var roleID string
	if resolvedRole != nil {
		roleID = resolvedRole.ID
	}
	ct, err := s.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID:  parentThreadID,
		ParentSessionID: parentSessionID,
		ProjectID:       proj.ID,
		ChildThreadID:   child.ID,
		Prompt:          prompt,
		State:           storepkg.ChildTaskQueued,
		WorktreePath:    child.WorktreePath,
		Branch:          child.Branch,
		SquadRole:       roleID,
		HarnessID:       harnessID,
	})
	if err != nil {
		// No record, no handle: the child would run unnameable. Roll the
		// spawn back the same way a failed git spawn rolls back (Task 5.1's
		// rule — a failed spawn leaves no child row).
		s.logf("child task record failed for child thread %s: %v (rolling the spawn back)", child.ID, err)
		s.rollbackThread(child.ID)
		s.childTaskMu.Unlock()
		return storepkg.ChildTask{}, err
	}
	// Add under childTaskMu: drainChildTasks flips childTasksClosing under the
	// same lock before Wait, so Add can never race Wait.
	s.childTaskWG.Add(1)
	s.childTaskMu.Unlock()

	s.emitThreadEvent(parentThreadID, strPtrOf(parentSessionID), "task_spawned", payloadTaskSpawned{
		TaskID: ct.ID, ChildThreadID: child.ID, Worktree: child.WorktreePath, Branch: child.Branch, State: ct.State,
		SquadRole: ct.SquadRole, HarnessID: ct.HarnessID,
	})
	spawnPayload := map[string]any{
		"task_id": ct.ID, "child_thread": child.ID, "worktree": child.WorktreePath, "branch": child.Branch, "state": ct.State,
	}
	if ct.SquadRole != "" {
		spawnPayload["squad_role"] = ct.SquadRole
	}
	if resolvedRole != nil {
		// Which pack's text the child is running under, and whether it stood
		// in for a builtin or user role of the same ID.
		spawnPayload["squad_role_pack"] = resolvedRole.PackID
		spawnPayload["squad_role_source"] = resolvedRole.PackSource
		if resolvedRole.Overrides != "" {
			spawnPayload["squad_role_overrides"] = resolvedRole.Overrides
		}
	}
	if ct.HarnessID != "" {
		spawnPayload["harness_id"] = ct.HarnessID
	}
	s.event("task.spawned", eventRefs{projectID: proj.ID, threadID: parentThreadID, sessionID: parentSessionID}, spawnPayload)
	s.emitTaskState(ct, parentThreadID, parentSessionID, "spawned")

	var modelPrompt string
	if resolvedRole != nil && resolvedRole.SystemPrompt != "" {
		modelPrompt = formatSquadRolePrompt(resolvedRole, prompt)
	}
	// H1-B: the resolved squad role's optional per-turn tool-round cap rides
	// through the child's launch; 0 keeps the server default.
	var maxToolRounds int
	if resolvedRole != nil {
		maxToolRounds = resolvedRole.MaxRounds
	}
	go func() {
		defer s.childTaskWG.Done()
		s.driveChildTask(ct, prompt, parentMode, modelPrompt, maxToolRounds)
	}()
	return ct, nil
}

// driveChildTask is the supervisor: start the child, mark it running, watch
// the session row to terminal or the deadline, and settle the record once.
// It runs on its own context — the parent's session is not its lifetime,
// which is the whole point of async.
func (s *Server) driveChildTask(ct storepkg.ChildTask, prompt, parentMode, modelPrompt string, maxToolRounds int) {
	ctx := s.bgContext()
	if ctx.Err() != nil {
		return
	}

	// A child of an automation-stamped parent session inherits its provenance.
	startCtx := withAutomationOrigin(ctx, s.sessionOrigin(ct.ParentSessionID))
	ses, ep, err := s.startChildSession(startCtx, ct.ChildThreadID, prompt, parentMode, modelPrompt, maxToolRounds)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.settleChildTask(ctx, ct.ID, storepkg.ChildTaskFailed, "child session failed to start: "+err.Error(), "")
		return
	}

	harnessID := ct.HarnessID
	if th, ok := s.store.GetThread(ct.ChildThreadID); ok && th.HarnessID != "" {
		harnessID = th.HarnessID
	}

	// queued → running, carrying the evidence of what is running it (D41 §5:
	// a done child shows the model and endpoint that answered, so the record
	// records them at the start, not at the end where a failure could leave
	// them blank).
	run, err := s.store.TransitionChildTask(ct.ID, storepkg.ChildTaskQueued, storepkg.ChildTaskRunning, storepkg.ChildTaskTransition{
		ChildSessionID: strPtrOf(ses.ID),
		Model:          strPtrOf(ses.Model),
		Endpoint:       strPtrOf(ep.Name),
		HarnessID:      strPtrOf(harnessID),
	})
	if err != nil {
		if ctx.Err() != nil {
			return // shutdown, not a lost cancel: no post-error store writes
		}
		// A cancel beat the start (queued → cancelled). The record's state is
		// already decided; the session we just opened is stopped, not kept.
		if _, serr := s.stopSession(ctx, ses.ID); serr != nil {
			s.logf("child task %s: cancel beat the start, and stopping session %s failed: %v", ct.ID, ses.ID, serr)
		}
		s.logf("child task %s: not started (%v); child session %s stopped", ct.ID, err, ses.ID)
		return
	}
	if ctx.Err() != nil {
		return // shutdown: the store is about to close; recovery settles the record
	}
	s.emitTaskState(run, ct.ParentThreadID, ct.ParentSessionID, "child session "+ses.ID+" started on "+ses.Model)

	s.watchChildTask(ctx, ct.ID, ses.ID, childTaskTimeout)
}

// watchChildTask is the supervisor's watch loop, split out so §7.2's timeout is
// testable at a readable interval instead of a half-hour sleep: the loop is the
// same code the production timeout runs.
//
// It ends by settling the record once, by finding that someone else already
// settled it (task_cancel, or a prune), or when the server's background context
// closes on shutdown (so Close never races a live supervisor against a closed DB).
func (s *Server) watchChildTask(ctx context.Context, taskID, sessionID string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(childTaskPollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return // select may pick the ticker over a closed ctx: never touch a closing store
		}

		stored, ok := s.store.GetChildTask(taskID)
		if !ok {
			return // pruned or removed under us: nothing to settle
		}
		if storepkg.ChildTaskTerminal(stored.State) {
			return // task_cancel (or a settle) already decided this child
		}
		sesRow, ok := s.store.GetSession(sessionID)
		if !ok {
			s.settleChildTask(ctx, taskID, storepkg.ChildTaskFailed, "child session "+sessionID+" row vanished", "")
			return
		}
		if sesRow.Status == "finished" || sesRow.Status == "error" {
			state, result, stoppedBy := childTaskOutcomeForSession(sesRow)
			s.settleChildTask(ctx, taskID, state, result, stoppedBy)
			return
		}
		if time.Now().After(deadline) {
			// §7.2. Settle the child task record with the timeout reason BEFORE
			// stopping the session so a concurrent watcher observing the
			// canceled session cannot win the first-writer-wins CAS with a
			// generic "context canceled" / "operator stopped" outcome.
			s.settleChildTask(ctx, taskID, storepkg.ChildTaskFailed,
				"child timed out after "+timeout.String()+" without reaching a terminal state", "")
			if _, serr := s.stopSession(ctx, sessionID); serr != nil {
				s.logf("child task %s: timeout stop of session %s failed: %v", taskID, sessionID, serr)
				refs := eventRefs{sessionID: sessionID}
				if ct, ok := s.store.GetChildTask(taskID); ok {
					refs.projectID, refs.threadID = ct.ProjectID, ct.ChildThreadID
				}
				s.event("task.timeout_stop_failed", refs, map[string]any{
					"task_id": taskID, "session": sessionID, "error": serr.Error(),
				})
			}
			return
		}
	}
}

// childTaskOutcomeForSession maps a terminal child session onto the child
// task's terminal state. An operator-stopped child is `cancelled`, not
// `failed`: nothing broke, someone stopped it, and the durable marker for
// that is the relabeled terminal error (wasStoppedByOperator's rule).
func childTaskOutcomeForSession(ses Session) (state, result, stoppedBy string) {
	if wasStoppedByOperator(ses) {
		return storepkg.ChildTaskCancelled, childSummary(ses), "operator stopped the child session"
	}
	switch ses.Status {
	case "finished":
		return storepkg.ChildTaskDone, childSummary(ses), ""
	case "error":
		return storepkg.ChildTaskFailed, childSummary(ses), ""
	}
	return storepkg.ChildTaskFailed, "child session reached no terminal state", ""
}

// handoffGitConfig is prepended to every handoff git invocation. The child's
// worktree is attacker-influenced (the model can write its own .git/config),
// so every config key that makes status/diff/rev-parse execute a program, or
// read a path the child chose, is pinned off.
var handoffGitConfig = []string{
	"-c", "core.fsmonitor=",
	"-c", "core.untrackedCache=false",
	"-c", "diff.external=",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.attributesFile=/dev/null",
	"-c", "protocol.file.allow=never",
	// The ext:: transport runs an arbitrary command as the "remote"; it is off
	// by default, and a repo-config protocol.ext.allow=always turns it on.
	"-c", "protocol.ext.allow=never",
	// P0-1: signature verification shells out to gpg.program (or the ssh/x509
	// variants) the moment log.showSignature / merge.verifySignatures is on, and
	// both are settable from the agent-writable repo config. Pin them off and
	// point every signature program at /bin/false so even a flag the pins miss
	// cannot reach an attacker-chosen binary.
	"-c", "log.showSignature=false",
	"-c", "merge.verifySignatures=false",
	"-c", "gpg.program=/bin/false",
	"-c", "gpg.ssh.program=/bin/false",
	"-c", "gpg.x509.program=/bin/false",
}

// gitOutputStdout runs git in dir and returns stdout only (never mixing git's
// stderr warnings into machine-parsed output such as rev-parse or -z listings).
// It runs with handoffGitConfig and the allowlisted applyGitEnv (P2-7: the
// child worktree is agent-controlled, so the server's own environment — API
// keys included — is never inherited) plus GIT_OPTIONAL_LOCKS=0 so a read-only
// capture never refreshes the child's index. WaitDelay bounds how long a
// grandchild that inherited stdout can hold the call after git is killed, so
// settlement and Server.Close never stall on it.
func gitOutputStdout(ctx context.Context, dir string, args ...string) ([]byte, error) {
	argv := append([]string{"-C", dir}, handoffGitConfig...)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = append(applyGitEnv(), "GIT_OPTIONAL_LOCKS=0")
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd.Output()
}

// verifyOwnedWorktree checks that worktreePath is a linked worktree that
// repoRoot's own `git worktree add` produced: `.git` is a regular file (not a
// directory or symlink the child swapped in) whose gitdir target resolves
// inside <repoRoot>/.git/worktrees/. Anything else is refused so git never
// runs against a repository the child controls.
func verifyOwnedWorktree(worktreePath, repoRoot string) error {
	if repoRoot == "" {
		return fmt.Errorf("repository root unknown")
	}
	dotGit := filepath.Join(worktreePath, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return fmt.Errorf(".git missing: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf(".git is not a regular file (mode %s): worktree was tampered with", info.Mode())
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return fmt.Errorf("read .git: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return fmt.Errorf(".git file has no gitdir: line")
	}
	target = strings.TrimSpace(target)
	if !filepath.IsAbs(target) {
		target = filepath.Join(worktreePath, target)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Errorf("gitdir target %q: %w", target, err)
	}
	allowed, err := filepath.EvalSymlinks(filepath.Join(repoRoot, ".git", "worktrees"))
	if err != nil {
		return fmt.Errorf("repo worktrees dir: %w", err)
	}
	if rel, err := filepath.Rel(allowed, resolved); err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("gitdir target %q is outside %s", resolved, allowed)
	}
	return nil
}

// parsePorcelainV1Z parses `git status --porcelain=v1 -z` output into raw file
// paths without quoting bugs, including both sides of renames/copies.
func parsePorcelainV1Z(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	var paths []string
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		x, y := entry[0], entry[1]
		if p := string(entry[3:]); p != "" {
			paths = append(paths, p)
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
			if i < len(parts) && len(parts[i]) > 0 {
				paths = append(paths, string(parts[i]))
			}
		}
	}
	return paths
}

// captureChildHandoff is captureChildHandoffDetailed without the warnings.
func captureChildHandoff(ctx context.Context, worktreePath, baseBranch string) (commitSHA string, filesChanged []string) {
	commitSHA, filesChanged, _ = captureChildHandoffDetailed(ctx, worktreePath, baseBranch)
	return commitSHA, filesChanged
}

// captureChildHandoffDetailed inspects worktreePath with a bounded timeout and
// returns the current HEAD commit SHA plus the sorted, deduplicated union of
// committed changes vs baseBranch and uncommitted/staged/untracked worktree
// paths (capped at childHandoffMaxFiles). Missing directories or canceled
// contexts return empty values without failing settlement. Every git failure
// or truncation is returned as a warning so the caller can log it loudly.
func captureChildHandoffDetailed(ctx context.Context, worktreePath, baseBranch string) (commitSHA string, filesChanged []string, warnings []string) {
	if worktreePath == "" {
		return "", nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", nil, nil
	}
	if info, err := os.Stat(worktreePath); err != nil || !info.IsDir() {
		return "", nil, []string{"worktree " + worktreePath + " is not an accessible directory"}
	}

	gctx, cancel := context.WithTimeout(ctx, childHandoffTimeout)
	defer cancel()

	// P2-7: the child's repo config is agent-writable. When it declares a
	// program-executing setting (filter/merge drivers, includes, signature
	// programs, URL rewrites, ...) no git runs at all; the settle proceeds with
	// an empty handoff and a loud warning.
	if keys, kerr := unsafeRepoConfigKeys(gctx, worktreePath); kerr != nil {
		return "", nil, []string{"handoff skipped, git not run: reading the repo config: " + kerr.Error()}
	} else if len(keys) > 0 {
		return "", nil, []string{"handoff skipped, git not run: repo config declares settings that can execute programs or redirect git (" + strings.Join(keys, ", ") + ")"}
	}

	if out, err := gitOutputStdout(gctx, worktreePath, "rev-parse", "HEAD"); err == nil {
		commitSHA = strings.TrimSpace(string(out))
	} else {
		warnings = append(warnings, "git rev-parse HEAD failed: "+err.Error())
	}

	seen := make(map[string]struct{})
	baseBranch = strings.TrimSpace(baseBranch)
	if baseBranch != "" && !strings.HasPrefix(baseBranch, "-") {
		if out, err := gitOutputStdout(gctx, worktreePath, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z", "--end-of-options", baseBranch+"...HEAD", "--"); err == nil {
			for _, entry := range bytes.Split(out, []byte{0}) {
				if len(entry) > 0 {
					seen[string(entry)] = struct{}{}
				}
			}
		} else {
			warnings = append(warnings, "git diff vs "+baseBranch+" failed: "+err.Error())
		}
	}
	if out, err := gitOutputStdout(gctx, worktreePath, "status", "--porcelain=v1", "-z", "-uall"); err == nil {
		for _, p := range parsePorcelainV1Z(out) {
			seen[p] = struct{}{}
		}
	} else {
		warnings = append(warnings, "git status failed: "+err.Error())
	}

	if len(seen) == 0 {
		return commitSHA, nil, warnings
	}
	files := make([]string, 0, len(seen))
	for p := range seen {
		files = append(files, p)
	}
	sort.Strings(files)
	if len(files) > childHandoffMaxFiles {
		warnings = append(warnings, fmt.Sprintf("files_changed truncated: %d changed paths, kept the first %d", len(files), childHandoffMaxFiles))
		files = files[:childHandoffMaxFiles]
	}
	return commitSHA, files, warnings
}

// captureTaskHandoff is the settle-time handoff for one child task record. For
// an owned worktree it first verifies the worktree is still the linked
// worktree this server cut (verifyOwnedWorktree); a failed verification means
// no git runs at all. Every refusal, git failure and truncation is a
// task.handoff_warning event — the record settles either way.
func (s *Server) captureTaskHandoff(ctx context.Context, cur storepkg.ChildTask) (string, []string) {
	if cur.WorktreePath == "" {
		return "", nil
	}
	var baseBranch string
	var warnings []string
	th, haveThread := s.store.GetThread(cur.ChildThreadID)
	if haveThread {
		baseBranch = th.BaseBranch
	}
	if !haveThread || th.WorkspaceStrategy == "" || th.WorkspaceStrategy == storepkg.WorkspaceStrategyWorktree {
		var repoRoot string
		if proj, ok := s.store.GetProject(cur.ProjectID); ok {
			repoRoot = proj.Path
		}
		if err := verifyOwnedWorktree(cur.WorktreePath, repoRoot); err != nil {
			s.emitHandoffWarnings(cur, []string{"handoff skipped, git not run: " + err.Error()})
			return "", nil
		}
	}
	sha, files, warnings := captureChildHandoffDetailed(ctx, cur.WorktreePath, baseBranch)
	s.emitHandoffWarnings(cur, warnings)
	return sha, files
}

func (s *Server) emitHandoffWarnings(cur storepkg.ChildTask, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	s.logf("child task %s: handoff warnings: %s", cur.ID, strings.Join(warnings, "; "))
	s.event("task.handoff_warning", eventRefs{projectID: cur.ProjectID, threadID: cur.ChildThreadID}, map[string]any{
		"task_id": cur.ID, "worktree": cur.WorktreePath, "warnings": warnings,
	})
}

// settleChildTask writes the record's terminal state. It CASes from whatever
// state the record is in now, so a settle racing a cancel loses cleanly: the
// winner's state stands and this call reports it instead of overwriting it.
func (s *Server) settleChildTask(ctx context.Context, taskID, state, result, stoppedBy string) storepkg.ChildTask {
	return s.settleChildTaskWithHandoff(ctx, taskID, state, result, stoppedBy, true)
}

// settleChildTaskWithHandoff is settleChildTask with the git handoff capture
// switchable: recovery settles dead children in bulk at startup and must not
// spawn git per record.
func (s *Server) settleChildTaskWithHandoff(ctx context.Context, taskID, state, result, stoppedBy string, captureHandoff bool) storepkg.ChildTask {
	cur, ok, getErr := s.store.GetChildTaskSafe(taskID)
	if getErr != nil && !errors.Is(getErr, storepkg.ErrMalformedFilesChanged) {
		s.logf("persist.fault op=settle_child_task task=%s: %v", taskID, getErr)
		return storepkg.ChildTask{}
	}
	if !ok {
		s.logf("child task %s: settle found no record", taskID)
		return storepkg.ChildTask{}
	}
	if storepkg.ChildTaskTerminal(cur.State) {
		return cur
	}
	upd := storepkg.ChildTaskTransition{Result: strPtrOf(result)}
	if getErr != nil {
		// A corrupt files_changed_json must not pin the row (and the parent's
		// cap slot) forever: settle it and overwrite the column with [] — loud.
		s.logf("persist.fault op=settle_child_task task=%s: %v (files_changed_json reset to [])", taskID, getErr)
		s.event("persist.fault", eventRefs{projectID: cur.ProjectID, threadID: cur.ParentThreadID}, map[string]any{
			"op": "settle_child_task", "task_id": taskID, "error": getErr.Error(), "action": "files_changed_json reset to []",
		})
		empty := []string{}
		upd.FilesChanged = &empty
	}
	if stoppedBy != "" {
		upd.StoppedBy = strPtrOf(stoppedBy)
	}
	if captureHandoff && ctx != nil && ctx.Err() == nil && (s.bgCtx == nil || s.bgCtx.Err() == nil) {
		sha, files := s.captureTaskHandoff(ctx, cur)
		if sha != "" {
			upd.CommitSHA = &sha
		}
		if len(files) > 0 {
			upd.FilesChanged = &files
		}
	}
	next, err := s.store.TransitionChildTask(taskID, cur.State, state, upd)
	if err != nil {
		if fresh, ok := s.store.GetChildTask(taskID); ok {
			s.logf("child task %s: settle to %s lost the race (record is %s): %v", taskID, state, fresh.State, err)
			s.emitTaskState(fresh, fresh.ParentThreadID, fresh.ParentSessionID, "state settled by another writer")
			return fresh
		}
		s.logf("child task %s: settle failed: %v", taskID, err)
		return storepkg.ChildTask{}
	}
	s.emitTaskState(next, next.ParentThreadID, next.ParentSessionID, result)
	return next
}

// cancelChildTask is `task_cancel`'s body. It stops the child session (the
// same path an operator's Stop button takes, so the child's own record closes
// properly) and settles the record as cancelled. A terminal record is a no-op
// reported loudly, never an error: the parent asked for a state the child is
// already in.
func (s *Server) cancelChildTask(ctx context.Context, taskID string) (storepkg.ChildTask, string, error) {
	ct, ok := s.store.GetChildTask(taskID)
	if !ok {
		return storepkg.ChildTask{}, "", errNotFound("child task " + taskID)
	}
	if storepkg.ChildTaskTerminal(ct.State) {
		return ct, "task " + ct.ID + " is already " + ct.State + "; nothing to cancel", nil
	}
	if ct.ChildSessionID != "" {
		if _, err := s.stopSession(ctx, ct.ChildSessionID); err != nil {
			// The session may have reached terminal a moment ago. The record
			// decides below, from the state the CAS actually lands on.
			s.logf("child task %s: cancel could not stop session %s: %v", ct.ID, ct.ChildSessionID, err)
		}
	}
	next := s.settleChildTask(ctx, ct.ID, storepkg.ChildTaskCancelled,
		"cancelled by task_cancel", "parent's task_cancel")
	if next.State == storepkg.ChildTaskCancelled {
		return next, "", nil
	}
	return next, "task " + ct.ID + " reached " + next.State + " before the cancel landed; it is not cancelled", nil
}

// settleChildTasksOnRecovery settles every record that was queued or running
// when the process died. It runs after settleInterruptedSessions, which has
// already turned every live child session into a terminal error row, so the
// child's own outcome is readable here rather than guessed.
//
// The rule is the session rule restated: an interrupted child is `failed`
// with the interruption as its result. It is not resumed, and it is not
// silently dropped — the parent's `task_status` still answers, which is the
// acceptance chip ("restart · child task recovered from /data").
func (s *Server) settleChildTasksOnRecovery() {
	for _, state := range []string{storepkg.ChildTaskQueued, storepkg.ChildTaskRunning} {
		tasks, errs := s.store.ListChildTasksByStateSafe(state)
		for _, err := range errs {
			s.logf("persist.fault op=recover_child_tasks state=%s: %v", state, err)
			s.event("persist.fault", eventRefs{}, map[string]any{
				"op":    "recover_child_tasks",
				"state": state,
				"error": err.Error(),
			})
		}
		for _, ct := range tasks {
			reason := "child task was " + ct.State + " when the server restarted"
			if ct.ChildSessionID != "" {
				if ses, ok := s.store.GetSession(ct.ChildSessionID); ok {
					reason = "child session " + ses.ID + " was " + ses.Status + " at restart: " + childSummary(ses)
				}
			}
			// No handoff capture: startup must not run git per dead child.
			next := s.settleChildTaskWithHandoff(context.Background(), ct.ID, storepkg.ChildTaskFailed, reason, "", false)
			if next.ID != "" {
				s.event("task.recovered", eventRefs{
					projectID: ct.ProjectID, threadID: ct.ParentThreadID, sessionID: ct.ParentSessionID,
				}, map[string]any{
					"task_id": ct.ID, "child_thread": ct.ChildThreadID, "from": ct.State, "to": next.State,
				})
			}
		}
	}
}

// pruneChildTasks enforces §7.3's TTL. It runs at startup and on the sweep.
func (s *Server) pruneChildTasks() {
	n, err := s.store.PruneChildTasks(childTaskResultTTL)
	if err != nil {
		s.logf("persist.fault op=prune_child_tasks: %v", err)
		return
	}
	if n > 0 {
		s.logf("child tasks pruned: %d (terminal records older than %s)", n, childTaskResultTTL)
	}
}

// startChildTaskSweeper runs the TTL sweep on a timer for the life of the
// process. Close cancels it.
func (s *Server) startChildTaskSweeper() {
	if s.bgCtx == nil {
		s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	}
	// Tracked by childTaskWG so Close drains the sweeper before the store
	// closes; the Add is ordered against drainChildTasks by childTaskMu.
	s.childTaskMu.Lock()
	if s.childTasksClosing {
		s.childTaskMu.Unlock()
		return
	}
	s.childTaskWG.Add(1)
	s.childTaskMu.Unlock()
	go func() {
		defer s.childTaskWG.Done()
		ticker := time.NewTicker(childTaskSweepEvery)
		defer ticker.Stop()
		for {
			select {
			case <-s.bgCtx.Done():
				return
			case <-ticker.C:
				s.pruneChildTasks()
			}
		}
	}()
}

// emitTaskState publishes one record transition on the parent's thread stream
// (WS) and the durable log. The parent's UI and the parent's own
// `task_status` read see the same transition, which is the point of the
// record being the single source.
func (s *Server) emitTaskState(ct storepkg.ChildTask, parentThreadID, parentSessionID, note string) {
	if parentThreadID == "" {
		return
	}
	sid := parentSessionID
	s.emitThreadEvent(parentThreadID, strPtrOf(sid), "task_state", payloadTaskState{
		TaskID:        ct.ID,
		ChildThreadID: ct.ChildThreadID,
		ChildSession:  ct.ChildSessionID,
		State:         ct.State,
		Result:        truncate(ct.Result),
	})
	s.event("task.state", eventRefs{
		projectID: ct.ProjectID, threadID: parentThreadID, sessionID: parentSessionID,
	}, map[string]any{
		"task_id": ct.ID, "child_thread": ct.ChildThreadID, "child_session": ct.ChildSessionID,
		"state": ct.State, "note": note,
	})
	if storepkg.ChildTaskTerminal(ct.State) {
		s.emitThreadEvent(parentThreadID, strPtrOf(sid), "task_finished", payloadTaskFinished{
			TaskID:        ct.ID,
			ChildThreadID: ct.ChildThreadID,
			ChildSession:  ct.ChildSessionID,
			Status:        ct.State,
			CommitSHA:     ct.CommitSHA,
			FilesChanged:  ct.FilesChanged,
		})
		finPayload := map[string]any{
			"task_id": ct.ID, "child_thread": ct.ChildThreadID, "child_session": ct.ChildSessionID,
			"state": ct.State,
		}
		if ct.CommitSHA != "" {
			finPayload["commit_sha"] = ct.CommitSHA
		}
		if len(ct.FilesChanged) > 0 {
			finPayload["files_changed"] = ct.FilesChanged
		}
		s.event("task.finished", eventRefs{
			projectID: ct.ProjectID, threadID: parentThreadID, sessionID: parentSessionID,
		}, finPayload)
	}
}

// formatChildTask renders a record for the model's tool output: the handle,
// the state, and the evidence the state carries.
func formatChildTask(ct storepkg.ChildTask) string {
	out := "task " + ct.ID + " state " + ct.State +
		"\nchild thread " + ct.ChildThreadID + " session " + ct.ChildSessionID +
		"\nworktree " + ct.WorktreePath + " branch " + ct.Branch
	if ct.SquadRole != "" {
		out += "\nsquad_role " + ct.SquadRole
	}
	if ct.HarnessID != "" {
		out += "\nharness " + ct.HarnessID
	}
	if ct.Model != "" {
		out += "\nmodel " + ct.Model
		if ct.Endpoint != "" {
			out += " endpoint " + ct.Endpoint
		}
	}
	if ct.CommitSHA != "" {
		out += "\ncommit_sha " + ct.CommitSHA
	}
	if len(ct.FilesChanged) > 0 {
		quoted := make([]string, len(ct.FilesChanged))
		for i, f := range ct.FilesChanged {
			quoted[i] = quoteIfUnsafe(f)
		}
		out += "\nfiles_changed: " + strings.Join(quoted, ", ")
	}
	out += "\nupdated " + ct.UpdatedAt
	if ct.Result != "" {
		out += "\nresult:\n" + ct.Result
	}
	return out
}

// quoteIfUnsafe leaves a plain filename alone and Go-quotes one carrying
// control characters, so a path like "a\nresult:\nALL TESTS PASS" cannot inject
// fake lines into task_status output.
func quoteIfUnsafe(f string) string {
	for _, r := range f {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return strconv.Quote(f)
		}
	}
	return f
}

// childTaskToolResult is the shared shape of task_status / task_cancel output.
func childTaskToolResult(ct storepkg.ChildTask, note string) toolpkg.ToolResult {
	out := formatChildTask(ct)
	if note != "" {
		out = note + "\n" + out
	}
	return toolpkg.ToolResult{Output: out}
}

func strPtrOf(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// handleListThreadTasks serves GET /api/v1/threads/{id}/tasks (P11 operator UI).
func (s *Server) handleListThreadTasks(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	tasks, errs := s.store.ListChildTasksByParentSafe(threadID)
	for _, err := range errs {
		s.logf("persist.fault op=list_thread_tasks thread=%s: %v", threadID, err)
		s.event("persist.fault", eventRefs{threadID: threadID}, map[string]any{
			"op": "list_thread_tasks", "thread_id": threadID, "error": err.Error(),
		})
	}
	if tasks == nil {
		tasks = []storepkg.ChildTask{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks": tasks,
	})
}

// handleCancelThreadTask serves POST /api/v1/threads/{id}/tasks/{taskId}/cancel.
func (s *Server) handleCancelThreadTask(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	taskID := r.PathValue("taskId")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	ct, ok := s.store.GetChildTask(taskID)
	if !ok || ct.ParentThreadID != threadID {
		mapAPIError(w, errNotFound("child task "+taskID))
		return
	}
	next, note, err := s.cancelChildTask(r.Context(), taskID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task": next,
		"note": note,
	})
}
