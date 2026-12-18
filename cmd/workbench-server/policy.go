package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

// Tiered policy (Task 3.1, policy contract v1): the product-side
// agentpolicy.Policy installation that replaces PassThrough in runSession.
// The classifier is a pure function of (mode, tool, args, workspace) —
// deterministic string-level analysis, no model judgment, no I/O (contract
// §1; Option B ruling, §2). The free tier is *matched*, never *confined*.

const (
	tierFree   = "free"
	tierDenied = "denied"
	tierHeld   = "held"
)

const (
	modeUnmanaged = "unmanaged"
	modeStandard  = "standard"
	modeManaged   = "managed"
)

// Rule ids are the audit trail (contract §1): every classification is
// event-logged with the rule that fired.
const (
	ruleReadInside = "read.inside"
	ruleReadEscape = "read.escape"
	// Unmanaged read of another checkout under the server data directory.
	// The thread worktree stays the write boundary.
	ruleReadShared       = "read.shared"
	ruleWriteInside      = "write.inside"
	ruleWriteEscape      = "write.escape"
	ruleExecCatastrophic = "exec.catastrophic"
	ruleExecInspect      = "exec.inspect"
	ruleExecGitRO        = "exec.gitro"
	ruleExecBuilds       = "exec.builds"
	ruleExecPush         = "exec.push"
	ruleExecRemote       = "exec.remote"
	ruleExecHTTP         = "exec.http"
	ruleExecOutsideWrite = "exec.outside_write"
	ruleExecDefault      = "exec.hold_default"
	ruleExecUnmanaged    = "exec.unmanaged"
	ruleUnclassified     = "unclassified"

	// Task 9.9 (tools contract §4): the native read/write tools, the external
	// network tools, the browser tools, and the MCP-registered tools.
	ruleGrepInside    = "grep.inside"
	ruleGrepEscape    = "grep.escape"
	ruleGrepShared    = "grep.shared"
	ruleGlobInside    = "glob.inside"
	ruleGlobEscape    = "glob.escape"
	ruleGlobShared    = "glob.shared"
	ruleListDirInside = "listdir.inside"
	ruleListDirEscape = "listdir.escape"
	ruleListDirShared = "listdir.shared"
	ruleEditInside    = "edit.inside"
	ruleEditEscape    = "edit.escape"
	ruleHTTPExternal  = "http.external"
	ruleHTTPUnmanaged = "http.unmanaged"
	ruleBrowserNav    = "browser.navigate"
	// Distinct from browser.navigate so an unattended navigation is visible
	// in the audit trail instead of looking like an approved hold.
	ruleBrowserNavUnmanaged = "browser.navigate.unmanaged"
	ruleBrowserSnap         = "browser.snapshot"
	ruleBrowserClick        = "browser.click"
	ruleBrowserType         = "browser.type"
	ruleMCPHeld             = "mcp.held"
	ruleMCPFree             = "mcp.free"
	// Structured non-force publish for this thread's branch only. Held in
	// standard and managed modes (operator review required before pushing or
	// opening a PR); free only in unmanaged mode. Shell git push stays held in
	// every mode so the agent cannot push arbitrary refs or force-push.
	rulePushBranch      = "branch.push"
	ruleOpenPullRequest = "pull_request.open"
	// Generic ACP harness permission prompt (e.g. acp.other) allowed in
	// unmanaged mode after secret/git-push screening; standard and managed
	// keep unknown acp.* effects held for operator review.
	ruleACPUnmanaged = "acp.unmanaged"
	// D56: guarded unsandboxed host execution — held for operator approval in
	// managed and standard modes, runs freely in unmanaged mode (except
	// catastrophic internal-state/block-device access which is hard-denied and
	// git push which stays held across all modes).
	ruleHostExec             = "host.exec"
	ruleHostExecUnmanaged    = "host.exec.unmanaged"
	ruleHostExecCatastrophic = "host.exec.catastrophic"
	// D57: ruleHostExecElevated / …Invalid / …Unavailable are declared in
	// host_exec_elevated.go next to the lifecycle they gate.
)

// Fixed reason strings from the contract (§6); the model receives the deny
// reasons prefixed "policy denied: " by the engine seam.
const (
	reasonReadEscape  = "read tool is workspace-confined (resolvePath rejects this path); reading outside the worktree is not an effect the tool can produce"
	reasonWriteEscape = "write tool is workspace-confined (resolvePath rejects this path); to write outside the worktree use exec — the operator will be asked"
	reasonExecPush    = "git push — remote write"
	reasonExecRemote  = "remote operation"
	reasonExecHTTP    = "external network"
	reasonExecDefault = "unmatched command — operator review"

	// Task 9.9 (tools contract §4): the workspace-escape denials mirror
	// read.escape / write.escape; the external-network holds name the effect.
	reasonGrepEscape    = "grep tool is workspace-confined; searching outside the worktree is not an effect the tool can produce"
	reasonGlobEscape    = "glob tool is workspace-confined; matching outside the worktree is not an effect the tool can produce"
	reasonListDirEscape = "list-dir tool is workspace-confined; listing outside the worktree is not an effect the tool can produce"
	reasonEditEscape    = "edit tool is workspace-confined (resolvePath rejects this path); to edit outside the worktree use exec — the operator will be asked"
)

// classify is the tier table (contract §6): most-specific-first, first match
// wins, unclassified defaults to held — never free.
func classify(mode, tool string, args map[string]any, ws string) (tier, rule, reason string) {
	return classifyWithArtifacts(mode, tool, args, ws, "")
}

func classifyWithArtifacts(mode, tool string, args map[string]any, ws, artifactsDir string) (tier, rule, reason string) {
	return classifyWithContext(mode, tool, args, ws, artifactsDir, nil)
}

func classifyWithContext(mode, tool string, args map[string]any, ws, artifactsDir string, companions []harness.CompanionRoot) (tier, rule, reason string) {
	return classifyFull(mode, tool, args, ws, artifactsDir, companions, false)
}

