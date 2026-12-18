package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// --- thread create (Task 2.3; approved design A) ---------------------------

type createThreadRequest struct {
	Title         string `json:"title"`
	ModelOverride string `json:"model_override"`
	// EndpointID pins the thread to a specific inference endpoint (e.g., when
	// selecting a model from a secondary endpoint during project onboarding).
	EndpointID string `json:"endpoint_id,omitempty"`
	// HarnessID picks the loop the thread runs on (D40); "" is native.
	HarnessID string `json:"harness_id"`
	// WorkspaceStrategy selects isolated worktree (default), existing worktree, or project root (P17, D47).
	WorkspaceStrategy *WorkspaceStrategy `json:"workspace_strategy,omitempty"`
	// Kind sets the thread kind (Backend PR A): ONLY "project" (the default;
	// empty is accepted) or "scheduled". Any other value — including
	// "chat"/"design"/"tomte" — is refused so callers can never spoof a
	// kind into Tomte or chat territory.
	Kind string `json:"kind,omitempty"`
}

// createThread implements the approved worktree lifecycle:
//   - the project must exist and not be archived (409),
//   - a non-git project (opened read-only) creates the thread WITHOUT a
//     worktree (branch/base/worktree empty); it is session START that is
//     the loud 409 (approved design A),
//   - the repo root is the project path for local projects or the clone
//     (cloned on first thread, reused after) for SCM projects (Phase 4,
//     Task 4.4 — ensureRepoRoot),
//   - the worktree is created AT THREAD CREATE (spec §3.2: thread = one
//     session = one worktree): `git worktree add <wt> -b wb/<pID>/<tID>
//     <base>` off the repo root's current HEAD (recorded as base_branch);
//     on a branch-name collision (a previous server run created it — ids
//     are process-scoped) the existing branch is reused,
//   - any git failure is a loud 500 carrying git's text and leaves no
//     thread record (the partially-created record is rolled back).
func (s *Server) createThread(ctx context.Context, projectID string, req createThreadRequest) (Thread, error) {
	if projectID == storepkg.ChatScratchProjectID {
		return Thread{}, errForbidden("use POST /api/v1/chats to create chat threads")
	}
	// Backend PR A: only "project" (or unset) and "scheduled" may be requested
	// at create time — chat/design/tomte threads are created by their own
	// surfaces, never through this door.
	reqKind := strings.TrimSpace(req.Kind)
	if reqKind != "" && reqKind != storepkg.ThreadKindProject && reqKind != storepkg.ThreadKindScheduled {
		return Thread{}, errInvalid(fmt.Sprintf("kind %q is not allowed: only %q or %q", reqKind, storepkg.ThreadKindProject, storepkg.ThreadKindScheduled))
	}
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		return Thread{}, errNotFound("project " + projectID)
	}
	if proj.ArchivedAt != nil {
		return Thread{}, errConflict("project " + projectID + " is archived: new threads need a live project")
	}
	repoRoot, err := s.ensureRepoRoot(ctx, proj)
	if err != nil {
		return Thread{}, err
	}

	var override *string
	if req.ModelOverride != "" {
		// The thread has no endpoint yet (it is being created): for native
		// threads, the env model list is the filter when set. External harness
		// models (Antigravity, Claude Code, OpenCode) are checked against the
		// harness catalog at turn time.
		requestedHarness := strings.TrimSpace(req.HarnessID)
		isNative := requestedHarness == "" || requestedHarness == harness.NativeID
		if isNative && len(s.cfg.Models) > 0 && !s.modelAllowed(req.ModelOverride, nil) {
			return Thread{}, errInvalid(fmt.Sprintf("model %q is not in the configured model list: %s", req.ModelOverride, strings.Join(s.cfg.Models, ", ")))
		}
		override = &req.ModelOverride
	}

	defaultTitle := req.Title == ""
	if defaultTitle {
		req.Title = "thread" // placeholder; finalized to "thread <id>" below
	}

	th := Thread{ProjectID: proj.ID, Title: req.Title, ModelOverride: override}
	if reqKind != "" {
		th.Kind = reqKind
	}
	harnessID := strings.TrimSpace(req.HarnessID)
	endpointID := strings.TrimSpace(req.EndpointID)
	if harnessID == "" && strings.TrimSpace(req.ModelOverride) == "" && endpointID == "" {
		// Smart first-run default (Wave 3.5): a bare project thread with no
		// harness, model, or endpoint on a server with zero configured inference
		// endpoints and no default inference URL prefers the first ready
		// provider-backed CLI harness. Any explicit model or endpoint keeps
		// native so the request is never silently re-homed to a harness that
		// does not offer it.
		if smart, ok := s.smartDefaultHarness(); ok {
			harnessID = smart
		}
	}
	if err := s.applyHarnessChoice(&th, harnessID); err != nil {
		return Thread{}, err
	}
	if endpointID != "" {
		ep, ok := s.store.GetEndpoint(endpointID)
		if !ok {
			return Thread{}, errInvalid("unknown endpoint " + endpointID + ": " + s.knownEndpoints())
		}
		if ep.ArchivedAt != nil {
			return Thread{}, errConflict("endpoint " + ep.ID + " is archived: pick another endpoint")
		}
		th.EndpointID = &endpointID
	}
	created, err := s.store.CreateThread(th)
	if err != nil {
		return Thread{}, err
	}
	created, err = s.applyThreadWorkspace(ctx, proj, repoRoot, created, req.WorkspaceStrategy, defaultTitle)
	if err != nil {
		return Thread{}, err
	}
	_ = s.syncThreadCompanions(ctx, created)
	return created, nil
}

