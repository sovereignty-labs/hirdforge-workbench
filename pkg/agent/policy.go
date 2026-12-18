package agent

// Effect-point policy seam — AGENTPOLICY_SEAM_v1.md (Phase 1 sub-PR 5).
// The consult sites (E1-E5) call consultPolicy; a nil Deps.Policy means no
// consult at all and the loop behaves exactly as before the seam.

import (
	"context"
	"fmt"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
)

// consultPolicy asks deps.Policy about one effect and applies the seam
// contract's Phase-1 semantics:
//
//   - allow: proceed; a non-nil ModifiedArgs replaces args (operator modify).
//   - deny:  do not run; log "policy_denied" (warn), emit a held_step event,
//     and hand the caller the "policy denied: <reason>" text to surface to
//     the model.
//   - hold:  Phase 1 has no approver wired — a hold is a contract violation.
//     Log "policy_hold_unsupported" loudly (error), emit held_step, and
//     escalate as deny ("held step with no approver configured"). Phase 3
//     retires this branch by making Decide block.
//   - Decide returning an error: treated as deny with the error text —
//     escalate loudly, never silently.
//
// Returns (allow, effectiveArgs, denyReason).
func (deps Deps) consultPolicy(ctx context.Context, e agentpolicy.Effect) (bool, map[string]interface{}, string) {
	p := deps.Policy
	if p == nil {
		return true, e.Args, ""
	}
	dec, err := p.Decide(ctx, e)
	if err != nil {
		reason := "policy error: " + err.Error()
		LogJSON("error", "policy_error", map[string]interface{}{
			"agent": e.AgentName, "session_id": e.SessionID, "task_id": e.TaskID,
			"kind": string(e.Kind), "tool": e.Tool, "error": err.Error(),
		})
		deps.emitHeldStep(e, reason)
		return false, nil, reason
	}
	switch dec.Verdict {
	case agentpolicy.VerdictAllow:
		if dec.ModifiedArgs != nil {
			return true, dec.ModifiedArgs, ""
		}
		return true, e.Args, ""
	case agentpolicy.VerdictDeny:
		reason := "policy denied: " + dec.Reason
		LogJSON("warn", "policy_denied", map[string]interface{}{
			"agent": e.AgentName, "session_id": e.SessionID, "task_id": e.TaskID,
			"kind": string(e.Kind), "tool": e.Tool, "reason": dec.Reason,
		})
		deps.emitHeldStep(e, reason)
		return false, nil, reason
	default: // hold — Phase 1: no approver exists; escalate loudly as deny.
		reason := "policy denied: held step with no approver configured"
		LogJSON("error", "policy_hold_unsupported", map[string]interface{}{
			"agent": e.AgentName, "session_id": e.SessionID, "task_id": e.TaskID,
			"kind": string(e.Kind), "tool": e.Tool,
		})
		deps.emitHeldStep(e, reason)
		return false, nil, reason
	}
}

func (deps Deps) emitHeldStep(e agentpolicy.Effect, reason string) {
	if deps.Events == nil {
		return
	}
	deps.Events(Event{
		Kind: EventHeldStep, SessionID: e.SessionID, TaskID: e.TaskID,
		Tool: e.Tool, Args: e.Args, Summary: policyEffectSummary(e), Err: reason,
	})
}

func policyEffectSummary(e agentpolicy.Effect) string {
	if e.Summary != "" {
		return e.Summary
	}
	if e.Tool != "" {
		return fmt.Sprintf("tool call: %s", e.Tool)
	}
	return string(e.Kind)
}

// consultToolCall is the E1 funnel guard: nil policy answers allow without
// building an Effect, and a deny carries the paired tool-response text.
// Living outside the processor closure keeps the loop's cyclomatic budget
// for the seam itself (gocyclo gates at 250).
func (deps Deps) consultToolCall(ctx context.Context, sessionID, taskID string, tc ToolCall, args map[string]interface{}) (allow bool, effArgs map[string]interface{}, denyMsg string) {
	if deps.Policy == nil {
		return true, args, ""
	}
	return deps.consultPolicy(ctx, agentpolicy.Effect{
		Kind: agentpolicy.EffectTool, SessionID: sessionID, TaskID: taskID,
		AgentName: deps.AgentName, Workspace: deps.Workspace,
		Tool: tc.Function.Name, Args: args,
	})
}

// appendToolResponse records a tool answer for a call in the model's history.
// Provider pairing (every call answered exactly once) requires it for calls
// that never executed — a skipped synthesis would leave a dangling call that
// strict backends reject. Synthetic (xml_/mm_) ids synthesize no response.
func appendToolResponse(messages *[]Message, tc ToolCall, content string) {
	if strings.HasPrefix(tc.ID, "xml_") || strings.HasPrefix(tc.ID, "mm_") {
		return
	}
	*messages = append(*messages, Message{Role: "tool", ToolCallID: tc.ID, Content: content})
}

// maybeValidateContextMemories is the E5 guard: consults, then fires the
// async validation PATCH only if the policy allows.
func (deps Deps) maybeValidateContextMemories(ctx context.Context, sessionID, taskID, outcome string) {
	if ok, _, _ := deps.consultPolicy(ctx, agentpolicy.Effect{
		Kind: agentpolicy.EffectMemoryWrite, SessionID: sessionID, TaskID: taskID,
		AgentName: deps.AgentName, Workspace: deps.Workspace,
		Summary: "memory validation (" + outcome + ")",
	}); ok {
		validateContextMemoriesAsync(deps.Store, deps.MemoryURL, sessionID, outcome)
	}
}