// classifyFull is the tier table. opsdConfigured (D57) is static
// configuration — whether HIRDFORGE_WORKBENCH_OPSD_SOCKET is set — passed in
// by tieredPolicy so the classifier stays a pure function with no I/O.
// Liveness of opsd is checked in Execute, never here.
func classifyFull(mode, tool string, args map[string]any, ws, artifactsDir string, companions []harness.CompanionRoot, opsdConfigured bool) (tier, rule, reason string) {
	switch tool {
	case projectListToolName:
		return tierFree, "project.list", ""
	case projectReadToolName:
		return tierFree, "project.read", ""
	case "task":
		// Phase 5: spawning a child session is free in every mode. The
		// spawn itself writes nothing (the child thread row + worktree
		// are server lifecycle, event-logged); every effect the child
		// produces classifies separately under the child's own policy in
		// the child's worktree. Holding the spawn would put a vote on a
		// non-effect — the vote belongs on the child's holds (which
		// escalate per Task 5.2).
		return tierFree, "task.spawn", ""
	case "task_status":
		// P11 (D41): reading this thread's own child-task record is a read of
		// server state, not an effect on the workspace. Holding it would put a
		// vote on the parent asking "is my child done".
		return tierFree, "task.status", ""
	case "task_cancel":
		// Stopping one of this thread's own children is the *less* invasive
		// action available on a child, and it is the same terminal transition
		// an operator's Stop button makes. Holding it would make the approval
		// queue the only way to stop a runaway child.
		return tierFree, "task.cancel", ""
	case linkPullRequestToolName:
		return tierFree, "pr.link", ""
	case unlinkPullRequestToolName:
		return tierFree, "pr.unlink", ""
	case listThreadPullRequestsToolName:
		return tierFree, "pr.list", ""
	case threadListToolName:
		return tierFree, "interop.thread_list", ""
	case threadReadToolName:
		return tierFree, "interop.thread_read", ""
	case threadWaitToolName:
		return tierFree, "interop.thread_wait", ""
	case askUserToolName:
		return tierFree, "question.ask", ""
	case "todo":
		// The externalized plan (M6) lives in per-session RAM only — no
		// workspace, network, or cross-thread effect — so it is free in every
		// mode. Holding it would put a vote on the model pinning its own plan.
		return tierFree, "plan.todo", ""
	case pendingQuestionListToolName:
		return tierFree, "question.list", ""
	case threadSendToolName, threadInterruptToolName, pendingQuestionRespondToolName:
		if mode == modeUnmanaged {
			return tierFree, "interop.unmanaged", ""
		}
		return tierHeld, "interop.cross_project", "cross-project thread interop (" + tool + ") — operator review"
	case worktreeStatusToolName:
		return tierFree, "workspace.status", ""
	case worktreeListToolName:
		return tierFree, "workspace.list", ""
	case threadLaunchToolName, worktreeHandoffToolName:
		if mode == modeUnmanaged {
			return tierFree, "workspace.mutate.unmanaged", ""
		}
		return tierHeld, "workspace.mutate", "workspace mutation (" + tool + ") — operator review"
	case threadSearchToolName:
		return tierFree, "thread.search", ""
	case promoteToProjectToolName:
		return classifyPromoteToProject(mode, args)
	case tomteListToolName, tomteGetToolName, tomteSkillListToolName:
		return tierFree, "tomte.read", ""
	case tomteCreateToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte.create.unmanaged", ""
		}
		return tierHeld, "tomte.create", tomteCreateReason(args)
	case tomteSkillCreateToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte_skill.create.unmanaged", ""
		}
		return tierHeld, "tomte_skill.create", tomteSkillCreateReason(args)
	case tomteUpdateToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte.update.unmanaged", ""
		}
		return tierHeld, "tomte.update", tomteUpdateReason(args)
	case tomteSkillUpdateToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte_skill.update.unmanaged", ""
		}
		return tierHeld, "tomte_skill.update", tomteSkillUpdateReason(args)
	case tomteDeleteToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte.delete.unmanaged", ""
		}
		return tierHeld, "tomte.delete", "delete tomte " + tomteIDFromArgs(args)
	case tomteSkillDeleteToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte_skill.delete.unmanaged", ""
		}
		return tierHeld, "tomte_skill.delete", "delete tomte skill " + skillIDFromArgsOrEmpty(args)
	case tomtePauseToolName, tomteWakeToolName, tomteRunToolName:
		if mode == modeUnmanaged {
			return tierFree, "tomte.lifecycle.unmanaged", ""
		}
		return tierHeld, "tomte.lifecycle", strings.TrimPrefix(tool, "tomte_") + " tomte " + tomteIDFromArgs(args)
	// P20 (D50): collaborative inline browser policy rules.
	case previewStatusToolName, previewSnapshotToolName, previewWaitForToolName:
		return tierFree, "preview.read", ""
	case previewCloseToolName, previewResizeToolName, previewSetAppearanceToolName:
		return tierFree, "preview.view", ""
	case previewOpenToolName:
		if mode == modeUnmanaged || isLoopbackPreviewURL(argString(args, "url")) {
			return tierFree, "preview.open.local", ""
		}
		return tierHeld, "preview.open.external", "collaborative browser open external URL: " + argString(args, "url")
	case previewNavigateToolName:
		act := strings.ToLower(strings.TrimSpace(argString(args, "action")))
		if mode == modeUnmanaged || act == "back" || act == "forward" || act == "reload" || isLoopbackPreviewURL(argString(args, "url")) {
			return tierFree, "preview.navigate.local", ""
		}
		return tierHeld, "preview.navigate.external", "collaborative browser navigate external URL: " + argString(args, "url")
	case previewClickToolName, previewTypeToolName, previewHoverToolName, previewPressToolName,
		previewScrollToolName, previewSelectToolName, previewEvaluateToolName, previewDialogToolName:
		if mode == modeUnmanaged {
			return tierFree, "preview.interact.unmanaged", ""
		}
		return tierHeld, "preview.interact", "collaborative browser action (" + tool + ") — operator review"
	case queueListToolName, queueReadToolName:
		return tierFree, "queue.read", ""
	case threadForkToolName:
		if mode == modeUnmanaged {
			return tierFree, "thread.fork.unmanaged", ""
		}
		return tierHeld, "thread.fork", "fork thread into a new worktree — operator review"
	case threadMergeBackToolName, queueEditToolName, queueCancelToolName, queueReorderToolName, queuePromoteToSteerToolName:
		if mode == modeUnmanaged {
			return tierFree, "interop.unmanaged", ""
		}
		return tierHeld, "interop.cross_project", "cross-project thread operation (" + tool + ") — operator review"
	case watchPullRequestToolName:
		return tierFree, "pr.watch", ""
	case unwatchPullRequestToolName:
		return tierFree, "pr.unwatch", ""
	case requestSecretToolName:
		// P14 (D43 §5): request_secret only opens a private operator prompt;
		// the operator's Submit click is the authorization boundary.
		return tierFree, "secret.request", ""
	case hostExecToolName:
		// D56: host_exec runs outside the Landlock worktree sandbox on the
		// Workbench host. Catastrophic targets and forbidden env injections
		// are ALWAYS hard-denied, and git push stays held across all modes
		// (matching exec / acp.*). Managed and standard modes hold every
		// remaining call for explicit operator approval; unmanaged runs it.
		cmd := argString(args, "command")
		if why := hostExecCatastrophic(cmd, argString(args, "cwd")); why != "" {
			return tierDenied, ruleHostExecCatastrophic, why
		}
		if _, err := parseHostExecSecretEnv(args); err != nil {
			return tierDenied, ruleHostExecCatastrophic, err.Error()
		}
		elev, runAs, err := parseHostExecElevation(args)
		if err != nil {
			return tierDenied, ruleHostExecElevatedInvalid, err.Error()
		}
		if elev {
			if !opsdConfigured {
				return tierDenied, ruleHostExecElevatedUnavailable,
					"elevated host execution is not configured on this host (" + envOpsdSocket + " unset)"
			}
			if why := hostexec.CatastrophicElevated(cmd, argString(args, "cwd")); why != "" {
				return tierDenied, ruleHostExecCatastrophic, why
			}
			// Display integrity: a command or cwd the approver cannot see
			// faithfully is refused before it reaches any approval surface.
			if verr := hostexec.ValidateCommand(strings.TrimSpace(cmd)); verr != nil {
				return tierDenied, ruleHostExecElevatedInvalid, verr.Error()
			}
			if c := strings.TrimSpace(argString(args, "cwd")); c != "" {
				if verr := hostexec.ValidateDisplayPath(c); verr != nil {
					return tierDenied, ruleHostExecElevatedInvalid, verr.Error()
				}
			}
			if kerr := hostexec.ValidateSecretEnvKeys(hostexec.SortedKeys(mustSecretEnv(args))); kerr != nil {
				return tierDenied, ruleHostExecElevatedInvalid, kerr.Error()
			}
			// D57: held in EVERY mode — managed, standard AND unmanaged. Never
			// free, and checked before the git-push and unmanaged shortcuts.
			return tierHeld, ruleHostExecElevated, hostExecElevatedHoldReason(runAs, args)
		}
		if mentionsGitPush(cmd) {
			return tierHeld, ruleExecPush, reasonExecPush
		}
		if mode == modeUnmanaged {
			return tierFree, ruleHostExecUnmanaged, ""
		}
		return tierHeld, ruleHostExec, hostExecHoldReason(args)
	case listScheduledTasksToolName:
		return tierFree, "schedule.list", ""
	case listLoopsToolName:
		return tierFree, "loop.list", ""
	case getLoopToolName:
		return tierFree, "loop.get", ""
	case startLoopToolName:
		if mode == modeUnmanaged {
			return tierFree, "loop.start.unmanaged", ""
		}
		return tierHeld, "loop.start", "start bounded loop on thread"
	case cancelLoopToolName:
		if mode == modeUnmanaged {
			return tierFree, "loop.cancel.unmanaged", ""
		}
		return tierHeld, "loop.cancel", "cancel bounded loop"
	case htmlPreviewToolName:
		// P15 (D45 §5): ephemeral headless Chromium preview is tierFree in
		// every mode (local image paths are strictly workspace-confined).
		return tierFree, "artifact.preview", ""
	case htmlRenderToolName:
		// P15 (D45 §5): publishing a sandboxed offline HTML visual artifact is
		// tierFree in every mode (depth-0 only, CSP connect-src 'none').
		return tierFree, "artifact.render", ""
	case scheduleTaskToolName:
		if mode == modeUnmanaged {
			return tierFree, "schedule.create.unmanaged", ""
		}
		return tierHeld, "schedule.create", "create persistent scheduled task"
	case updateScheduledTaskToolName:
		if mode == modeUnmanaged {
			return tierFree, "schedule.update.unmanaged", ""
		}
		return tierHeld, "schedule.update", "update scheduled task " + argString(args, "scheduledTaskId")
	case deleteScheduledTaskToolName:
		if mode == modeUnmanaged {
			return tierFree, "schedule.delete.unmanaged", ""
		}
		return tierHeld, "schedule.delete", "delete scheduled task " + argString(args, "scheduledTaskId")
	case runScheduledTaskNowToolName:
		if mode == modeUnmanaged {
			return tierFree, "schedule.run.unmanaged", ""
		}
		return tierHeld, "schedule.run", "run scheduled task " + argString(args, "taskId")
	case "read":
		return classifyReadWithCompanions(mode, ws, artifactsDir, companions, args)
	case "write":
		p := argString(args, "path")
		if pathInsideWS(ws, p) || pathInsideCompanion(companions, p, true) {
			if mode == modeUnmanaged {
				return tierFree, ruleWriteInside, ""
			}
			return tierHeld, ruleWriteInside, "file edit: " + p
		}
		if pathInsideCompanion(companions, p, false) {
			return tierDenied, ruleWriteEscape, "companion repository is attached read-only; switch it to read-write to edit " + p
		}
		return tierDenied, ruleWriteEscape, reasonWriteEscape
	case "exec":
		return classifyExec(mode, argString(args, "command"), ws)
	case "grep", "glob", "list-dir":
		// Empty path = the whole workspace (these tools' default), so empty
		// classifies inside — unlike read, whose path is required.
		inside, shared := pathScopeWithCompanions(mode, ws, artifactsDir, companions, argString(args, "path"), true)
		if !inside && !shared {
			return tierDenied, escapeRule(tool), escapeReason(tool)
		}
		if shared {
			return tierFree, sharedRule(tool), ""
		}
		return tierFree, insideRule(tool), ""
	case "edit":
		p := argString(args, "path")
		if pathInsideWS(ws, p) || pathInsideCompanion(companions, p, true) {
			if mode == modeUnmanaged {
				return tierFree, ruleEditInside, ""
			}
			return tierHeld, ruleEditInside, "file edit: " + p
		}
		if pathInsideCompanion(companions, p, false) {
			return tierDenied, ruleEditEscape, "companion repository is attached read-only; switch it to read-write to edit " + p
		}
		return tierDenied, ruleEditEscape, reasonEditEscape
	case "http":
		// Unmanaged runs unattended, including the http tool. Standard and
		// managed still hold every external fetch.
		if mode == modeUnmanaged {
			return tierFree, ruleHTTPUnmanaged, ""
		}
		return tierHeld, ruleHTTPExternal, reasonExecHTTP
	case "browser-navigate":
		if mode == modeUnmanaged {
			return tierFree, ruleBrowserNavUnmanaged, ""
		}
		return tierHeld, ruleBrowserNav, "external network: browser navigation to " + argString(args, "url")
	case "browser-snapshot":
		return tierFree, ruleBrowserSnap, ""
	case "browser-click":
		if mode == modeUnmanaged {
			return tierFree, ruleBrowserClick, ""
		}
		return tierHeld, ruleBrowserClick, "browser click: " + argString(args, "selector")
	case "browser-type":
		if mode == modeUnmanaged {
			return tierFree, ruleBrowserType, ""
		}
		return tierHeld, ruleBrowserType, "browser type: " + argString(args, "selector")
	case "push-branch":
		// Wave 3.7 publish-tool hardening: agent-initiated remote publish is
		// explicitly held in standard and managed modes so an agent cannot push
		// to a remote without operator approval. Deliberate operator UI Git HTTP
		// endpoints (/git/push-branch) do not pass through tieredPolicy and
		// remain instant. Unmanaged mode permits non-force thread-branch push;
		// shell git push stays held in every mode.
		if mode == modeUnmanaged {
			return tierFree, rulePushBranch, ""
		}
		return tierHeld, rulePushBranch, "push thread branch to remote — operator review"
	case "open-pull-request":
		// Wave 3.7 publish-tool hardening: agent-initiated PR creation (which
		// also pushes to the remote) is explicitly held in standard and managed
		// modes. Deliberate operator UI Git HTTP endpoints (/git/open-pull-request)
		// remain instant. Unmanaged mode permits non-force thread-branch PR
		// opening; shell git push stays held in every mode.
		if mode == modeUnmanaged {
			return tierFree, ruleOpenPullRequest, ""
		}
		return tierHeld, ruleOpenPullRequest, "push branch and open pull request — operator review"
	default:
		if strings.HasPrefix(tool, "acp.") {
			return classifyACPUnmapped(mode, args)
		}
		return tierHeld, ruleUnclassified, "unclassified effect — operator review"
	}
}

