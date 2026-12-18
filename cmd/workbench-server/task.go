// The `task` tool family (Phase 5 Task 5.1, made async by P11 / D41): a
// parent session spawns a child session in a sibling worktree of the same
// project and gets a *durable handle* instead of a blocked tool call.
//
//	task({prompt, title?, squad_role?, worktree?}) → {task_id, state: "queued"}   returns now
//	task_status({task_id})                         → {state, result?, updated_at}
//	task_cancel({task_id})                         → {state: "cancelled"}
//
// The child is unchanged in kind: a real thread, a real session, its own
// worktree, its own policy and approval queue (escalating to the parent's
// queue, Task 5.2). What changed is where the parent's handle lives — on the
// child_tasks record (childtasks.go), which outlives the tool call, the
// session, and the process.
//
// Depth enforcement is still structural: the child's registry registers none
// of these three tools, so a grandchild is "unknown tool", never a quiet
// nest. No depth counter exists to drift.
package main

import (
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// The tool names in the parent's registry. A child's registry never carries
// any of them (depth 1, structural).
const (
	taskToolName       = "task"
	taskStatusToolName = "task_status"
	taskCancelToolName = "task_cancel"
)

// taskTool spawns an async child and returns its record. It holds the server
// (thread/session lifecycle + the store) and the parent's ids (linkage,
// events, and the scope every later status/cancel read is checked against).
type taskTool struct {
	server         *Server
	parentThreadID string
	parentSession  Session
}

func (t *taskTool) Name() string { return taskToolName }

func (t *taskTool) Description() string {
	base := "Spawn a self-contained unit of work as an async child session in its own sibling worktree of the same project. Returns immediately with a task_id and state \"queued\"; the child keeps running without this session. Read the outcome with task_status({task_id}); stop it with task_cancel({task_id}). Optional squad_role (string) selects a pack-defined squad role preset to route the child's harness, model, system prompt, and workspace strategy (omitting squad_role inherits the parent thread's harness/model). Every child gets its own worktree by default (D41 §7.5; a worktree value other than true is refused — choosing a child's workspace is P17). Depth 1: a child session cannot spawn further children."
	if hint := t.server.formatAvailableSquadRolesHint(t.parentThreadID); hint != "" {
		return base + " " + hint
	}
	return base
}

func (t *taskTool) Parameters() map[string]string {
	return map[string]string{
		"prompt": "The task for the child session (required; empty is an error, never an aimless child)",
		"title":  "Child thread title (optional; defaults to the prompt's first line)",
	}
}

func (t *taskTool) OptionalParameters() map[string]string {
	desc := "Optional pack-defined squad role preset ID selecting the child's harness, model, and system prompt. Prefer choosing a role suited to the task; omit only to inherit the parent thread's harness/model."
	if ids := t.server.availableSquadRoleIDsForThread(t.parentThreadID); len(ids) > 0 {
		desc += " Available: " + strings.Join(ids, ", ") + "."
	}
	return map[string]string{
		"squad_role": desc,
	}
}

func (t *taskTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return toolpkg.ToolResult{Error: "prompt is required"}
	}
	title, _ := args["title"].(string)
	if strings.TrimSpace(title) == "" {
		// Default from the prompt's first line (the thread-create
		// convention: deterministic, readable, no second creative act).
		title = strings.TrimSpace(strings.SplitN(strings.TrimSpace(prompt), "\n", 2)[0])
	}
	// `worktree` is accepted when a caller sends it (bool or string) but is
	// not advertised in Parameters(): the def shape this product builds
	// (toolDefsFor) marks every parameter required, so advertising a knob with
	// one legal value would force every call to make a choice that has only
	// one answer. Isolation is default-on (D41 §7.5); a caller that asks for
	// anything else (including JSON boolean false) is refused loudly — a child
	// sharing the parent's checkout is the silent corruption the charter names,
	// and P17 is the phase that gets to offer workspace choice.
	explicitWorktree := false
	if raw, has := args["worktree"]; has && raw != nil {
		const refuseMsg = "worktree: only true is accepted in P11 — child isolation is default-on (D41 §7.5); choosing a child's workspace is P17"
		switch v := raw.(type) {
		case bool:
			if !v {
				return toolpkg.ToolResult{Error: refuseMsg}
			}
			explicitWorktree = true
		case string:
			if w := strings.TrimSpace(v); w != "" && !oneOf(w, "true", "1", "yes") {
				return toolpkg.ToolResult{Error: refuseMsg}
			} else if w != "" {
				explicitWorktree = true
			}
		default:
			return toolpkg.ToolResult{Error: refuseMsg}
		}
	}

	// `squad_role` is optional (same toolDefsFor required-param rule as
	// `worktree`): when provided, it resolves a pack-defined squad role preset.
	var squadRole string
	if raw, has := args["squad_role"]; has && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return toolpkg.ToolResult{Error: "squad_role must be a string"}
		}
		squadRole = strings.TrimSpace(v)
	}

	ct, err := t.server.spawnChildTaskWithOpts(t.server.bgContext(), t.parentThreadID, t.parentSession.ID, t.parentSession.Mode, prompt, title, squadRole, explicitWorktree)
	if err != nil {
		return toolpkg.ToolResult{Error: "spawn child: " + err.Error()}
	}
	return toolpkg.ToolResult{Output: formatChildTask(ct) +
		"\n\nThe child is running. Ask task_status({\"task_id\":\"" + ct.ID + "\"}) for its result; task_cancel stops it."}
}