// childThreadOptions carries optional squad-role overrides applied when
// creating a child thread. Zero values inherit the parent thread's settings
// and cut an isolated sibling worktree (the default P11 / D41 behavior).
type childThreadOptions struct {
	HarnessID         string
	Model             string
	WorkspaceStrategy string // "" -> default cutThreadWorktree; "worktree" or "root" -> applyThreadWorkspace
}

// createChildThread spawns a child thread for the task tool (Phase 5, Task
// 5.1): the identical worktree path as a top-level thread (sibling
// worktree wb/<pID>/<child-tID> off the same repo root), plus the link
// (ParentThreadID, stop-and-ask #1). A git failure rolls the thread back —
// a failed spawn leaves no child row, same as createThread.
func (s *Server) createChildThread(ctx context.Context, projectID, parentThreadID, title string) (Thread, error) {
	return s.createChildThreadWithOptions(ctx, projectID, parentThreadID, title, childThreadOptions{})
}

func (s *Server) createChildThreadWithOptions(ctx context.Context, projectID, parentThreadID, title string, opts childThreadOptions) (Thread, error) {
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		return Thread{}, errNotFound("project " + projectID)
	}
	if proj.ArchivedAt != nil {
		return Thread{}, errConflict("project " + projectID + " is archived: new threads need a live project")
	}
	// The parent must be a live thread: spawning from an archived (or
	// missing) parent is a 404/409, never a dangling link.
	parent, ok := s.store.GetThread(parentThreadID)
	if !ok {
		return Thread{}, errNotFound("parent thread " + parentThreadID)
	}
	if parent.ArchivedAt != nil {
		return Thread{}, errConflict("parent thread " + parentThreadID + " is archived: no child threads")
	}
	// Inherit the parent's policy mode and model/endpoint selectors (P11 §5,
	// D41) so a child runs under the same tier posture and model selection as
	// its parent instead of silently resetting to standard/default.
	currentHarness := parent.HarnessID
	if currentHarness == "" {
		currentHarness = harness.NativeID
	}
	parentMode := parent.AccessMode
	if parentMode == "" {
		parentMode = modeStandard
	}
	th := Thread{
		ProjectID:      proj.ID,
		Title:          title,
		ParentThreadID: &parentThreadID,
		AccessMode:     parent.AccessMode,
		EndpointID:     parent.EndpointID,
		ModelOverride:  parent.ModelOverride,
		Effort:         parent.Effort,
		HarnessID:      currentHarness,
	}

	requestedHarness := strings.TrimSpace(opts.HarnessID)
	requestedModel := strings.TrimSpace(opts.Model)
	if requestedHarness != "" && requestedHarness != th.HarnessID {
		if err := s.applyHarnessChoice(&th, requestedHarness); err != nil {
			return Thread{}, err
		}
		// applyHarnessChoice starts a top-level plugin thread at unmanaged;
		// a delegated child must never be wider than its parent. Restore the
		// parent's mode so pluginModeAllowed below refuses LOUDLY when the
		// sandbox cannot hold it, instead of silently escalating.
		th.AccessMode = parentMode
		if accessModeRank(th.AccessMode) > accessModeRank(parentMode) {
			return Thread{}, errInvalid("child access_mode " + th.AccessMode + " exceeds parent access_mode " + parentMode)
		}
		// Never carry a parent model override across a harness switch unless
		// the role explicitly names a model for the target harness.
		if requestedModel == "" {
			th.ModelOverride = nil
		}
	}
	if requestedModel != "" {
		m := requestedModel
		th.ModelOverride = &m
	}
	if !s.pluginModeAllowed(th.HarnessID, th.AccessMode) {
		return Thread{}, errNeedsSandbox(th.HarnessID, th.AccessMode)
	}
	if requestedModel != "" && (th.HarnessID == "" || th.HarnessID == harness.NativeID) && len(s.cfg.Models) > 0 && !s.modelAllowed(requestedModel, nil) {
		return Thread{}, errInvalid(fmt.Sprintf("model %q is not in the configured model list: %s", requestedModel, strings.Join(s.cfg.Models, ", ")))
	}
	// Wave 3.6 (P1-4 review): external CLI harnesses (codex-cli, gemini-cli)
	// do NOT implement the model catalog — they accept any non-empty model
	// string and pass it to the CLI verbatim. The guard above already skips
	// them (only native/empty is validated), so gpt-6.3-astra /
	// gemini-2.5-pro are never 400'd against the native LiteLLM list.

	wsType := strings.TrimSpace(opts.WorkspaceStrategy)
	if wsType != "" && wsType != storepkg.WorkspaceStrategyWorktree && wsType != storepkg.WorkspaceStrategyRoot {
		return Thread{}, errInvalid(fmt.Sprintf("unsupported squad role workspace_strategy %q (expected %q or %q)", wsType, storepkg.WorkspaceStrategyWorktree, storepkg.WorkspaceStrategyRoot))
	}

	repoRoot, err := s.ensureRepoRoot(ctx, proj)
	if err != nil {
		return Thread{}, err
	}
	created, err := s.store.CreateThread(th)
	if err != nil {
		return Thread{}, err
	}
	if wsType != "" {
		created, err = s.applyThreadWorkspace(ctx, proj, repoRoot, created, &WorkspaceStrategy{Type: wsType}, false)
	} else {
		created, err = s.cutThreadWorktree(ctx, proj, repoRoot, created, false)
	}
	if err != nil {
		return Thread{}, err
	}
	s.event("thread.child_created", eventRefs{projectID: proj.ID, threadID: created.ID},
		map[string]any{"parent_thread": parentThreadID, "branch": created.Branch, "worktree": created.WorktreePath})
	return created, nil
}