// insideRule / escapeRule / escapeReason map the three workspace-scoped
// read tools (grep/glob/list-dir) to their per-tool rule ids and reasons.
func insideRule(tool string) string {
	switch tool {
	case "grep":
		return ruleGrepInside
	case "glob":
		return ruleGlobInside
	default:
		return ruleListDirInside
	}
}

func sharedRule(tool string) string {
	switch tool {
	case "grep":
		return ruleGrepShared
	case "glob":
		return ruleGlobShared
	case "read":
		return ruleReadShared
	default:
		return ruleListDirShared
	}
}

// classifyRead allows every path, or denies the whole call. A path inside
// the thread worktree is the usual read. An unmanaged read may also enter
// the server's other project checkouts and thread worktrees. One path
// outside both denies the call, including a credential file sitting inside
// a checkout.
func pathInsideCompanion(companions []harness.CompanionRoot, p string, writableOnly bool) bool {
	if strings.TrimSpace(p) == "" || agentpolicy.SecretFragment(p) != "" {
		return false
	}
	for _, cr := range companions {
		if writableOnly && !cr.Writable {
			continue
		}
		if strings.TrimSpace(cr.Path) == "" {
			continue
		}
		// Write checks (writableOnly) are symlink-aware; read scope stays
		// lexical so linked dependency trees remain readable.
		if writableOnly {
			if pathInsideWS(cr.Path, p) {
				return true
			}
		} else if pathInsideWSLexical(cr.Path, p) {
			return true
		}
	}
	return false
}

func classifyRead(mode, ws, artifactsDir string, args map[string]any) (tier, rule, reason string) {
	return classifyReadWithCompanions(mode, ws, artifactsDir, nil, args)
}

func classifyReadWithCompanions(mode, ws, artifactsDir string, companions []harness.CompanionRoot, args map[string]any) (tier, rule, reason string) {
	paths := effectPaths(args)
	if len(paths) == 0 {
		return tierDenied, ruleReadEscape, reasonReadEscape
	}
	shared := false
	for _, p := range paths {
		inside, isShared := pathScopeWithCompanions(mode, ws, artifactsDir, companions, p, false)
		if !inside && !isShared {
			return tierDenied, ruleReadEscape, reasonReadEscape
		}
		if isShared {
			shared = true
		}
	}
	if shared {
		return tierFree, ruleReadShared, ""
	}
	return tierFree, ruleReadInside, ""
}

// pathScope reports whether p is inside the worktree (or this thread's own
// read-only artifacts directory) or, in unmanaged, a shared project/worktree
// path. emptyInside treats "" as the worktree, which is the grep/glob/list-dir
// default. read passes false: a missing path is not a read.
func pathScope(mode, ws, artifactsDir, p string, emptyInside bool) (inside, shared bool) {
	return pathScopeWithCompanions(mode, ws, artifactsDir, nil, p, emptyInside)
}

func pathScopeWithCompanions(mode, ws, artifactsDir string, companions []harness.CompanionRoot, p string, emptyInside bool) (inside, shared bool) {
	if emptyInside && strings.TrimSpace(p) == "" {
		return true, false
	}
	// Read scope starts lexical: auto-linked dependency trees (node_modules
	// -> base repo) must stay readable, so a path under the worktree is not
	// required to resolve under it. But it must resolve somewhere this
	// project owns (readTargetAllowed): a symlink committed to the repo, or
	// shipped in a dependency, that points at ~/.ssh is otherwise a free
	// read of anything on disk. Mutations use the stricter pathInsideWS.
	//
	// Unmanaged mode skips the resolution: there a command can read the
	// same file anyway, and refusing the read tool alone is noise.
	if pathInsideWSLexical(ws, p) {
		if mode == modeUnmanaged || readTargetAllowed(ws, companions, p) {
			return true, false
		}
		return false, false
	}
	if pathInsideCompanion(companions, p, false) {
		return true, false
	}
	if agentpolicy.ThreadArtifactRead(ws, p) || agentpolicy.ArtifactDirRead(artifactsDir, ws, p) || agentpolicy.HarnessMCPRead(ws, artifactsDir, p) {
		return true, false
	}
	if agentpolicy.UnmanagedSharedReadWithArtifacts(mode, ws, artifactsDir, p) {
		return false, true
	}
	return false, false
}

