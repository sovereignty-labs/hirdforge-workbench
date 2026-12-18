// Package agentpolicy defines the effect-point seam between pkg/agent and
// an operator policy (Phase 1 sub-PR 5, AGENTPOLICY_SEAM_v1.md). It is a
// leaf package: stdlib imports only, so pkg/agent can depend on it without
// cycles, and a consumer (the k8s shell, the workbench server) can implement
// Policy without importing anything from the agent.
package agentpolicy

import "context"

// Verdict is the policy's answer for one effect.
type Verdict string

const (
	// VerdictAllow runs the effect as-is.
	VerdictAllow Verdict = "allow"
	// VerdictHold pauses the session until an operator decides; the decided
	// outcome arrives from Decide as a final Verdict (allow/deny), possibly
	// carrying ModifiedArgs (§4). Phase 1 has no approver wired: a Hold
	// reaching pkg/agent is escalated loudly as a deny (seam contract §4).
	VerdictHold Verdict = "hold"
	// VerdictDeny refuses the effect; Reason is fed back to the model as the
	// tool error and the session continues (spec §4, denied row).
	VerdictDeny Verdict = "deny"
)

// EffectKind classifies which seam produced an effect (seam contract §3).
type EffectKind string

const (
	// EffectTool: a model-issued tool call at the loop's single funnel
	// (E1). Tool and Args carry the call.
	EffectTool EffectKind = "tool"
	// EffectSCMWrite: a source-control write initiated by the harness, not
	// the model's tool loop — e.g. the self-improvement PR (E2).
	EffectSCMWrite EffectKind = "scm_write"
	// EffectFetch: a read-side network fetch that writes inside the agent's
	// own directories — persona-repo sync (E3).
	EffectFetch EffectKind = "fetch"
	// EffectMemoryWrite: a write to the Seidr memory service initiated by
	// the harness (E4, E5).
	EffectMemoryWrite EffectKind = "memory_write"
)

// Effect describes one attempt to produce an outside-world (or
// cross-worktree) result from a session.
type Effect struct {
	Kind      EffectKind
	SessionID string
	TaskID    string
	AgentName string
	// Workspace is the session worktree root — the boundary every verdict
	// classifier measures "outside" against.
	Workspace string
	// Tool is the tool name for EffectTool; empty otherwise.
	Tool string
	// Args are the parsed call arguments (EffectTool). May be replaced by a
	// decision's ModifiedArgs at the seam.
	Args map[string]interface{}
	// Summary is a human/operator-safe one-line description for non-tool
	// effects (E2-E5).
	Summary string
	// AutoReview carries optional harness auto-review metadata (e.g.
	// Antigravity _meta.antigravity.autoReview) attached to a permission hold
	// for operator visibility. It never alters policy classification.
	AutoReview map[string]any
}

// Decision is the policy's answer to one Effect.
type Decision struct {
	Verdict Verdict
	// Reason is required for deny; it is shown to the model (prefixed
	// "policy denied: ") and logged.
	Reason string
	// ModifiedArgs, when non-nil on an allow decision (the operator picked
	// "modify" on a held step, Phase 3), replaces Effect.Args for this
	// call.
	ModifiedArgs map[string]interface{}
}

// Policy answers Decide for every effect point the agent reaches. Decide
// must return promptly for Allow/Deny. A Hold blocks inside Decide until
// the operator resolves it or ctx is canceled; a canceled hold resolves as
// deny ("no decision in time"). Sinks/callbacks invoked from the agent run
// on the session goroutine — do not block beyond the hold itself.
type Policy interface {
	Decide(ctx context.Context, e Effect) (Decision, error)
}

// PassThrough always allows, immediately. It is the k8s shell's Phase 1
// installation: the seam exists, the answer is never "hold" or "deny", and
// loop behavior is identical to no policy at all.
type passThrough struct{}

func (passThrough) Decide(context.Context, Effect) (Decision, error) {
	return Decision{Verdict: VerdictAllow}, nil
}

func PassThrough() Policy { return passThrough{} }