// cutThreadWorktree cuts the sibling worktree for a created thread record
// (shared by top-level and child creates): branch wb/<pID>/<tID> off the
// repo root's HEAD, persisted on the thread. Any git failure rolls the
// thread back (a failed create leaves no record).
func (s *Server) cutThreadWorktree(ctx context.Context, proj Project, repoRoot string, created Thread, defaultTitle bool) (Thread, error) {
	// Non-git (declined) project: the thread exists without a worktree;
	// session start is the loud 409. (SCM projects are always git-backed,
	// so this leg is local-only by construction.)
	if !proj.IsGitRepo {
		if defaultTitle {
			created.Title = "thread " + created.ID
		}
		if err := s.store.UpdateThread(created); err != nil {
			return Thread{}, err
		}
		s.event("thread.created", eventRefs{projectID: proj.ID, threadID: created.ID},
			map[string]any{"note": "non-git project: no worktree"})
		return created, nil
	}

	base, baseBranch, err := repoHeadAndBranch(ctx, repoRoot)
	if err != nil {
		s.rollbackThread(created.ID)
		s.event("thread.create_failed", eventRefs{projectID: proj.ID, threadID: created.ID},
			map[string]any{"error": err.Error()})
		return Thread{}, errInternal(err.Error())
	}
	branch := "wb/" + proj.ID + "/" + created.ID
	wt, err := s.addWorktree(ctx, repoRoot, base, branch)
	if err != nil {
		s.rollbackThread(created.ID)
		s.event("thread.create_failed", eventRefs{projectID: proj.ID, threadID: created.ID},
			map[string]any{"error": "worktree create for thread " + created.ID + ": " + err.Error()})
		return Thread{}, errInternal("worktree create for thread " + created.ID + ": " + err.Error())
	}

	created.Branch = branch
	created.BaseBranch = baseBranch
	created.WorktreePath = wt
	if defaultTitle {
		created.Title = "thread " + created.ID
	}
	// Persist the finalized thread (id, branch, base, worktree, title).
	if err := s.store.UpdateThread(created); err != nil {
		return Thread{}, err
	}
	payload := map[string]any{"branch": branch, "base": baseBranch, "worktree": wt}
	if proj.RepoURL != nil {
		payload["forge"] = s.forge.Name()
	}
	s.event("thread.created", eventRefs{projectID: proj.ID, threadID: created.ID}, payload)
	return created, nil
}

// ensureRepoRoot resolves the git dir threads cut worktrees from (Phase 4,
// Task 4.4). Local projects use their operator path, unchanged. SCM
// projects use the server-owned clone: cloned on first thread, reused
// after. Reuse validity is origin-matching (the dir must be a repo whose
// origin is the project's repo_url); anything else — missing dir,
// non-repo, wrong origin, partial clone from a crashed first clone — is a
// loud 500 + thread.create_failed, never a silent re-clone over operator
// data (that dir may hold unpushed work from a previous life).
func (s *Server) ensureRepoRoot(ctx context.Context, proj Project) (string, error) {
	if proj.RepoURL == nil {
		return proj.Path, nil
	}
	if s.forge == nil {
		return "", errInternal("no SCM forge configured")
	}
	root := proj.Path // the clone dir, derived at open (design doc §3)
	if ok, reason := scmspkg.ValidCloneOrigin(ctx, root, *proj.RepoURL); ok {
		return root, nil
	} else {
		// Distinguish "no clone yet" (fresh dir → clone) from "a clone
		// exists but is wrong" (loud, operator acts). The probe is the
		// filesystem: missing dir, or an empty dir, means nothing to
		// protect; anything else stays untouched.
		if !cloneDirEmpty(root) {
			s.event("thread.create_failed", eventRefs{projectID: proj.ID},
				map[string]any{"error": "clone dir holds a non-matching repo: " + reason})
			return "", errInternal("clone dir " + root + " is not a clone of the project repo (" + reason + "): remove it and retry")
		}
		if err := scmspkg.EnsureCloneDir(root); err != nil {
			return "", errInternal(err.Error())
		}
		if err := s.forge.Clone(ctx, *proj.RepoURL, root); err != nil {
			s.event("thread.create_failed", eventRefs{projectID: proj.ID},
				map[string]any{"error": "clone failed: " + err.Error()})
			return "", errInternal("clone " + *proj.RepoURL + ": " + err.Error())
		}
		s.event("project.cloned", eventRefs{projectID: proj.ID},
			map[string]any{"repo_url": *proj.RepoURL, "path": root, "forge": s.forge.Name()})
		return root, nil
	}
}