// effectPaths is the path plus any extra paths the ACP driver attached
// when one permission names several directories. Blank pieces are dropped.
func effectPaths(args map[string]any) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(argString(args, "path"))
	for _, p := range strings.Split(argString(args, "paths"), "\n") {
		add(p)
	}
	return out
}

func escapeRule(tool string) string {
	switch tool {
	case "grep":
		return ruleGrepEscape
	case "glob":
		return ruleGlobEscape
	default:
		return ruleListDirEscape
	}
}

func escapeReason(tool string) string {
	switch tool {
	case "grep":
		return reasonGrepEscape
	case "glob":
		return reasonGlobEscape
	default:
		return reasonListDirEscape
	}
}

// classifyEffect classifies one effect: an MCP-registered tool by the turn's
// discovery result (tools contract §4 — free only when its server is
// allowlisted AND the mode is unmanaged; otherwise held), everything else by
// the tier table.
func (p *tieredPolicy) classifyEffect(e agentpolicy.Effect) (tier, rule, reason string) {
	switch e.Tool {
	case threadSendToolName, threadInterruptToolName, pendingQuestionRespondToolName,
		threadMergeBackToolName, queueEditToolName, queueCancelToolName, queueReorderToolName, queuePromoteToSteerToolName:
		if p.mode == modeUnmanaged {
			return tierFree, "interop.unmanaged", ""
		}
		targetID := strings.TrimSpace(argString(e.Args, "targetThreadId"))
		if targetID == "" {
			targetID = strings.TrimSpace(argString(e.Args, "target_thread_id"))
		}
		if targetID == "" {
			targetID = strings.TrimSpace(argString(e.Args, "threadId"))
		}
		if targetID == "" {
			targetID = strings.TrimSpace(argString(e.Args, "thread_id"))
		}
		sourceID := ""
		if e.Tool == threadMergeBackToolName {
			sourceID = strings.TrimSpace(argString(e.Args, "sourceThreadId"))
			if sourceID == "" {
				sourceID = strings.TrimSpace(argString(e.Args, "source_thread_id"))
			}
		}
		targetOK := targetID == "" || (p.sameProject != nil && p.sameProject(targetID))
		sourceOK := sourceID == "" || (p.sameProject != nil && p.sameProject(sourceID))
		if targetOK && sourceOK {
			return tierFree, "interop.same_project", ""
		}
		return tierHeld, "interop.cross_project", "cross-project thread interop (" + e.Tool + ") — operator review"
	}
	if server, ok := p.mcpTools[e.Tool]; ok {
		if p.mcpAllowed[server] && p.mode == modeUnmanaged {
			return tierFree, ruleMCPFree, ""
		}
		return tierHeld, ruleMCPHeld, "MCP tool " + e.Tool + " (server " + server + ") — operator review"
	}
	return classifyFull(p.mode, e.Tool, e.Args, p.workspace, p.artifactsDir, p.companions, p.opsdConfigured)
}

// classifyACPUnmapped classifies generic ACP permission asks (such as
// acp.other) that did not carry a shell command, file path, or recognized
// built-in Workbench MCP tool name. Catastrophic secret fragments are always
// denied and git push stays held in every mode. In unmanaged mode (unattended),
// remaining acp.* prompts run freely; standard and managed keep them held.
func classifyACPUnmapped(mode string, args map[string]any) (tier, rule, reason string) {
	if len(args) > 0 {
		if raw, err := json.Marshal(args); err == nil {
			s := string(raw)
			if frag := agentpolicy.SecretFragment(s); frag != "" {
				return tierDenied, ruleExecCatastrophic, "credential path access: " + frag
			}
		}
		// The push screen reads the argument values, not their JSON encoding:
		// in JSON a tab or newline between the two words is the two characters
		// `\t` / `\n`, which is not whitespace.
		if anyStringValue(args, mentionsGitPush) {
			return tierHeld, ruleExecPush, reasonExecPush
		}
	}
	if mode == modeUnmanaged {
		return tierFree, ruleACPUnmanaged, ""
	}
	return tierHeld, ruleUnclassified, "unclassified effect — operator review"
}

// anyStringValue reports whether fn holds for any string nested in v.
func anyStringValue(v any, fn func(string) bool) bool {
	switch x := v.(type) {
	case string:
		return fn(x)
	case map[string]any:
		for _, e := range x {
			if anyStringValue(e, fn) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if anyStringValue(e, fn) {
				return true
			}
		}
	}
	return false
}

// gitPushRE matches `git ... push` with any run of whitespace and any global
// options (-C dir, -c k=v, --git-dir=x, --no-pager) between the two words.
var gitPushRE = regexp.MustCompile(`(?i)\bgit(?:\s+-c\s+\S+|\s+--?[\w-]+(?:=\S+)?)*\s+push\b`)

// mentionsGitPush is the string-level "git push stays held in every mode"
// screen used where a command is not token-parsed: the unmanaged upgrade,
// host_exec, and unmapped ACP effects. The literal `"git push"` substring it
// replaces was defeated by a second space, a tab, or `git -C . push`.
//
// It is a screen, not a parser: a shell can still spell a push this cannot
// see (`g=git; $g push`, an alias, a script). In unmanaged mode the operator
// has chosen to let commands run unreviewed, and this catches the plain
// spellings; it is not a guarantee that no push can happen there.
func mentionsGitPush(cmd string) bool {
	return gitPushRE.MatchString(cmd)
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return s
}

// pathInsideWS reports whether p resolves under ws the way the engine's
// resolvePath resolves tool paths (relative joins to the workspace root,
// absolute as-is), AND stays under ws after symlink resolution. A path that
// lexically sits under ws but traverses a symlink leaving it (an auto-linked
// node_modules pointing at the base repo) is NOT inside: mutations through it
// must not be classified as workspace-local. Best-effort analysis (contract
// §6): the guarantee is *matched*, not *confined*.
func pathInsideWS(ws, p string) bool {
	if !pathInsideWSLexical(ws, p) {
		return false
	}
	abs := lexicalAbs(ws, p)
	root := filepath.Clean(ws)
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		// Workspace root does not exist yet; nothing to resolve through.
		return true
	}
	resolved := evalNearestAncestor(abs)
	return resolved == resolvedRoot || strings.HasPrefix(resolved, resolvedRoot+string(os.PathSeparator))
}

// readTargetAllowed reports whether a path lexically under the worktree
// still points, after symlink resolution, at something this project owns:
// the worktree itself, the project's primary checkout (where the server
// links dependency trees from), or a companion root.
func readTargetAllowed(ws string, companions []harness.CompanionRoot, p string) bool {
	resolved := evalNearestAncestor(lexicalAbs(ws, p))
	under := func(root string) bool {
		if root == "" {
			return false
		}
		r, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			return false
		}
		return resolved == r || strings.HasPrefix(resolved, r+string(os.PathSeparator))
	}
	if _, err := os.Lstat(filepath.Clean(ws)); err != nil {
		// The worktree does not exist (yet): nothing can resolve through it.
		return true
	}
	if under(ws) || under(primaryCheckoutRoot(ws)) {
		return true
	}
	for _, c := range companions {
		if under(c.Path) {
			return true
		}
	}
	return false
}

// primaryCheckoutRoot is the main checkout a linked worktree belongs to,
// read from the worktree's .git file ("gitdir: <repo>/.git/worktrees/<n>").
// Empty when ws is itself a primary checkout, or is not a linked worktree.
func primaryCheckoutRoot(ws string) string {
	raw, err := os.ReadFile(filepath.Join(ws, ".git"))
	if err != nil {
		return "" // a directory (primary checkout) or absent
	}
	line := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
	gitdir, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(ws, gitdir)
	}
	marker := string(os.PathSeparator) + ".git" + string(os.PathSeparator) + "worktrees" + string(os.PathSeparator)
	i := strings.LastIndex(filepath.Clean(gitdir)+string(os.PathSeparator), marker)
	if i <= 0 {
		return ""
	}
	return filepath.Clean(gitdir)[:i]
}

func lexicalAbs(ws, p string) string {
	p = strings.TrimSpace(p)
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(ws, p))
}

// pathInsideWSLexical is the string-only containment check (read scope).
func pathInsideWSLexical(ws, p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || strings.HasPrefix(p, "~") {
		return false
	}
	abs := lexicalAbs(ws, p)
	root := filepath.Clean(ws)
	return abs == root || strings.HasPrefix(abs, root+string(os.PathSeparator))
}