// taskStatusTool reads one of this thread's child-task records. It is the
// parent's only window on a child it is no longer waiting on.
type taskStatusTool struct {
	server         *Server
	parentThreadID string
	parentSession  Session
}

func (t *taskStatusTool) Name() string { return taskStatusToolName }

func (t *taskStatusTool) Description() string {
	return "Read one child task spawned by this thread: its state (queued | running | done | cancelled | failed), the model and endpoint that ran it, and the result transcript once it is terminal. Terminal states are final."
}

func (t *taskStatusTool) Parameters() map[string]string {
	return map[string]string{
		"task_id": "The task_id returned by task (required)",
	}
}

func (t *taskStatusTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ct, res := lookupChildTaskForParent(t.server, t.parentThreadID, args)
	if res.Error != "" {
		return res
	}
	return childTaskToolResult(ct, "")
}

// taskCancelTool stops a running (or not-yet-started) child of this thread.
type taskCancelTool struct {
	server         *Server
	parentThreadID string
	parentSession  Session
}

func (t *taskCancelTool) Name() string { return taskCancelToolName }

func (t *taskCancelTool) Description() string {
	return "Cancel one child task spawned by this thread: stop its session (the same path an operator's Stop takes) and settle the record as cancelled. A task that already reached done/failed/cancelled is reported, not rewritten."
}

func (t *taskCancelTool) Parameters() map[string]string {
	return map[string]string{
		"task_id": "The task_id returned by task (required)",
	}
}

func (t *taskCancelTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ct, res := lookupChildTaskForParent(t.server, t.parentThreadID, args)
	if res.Error != "" {
		return res
	}
	next, note, err := t.server.cancelChildTask(t.server.bgContext(), ct.ID)
	if err != nil {
		return toolpkg.ToolResult{Error: "cancel child task: " + err.Error()}
	}
	if next.ID == "" {
		return toolpkg.ToolResult{Error: "cancel child task " + ct.ID + ": the record vanished"}
	}
	return childTaskToolResult(next, note)
}

// lookupChildTaskForParent resolves a task_id *for this parent thread*. A
// task id belonging to another thread answers as not-found: the id is opaque,
// but "another thread's task" is not information this session is owed, and a
// status or cancel that could reach across threads would make the parent
// thread's cap and the child's ownership a suggestion.
func lookupChildTaskForParent(s *Server, parentThreadID string, args map[string]interface{}) (storepkg.ChildTask, toolpkg.ToolResult) {
	id := strings.TrimSpace(argString(args, "task_id"))
	if id == "" {
		id = strings.TrimSpace(argString(args, "taskId"))
	}
	if id == "" {
		return storepkg.ChildTask{}, toolpkg.ToolResult{Error: "task_id is required"}
	}
	ct, ok := s.store.GetChildTask(id)
	if !ok || ct.ParentThreadID != parentThreadID {
		return storepkg.ChildTask{}, toolpkg.ToolResult{Error: "no task " + id + " for this thread (task_status and task_cancel see only this thread's own children)"}
	}
	return ct, toolpkg.ToolResult{}
}

// parentProjectOf resolves the parent thread's project (the child's
// project: same project, sibling worktree).
func parentProjectOf(s *Server, parentThreadID string) (Project, bool) {
	th, ok := s.store.GetThread(parentThreadID)
	if !ok {
		return Project{}, false
	}
	proj, ok := s.store.GetProject(th.ProjectID)
	return proj, ok
}

// childSummary is the handoff: the child's final content, or its error
// when it has no content. Never empty without explanation.
func childSummary(stored Session) string {
	if stored.FinalContent != nil && strings.TrimSpace(*stored.FinalContent) != "" {
		return *stored.FinalContent
	}
	if stored.Error != nil && *stored.Error != "" {
		return "child " + stored.Status + ": " + *stored.Error
	}
	return "child " + stored.Status + " with no summary"
}

// wasStoppedByOperator distinguishes a child the operator stopped from one
// that errored. The durable marker is the relabeled terminal error
// ("session stopped by operator", design D, events.go) — the host flag
// dies with the process, so the row text is the ground truth.
func wasStoppedByOperator(stored Session) bool {
	if stored.Status == "finished" {
		return false
	}
	if stored.Error == nil {
		return false
	}
	return strings.Contains(*stored.Error, "stopped by operator")
}

func oneOf(v string, opts ...string) bool {
	for _, o := range opts {
		if v == o {
			return true
		}
	}
	return false
}
