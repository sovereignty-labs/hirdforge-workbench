// P17 (D47) agent tools:
//   - thread_launch
//   - worktree_status
//   - worktree_list
//   - worktree_handoff
package main

import (
	"context"
	"encoding/json"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	threadLaunchToolName    = "thread_launch"
	worktreeStatusToolName  = "worktree_status"
	worktreeListToolName    = "worktree_list"
	worktreeHandoffToolName = "worktree_handoff"
)

// --- 1. thread_launch -------------------------------------------------------

type threadLaunchTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *threadLaunchTool) Name() string { return threadLaunchToolName }
func (t *threadLaunchTool) Description() string {
	base := "Create a new top-level thread with an explicit workspace strategy and optional first message. Optional arguments: projectId (defaults to caller's project), workspaceStrategy (object or JSON string: {type: 'worktree'|'existing_worktree'|'root'|'review', baseRef?, branch?, startFromOrigin?, worktreePath?}; 'review' cuts a read-only detached checkout of an existing pull request head and accepts an optional prNumber), message (optional first prompt), harnessId (e.g. 'native', 'antigravity', 'claude-code', 'opencode'), squadRole (pack-defined squad role preset selecting harness/model/system_prompt; omitting squadRole and harnessId inherits the calling thread's harness/model), modelOverride, accessMode (cannot exceed calling thread's access_mode)."
	if hint := t.server.formatAvailableSquadRolesHint(t.threadID); hint != "" {
		return base + " " + hint
	}
	return base
}
func (t *threadLaunchTool) Parameters() map[string]string {
	return map[string]string{
		"title": "Human-readable title for the new top-level thread",
	}
}
func (t *threadLaunchTool) OptionalParameters() map[string]string {
	roleDesc := "Optional pack-defined squad role preset ID selecting harness, model, and system prompt."
	if ids := t.server.availableSquadRoleIDsForThread(t.threadID); len(ids) > 0 {
		roleDesc += " Available: " + strings.Join(ids, ", ") + "."
	}
	return map[string]string{
		"projectId":         "Target project ID (defaults to calling thread's project).",
		"workspaceStrategy": "Workspace strategy object ({type: 'worktree'|'existing_worktree'|'root'|'review', baseRef?, branch?, startFromOrigin?, worktreePath?}; 'review' accepts an optional prNumber).",
		"message":           "Optional first user prompt to immediately start a turn on the new thread.",
		"squadRole":         roleDesc,
		"harnessId":         "Optional harness ID ('native', 'antigravity', 'claude-code', 'opencode').",
		"modelOverride":     "Optional model override for the chosen harness.",
		"accessMode":        "Optional policy access mode ('managed', 'standard', 'unmanaged'); cannot exceed caller's access_mode.",
	}
}

func (t *threadLaunchTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	title := parseOptionalString(args, "title")
	if title == "" {
		return toolpkg.ToolResult{Error: "title is required"}
	}
	projectID := parseOptionalString(args, "projectId", "project_id")
	message := parseOptionalString(args, "message", "prompt")
	modelOverride := parseOptionalString(args, "modelOverride", "model_override")
	harnessID := parseOptionalString(args, "harnessId", "harness_id", "harness")
	squadRole := parseOptionalString(args, "squadRole", "squad_role")
	accessMode := parseOptionalString(args, "accessMode", "access_mode")

	var ws *WorkspaceStrategy
	rawWS, hasWS := args["workspaceStrategy"]
	if !hasWS {
		rawWS, hasWS = args["workspace_strategy"]
	}
	if hasWS && rawWS != nil {
		parsed, err := parseWorkspaceStrategyArg(rawWS)
		if err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
		ws = parsed
	}

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.launchTopLevelThread(ctx, t.threadID, launchThreadInput{
		Title:             title,
		ProjectID:         projectID,
		WorkspaceStrategy: ws,
		Message:           message,
		ModelOverride:     modelOverride,
		HarnessID:         harnessID,
		SquadRole:         squadRole,
		AccessMode:        accessMode,
	})
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(res)
}

func parseWorkspaceStrategyArg(raw any) (*WorkspaceStrategy, error) {
	var data []byte
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, nil
		}
		data = []byte(trimmed)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, errInvalid("workspaceStrategy must be an object: " + err.Error())
		}
		data = b
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, errInvalid("workspaceStrategy must be a JSON object: " + err.Error())
	}
	ws := &WorkspaceStrategy{
		Type:            parseOptionalString(obj, "type"),
		BaseRef:         parseOptionalString(obj, "baseRef", "base_ref"),
		Branch:          parseOptionalString(obj, "branch"),
		StartFromOrigin: parseOptionalBool(obj, false, "startFromOrigin", "start_from_origin"),
		WorktreePath:    parseOptionalString(obj, "worktreePath", "worktree_path"),
	}
	// H1-C: pr_number selects the pull request head for type "review".
	for _, k := range []string{"prNumber", "pr_number"} {
		if raw, ok := obj[k]; ok && raw != nil {
			switch v := raw.(type) {
			case float64:
				ws.PRNumber = int(v)
			case int:
				ws.PRNumber = v
			case json.Number:
				n, err := v.Int64()
				if err != nil {
					return nil, errInvalid("workspaceStrategy." + k + " must be an integer")
				}
				ws.PRNumber = int(n)
			default:
				return nil, errInvalid("workspaceStrategy." + k + " must be an integer")
			}
			break
		}
	}
	return ws, nil
}

// --- 2. worktree_status -----------------------------------------------------

type worktreeStatusTool struct {
	server   *Server
	threadID string
}

