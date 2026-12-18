// P18 (D48) — Single canonical Workbench tool registration shared by both the
// in-tree native harness and the built-in loopback Workbench MCP bridge for
// external ACP plugin harnesses (OpenCode, Antigravity, Claude Code, Codex).
package main

import (
	"context"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// registerWorkbenchTools registers every Workbench-native orchestration and
// operator-surface tool (P11–P17+) onto reg for a single turn. Depth-0-only
// tools are omitted for child sessions so sub-agents cannot escalate or spawn
// out-of-band operator surfaces.
func (s *Server) registerWorkbenchTools(ctx context.Context, ses Session, host *sessionHost, turnID string, reg *toolpkg.Registry) {
	if !ses.Child {
		// P11 (D41): async sub-agents (depth-0 only; grandchildren structural refusal).
		reg.Register(&taskTool{server: s, parentThreadID: ses.ThreadID, parentSession: ses})
		reg.Register(&taskStatusTool{server: s, parentThreadID: ses.ThreadID, parentSession: ses})
		reg.Register(&taskCancelTool{server: s, parentThreadID: ses.ThreadID, parentSession: ses})
		// P14 (D43): private operator secret prompt (depth-0 only).
		reg.Register(&requestSecretTool{server: s, threadID: ses.ThreadID, sessionID: ses.ID, ctx: ctx})
		// D56: guarded host execution with secretRef env injection (depth-0 only, always held).
		reg.Register(&hostExecTool{server: s, threadID: ses.ThreadID, sessionID: ses.ID, ctx: ctx, depth: 0})
		// P13 (D44): persistent scheduled tasks & webhooks (depth-0 only).
		reg.Register(&scheduleTaskTool{server: s, threadID: ses.ThreadID})
		reg.Register(&listScheduledTasksTool{server: s, threadID: ses.ThreadID})
		reg.Register(&updateScheduledTaskTool{server: s, threadID: ses.ThreadID})
		reg.Register(&deleteScheduledTaskTool{server: s, threadID: ses.ThreadID})
		reg.Register(&runScheduledTaskNowTool{server: s, threadID: ses.ThreadID})
		// Bounded loops: start and cancel (depth-0 only).
		reg.Register(&startLoopTool{server: s, threadID: ses.ThreadID})
		reg.Register(&cancelLoopTool{server: s, threadID: ses.ThreadID})
		// P15 (D45): publish sandboxed HTML visual artifact into chat (depth-0 only).
		reg.Register(&htmlRenderTool{server: s, threadID: ses.ThreadID, turnID: turnID, sessionID: ses.ID, ctx: ctx})
		// P17 (D47): workspace mutation tools (depth-0 only).
		reg.Register(&threadLaunchTool{server: s, threadID: ses.ThreadID, ctx: ctx})
		reg.Register(&worktreeHandoffTool{server: s, threadID: ses.ThreadID, host: host, ctx: ctx})
		// P19 (D49): thread fork (depth-0 only).
		reg.Register(&threadForkTool{server: s, threadID: ses.ThreadID, ctx: ctx})
		// Four modes (v23): promote this conversation into a project (depth-0 only).
		reg.Register(&promoteToProjectTool{server: s, threadID: ses.ThreadID, ctx: ctx})
		// Tomte lifecycle: create / update / pause / wake / run / delete standing
		// agents (depth-0 only; held in managed/standard, always held for a Tomte).
		reg.Register(&tomteCreateTool{server: s, ctx: ctx, threadID: ses.ThreadID})
		reg.Register(&tomteUpdateTool{server: s, ctx: ctx, threadID: ses.ThreadID})
		reg.Register(&tomtePauseWakeTool{server: s, ctx: ctx, pause: true})
		reg.Register(&tomtePauseWakeTool{server: s, ctx: ctx, pause: false})
		reg.Register(&tomteRunTool{server: s, ctx: ctx})
		reg.Register(&tomteDeleteTool{server: s, threadID: ses.ThreadID, ctx: ctx})
		// Tomte skills library: create / update / delete (depth-0 only; the
		// library every Tomte's standing prompt draws from).
		reg.Register(&tomteSkillCreateTool{server: s, ctx: ctx})
		reg.Register(&tomteSkillUpdateTool{server: s, ctx: ctx})
		reg.Register(&tomteSkillDeleteTool{server: s, ctx: ctx})
	}
	// Tomte inspection (depth-0 and child, read-only).
	reg.Register(&tomteListTool{server: s})
	reg.Register(&tomteGetTool{server: s})
	reg.Register(&tomteSkillListTool{server: s})
	// P15 (D45): ephemeral visual preview (depth-0 and child).
	reg.Register(&htmlPreviewTool{server: s, threadID: ses.ThreadID, ctx: ctx})
	// Branch pushing, PR publishing + P12 (D42) PR linking & monitoring (depth-0 and child).
	reg.Register(&pushBranchTool{server: s, threadID: ses.ThreadID})
	reg.Register(&openPullRequestTool{server: s, threadID: ses.ThreadID})
	reg.Register(&linkPullRequestTool{server: s, threadID: ses.ThreadID})
	reg.Register(&unlinkPullRequestTool{server: s, threadID: ses.ThreadID})
	reg.Register(&listThreadPullRequestsTool{server: s, threadID: ses.ThreadID})
	reg.Register(&watchPullRequestTool{server: s, threadID: ses.ThreadID})
	reg.Register(&unwatchPullRequestTool{server: s, threadID: ses.ThreadID})
	// Linked companion repo / project discovery (depth-0 and child, read-only).
	reg.Register(&projectListTool{server: s})
	reg.Register(&projectReadTool{server: s})
	// Bounded loops: read-only inspection (depth-0 and child).
	reg.Register(&listLoopsTool{server: s, threadID: ses.ThreadID})
	reg.Register(&getLoopTool{server: s, threadID: ses.ThreadID})
	// P16 (D46): cross-thread interop & durable pending user questions (depth-0 and child).
	reg.Register(&threadListTool{server: s, threadID: ses.ThreadID})
	reg.Register(&threadReadTool{server: s})
	reg.Register(&threadSendTool{server: s, threadID: ses.ThreadID, ctx: ctx})
	reg.Register(&threadWaitTool{server: s, ctx: ctx})
	reg.Register(&threadInterruptTool{server: s, threadID: ses.ThreadID, ctx: ctx})
	reg.Register(&askUserTool{server: s, threadID: ses.ThreadID, sessionID: ses.ID, ctx: ctx})
	reg.Register(&pendingQuestionListTool{server: s, threadID: ses.ThreadID})
	reg.Register(&pendingQuestionRespondTool{server: s, threadID: ses.ThreadID})
	// P17 (D47): read-only worktree inspection (depth-0 and child).
	reg.Register(&worktreeStatusTool{server: s, threadID: ses.ThreadID})
	reg.Register(&worktreeListTool{server: s, threadID: ses.ThreadID, ctx: ctx})
	// P19 (D49): cross-thread search, merge-back, and editable follow-up queue (depth-0 and child).
	reg.Register(&threadSearchTool{server: s, threadID: ses.ThreadID})
	reg.Register(&threadMergeBackTool{server: s, threadID: ses.ThreadID, ctx: ctx})
	reg.Register(&queueListTool{server: s, threadID: ses.ThreadID})
	reg.Register(&queueReadTool{server: s, threadID: ses.ThreadID})
	reg.Register(&queueEditTool{server: s, threadID: ses.ThreadID})
	reg.Register(&queueCancelTool{server: s, threadID: ses.ThreadID})
	reg.Register(&queueReorderTool{server: s, threadID: ses.ThreadID})
	reg.Register(&queuePromoteToSteerTool{server: s, threadID: ses.ThreadID})
	// P20 (D50): collaborative inline browser tools (native + MCP harnesses).
	reg.Register(&previewStatusTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewOpenTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewCloseTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewNavigateTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewSnapshotTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewClickTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewTypeTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewHoverTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewPressTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewScrollTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewSelectTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewEvaluateTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewWaitForTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewResizeTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewSetAppearanceTool{server: s, threadID: ses.ThreadID})
	reg.Register(&previewDialogTool{server: s, threadID: ses.ThreadID})
}

// builtinWorkbenchToolNames returns the sorted list of Workbench tool names
// bridged to harnesses for the given depth (used by /api/v1/harnesses and
// /api/v1/threads/{id}/surface).
func (s *Server) builtinWorkbenchToolNames(child bool) []string {
	reg := toolpkg.NewRegistry()
	s.registerWorkbenchTools(context.Background(), Session{Child: child}, nil, "", reg)
	return reg.List()
}