// cloneDirEmpty reports whether dir is missing or holds nothing — the only
// states Clone may write into. Any content means operator data until
// proven otherwise.
func cloneDirEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return os.IsNotExist(err)
	}
	return len(entries) == 0
}

// rollbackThread removes a partially-created thread record after a git
// failure (approved design: a failed create leaves no record).
func (s *Server) rollbackThread(id string) {
	if err := s.store.DeleteThread(id); err != nil {
		s.event("thread.rollback_failed", eventRefs{threadID: id}, map[string]any{"error": err.Error()})
	}
}

// addWorktree runs `git worktree add` under the server's worktrees root. On
// a "branch already exists" collision (a previous run created the same
// id-shaped branch) it retries reusing the branch — the branch name is
// derived from process-scoped ids, so a collision means exactly that.
func (s *Server) addWorktree(ctx context.Context, repo, base, branch string) (string, error) {
	wt := filepath.Join(s.dataDir, "worktrees", strings.TrimPrefix(branch, "wb/"))
	if err := os.MkdirAll(filepath.Dir(wt), 0o700); err != nil {
		return "", err
	}
	if err := runGit(ctx, repo, "worktree", "add", wt, "-b", branch, base); err != nil {
		if strings.Contains(err.Error(), "already exists") {
			if err := runGit(ctx, repo, "worktree", "add", wt, branch); err != nil {
				return "", fmt.Errorf("branch %s exists but reusing it failed: %w", branch, err)
			}
			s.event("worktree.branch_reused", eventRefs{}, map[string]any{"branch": branch})
			if deps := linkWorktreeNodeModules(ctx, repo, wt); !deps.Empty() {
				s.event("worktree.deps_linked", eventRefs{}, deps.eventPayload(wt))
			}
			return wt, nil
		}
		return "", err
	}
	if deps := linkWorktreeNodeModules(ctx, repo, wt); !deps.Empty() {
		s.event("worktree.deps_linked", eventRefs{}, deps.eventPayload(wt))
	}
	return wt, nil
}

// repoHeadAndBranch returns the project repo's current HEAD commit and the
// branch name it is on (the thread's base, per the approved design). A
// detached HEAD is not a failure — the base is the commit; base_branch then
// carries the short hash.
func repoHeadAndBranch(ctx context.Context, repo string) (head, branch string, err error) {
	headOut, err := runGitOutput(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("repo has no HEAD (empty repo?): %w", err)
	}
	head = strings.TrimSpace(headOut)
	br, err := runGitOutput(ctx, repo, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return head, head[:min(7, len(head))], nil // detached: name the commit
	}
	return head, strings.TrimSpace(br), nil
}

// --- diff surface (contract; approved) --------------------------------------

type diffResponse struct {
	ThreadID     string `json:"thread_id"`
	Branch       string `json:"branch"`
	BaseBranch   string `json:"base_branch"`
	Staged       string `json:"staged"`
	Unstaged     string `json:"unstaged"`
	Untracked    string `json:"untracked"`
	AheadCommits int    `json:"ahead_commits"`
}

// handleThreadDiff serves GET /api/v1/threads/{id}/diff. Ground truth is the
// worktree's git, never a cache; a missing worktree is a 404 AND a loud
// server event (the contract's explicit line). Untracked files get their own
// field (D39): git diff in neither form can show them, and the engine's
// write-tool auto-stage is inert in a linked worktree (findGitRepoRoot
// matches `.git` directories only), so a session's new files live here.
func (s *Server) handleThreadDiff(w http.ResponseWriter, r *http.Request) {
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
		s.event("diff.worktree_missing", eventRefs{threadID: th.ID}, map[string]any{"path": th.WorktreePath})
		mapAPIError(w, errNotFound("worktree missing for thread "+th.ID+": "+th.WorktreePath))
		return
	}

	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	if scope != "" && scope != "all" && scope != "uncommitted" {
		mapAPIError(w, errInvalid("scope must be 'all' or 'uncommitted'"))
		return
	}

	// P0-3: the worktree's repo config is agent-writable. Refuse before any git
	// runs when it declares a program-executing setting, then run every read
	// through the pinned applyGitStdout (handoffGitConfig + allowlisted env)
	// with --no-ext-diff --no-textconv so diff.external, diff.<driver>.command
	// and diff.<driver>.textconv can never execute from a GET.
	ctx, cancel := context.WithTimeout(r.Context(), applyGitTimeout)
	defer cancel()
	if err := s.refuseUnsafeConfigAt(ctx, th.ID, th.WorktreePath, "thread-diff"); err != nil {
		mapAPIError(w, err)
		return
	}
	aheadBase := diffAheadBaseRef(ctx, th.WorktreePath, th.BaseBranch)
	headValid := gitRefExists(ctx, th.WorktreePath, "HEAD")

	if scope != "" {
		gitOutBounded := func(args ...string) (string, error) {
			out, trunc, err := applyGitStdoutBounded(ctx, th.WorktreePath, diffMaxLegacyBytes, args...)
			if err != nil {
				return "", err
			}
			if trunc {
				out = trimToLastNewline(out)
			}
			return string(out), nil
		}
		staged, err := gitOutBounded("diff", "--no-ext-diff", "--no-textconv", "--no-color", "--cached")
		if err != nil {
			mapAPIError(w, errInternal("git diff --cached: "+err.Error()))
			return
		}
		unstaged, err := gitOutBounded("diff", "--no-ext-diff", "--no-textconv", "--no-color")
		if err != nil {
			mapAPIError(w, errInternal("git diff: "+err.Error()))
			return
		}
		untracked, err := gitOutBounded("ls-files", "--others", "--exclude-standard")
		if err != nil {
			mapAPIError(w, errInternal("git ls-files: "+err.Error()))
			return
		}
		scoped, err := buildScopedDiffResponse(ctx, th, scope, aheadBase, headValid, staged, unstaged, untracked)
		if err != nil {
			mapAPIError(w, errInternal("build scoped diff: "+err.Error()))
			return
		}
		writeJSON(w, http.StatusOK, scoped)
		return
	}

	// Legacy unscoped contract: return full git stdout without silent truncation.
	gitOut := func(args ...string) (string, error) {
		out, err := applyGitStdout(ctx, th.WorktreePath, args...)
		if err != nil {
			return "", errors.New(gitStderrText(err))
		}
		return string(out), nil
	}
	staged, err := gitOut("diff", "--no-ext-diff", "--no-textconv", "--no-color", "--cached")
	if err != nil {
		mapAPIError(w, errInternal("git diff --cached: "+err.Error()))
		return
	}
	unstaged, err := gitOut("diff", "--no-ext-diff", "--no-textconv", "--no-color")
	if err != nil {
		mapAPIError(w, errInternal("git diff: "+err.Error()))
		return
	}
	untracked, err := gitOut("ls-files", "--others", "--exclude-standard")
	if err != nil {
		mapAPIError(w, errInternal("git ls-files: "+err.Error()))
		return
	}
	ahead, _ := gitAheadBehind(ctx, th.WorktreePath, aheadBase, headValid)

	writeJSON(w, http.StatusOK, diffResponse{
		ThreadID: th.ID, Branch: th.Branch, BaseBranch: th.BaseBranch,
		Staged: staged, Unstaged: unstaged, Untracked: untracked, AheadCommits: ahead,
	})
}

