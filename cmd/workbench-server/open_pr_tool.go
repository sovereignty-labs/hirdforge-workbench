package main

import (
	"context"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// pushBranchTool is how the agent pushes the thread's branch without opening a
// pull request. It is the same action as the git panel button: push this
// thread's branch with no --force and no PR creation. It does not accept a
// remote, a refspec, or a force flag, so the agent cannot use it to push
// anything else. Shell git push stays a separate held command.
type pushBranchTool struct {
	server   *Server
	threadID string
}

func (t *pushBranchTool) Name() string { return "push-branch" }

func (t *pushBranchTool) Description() string {
	return "Push this thread's branch (or an attached read-write companion repository's branch when optional `repo` is provided) to origin without --force and without opening a pull request. Call this when the operator asks to push the branch without opening a pull request yet. If the worktree has uncommitted changes, commit them first and call this again. Do not push from the shell."
}

func (t *pushBranchTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *pushBranchTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, ok := t.server.store.GetThread(t.threadID)
	if !ok {
		return toolpkg.ToolResult{Error: "thread " + t.threadID + " not found"}
	}
	// H1-C: a detached review checkout has no branch to push.
	if th.WorkspaceOwnership == workspaceOwnershipReview {
		return toolpkg.ToolResult{Error: "review workspaces are read-only and cannot push or open pull requests"}
	}
	target, err := t.server.resolvePushTarget(th, parseOptionalString(args, "repo", "companion"))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	// Skip the panel's running-turn guard. This call is that turn.
	res, err := t.server.pushThreadBranch(context.Background(), target)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return toolpkg.ToolResult{Output: res.Output}
}

// openPullRequestTool is how the agent opens a pull request. It is the same
// action as the git panel button: push this thread's branch with no --force,
// then create the forge request against the thread's base branch. It does
// not accept a remote, a refspec, or a force flag, so the agent cannot use
// it to push anything else. Shell git push stays a separate held command.
type openPullRequestTool struct {
	server   *Server
	threadID string
}

func (t *openPullRequestTool) Name() string { return "open-pull-request" }

func (t *openPullRequestTool) Description() string {
	return "Push this thread's branch (or an attached read-write companion repository's branch when optional `repo` is provided) without --force and open a Gitea pull request into its base branch. Returns the pull request URL. Optional arguments: `title` (string, pull request title; defaults to the latest commit subject ahead of origin/<base>), `body` (string, Markdown pull request description; defaults to commit subjects ahead of origin/<base>), `repo` (string, attached read-write companion repo name or id). Call this when the operator asks for a pull request (to push the branch without opening a pull request yet, call push-branch instead). If the worktree has uncommitted changes, commit them first and call this again. Do not push from the shell."
}

func (t *openPullRequestTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *openPullRequestTool) OptionalParameters() map[string]string {
	return map[string]string{
		"title": "Optional pull request title (defaults to the latest commit subject ahead of origin/<base>).",
		"body":  "Optional pull request description/body in Markdown (defaults to commit subjects ahead of origin/<base>).",
		"repo":  "Optional attached read-write companion repository name or id to push and open a PR for instead of the primary thread repo.",
	}
}

func (t *openPullRequestTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, ok := t.server.store.GetThread(t.threadID)
	if !ok {
		return toolpkg.ToolResult{Error: "thread " + t.threadID + " not found"}
	}
	// H1-C: a detached review checkout has no branch to push a request from.
	if th.WorkspaceOwnership == workspaceOwnershipReview {
		return toolpkg.ToolResult{Error: "review workspaces are read-only and cannot push or open pull requests"}
	}
	target, err := t.server.resolvePushTarget(th, parseOptionalString(args, "repo", "companion"))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	opts := openPullRequestOptions{
		Title: parseOptionalString(args, "title"),
		Body:  parseOptionalString(args, "body", "description"),
	}
	// Skip the panel's running-turn guard. This call is that turn.
	res, err := t.server.openPullRequest(context.Background(), target, opts)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	out := res.Output
	if res.URL != "" && !strings.Contains(out, res.URL) {
		if out != "" {
			out += "\n"
		}
		out += res.URL
	}
	return toolpkg.ToolResult{Output: out}
}

func (s *Server) resolvePushTarget(th Thread, repo string) (Thread, error) {
	if strings.TrimSpace(repo) == "" {
		// H1-C: a detached review checkout has no branch to push.
		if th.WorkspaceOwnership == workspaceOwnershipReview {
			return Thread{}, errConflict("review workspaces are read-only and cannot push or open pull requests")
		}
		if th.WorktreePath == "" || th.Branch == "" {
			return Thread{}, errConflict("this thread has no worktree branch to push")
		}
		return th, nil
	}
	comp, ok := s.resolveThreadCompanion(th.ID, repo)
	if !ok {
		return Thread{}, errNotFound("companion repository " + repo + " is not attached to this thread")
	}
	if comp.Access != storepkg.CompanionAccessRW {
		return Thread{}, errForbidden("companion repository " + comp.Name + " is attached read-only")
	}
	if comp.WorktreePath == "" || comp.Branch == "" {
		return Thread{}, errConflict("companion repository " + comp.Name + " has no worktree branch")
	}
	target := th
	target.ProjectID = comp.CompanionProjectID
	target.WorktreePath = comp.WorktreePath
	target.Branch = comp.Branch
	target.BaseBranch = comp.BaseBranch
	return target, nil
}