// evalNearestAncestor resolves symlinks on the longest existing prefix of abs
// and re-appends the not-yet-existing remainder.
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

// --- exec classification (contract §6, X0–X6) --------------------------------

// classifyExec is the exec tier. Standard and managed keep the historical
// table, plus workspace-local cd and flag-only date/pwd (inspection).
// Unmanaged runs the command: a held exec becomes free, except git push
// (still held, including when it is hidden inside $()) and anything
// catastrophic (still denied). The http tool and browser navigation are
// not exec; unmanaged frees them, and standard and managed still hold them.
func classifyExec(mode, cmd, ws string) (tier, rule, reason string) {
	trimmed := strings.TrimSpace(cmd)
	if why := execCatastrophic(trimmed); why != "" {
		return tierDenied, ruleExecCatastrophic, why
	}
	tier, rule, reason = classifyExecBody(mode, cmd, ws)
	if unmanagedExecRuns(mode, trimmed, tier, rule) {
		return tierFree, ruleExecUnmanaged, ""
	}
	// A free command that merely contains the words "git push" (echo git
	// push) stays held. An actual git push is already ruleExecPush.
	if tier == tierFree && mentionsGitPush(trimmed) {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	return tier, rule, reason
}

// unmanagedExecRuns is the unmanaged upgrade. It applies only to a hold,
// never to a denial, and never to git push. An empty command stays held.
func unmanagedExecRuns(mode, cmd, tier, rule string) bool {
	if mode != modeUnmanaged || tier != tierHeld || rule == ruleExecPush {
		return false
	}
	if strings.TrimSpace(cmd) == "" {
		return false
	}
	return !mentionsGitPush(cmd)
}

func classifyExecBody(mode, cmd, ws string) (tier, rule, reason string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	// Command substitution and subshells are unparseable at string level
	// (contract §6.1: they fall to X6, never to a free pattern).
	if strings.ContainsAny(cmd, "`$()") {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	// X0 on the whole command first (most specific: denied beats every
	// tier, in every mode).
	if reason := execCatastrophic(cmd); reason != "" {
		return tierDenied, ruleExecCatastrophic, reason
	}
	// Held segments are ranked most-specific-first (X2 > X3 > X4 > X5 > X6);
	// free segments combine with the weakest free rule governing (builds >
	// gitro > inspect).
	heldRank := map[string]int{
		ruleExecPush:         1,
		ruleExecRemote:       2,
		ruleExecHTTP:         3,
		ruleExecOutsideWrite: 4,
		ruleExecDefault:      99, // the catch-all loses to any specific rule
	}
	var heldRule, heldReason string
	bestFree := ruleExecInspect
	hasBuilds := false
	for _, seg := range splitSegments(cmd) {
		t, r, why := classifySegment(mode, seg, ws)
		switch t {
		case tierDenied:
			return tierDenied, r, why
		case tierHeld:
			if heldRule == "" || heldRank[r] < heldRank[heldRule] {
				heldRule, heldReason = r, why
			}
		default:
			switch r {
			case ruleExecGitRO:
				bestFree = ruleExecGitRO
			case ruleExecBuilds:
				bestFree = ruleExecBuilds
				hasBuilds = true
			}
		}
	}
	if heldRule != "" {
		return tierHeld, heldRule, heldReason
	}
	if hasBuilds && mode == modeManaged {
		return tierHeld, ruleExecBuilds, "build/test: " + cmd
	}
	return tierFree, bestFree, ""
}

// splitSegments breaks a command into top-level segments on the shell
// separators ; | & (including && / ||) and newlines. Quotes and backslash
// escapes are honored, so a pattern like 'grafana\|prometheus' stays one segment.
func splitSegments(cmd string) []string {
	var segs []string
	var b strings.Builder
	inSingle, inDouble := false, false
	flush := func() {
		if seg := strings.TrimSpace(b.String()); seg != "" {
			segs = append(segs, seg)
		}
		b.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if c == '\\' && !inSingle && i+1 < len(cmd) {
			b.WriteByte(c)
			i++
			b.WriteByte(cmd[i])
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			b.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			b.WriteByte(c)
			continue
		}
		if !inSingle && !inDouble && (c == ';' || c == '\n' || c == '&' || c == '|') {
			if (c == '&' || c == '|') && i+1 < len(cmd) && cmd[i+1] == c {
				i++
			}
			flush()
			continue
		}
		b.WriteByte(c)
	}
	flush()
	if len(segs) == 0 {
		segs = []string{cmd}
	}
	return segs
}

// execCatastrophic is the X0 substring set (contract §6): credential paths,
// block-device writes. Returns the reason, or "" when not catastrophic.
// rm is checked per segment (rmSegment) because it needs token structure.
func execCatastrophic(cmd string) string {
	// Credential paths plus the server database and the mounted CLI logins.
	// An unmanaged shell runs a held command, so naming state.sqlite or
	// auth.json has to be a denial here, not a hold the upgrade would free.
	if frag := agentpolicy.SecretFragment(cmd); frag != "" {
		return "credential path access: " + frag
	}
	low := strings.ToLower(cmd)
	if strings.Contains(low, "mkfs") {
		return "write to a block device"
	}
	if strings.Contains(low, "of=/dev/") && !strings.Contains(low, "of=/dev/null") {
		return "write to a block device"
	}
	return ""
}

func classifySegment(mode, seg, ws string) (tier, rule, reason string) {
	toks := strings.Fields(seg)
	i := 0
	for i < len(toks) && isEnvAssign(toks[i]) {
		i++
	}
	if i >= len(toks) {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	base := toks[i]
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	toks = toks[i+1:]
	// X5: a redirection whose target resolves outside the workspace.
	if target, ok := outsideRedirect(toks, ws); ok {
		return tierHeld, ruleExecOutsideWrite, "write outside the worktree: " + target
	}
	switch base {
	case "ls", "find":
		return inspectSegment(toks, ws)
	case "grep", "rg":
		return grepSegment(toks, ws)
	case "date", "pwd":
		// Bare date/pwd (and flag-only forms) are inspection. A non-flag
		// argument stays held: date -d takes a string, pwd does not take a path.
		return flagOnlyInspect(toks)
	case "cd":
		// Models prefix inspection with `cd <worktree> &&`. A cd whose single
		// path is inside the workspace is inspection. No target (cd, cd -)
		// leaves the worktree; more than one path, or a path outside it, stays
		// held in standard and managed. Unmanaged still upgrades that hold.
		return cdSegment(toks, ws)
	case "head", "tail", "wc":
		// head -50 and wc -l read stdin. A path argument still has to be
		// inside the workspace. Bare cat stays held.
		if !hasPathToken(nonRedirectTokens(toks)) {
			return tierFree, ruleExecInspect, ""
		}
		fallthrough
	case "cat":
		if hasPathToken(nonRedirectTokens(toks)) {
			if t, r, why := inspectSegment(nonRedirectTokens(toks), ws); t == tierFree {
				return tierFree, r, why
			}
		}
		return tierHeld, ruleExecDefault, reasonExecDefault
	case "echo":
		// echo --- is how models separate git status from git log. A
		// redirection is a write and stays held.
		if segmentWrites(toks) {
			return tierHeld, ruleExecDefault, reasonExecDefault
		}
		return tierFree, ruleExecInspect, ""
	case "git":
		return gitSegment(toks)
	case "go":
		return goSegment(toks)
	case "npm":
		return npmSegment(toks)
	case "make":
		return tierFree, ruleExecBuilds, ""
	case "rm":
		return rmSegment(toks, ws)
	case "gh", "glab":
		return tierHeld, ruleExecRemote, reasonExecRemote
	case "curl", "wget":
		if isForgeHost(seg) {
			return tierHeld, ruleExecRemote, reasonExecRemote
		}
		return tierHeld, ruleExecHTTP, reasonExecHTTP
	case "nc", "ssh", "scp", "rsync":
		return tierHeld, ruleExecHTTP, reasonExecHTTP
	case "tee", "sed", "dd", "cp", "mv", "ln", "install":
		return writeUtilitySegment(toks, ws)
	default:
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
}

// grepSegment frees grep and rg. The first non-flag token is the pattern,
// not a path. Later tokens are paths and must sit inside the workspace.
// No path means the command reads stdin or the worktree cwd.
func grepSegment(toks []string, ws string) (tier, rule, reason string) {
	var words []string
	for _, t := range toks {
		if strings.HasPrefix(t, "-") || redirectToken(t) {
			continue
		}
		words = append(words, t)
	}
	if len(words) <= 1 {
		return tierFree, ruleExecInspect, ""
	}
	for _, p := range words[1:] {
		if !pathInsideWS(ws, p) {
			return tierHeld, ruleExecDefault, reasonExecDefault
		}
	}
	return tierFree, ruleExecInspect, ""
}

// nonRedirectTokens drops redirection operators so inspect does not treat
// 2>/dev/null as a path.
func nonRedirectTokens(toks []string) []string {
	var out []string
	for _, t := range toks {
		if redirectToken(t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func redirectToken(t string) bool {
	_, ok := parseRedirect(t)
	return ok
}

// segmentWrites is a redirection whose target is a real file. /dev/null is
// a discard. Outside targets are classified earlier.
func segmentWrites(toks []string) bool {
	for i, t := range toks {
		target, ok := parseRedirect(t)
		if !ok {
			continue
		}
		if target == "" && i+1 < len(toks) {
			target = toks[i+1]
		}
		if target != "" && target != "/dev/null" {
			return true
		}
	}
	return false
}

// inspectSegment (X1a): every non-flag token must resolve inside the
// workspace; any other token falls the segment to X6.
func inspectSegment(toks []string, ws string) (tier, rule, reason string) {
	for _, t := range toks {
		if strings.HasPrefix(t, "-") {
			continue
		}
		if !pathInsideWS(ws, t) {
			return tierHeld, ruleExecDefault, reasonExecDefault
		}
	}
	return tierFree, ruleExecInspect, ""
}

// flagOnlyInspect frees a command whose every remaining token is a flag.
func flagOnlyInspect(toks []string) (tier, rule, reason string) {
	for _, t := range toks {
		if !strings.HasPrefix(t, "-") {
			return tierHeld, ruleExecDefault, reasonExecDefault
		}
	}
	return tierFree, ruleExecInspect, ""
}

// cdSegment is free when exactly one non-flag token resolves inside the
// workspace. Flags (cd -P <path>) are ignored. cd and cd - have no path
// token, so they stay held rather than being treated as inspection.
func cdSegment(toks []string, ws string) (tier, rule, reason string) {
	var paths []string
	for _, t := range toks {
		if strings.HasPrefix(t, "-") {
			continue
		}
		paths = append(paths, t)
	}
	if len(paths) != 1 || !pathInsideWS(ws, paths[0]) {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	return tierFree, ruleExecInspect, ""
}

func hasPathToken(toks []string) bool {
	for _, t := range toks {
		if !strings.HasPrefix(t, "-") {
			return true
		}
	}
	return false
}

// gitSegment (X1b + X2 + X3): read-only git is free in every mode; push is
// X2, fetch/pull X3; anything not on the curated read-only list falls to X6.
func gitSegment(toks []string) (tier, rule, reason string) {
	i := 0
	for i < len(toks) {
		t := toks[i]
		if strings.HasPrefix(t, "-") {
			if gitFlagWithValue[t] {
				i += 2
				continue
			}
			i++
			continue
		}
		break
	}
	if i >= len(toks) {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	sub := toks[i]
	rest := toks[i+1:]
	switch sub {
	case "push":
		return tierHeld, ruleExecPush, reasonExecPush
	case "fetch", "pull":
		return tierHeld, ruleExecRemote, reasonExecRemote
	case "status", "diff", "log", "show", "rev-parse":
		return tierFree, ruleExecGitRO, ""
	case "branch":
		for _, f := range rest {
			if f != "-a" && f != "-v" && f != "-av" && f != "-va" {
				return tierHeld, ruleExecDefault, reasonExecDefault
			}
		}
		return tierFree, ruleExecGitRO, ""
	case "worktree":
		if len(rest) == 1 && rest[0] == "list" {
			return tierFree, ruleExecGitRO, ""
		}
		return tierHeld, ruleExecDefault, reasonExecDefault
	case "remote":
		if len(rest) == 1 && rest[0] == "-v" {
			return tierFree, ruleExecGitRO, ""
		}
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	return tierHeld, ruleExecDefault, reasonExecDefault
}

// gitFlagWithValue are git global flags that consume the next token (mirrors
// the engine's own scanner, pkg/tools/exec.go).
var gitFlagWithValue = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
}

// goSegment (X1c): go build/test/vet/run are the build/test row; every other
// go subcommand falls to X6.
func goSegment(toks []string) (tier, rule, reason string) {
	if len(toks) > 0 {
		switch toks[0] {
		case "build", "test", "vet", "run":
			return tierFree, ruleExecBuilds, ""
		}
	}
	return tierHeld, ruleExecDefault, reasonExecDefault
}

// npmSegment (X1c): npm test and npm run <script> are the build/test row;
// every other npm subcommand (including install: network) falls to X6.
func npmSegment(toks []string) (tier, rule, reason string) {
	if len(toks) > 0 {
		switch toks[0] {
		case "test":
			return tierFree, ruleExecBuilds, ""
		case "run":
			if len(toks) >= 2 {
				return tierFree, ruleExecBuilds, ""
			}
		}
	}
	return tierHeld, ruleExecDefault, reasonExecDefault
}

// rmSegment (X0): rm with recursive or force on a root-level or
// non-worktree target is catastrophic; any other rm falls to X6.
func rmSegment(toks []string, ws string) (tier, rule, reason string) {
	recursive, force := false, false
	var targets []string
	for _, t := range toks {
		switch {
		case t == "--recursive":
			recursive = true
		case t == "--force":
			force = true
		case strings.HasPrefix(t, "-") && t != "-":
			if strings.ContainsAny(t[1:], "r") {
				recursive = true
			}
			if strings.ContainsAny(t[1:], "f") {
				force = true
			}
		default:
			targets = append(targets, t)
		}
	}
	if !recursive && !force {
		return tierHeld, ruleExecDefault, reasonExecDefault
	}
	for _, target := range targets {
		if !pathInsideWS(ws, target) {
			return tierDenied, ruleExecCatastrophic, "destructive delete outside the worktree: " + target
		}
	}
	return tierHeld, ruleExecDefault, reasonExecDefault
}

// writeUtilitySegment (X5): a write utility whose file target resolves
// outside the workspace is held with the target named; inside-worktree
// targets and unparseable ones fall to X6, never free.
func writeUtilitySegment(toks []string, ws string) (tier, rule, reason string) {
	for _, t := range toks {
		if strings.HasPrefix(t, "-") {
			continue
		}
		if strings.HasPrefix(t, "of=") {
			if target := t[3:]; target != "/dev/null" && !pathInsideWS(ws, target) {
				return tierHeld, ruleExecOutsideWrite, "write outside the worktree: " + target
			}
			continue
		}
		if i := strings.IndexByte(t, '='); i > 0 {
			continue // other key=value args (if=…) are not write targets
		}
		if t == "/dev/null" {
			continue
		}
		if !pathInsideWS(ws, t) {
			return tierHeld, ruleExecOutsideWrite, "write outside the worktree: " + t
		}
	}
	return tierHeld, ruleExecDefault, reasonExecDefault
}

// outsideRedirect reports the target of a redirection (>, >>, <) that
// resolves outside the workspace (contract X5). /dev/null is a discard, not
// a target.
func outsideRedirect(toks []string, ws string) (string, bool) {
	for i, t := range toks {
		target, ok := parseRedirect(t)
		if !ok {
			continue
		}
		if target == "" && i+1 < len(toks) {
			target = toks[i+1]
		}
		if target == "" || target == "/dev/null" {
			continue
		}
		if !pathInsideWS(ws, target) {
			return target, true
		}
	}
	return "", false
}

// parseRedirect reports whether t is a redirection token (> f, >> f, < f,
// 2> f, … or a bare operator whose target is the next token) and returns its
// embedded target.
func parseRedirect(t string) (string, bool) {
	if t == ">" || t == ">>" || t == "<" {
		return "", true // bare operator: the target is the next token
	}
	stripped := strings.TrimLeft(t, "012")
	if stripped == t {
		return "", false
	}
	if strings.HasPrefix(stripped, ">>") {
		return stripped[2:], true
	}
	if strings.HasPrefix(stripped, ">") {
		return stripped[1:], true
	}
	if strings.HasPrefix(stripped, "<") {
		return stripped[1:], true
	}
	return "", false
}

func isForgeHost(cmd string) bool {
	low := strings.ToLower(cmd)
	for _, host := range []string{"gitea", "gitlab", "github", "bitbucket", "codeberg", "sourcehut"} {
		if strings.Contains(low, host) {
			return true
		}
	}
	return false
}

func isEnvAssign(t string) bool {
	i := strings.IndexByte(t, '=')
	if i <= 0 {
		return false
	}
	for _, r := range t[:i] {
		if !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// --- the policy (contract §1, §4, §8, §9) ------------------------------------

// tieredPolicy is the workbench's Phase 3 Policy installation: one per
// session, built from the session's mode and its worktree root. It implements
// the blocking hold contract (contract §1): a held effect pauses inside
// Decide until the operator resolves it or the session's ctx is canceled; a
// canceled hold resolves as deny "no decision in time". Decide never returns
// VerdictHold — the engine's policy_hold_unsupported escalation stays a
// contract-violation backstop that is unreachable (pinned by test).
type tieredPolicy struct {
	mode      string
	workspace string
	threadID  string
	sessionID string
	store     *decisionStore
	emit      func(kind string, payload any)
	nextCall  func() string
	// log appends the policy's own lines to the durable event log
	// (policy.* kinds); nil in unit tests that wire no log.
	log func(kind string, payload map[string]any)

	// Task 9.9 (tools contract §4): the turn's MCP discovery result. mcpTools
	// maps a discovered tool name to its server name; mcpAllowed maps a server
	// name to its allow_unmanaged flag. An MCP tool is free only when its
	// server is allowlisted AND the mode is unmanaged; otherwise held.
	mcpTools   map[string]string
	mcpAllowed map[string]bool

	// P16 (D46 §5): reports whether a target thread belongs to the same project
	// as the calling thread (same-project interop is free; cross-project is held
	// in standard/managed).
	sameProject func(targetThreadID string) bool

	// Thread-owned artifacts directory (<data>/artifacts/<thread>), readable
	// read-only even when workspace_strategy is root.
	artifactsDir string

	// Linked companion worktrees attached to this thread.
	companions []harness.CompanionRoot

	// D57: whether workbench-opsd is configured (static config only).
	opsdConfigured bool

	// Four modes: set only when the session's thread backs a Tomte. A Tomte
	// is never exempt from policy; this scope only ever tightens (free -> held)
	// the schedule and project-targeting tools below.
	tomteScope *tomtePolicyScope

	// Wave B9 (subagent_wake.go): optional hooks fired when a held step's
	// lifecycle changes on this session's thread — the held-transition
	// [Subagent Wake] push so a child thread's parent never has to poll
	// thread_list to discover a held worker. onHold fires once when the hold
	// registers (deduped per decision id); dropHold fires when it resolves so
	// the dedupe map stays bounded. Both nil in unit tests that wire no server.
	onHold   func(threadID string, rec DecisionRecord)
	dropHold func(decisionID string)

	// Wave 3.7 (trust_leases.go): optional runtime trust lease binding for this
	// session. Checked ONLY for explicitly eligible held effects AFTER deny and
	// Tomte scope checks. Nil in unit tests that wire no lease store.
	leases          *trustLeaseStore
	operatorID      string
	harnessID       string
	confinedExec    bool
	threadLookup    func(threadID string) (Thread, bool)
	leaseOptionsFor func(tool, rule string, args map[string]any) []LeaseOption

	mu      sync.Mutex
	handled map[string]bool
	pending string // the decision id the next tool_start links to
}

func newTieredPolicy(store *decisionStore, threadID, sessionID, mode, workspace string, emit func(kind string, payload any), nextCall func() string, log func(kind string, payload map[string]any)) *tieredPolicy {
	return &tieredPolicy{
		mode: mode, workspace: workspace, threadID: threadID, sessionID: sessionID,
		store: store, emit: emit, nextCall: nextCall, log: log,
		handled: map[string]bool{},
	}
}

// setMCPDiscovery installs the turn's MCP discovery result (tools contract
// §4): the tool→server map and the server→allow_unmanaged map. Called once
// at registry construction, before the loop runs.
func (p *tieredPolicy) setMCPDiscovery(tools map[string]string, allowed map[string]bool) {
	p.mcpTools = tools
	p.mcpAllowed = allowed
}

func (p *tieredPolicy) setSameProjectCheck(fn func(targetThreadID string) bool) {
	p.sameProject = fn
}

func (p *tieredPolicy) setOpsdConfigured(v bool) { p.opsdConfigured = v }

// tomtePolicyScope is the extra boundary a Tomte's session carries: it may not
// touch its own schedule, or target a project outside its assigned projects,
// without the operator's decision — in any autonomy level, trusted included.
type tomtePolicyScope struct {
	TomteID       string
	ScheduleID    string
	ProjectIDs    map[string]bool              // allowed project IDs
	ThreadProject func(threadID string) string // resolves target_thread_id -> project_id
}

func (p *tieredPolicy) setTomteScope(sc *tomtePolicyScope) { p.tomteScope = sc }

// applyTomteScope tightens a free classification for a Tomte session. It never
// weakens a held or denied tier (only tierFree is ever overridden).
func (p *tieredPolicy) applyTomteScope(e agentpolicy.Effect, tier, rule, reason string) (string, string, string) {
	sc := p.tomteScope
	if sc == nil || tier != tierFree {
		return tier, rule, reason
	}
	heldProject := func(projectID string) (string, string, string, bool) {
		if projectID == "" || sc.ProjectIDs[projectID] {
			return "", "", "", false
		}
		return tierHeld, "tomte.project.outside_scope",
			"tomte cannot target project " + projectID + " outside its assigned projects without operator approval", true
	}
	if tomteMutatingToolNames[e.Tool] || tomteSkillMutatingToolNames[e.Tool] {
		// A Tomte never creates, edits, runs or deletes Tomtes (or the
		// skills library every Tomte draws from) on its own authority — not a
		// peer's, not the library's — whatever its autonomy level.
		return tierHeld, "tomte.manage.self_scope", "tomte cannot create, modify, run, or delete tomtes without operator approval"
	}
	switch e.Tool {
	case updateScheduledTaskToolName, deleteScheduledTaskToolName, runScheduledTaskNowToolName:
		id := parseOptionalString(e.Args, "task_id", "taskId", "id", "scheduledTaskId", "scheduled_task_id")
		if sc.ScheduleID != "" && id == sc.ScheduleID {
			return tierHeld, "tomte.schedule.self", "tomte cannot modify or trigger its own schedule without operator approval"
		}
	case promoteToProjectToolName, threadLaunchToolName:
		pid := parseOptionalString(e.Args, "project_id", "projectId")
		if pid == "" && e.Tool == threadLaunchToolName && sc.ThreadProject != nil {
			pid = sc.ThreadProject(p.threadID)
		}
		if t, r, why, ok := heldProject(pid); ok {
			return t, r, why
		}
	case threadSendToolName:
		tid := parseOptionalString(e.Args, "target_thread_id", "targetThreadId", "thread_id", "threadId")
		if tid != "" && sc.ThreadProject != nil {
			if t, r, why, ok := heldProject(sc.ThreadProject(tid)); ok {
				return t, r, why
			}
		}
	}
	return tier, rule, reason
}

func (p *tieredPolicy) setArtifactsDir(dir string) {
	p.artifactsDir = dir
}

func (p *tieredPolicy) setCompanionRoots(roots []harness.CompanionRoot) {
	p.companions = roots
}

func (p *tieredPolicy) setTrustLeaseContext(
	leases *trustLeaseStore,
	operatorID, harnessID string,
	confinedExec bool,
	threadLookup func(threadID string) (Thread, bool),
	leaseOptionsFor func(tool, rule string, args map[string]any) []LeaseOption,
) {
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	p.leases = leases
	p.operatorID = operatorID
	p.harnessID = harnessID
	p.confinedExec = confinedExec
	p.threadLookup = threadLookup
	p.leaseOptionsFor = leaseOptionsFor
}

func (p *tieredPolicy) matchTrustLease(e agentpolicy.Effect, rule string) (TrustLease, bool) {
	if p.leases == nil {
		return TrustLease{}, false
	}
	req := leaseMatchRequest{
		ThreadID:      p.threadID,
		SessionID:     p.sessionID,
		OperatorID:    p.operatorID,
		WorkspacePath: p.workspace,
		HarnessID:     p.harnessID,
		AccessMode:    p.mode,
		Tool:          e.Tool,
		Rule:          rule,
		Args:          e.Args,
		ConfinedExec:  p.confinedExec,
		ThreadLookup:  p.threadLookup,
	}
	return p.leases.TryUse(req)
}

// logEvent appends one policy line to the durable event log (nil-safe: a
// policy wired without a log emits nothing, as the unit tests do).
func (p *tieredPolicy) logEvent(kind string, payload map[string]any) {
	if p.log != nil {
		p.log(kind, payload)
	}
}

func (p *tieredPolicy) Decide(ctx context.Context, e agentpolicy.Effect) (agentpolicy.Decision, error) {
	if e.Kind != agentpolicy.EffectTool {
		// E2–E5: their surfaces do not exist in the v2 server (contract §5:
		// forward entries). The answer must never be hold: the engine's E5
		// consult fires after every tool result even with the memory service
		// unconfigured (engine maybeValidateContextMemories), where the gated
		// effect is a no-op — a hold would block the loop on a gate no
		// operator can act on. memory_write allows (inert gate); every other
		// kind denies a real external write by default. Each occurrence is
		// logged loudly: the canary for when the surfaces turn on.
		if e.Kind == agentpolicy.EffectMemoryWrite {
			p.logEvent("policy.non_tool_effect", map[string]any{"kind": "memory_write", "summary": e.Summary, "verdict": "allow", "note": "no memory surface; effect inert"})
			return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
		}
		if e.Kind == agentpolicy.EffectSCMWrite {
			// Phase 6 ruling (stop-and-ask #5, 2026-09-07): denied stands.
			// The credential boundary is live (the Gitea token keychain,
			// Task 6.4), but there is no push-preview surface — a bare
			// approve-blind-push vote is thinner evidence than every other
			// held step gets. Shell git push stays the held gate
			// (ruleExecPush). The agent's push-branch and open-pull-request
			// tools are EffectTools (held in standard/managed modes, free only
			// in unmanaged); not this effect kind. The E2 surface
			// (harness-initiated SCM write) does not exist.
			p.logEvent("policy.non_tool_effect", map[string]any{"kind": "scm_write", "summary": e.Summary, "verdict": "deny", "note": "no push-preview surface (Phase 6 ruling); git push via exec is the held gate"})
			return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "scm_write denied: no push-preview surface (policy contract §5, Phase 6 ruling); git push via exec is the held push gate"}, nil
		}
		p.logEvent("policy.non_tool_effect", map[string]any{"kind": string(e.Kind), "summary": e.Summary, "verdict": "deny", "note": "no " + string(e.Kind) + " surface"})
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "no " + string(e.Kind) + " surface (policy contract forward entry)"}, nil
	}

	tier, rule, reason := p.classifyEffect(e)
	tier, rule, reason = p.applyTomteScope(e, tier, rule, reason)
	fp := effectFingerprint(e.Tool, e.Args)
	switch tier {
	case tierFree:
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	case tierDenied:
		// The denied tier is a tool-level refusal, not a held step: the
		// wire frame is policy_denied (contract §4), and the engine's paired
		// EventHeldStep is suppressed downstream (isHandled).
		p.markHandled(fp)
		p.emit("policy_denied", payloadPolicyDenied{CallID: p.nextCall(), Tool: e.Tool, Rule: rule, Reason: reason})
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: reason}, nil
	}

	// Wave 3.7: check active trust leases ONLY for held effects, strictly after
	// classifyEffect and applyTomteScope have already settled any deny or Tomte
	// restriction. TryUse re-validates every containment and binding invariant.
	if lease, ok := p.matchTrustLease(e, rule); ok {
		p.logEvent("policy.lease_allowed", map[string]any{
			"lease_id":  lease.ID,
			"scope":     lease.Scope,
			"tool":      e.Tool,
			"rule":      rule,
			"use_count": lease.UseCount,
		})
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	}

	var leaseOpts []LeaseOption
	if p.leaseOptionsFor != nil {
		leaseOpts = p.leaseOptionsFor(e.Tool, rule, e.Args)
	}

	rec, done, err := p.store.registerWithAutoReview(p.threadID, p.sessionID, p.mode, e.Tool, e.Args, tier, rule, reason, e.AutoReview)
	if err != nil {
		return agentpolicy.Decision{}, err
	}
	// Persist the durable decision.held event BEFORE broadcasting the live WS
	// held_step frame so any WS consumer (or test) waking on held_step is
	// guaranteed to observe the committed audit event in SQLite.
	// decision.held is the automations trigger for a hold (the session's
	// provenance is stamped by the policy log sink). The harness
	// auto-review metadata (when the effect carried it) rides along for
	// operator visibility — strictly metadata, never classification.
	heldPayload := map[string]any{
		"decision_id": rec.ID,
		"tool":        e.Tool,
		"tier":        tier,
		"rule":        rule,
		"reason":      reason,
	}
	if len(e.AutoReview) > 0 {
		heldPayload["auto_review"] = e.AutoReview
	}
	if len(leaseOpts) > 0 {
		heldPayload["lease_options"] = leaseOpts
	}
	p.logEvent("decision.held", heldPayload)
	p.emit("held_step", payloadHeldStep{
		CallID:       p.nextCall(),
		Tool:         e.Tool,
		Verdict:      "hold",
		Reason:       reason,
		DecisionID:   rec.ID,
		Rule:         rule,
		Tier:         tier,
		AutoReview:   e.AutoReview,
		LeaseOptions: leaseOpts,
	})
	// Wave B9: a hold that registers on a child thread transitions the thread
	// into "held" — push the held-transition [Subagent Wake] to the parent so
	// the orchestrator never has to poll thread_list to discover it. The hook
	// dedupes per decision id, so Decide re-scans never double-wake.
	if p.onHold != nil {
		p.onHold(p.threadID, *rec)
	}
	var res decisionResolution
	select {
	case res = <-done:
	case <-ctx.Done():
		p.store.expire(rec.ID) // loses to an operator decision that reached the store first
		res = <-done
	}
	p.markHandled(fp)
	// Wave B9: the hold is no longer pending — release its wake dedupe key so
	// the map stays bounded and a later hold on the same thread still wakes.
	if p.dropHold != nil {
		p.dropHold(rec.ID)
	}
	p.emit("held_resolved", payloadHeldResolved{
		DecisionID:   rec.ID,
		Verdict:      res.Verdict,
		DecidedAt:    res.DecidedAt,
		ModifiedArgs: res.ModifiedArgs,
	})
	switch res.Verdict {
	case decisionApprove:
		p.setPendingLink(rec.ID)
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	case decisionModify:
		p.setPendingLink(rec.ID)
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow, ModifiedArgs: res.ModifiedArgs}, nil
	case decisionReject:
		p.store.setOutcome(rec.ID, DecisionOutcome{Ran: false, ToolError: "policy denied: " + res.Reason})
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: res.Reason}, nil
	case decisionExpired:
		p.store.setOutcome(rec.ID, DecisionOutcome{Ran: false, ToolError: "policy denied: no decision in time"})
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "no decision in time"}, nil
	}
	// Unreachable: the store only resolves with a known verdict. A fall-
	// through deny keeps the loop alive; it is a server bug, logged loudly.
	p.logEvent("policy.unresolved_verdict", map[string]any{"decision_id": rec.ID, "verdict": res.Verdict})
	return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "no decision in time"}, nil
}

// --- mapper support (contract §4) ---------------------------------------------

// takeDecisionLink returns the decision id the next tool_start must carry
// (the approved outcome of a held decision; evidence linkage) and clears it.
func (p *tieredPolicy) takeDecisionLink() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := p.pending
	p.pending = ""
	return id
}

func (p *tieredPolicy) setPendingLink(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = id
}

// recordToolOutcome fills the decision record's evidence (contract §3) when
// the approved/modified effect resolves at tool_end.
func (p *tieredPolicy) recordToolOutcome(decisionID string, ok bool, summary string) {
	p.store.setOutcome(decisionID, DecisionOutcome{Ran: true, ToolOK: ok, Summary: summary})
}

// isHandled reports whether this policy already emitted the wire frames for
// the effect (denied tier, rejected, expired): the engine's paired
// EventHeldStep is then suppressed, not re-mapped (contract §4 ordering).
func (p *tieredPolicy) isHandled(tool string, args map[string]any) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handled[effectFingerprint(tool, args)]
}

func (p *tieredPolicy) markHandled(fp string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handled[fp] = true
}

// effectFingerprint is the identity of one effect for frame suppression:
// tool + canonical args (encoding/json sorts map keys: deterministic).
func effectFingerprint(tool string, args map[string]any) string {
	raw, _ := json.Marshal(args)
	return tool + "\x00" + string(raw)
}
