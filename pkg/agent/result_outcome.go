package agent

import (
	"strconv"
	"strings"
)

// result_outcome.go is the result-extraction seam from the deterministic e2e
// harness contract (docs/e2e-staging-harness-contract.md). It maps a finished
// agent run — its final content plus the canonical session_termination reason —
// into a typed outcome that a future staging controller can consume. It makes no
// merge/eligibility decision itself; it only reports what the run produced and
// how it ended, so the controller can apply its own policy.

// OutcomeKind is the high-level result of an agent run.
type OutcomeKind string

const (
	// OutcomePR: the run reported a created PR (a PR URL and/or PR number).
	OutcomePR OutcomeKind = "pr"
	// OutcomeFailed: the run reported an explicit FAILED: result.
	OutcomeFailed OutcomeKind = "failed"
	// OutcomeNoop: the run reported an explicit NOOP: result.
	OutcomeNoop OutcomeKind = "noop"
	// OutcomeUnknown: the final content carried no recognized completion signal.
	OutcomeUnknown OutcomeKind = "unknown"
)

// RunOutcome is the typed result of an agent run.
type RunOutcome struct {
	Kind OutcomeKind
	// PRURL / PRNumber are set when Kind == OutcomePR (either may be empty/zero
	// if only one form was present).
	PRURL    string
	PRNumber int
	// FailedReason is the text after "FAILED:" when Kind == OutcomeFailed.
	FailedReason string
	// NoopReason is the text after "NOOP:" when Kind == OutcomeNoop.
	NoopReason string
	// TerminationReason is the canonical session_termination reason for the run.
	// It is always carried so the controller can reject otherwise-valid content
	// that ended in a degraded way (e.g. Kind == pr but reason == max_turns).
	TerminationReason TerminationReason
}

// ClassifyRunOutcome maps a finished run's final content and termination reason
// into a typed RunOutcome. It extracts from the SAME completion-signal patterns
// that production detection uses (Completion*Pattern in termination.go), so detection
// and extraction cannot drift. Precedence among signals is PR (URL, then number),
// then FAILED, then NOOP — a reported PR is treated as the success outcome. The
// termination reason is always carried through unchanged.
func ClassifyRunOutcome(finalContent string, reason TerminationReason) RunOutcome {
	out := RunOutcome{Kind: OutcomeUnknown, TerminationReason: reason}
	content := strings.TrimSpace(finalContent)

	// Reuse the production gate: no recognized signal -> unknown.
	if !ContentHasCompletionSignal(content) {
		return out
	}

	if m := CompletionPRURLPattern.FindStringSubmatch(content); m != nil {
		out.Kind = OutcomePR
		out.PRURL = m[0]
		out.PRNumber, _ = strconv.Atoi(m[1])
		return out
	}
	if m := CompletionPRNumPattern.FindStringSubmatch(content); m != nil {
		out.Kind = OutcomePR
		out.PRNumber, _ = strconv.Atoi(m[1])
		return out
	}
	if m := CompletionFailedPattern.FindStringSubmatch(content); m != nil {
		out.Kind = OutcomeFailed
		out.FailedReason = strings.TrimSpace(m[1])
		return out
	}
	if m := CompletionNoopPattern.FindStringSubmatch(content); m != nil {
		out.Kind = OutcomeNoop
		out.NoopReason = strings.TrimSpace(m[1])
		return out
	}

	// ContentHasCompletionSignal matched but no specific pattern did — keep
	// unknown rather than guessing.
	return out
}