func (t *worktreeStatusTool) Name() string { return worktreeStatusToolName }
func (t *worktreeStatusTool) Description() string {
	return "Report the calling thread's workspace strategy, ownership (owned|external|root), worktreePath, branch, baseBranch, projectRoot, shared thread count, and whether worktree_handoff is available."
}
func (t *worktreeStatusTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *worktreeStatusTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, ok := t.server.store.GetThread(t.threadID)
	if !ok {
		return toolpkg.ToolResult{Error: "calling thread not found"}
	}
	proj, ok := t.server.store.GetProject(th.ProjectID)
	if !ok {
		return toolpkg.ToolResult{Error: "project " + th.ProjectID + " not found"}
	}
	shared := t.server.store.CountLiveThreadsByWorktree(th.ProjectID, th.WorktreePath)
	handoffAvailable := proj.IsGitRepo && th.ArchivedAt == nil && th.WorkspaceOwnership == storepkg.WorkspaceOwnershipRoot
	return jsonToolOutput(map[string]any{
		"threadId":               th.ID,
		"projectId":              th.ProjectID,
		"projectRoot":            proj.Path,
		"isGitRepo":              proj.IsGitRepo,
		"workspaceStrategy":      th.WorkspaceStrategy,
		"workspaceOwnership":     th.WorkspaceOwnership,
		"worktreePath":           th.WorktreePath,
		"branch":                 th.Branch,
		"baseBranch":             th.BaseBranch,
		"sharedWorkspaceThreads": shared,
		"handoffAvailable":       handoffAvailable,
	})
}

// --- 3. worktree_list -------------------------------------------------------

type worktreeListTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *worktreeListTool) Name() string { return worktreeListToolName }
func (t *worktreeListTool) Description() string {
	return "List registered git worktrees and local/remote branches for a project (defaults to calling thread's project). Optional arguments: projectId, query (substring filter), refKind ('all' default | 'local' | 'remote'), limit (1..200, default 100)."
}
func (t *worktreeListTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *worktreeListTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	projectID := parseOptionalString(args, "projectId", "project_id")
	if projectID == "" {
		caller, ok := t.server.store.GetThread(t.threadID)
		if !ok {
			return toolpkg.ToolResult{Error: "calling thread not found"}
		}
		projectID = caller.ProjectID
	}
	query := strings.ToLower(strings.TrimSpace(parseOptionalString(args, "query")))
	refKind := strings.ToLower(strings.TrimSpace(parseOptionalString(args, "refKind", "ref_kind")))
	if refKind == "" {
		refKind = "all"
	}
	if refKind != "all" && refKind != "local" && refKind != "remote" {
		return toolpkg.ToolResult{Error: "refKind must be one of all, local, remote"}
	}
	limit, err := parseOptionalInt64(args, "limit")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := t.server.listProjectWorktrees(ctx, projectID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}

	filterStrs := func(in []string) []string {
		out := []string{}
		for _, s := range in {
			if query != "" && !strings.Contains(strings.ToLower(s), query) {
				continue
			}
			out = append(out, s)
			if int64(len(out)) >= limit {
				break
			}
		}
		return out
	}

	wts := []WorktreeEntry{}
	for _, w := range resp.Worktrees {
		if query != "" &&
			!strings.Contains(strings.ToLower(w.Path), query) &&
			!strings.Contains(strings.ToLower(w.Branch), query) {
			continue
		}
		wts = append(wts, w)
		if int64(len(wts)) >= limit {
			break
		}
	}

	local := []string{}
	if refKind == "all" || refKind == "local" {
		local = filterStrs(resp.Branches)
	}
	remote := []string{}
	if refKind == "all" || refKind == "remote" {
		remote = filterStrs(resp.RemoteBranches)
	}

	return jsonToolOutput(map[string]any{
		"projectId":      projectID,
		"projectRoot":    resp.ProjectRoot,
		"worktrees":      wts,
		"branches":       local,
		"remoteBranches": remote,
	})
}

// --- 4. worktree_handoff ----------------------------------------------------

type worktreeHandoffTool struct {
	server   *Server
	threadID string
	host     *sessionHost
	ctx      context.Context
}

func (t *worktreeHandoffTool) Name() string { return worktreeHandoffToolName }
func (t *worktreeHandoffTool) Description() string {
	return "Move a root-bound thread into a newly created isolated worktree without touching uncommitted files in the project root. Refused if the thread is already in a worktree. Optional arguments: baseRef (default root HEAD), startFromOrigin (boolean, default false), continuationPrompt (optional prompt dispatched automatically in the new worktree when this turn finishes)."
}
func (t *worktreeHandoffTool) Parameters() map[string]string {
	return map[string]string{
		"branch": "New git branch name for the isolated worktree",
	}
}

func (t *worktreeHandoffTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	branch := parseOptionalString(args, "branch")
	if branch == "" {
		return toolpkg.ToolResult{Error: "branch is required"}
	}
	baseRef := parseOptionalString(args, "baseRef", "base_ref")
	startFromOrigin := parseOptionalBool(args, false, "startFromOrigin", "start_from_origin")
	continuationPrompt := parseOptionalString(args, "continuationPrompt", "continuation_prompt")

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	host := t.host
	if host == nil {
		host = t.server.liveHost(t.threadID)
	}
	th, err := t.server.handoffThreadWorktree(ctx, t.threadID, handoffWorktreeInput{
		Branch:             branch,
		BaseRef:            baseRef,
		StartFromOrigin:    startFromOrigin,
		ContinuationPrompt: continuationPrompt,
	}, host)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"thread":                    th,
		"continuationScheduled":     continuationPrompt != "",
		"detachedAtEndOfCurrentRun": host != nil,
	})
}