// --- thread HTTP handlers ---------------------------------------------------

func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	var req createThreadRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	th, err := s.createThread(r.Context(), r.PathValue("project_id"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.annotateThread(th))
}

// --- NBR Phase 2 (Track N6): uncompressed wire-byte diet ---------------------
//
// The thread JSON resource's wire shape lives in pkg/store (shared by every
// surface), so its keys cannot grow per-surface omitempty tags. Instead the
// high-traffic LIST handlers (GET /api/v1/projects/{id}/threads and GET
// /api/v1/chats, both full Thread rows per thread) drop keys that are
// provably never consumed on the wire after verifying web/src:
//
//   - parent_thread_id / launched_by_thread_id: read only through truthiness
//     or `===` comparisons against an id (ActivitySidebar.tsx, subagentTree.ts,
//     App.tsx) — undefined behaves exactly like null there.
//   - endpoint_id / effort / parent_thread_id / launched_by_thread_id: null
//     or empty on most threads; absent reads as unset/null for every consumer.
//   - updated_at: dropped ONLY when empty/null. PR #191's sidebar 24h Active
//     grouping depends on a non-empty updated_at, so that value is NEVER
//     dropped; threadActivityTimestampMs treats absent and empty alike.
//
// harness_id and kind are NOT dropped even when non-empty — the store's
// single-resource shape and existing wire tests read them verbatim.
//
// session is deliberately KEPT (present with null): App.tsx and liveStore
// read `t.session !== null && t.session.status …` and a missing key would
// compare undefined against null and crash on .status. archived_at is kept
// too: the contract carries it present-with-null until archived. The dropped
// keys are all re-fetchable (GET /api/v1/threads/{id} returns the full shape)
// and every write path re-reads the store, never the wire.

// nbrDropEmptyThreadKeys slims a marshaled thread-array body by removing keys
// whose value is null or empty string — NOTHING else. Non-empty values are
// always kept: PR #191's sidebar 24h Active grouping reads updated_at (only
// empty/null may go), and consumers such as TestChatCreateAndListScratchIsolation
// read kind/harness_id verbatim off list bodies. threadActivityTimestampMs
// treats absent and empty alike, so dropping the empty ones is lossless there.
//
// It is used on list bodies only — single-resource responses
// (GET /api/v1/threads/{id}) keep the documented present-with-null contract
// verbatim.
func nbrDropEmptyThreadKeys(raw []byte) []byte {
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return raw // never slim what we cannot parse; pass through verbatim
	}
	for _, obj := range arr {
		for _, k := range []string{"parent_thread_id", "launched_by_thread_id", "endpoint_id", "effort", "updated_at"} {
			v, ok := obj[k]
			if !ok {
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s); err == nil && s == "" {
				delete(obj, k)
				continue
			}
			if string(v) == "null" {
				delete(obj, k)
			}
		}
	}
	out, err := json.Marshal(arr)
	if err != nil {
		return raw
	}
	return out
}

