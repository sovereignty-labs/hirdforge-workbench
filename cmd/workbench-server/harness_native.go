package main

import (
	"context"
	"errors"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// nativeHarness is the in-tree loop behind the harness seam (H1): the body
// runSession used to run, moved here unchanged. It is the reference driver
// and every thread's default (D40).
type nativeHarness struct {
	server *Server
}

var _ harness.Harness = (*nativeHarness)(nil)

func (h *nativeHarness) ID() string { return harness.NativeID }

// readScopeFor resolves the read-before-edit scope for a session's file tools:
// the thread id (the record must survive across turns of the thread), falling
// back to the session id when the thread id is empty, and to "" (per-call
// _session_id enforcement) when both are empty.
func readScopeFor(ses Session) string {
	if ses.ThreadID != "" {
		return ses.ThreadID
	}
	return ses.ID
}

func (h *nativeHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: harness.NativeID, Name: "Workbench", Driver: "native", Status: harness.StatusReady}, nil
}

// errNativeNeedsSessionIO: the native loop needs the server's session
// internals (the host for the task tool, the concrete policy for MCP
// discovery), which only the server's own TurnIO carries.
var errNativeNeedsSessionIO = errors.New("native harness: TurnIO is not the server's session IO")

func (h *nativeHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	t, ok := io.(*sessionTurnIO)
	if !ok {
		return harness.TurnResult{}, errNativeNeedsSessionIO
	}
	s := h.server
	ses, policy := t.ses, t.policy
	workDir := spec.Workdir
	history := spec.History

	reg := toolpkg.NewRegistry()
	// RegisterDefaults leaves the exec tool's WorkDir empty (the engine's
	// non-workspace callers), which would run session commands in the server
	// process's cwd. The policy contract (§2) is explicit: exec runs with
	// cwd = workspace — so the exec tool is registered with the worktree,
	// mirroring the engine's own registration (pkg/agent/tools.go).
	execTool := toolpkg.NewExecTool()
	execTool.WorkDir = workDir
	// Stop reaches a running command: the turn's context cancels it.
	execTool.Ctx = ctx
	// Wave A2 (Track A2): the optional sandbox exec backend. "host" (the
	// default) keeps this registration byte-for-byte unchanged; an explicit
	// "docker" swaps in the pkg/sandbox-backed runner. Sessions carry no
	// user column yet (multi-user attribution arrives with the auth wave),
	// so the container user namespacing is empty until then.
	if sandboxExec := execSandboxFor(s, workDir, ""); sandboxExec != nil {
		if sb, ok := sandboxExec.(*execSandboxTool); ok {
			sb.Ctx = ctx // Stop reaches the sandboxed command too.
		}
		reg.Register(sandboxExec)
	} else {
		reg.Register(execTool)
	}
	var compReadRoots, compWriteRoots []string
	for _, cr := range spec.CompanionRoots {
		if cr.Path == "" {
			continue
		}
		compReadRoots = append(compReadRoots, cr.Path)
		if cr.Writable {
			compWriteRoots = append(compWriteRoots, cr.Path)
		}
	}
	readTool := toolpkg.NewReadTool(workDir)
	readTool.ExtraRoots = compReadRoots
	// Thread-scoped read-before-edit: the record lives on the THREAD, not the
	// per-turn session, so turn N+1 edits what turn N read without a redundant
	// re-read (external changes still invalidate via the content hash). Fallback
	// to the session id when the thread id is empty (never observed, but the
	// per-call _session_id path then applies instead).
	readTool.ReadScope = readScopeFor(ses)
	reg.Register(readTool)
	writeTool := toolpkg.NewWriteTool(workDir)
	writeTool.ExtraRoots = compWriteRoots
	writeTool.ReadScope = readScopeFor(ses)
	reg.Register(writeTool)
	// Task 9.9 (tools contract §7): the native read/write tools, worktree-
	// scoped (+ any explicitly linked companion worktrees), plus http.
	grepTool := toolpkg.NewGrepTool(workDir)
	grepTool.ExtraRoots = compReadRoots
	reg.Register(grepTool)
	globTool := toolpkg.NewGlobTool(workDir)
	globTool.ExtraRoots = compReadRoots
	reg.Register(globTool)
	listDirTool := toolpkg.NewListDirTool(workDir)
	listDirTool.ExtraRoots = compReadRoots
	reg.Register(listDirTool)
	editTool := toolpkg.NewEditTool(workDir)
	editTool.ExtraRoots = compWriteRoots
	editTool.ReadScope = readScopeFor(ses)
	reg.Register(editTool)
	httpTool := toolpkg.NewHTTPTool()
	// P1-1: http's SSRF dial guard blocks loopback/link-local/metadata by
	// default; the operator's explicit opt-out (config) is the only way a
	// session reaches local endpoints.
	httpTool.AllowPrivateNetwork = s.cfg.AllowPrivateNetwork
	reg.Register(httpTool)
	// The externalized plan (M6): the engine injects _session_id and keeps the
	// checklist in per-session RAM — no filesystem effect, so it rides in every
	// mode, review sessions included (a read-only reviewer benefits from the
	// same plan pinning). Policy classifies it free (policy.go).
	reg.Register(&agent.TodoTool{})
	// Task 9.9: the four browser tools share one per-session instance (lazy
	// launch on the first call; closed at session end — the browser is a
	// tool, not state).
	browser := toolpkg.NewBrowser()
	// P1-2: navigate rejects private hosts by default; the same explicit
	// operator opt-out lifts it (the http/https scheme allow-list still holds).
	browser.AllowPrivateNetwork = s.cfg.AllowPrivateNetwork
	defer browser.Close()
	for _, bt := range browser.Tools() {
		reg.Register(bt)
	}
	// Phase 5: the task tool spawns child sessions in sibling worktrees.
	// P11 (D41) makes it async and adds the two tools that read and stop the
	// durable record it creates. Depth is structural (only depth-0 sessions
	// carry any of the three): the child registry registers none of them, so
	// grandchildren are "unknown tool".
	// The defs ride the registry (engine buildToolDefs is unexported, and
	// the freeze forbids touching it): toolDefsFor mirrors its
	// required-shape — every param required.
	// P18 (D48): shared Workbench tool registration (P11–P17+), identical to
	// the built-in loopback MCP bridge exposed to external ACP plugin harnesses.
	s.registerWorkbenchTools(ctx, ses, t.host, t.turnID, reg)
	// Task 9.9 (tools contract §2): MCP discovery at registry construction.
	// Each live server's tools register under their remote name; collisions
	// and unreachable servers are loud skips (the turn proceeds). stdio
	// clients are kept alive for the turn and killed at session end.
	mcpTools, mcpAllowed, stdioClients := s.registerMCPTools(ctx, ses, workDir, reg)
	defer func() {
		for _, c := range stdioClients {
			_ = c.Close()
		}
	}()
	// The workbench's policy is the tiered policy (tools contract §4); the
	// assertion is the seam — a non-tiered policy (the k8s shell's
	// PassThrough) simply carries no MCP discovery.
	policy.setMCPDiscovery(mcpTools, mcpAllowed)
	defs := toolDefsFor(reg)

	// The loop reads its conversation history from the session store
	// (FirstHistory). A fresh store is empty, so a multi-turn thread
	// pre-seeds it with the prior transcript: turn N then sees turns
	// 1..N-1 as ordinary user/assistant messages (Task 9.3). The legacy
	// one-shot paths pass nil and stay exactly as before.
	sessionStore := agent.NewSessionStore()
	if len(history) > 0 {
		sessionStore.AppendHistory(ses.ID, history...)
	}

	// The family template is prepended to the soul. Lane names such as
	// flash2 do not contain "qwen", so they take the default template,
	// which carries the same tool-call disposition as the qwen one.
	_, modelTemplate, _ := agent.ResolveModelTemplate(ses.Model, "", "")

	// H1-B: a squad role's optional per-turn tool-round cap overrides the
	// server default; 0 (unset) keeps s.cfg.MaxToolRounds.
	maxToolRounds := s.cfg.MaxToolRounds
	if spec.MaxToolRounds > 0 {
		maxToolRounds = spec.MaxToolRounds
	}

	deps := agent.Deps{
		Workspace: workDir,
		Store:     sessionStore,
		Reg:       reg,
		ToolDefs:  defs,
		// Task 9.4: the turn's resolved endpoint (base URL + the RAM-only
		// key) and the effort snapshot — never the server-wide env values.
		InferenceURL:        spec.Endpoint.BaseURL,
		APIKey:              spec.Endpoint.Key,
		ReasoningEffort:     spec.Effort,
		Model:               ses.Model,
		InferenceTimeout:    sessionInferenceTimeout,
		MaxToolRounds:       maxToolRounds,
		MaxContext:          sessionMaxContext,
		MaxContextChars:     sessionMaxContextChars,
		MaxCompletionTokens: sessionMaxCompletionTokens,
		AgentName:           "workbench",
		Events:              io.AgentEvent,
		Policy:              policy, // Phase 3: the tiered policy (contract §1) — the only call-site change; the k8s shell keeps PassThrough()
		// A workbench turn is a coding session, not the k8s PR harness.
		// "none" skips the builder procedure and the PR/FAILED gate.
		// StreamToolRounds shows assistant text while tools run and does
		// not spend a second inference call regenerating a finished answer.
		Soul:             soulWithCompanions(workbenchSoul, spec.CompanionRoots),
		Procedure:        "none",
		Completion:       "none",
		StreamToolRounds: true,
		ModelTemplate:    modelTemplate,
		// Task 9.9 (tools contract §6): the session's skill files, appended
		// to the system prompt after the procedure (the engine does the append).
		SkillsContent: s.loadSkills(eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, s.resolveProjectPath(ses.ThreadID)),
	}
	deps.NextSteer = io.Steers
	// An abnormal end of the tool loop (round limit, repeated call, tool
	// errors exhausted) still returns handoff text and no error. Record why
	// on the turn — the transcript shows a stop reason other than end_turn —
	// and in the event log, so "finished" is not the whole story.
	var abnormalExit string
	deps.OnAbnormalExit = func(reason agent.TerminationReason) {
		abnormalExit = reason.String()
		s.event("turn.ended_abnormally", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, map[string]any{
			"reason":     abnormalExit,
			"max_rounds": maxToolRounds,
		})
	}

	// What the loop did instead of what was asked — a retried connection,
	// history dropped to fit the window, a tool call it could not parse —
	// goes in the durable event log, not only the process log.
	ctx = agent.WithDegradeSink(ctx, func(kind string, fields map[string]interface{}) {
		payload := map[string]any{}
		for k, v := range fields {
			payload[k] = v
		}
		s.event("agent."+kind, eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, payload)
	})

	proc := agent.NewConversationProcessor(deps)
	prompt := spec.Prompt
	if prompt == "" {
		prompt = ses.Task
	}
	final, runErr := proc(ctx, ses.ID, "", prompt, nil, nil)
	return harness.TurnResult{Final: final, StopReason: abnormalExit}, runErr
}

func soulWithCompanions(base string, roots []harness.CompanionRoot) string {
	if ctx := harness.FormatCompanionPromptContext(roots); ctx != "" {
		return base + "\n\n" + ctx
	}
	return base
}