// writeSlimeThreadArray marshals the annotated thread list and drops the
// empty optional keys above in one pass.
func (s *Server) writeSlimThreadArray(w http.ResponseWriter, list []Thread) {
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	raw, err := json.Marshal(list)
	if err != nil {
		return // headers already sent; the client sees an empty body, never a crash
	}
	_, _ = w.Write(nbrDropEmptyThreadKeys(raw))
}

func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request) {
	annotated := s.annotateThreads(s.store.ListThreads(r.PathValue("project_id")))
	filtered := filterThreadsBySubagentQuery(annotated, r)
	if acceptsGzip(r) {
		writeJSONCompressed(w, r, http.StatusOK, filtered)
		return
	}
	s.writeSlimThreadArray(w, filtered)
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	th, ok := s.store.GetThread(r.PathValue("id"))
	if !ok {
		mapAPIError(w, errNotFound("thread "+r.PathValue("id")))
		return
	}
	writeJSON(w, http.StatusOK, s.annotateThread(th))
}

// threadLoopStopWait bounds how long archive/delete wait for a cancelled
// loop to settle.
const threadLoopStopWait = 3 * time.Second

// stopThreadLoop cancels the thread's active bounded loop (if any) and waits,
// bounded, for it to settle — so an archive/delete never races a loop that is
// still launching turns or writing iteration rows on the thread. A loop that
// has not settled in time is a loud 409: nothing is archived or removed.
func (s *Server) stopThreadLoop(ctx context.Context, threadID string) error {
	if s.loopsEngine == nil {
		return nil
	}
	active, ok := s.loopsEngine.ActiveForThread(threadID)
	if !ok {
		return nil
	}
	if err := s.loopsEngine.Cancel(active.Spec.ID); err != nil && !errors.Is(err, loops.ErrNotActive) {
		return errInternal("cancel loop " + active.Spec.ID + ": " + err.Error())
	}
	wctx, cancel := context.WithTimeout(ctx, threadLoopStopWait)
	defer cancel()
	if _, err := s.loopsEngine.Wait(wctx, active.Spec.ID); err != nil {
		return errConflict("thread " + threadID + " has a loop " + active.Spec.ID + " that is still stopping: retry shortly")
	}
	s.event("thread.loop_cancelled", eventRefs{threadID: threadID}, map[string]any{"loop_id": active.Spec.ID})
	return nil
}

func (s *Server) handleArchiveThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetThread(id); ok {
		if err := s.stopThreadLoop(r.Context(), id); err != nil {
			mapAPIError(w, err)
			return
		}
	}
	// Hold policyMu.Lock() across policyGen++, lease revocation, AND durable
	// ArchiveThread commit so no grant or match can observe a split archive state.
	if err := s.withThreadPolicyMutation(id, "thread_archived", func() error {
		return s.store.ArchiveThread(id)
	}); err != nil {
		mapAPIError(w, err)
		return
	}
	// O16: replay is for the live, not the archive — an archived thread
	// takes no new sessions, so its ring and seq are dropped.
	s.cleanupArchivedThread(id, "thread archived")
	th, _ := s.store.GetThread(id)
	s.event("thread.archived", eventRefs{threadID: id}, nil)
	writeJSON(w, http.StatusOK, s.annotateThread(th))
}

// cleanupArchivedThread tears down per-thread runtime state after a thread is
// archived across every archive path (REST archive, scheduled-task cleanup,
// tomte deletion).
func (s *Server) cleanupArchivedThread(threadID, reason string) {
	_ = s.store.StopAllThreadWatches(threadID, s.prNowRFC3339())
	s.revokeThreadSecrets(threadID, reason)
	s.cancelThreadQuestions(threadID, reason)
	_, _ = s.cancelPendingQueued(threadID)
	if s.preview != nil {
		s.preview.CloseThread(threadID)
	}
	s.events.dropThread(threadID)
	// Thread-scoped read-before-edit state dies with the archive so RAM does
	// not accumulate for threads that can never take another session.
	toolpkg.ClearReadState(threadID)
}

func (s *Server) handleUnarchiveThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.UnarchiveThread(id); err != nil {
		mapAPIError(w, err)
		return
	}
	// The thread is live again. Archive already dropped the ring; the next
	// session starts a fresh epoch. Leave the (empty) ring alone.
	th, _ := s.store.GetThread(id)
	s.event("thread.unarchived", eventRefs{threadID: id}, nil)
	writeJSON(w, http.StatusOK, s.annotateThread(th))
}

// handleDeleteThread serves DELETE /api/v1/threads/{id} (ratified
// 2026-10-11): the thread, its turns and messages, its attachments, and
// its worktree folder are removed. The branch is kept, so committed work
// stays recoverable; uncommitted changes in the worktree go with it (the
// UI's two-step confirm says so). The event log and approval records are
// the audit trail and keep their rows. A thread with a running turn, or
// with task threads of its own, is a 409 — nothing is removed.
func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	if err := s.deleteThread(r.Context(), r.PathValue("id")); err != nil {
		mapAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteThread(ctx context.Context, id string) error {
	th, ok := s.store.GetThread(id)
	if !ok {
		return errNotFound("thread " + id)
	}
	// A Tomte's backing thread is owned by the Tomte: deleting it directly
	// would orphan the Tomte row and its scratch dir. Refuse loudly.
	if t, ok := s.store.GetTomteByThreadID(id); ok {
		return errConflict("thread " + id + " belongs to tomte " + t.ID + ": delete the tomte via DELETE /api/v1/tomtes/" + t.ID)
	}
	// A bounded loop is cancelled (and awaited) first: its in-flight turn is
	// what would otherwise trip the running-session guard below, and a loop
	// must never outlive the rows it writes to.
	if err := s.stopThreadLoop(ctx, id); err != nil {
		return err
	}
	if _, sid, live := s.runningTurn(id); live {
		return errConflict("thread " + id + " has a running session " + sid + ": stop it before deleting")
	}
	if kids := s.store.ListChildThreads(id); len(kids) > 0 {
		names := make([]string, 0, len(kids))
		for _, k := range kids {
			names = append(names, k.ID)
		}
		return errConflict("thread " + id + " has task threads (" + strings.Join(names, ", ") + "): delete those first")
	}

	worktree := "kept: none"
	if th.WorktreePath != "" {
		// P17 (D47 §7.2): only remove checkouts Workbench created and owns.
		// Root and externally-owned worktrees are never deleted on thread delete.
		if scratch, ok := s.chatScratchDirOf(th.WorktreePath); ok &&
			th.Kind == storepkg.ThreadKindChat && th.WorkspaceOwnership == storepkg.WorkspaceOwnershipOwned {
			// Four modes: a chat scratch directory is a plain folder (never a
			// git worktree), so `git rev-parse` would fail on it. It is
			// Workbench's own per-thread directory, strictly inside
			// <dataDir>/chat-scratch, and the thread is an owned chat:
			// remove it directly.
			if err := os.RemoveAll(scratch); err != nil {
				s.event("thread.delete_failed", eventRefs{projectID: th.ProjectID, threadID: id},
					map[string]any{"error": err.Error(), "stage": "scratch"})
				return errInternal("remove scratch directory " + scratch + ": " + err.Error())
			}
			worktree = "removed: " + scratch
		} else if th.WorkspaceOwnership == "" || th.WorkspaceOwnership == storepkg.WorkspaceOwnershipOwned {
			removed, err := s.removeWorktree(ctx, th.WorktreePath)
			if err != nil {
				s.event("thread.delete_failed", eventRefs{projectID: th.ProjectID, threadID: id},
					map[string]any{"error": err.Error(), "stage": "worktree"})
				return errInternal("remove worktree " + th.WorktreePath + ": " + err.Error())
			}
			worktree = removed
		} else {
			worktree = "kept: " + th.WorkspaceOwnership
		}
	}
	if err := s.removeThreadCompanionWorktrees(ctx, th); err != nil {
		return err
	}
	s.revokeThreadSecrets(id, "thread deleted")
	s.cancelThreadQuestions(id, "thread deleted")
	if s.preview != nil {
		s.preview.CloseThread(id)
	}
	if err := s.withThreadPolicyMutation(id, "thread_deleted", func() error {
		return s.store.PurgeThread(id)
	}); err != nil {
		s.event("thread.delete_failed", eventRefs{projectID: th.ProjectID, threadID: id},
			map[string]any{"error": err.Error(), "stage": "records", "worktree": worktree})
		return err
	}
	s.events.dropThread(id)
	// Thread-scoped read-before-edit state dies with the thread so RAM does
	// not accumulate for threads that no longer exist.
	toolpkg.ClearReadState(id)
	payload := map[string]any{"title": th.Title, "worktree": worktree}
	if th.Branch != "" {
		payload["branch_kept"] = th.Branch
	}
	if err := os.RemoveAll(s.attachmentsDir(id)); err != nil {
		payload["attachments_error"] = err.Error()
	}
	if err := os.RemoveAll(s.artifactsDir(id)); err != nil {
		payload["artifacts_error"] = err.Error()
	}
	s.event("thread.deleted", eventRefs{projectID: th.ProjectID, threadID: id}, payload)
	return nil
}

// chatScratchDirOf reports whether wt is a chat scratch directory the server
// owns: a path strictly INSIDE <dataDir>/chat-scratch (the subtree root
// itself, a parent, or a ".." escape never qualifies). The check is lexical
// on cleaned paths; the returned path is the cleaned one. Tomte scratch is
// never removed through thread delete (the tomte owns it).
func (s *Server) chatScratchDirOf(wt string) (string, bool) {
	if wt == "" || !filepath.IsAbs(wt) || s.dataDir == "" {
		return "", false
	}
	clean := filepath.Clean(wt)
	root := filepath.Clean(filepath.Join(s.dataDir, chatScratchDirName))
	rel, err := filepath.Rel(root, clean)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return clean, true
}

// removeWorktree removes a thread's worktree through git, from the repo
// that owns it (found from the worktree's common git dir), with --force:
// the operator confirmed losing uncommitted changes. The branch is not
// touched. A folder that is already gone is reported, not an error.
func (s *Server) removeWorktree(ctx context.Context, wt string) (string, error) {
	if _, err := os.Stat(wt); os.IsNotExist(err) {
		return "already absent: " + wt, nil
	}
	common, err := runGitOutput(ctx, wt, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("find the owning repo: %w", err)
	}
	common = strings.TrimSpace(common)
	repo := common
	if filepath.Base(common) == ".git" {
		repo = filepath.Dir(common)
	}
	if err := runGit(ctx, repo, "worktree", "remove", "--force", wt); err != nil {
		return "", err
	}
	return "removed: " + wt, nil
}

// applyHarnessChoice sets a thread's harness. Choosing a plugin starts the
// thread at unmanaged. Standard and managed are a separate switch, and only
// while the sandbox is active (D40.4).
func (s *Server) applyHarnessChoice(th *Thread, id string) error {
	// Pure contract: an empty id means native, nothing else. Callers that
	// want the smart first-run default (createChat / createThread) apply it
	// explicitly BEFORE calling, guarded on the request's model and endpoint
	// too — this function cannot see the request, only the thread.
	if id == "" || id == harness.NativeID {
		th.HarnessID = harness.NativeID
		return nil
	}
	if _, ok := s.harnesses[id]; !ok {
		return errInvalid("unknown harness " + id + ": " + s.knownHarnesses())
	}
	th.HarnessID = id
	th.AccessMode = modeUnmanaged
	return nil
}

// smartDefaultHarness returns the id of a ready, affirmatively authenticated
// CLI harness to use as the chat default when no usable inference endpoint
// exists. It reports false when the choice must stay native: a usable env
// inference URL is configured, at least one non-archived inference endpoint
// probed cleanly with >= 1 usable model, or no CLI harness probes ready with
// AuthConfigured == true.
//
// Mirrors pickDefaultHarness in web/src/appShared.ts:
//   - Broken (probe_error != ""), unprobed store rows, archived, or 0-model
//     endpoints do NOT block auto-selecting a ready authenticated CLI harness.
//   - When s.cfg.InferenceURL is set, a failed or 0-model probe (or an
//     archived migrated store row for that URL) likewise does NOT block an
//     authenticated CLI harness; an unprobed or cleanly probed env URL keeps
//     native.
//   - Any CLI harness without affirmative authentication (AuthConfigured == false,
//     including unprobed CLIs with empty ReauthMode such as gemini-cli) is
//     NEVER auto-selected for bare chats.
func (s *Server) smartDefaultHarness() (string, bool) {
	if s.envInferenceURLUsable() {
		return "", false
	}
	if s.hasUsableEndpoint() {
		return "", false
	}
	for _, id := range smartDefaultHarnessOrder {
		if s.harnessUsesEndpoint(id) {
			// Endpoint-dependent harnesses (ACP harnesses with a non-empty
			// model_prefix that route through Workbench's inference endpoint)
			// cannot run without a usable endpoint — exclude them from the
			// endpoint-free fallback so turn 1 never fails on missing endpoint.
			continue
		}
		h, ok := s.harnesses[id]
		if !ok {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), smartDefaultHarnessProbeTimeout)
		info, err := h.Probe(ctx)
		cancel()
		if err != nil || info.Status != "ready" || !info.AuthConfigured {
			continue
		}
		return id, true
	}
	return "", false
}

// envInferenceURLUsable reports whether s.cfg.InferenceURL represents a usable
// native inference endpoint. Returns false when unset, when its migrated store
// row(s) are all archived, or when a recorded probe failed or yielded 0 usable
// models. An unprobed env URL (no archived store row, no failed probe) stays
// usable so legacy env-configured deployments keep native.
func (s *Server) envInferenceURLUsable() bool {
	if strings.TrimSpace(s.cfg.InferenceURL) == "" {
		return false
	}
	envBase := agentInferenceBase(s.cfg.InferenceURL)
	matchedAny := false
	matchedLive := false
	for _, ep := range s.store.ListEndpoints() {
		if agentInferenceBase(ep.BaseURL) == envBase {
			matchedAny = true
			if ep.ArchivedAt == nil {
				matchedLive = true
				break
			}
		}
	}
	if matchedAny && !matchedLive {
		return false
	}
	if r, probed := s.lastProbe(s.cfg.InferenceURL); probed {
		if r.Err != "" {
			return false
		}
		for _, m := range s.pickerModels(s.cfg.InferenceURL) {
			if strings.TrimSpace(m) != "" {
				return true
			}
		}
		return false
	}
	return true
}

// smartDefaultHarnessOrder is the CLI harness preference order for the smart
// first-run default: the named CLI adapters first (codex-cli, gemini-cli),
// then any other non-native installed harness (claude-code, antigravity,
// opencode arrive as operator manifests and are accepted when ready).
var smartDefaultHarnessOrder = []string{
	CodexHarnessID,
	GeminiCLIHarnessID,
	"claude-code",
	"antigravity",
	"opencode",
}

const smartDefaultHarnessProbeTimeout = 2 * time.Second

func (s *Server) knownHarnesses() string {
	ids := make([]string, 0, len(s.harnesses))
	for id := range s.harnesses {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return "installed: " + strings.Join(ids, ", ")
}

// pluginModeAllowed is false when a plugin harness is asked for standard or
// managed and this kernel cannot sandbox it.
func (s *Server) pluginModeAllowed(harnessID, mode string) bool {
	if harnessID == "" || harnessID == harness.NativeID || mode == modeUnmanaged {
		return true
	}
	return s.sandboxReady
}

// errNeedsSandbox is the access-mode refusal for plugin harnesses (D40.4).
func errNeedsSandbox(harnessID, mode string) error {
	return errInvalid("access_mode " + mode + " needs the harness sandbox; " + harnessID + " threads run unmanaged until it exists")
}
