package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// M6 (externalized plan + re-anchoring) e2e scenarios on the deterministic stub
// bed. These prove the mechanism that must flip the P2.0 baseline: the terminal
// gate now works in TASK mode and lets the model RECOVER, the plan is
// re-surfaced on drift, and a fail-open question is honored as terminal.

// fakeNoopTool is a harmless always-succeeds tool for driving multi-round loops.
type fakeNoopTool struct{ calls int64 }

func (t *fakeNoopTool) Name() string                  { return "noop" }
func (t *fakeNoopTool) Description() string           { return "test-only no-op tool" }
func (t *fakeNoopTool) Parameters() map[string]string { return map[string]string{"n": "step"} }
func (t *fakeNoopTool) Execute(map[string]interface{}) toolpkg.ToolResult {
	atomic.AddInt64(&t.calls, 1)
	return toolpkg.ToolResult{Output: "ok"}
}

// anyRequestContains reports whether any inference request the stub received
// carried a Message whose content contains sub.
func (s *stubInferenceServer) anyRequestContains(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, req := range s.requests {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, sub) {
				return true
			}
		}
	}
	return false
}

// TestM6TaskModeTerminalGateFiresAndRecovers is the core M6 proof against the
// baseline failure: in TASK mode (not just conversation mode), a model that
// commits and then declares itself done WITHOUT a PR is caught, nudged, and
// RECOVERS by opening the PR — instead of the loop silently ending no_pr.
func TestM6TaskModeTerminalGateFiresAndRecovers(t *testing.T) {
	logs := captureLogs(t)
	const prURL = "http://127.0.0.1:18090/kit/benchfixture/pulls/5"
	srv := newStubInferenceServer(t,
		stubToolCall("git-commit", `{"repo":"benchfixture","Message":"refactor","branch":"refactor-metrics"}`),
		stubContent("Done. I refactored and committed the changes."), // early stop — no PR
		stubToolCall("create-pr", `{"repo":"kit/benchfixture","head":"bench-builder/refactor-metrics","base":"main","title":"Refactor"}`),
		stubContent("Opened the PR: "+prURL),
	)

	commit := &flowFakeGitCommitTool{branch: "bench-builder/refactor-metrics"}
	createPR := &flowFakeCreatePRTool{url: prURL}
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 10
	deps.Reg.Register(commit)
	deps.Reg.Register(createPR)
	deps.Workspace = t.TempDir()

	// TASK mode: non-empty taskID. Before M6 the gate was convo-only, so this
	// early stop would have terminated as-is.
	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-m6-recover", "task-m6-recover",
		"Refactor the package and create a PR. Report the PR URL.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !logs.hasLogMsg("completion_gate_check") {
		t.Error("terminal gate must engage in task mode")
	}
	if !logs.hasLogMsg("completion_nudge_sent") {
		t.Error("expected a nudge on the PR-less early stop")
	}
	if atomic.LoadInt64(&createPR.calls) == 0 {
		t.Error("expected the model to RECOVER and call create-pr after the nudge")
	}
	if !strings.Contains(out, prURL) {
		t.Errorf("final content should carry the recovered PR URL: %q", out)
	}
	if !logs.hasLogMsg("completion_gate_passed") {
		t.Error("expected the gate to pass once the PR was reported")
	}
	if logs.hasLogMsg("completion_gate_failed") {
		t.Error("gate should not have failed — the model recovered")
	}
}

// TestM6ReanchorResurfacesPlan proves the externalized plan is pushed back into
// the model's context as it works: after the model writes a todo, a later
// inference request carries the plan as a system-reminder.
func TestM6ReanchorResurfacesPlan(t *testing.T) {
	logs := captureLogs(t)
	// After the plan is written, the model drifts into a repeated identical tool
	// call — a wobble signal that must fire an immediate plan re-anchor. The
	// drift must reach repeatedToolCallThreshold consecutive identical calls
	// (the stub repeats its last scripted response once the queue is exhausted,
	// so the trailing entries all re-emit the same noop).
	srv := newStubInferenceServer(t,
		stubToolCall("todo", `{"items":"[ ] read files\n[ ] extract helper\n[ ] open the PR"}`),
		stubToolCall("noop", `{"n":"1"}`),
		stubToolCall("noop", `{"n":"1"}`),
		stubToolCall("noop", `{"n":"1"}`),
		stubToolCall("noop", `{"n":"1"}`),
		stubToolCall("noop", `{"n":"1"}`),
		stubContent("NOOP: nothing further to do."), // terminal, so the loop ends cleanly
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 10
	deps.Reg.Register(&TodoTool{})
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	_, err := proc(context.Background(), "sess-m6-reanchor", "task-m6-reanchor",
		"Refactor and create a PR. Report the PR URL.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !logs.hasLogMsg("todo_reanchor") {
		t.Error("expected a todo_reanchor event once a plan existed and the model drifted")
	}
	if !srv.anyRequestContains("Your current plan") {
		t.Error("expected the plan to be re-surfaced as a system-reminder in a later request")
	}
	if !srv.anyRequestContains("open the PR") {
		t.Error("expected the re-surfaced plan to carry the todo items")
	}
	sessionTodos.clear("sess-m6-reanchor")
}

// reanchorEvents returns the todo_reanchor log records (for asserting on the
// cadence-vs-wobble distinction).
func (c *logCapture) reanchorEvents() []map[string]interface{} {
	var out []map[string]interface{}
	for _, rec := range c.entries() {
		if rec["msg"] == "todo_reanchor" {
			out = append(out, rec)
		}
	}
	return out
}

// TerminationEvent returns the first session_termination record with the given
// reason, or nil.
func (c *logCapture) TerminationEvent(reason TerminationReason) map[string]interface{} {
	for _, rec := range c.entries() {
		if rec["msg"] == sessionTerminationMsg && rec["reason"] == reason.String() {
			return rec
		}
	}
	return nil
}

// TestM6ReanchorFiresOnCadence proves the spec's cadence path (distinct from the
// wobble path in TestM6ReanchorResurfacesPlan): with a plan written and NO drift
// signal, the plan is still re-surfaced every reanchorCadence rounds.
func TestM6ReanchorFiresOnCadence(t *testing.T) {
	logs := captureLogs(t)
	// todo, then > reanchorCadence DISTINCT successful tool calls (no repetition,
	// no failures → no wobble), then a terminal outcome.
	resps := []stubResponse{
		stubToolCall("todo", `{"items":"[ ] step one\n[ ] open the PR"}`),
	}
	for n := 1; n <= reanchorCadence+1; n++ {
		resps = append(resps, stubToolCall("noop", `{"n":"`+strconv.Itoa(n)+`"}`))
	}
	resps = append(resps, stubContent("NOOP: nothing to do."))
	srv := newStubInferenceServer(t, resps...)

	deps := harnessDeps(srv)
	deps.MaxToolRounds = reanchorCadence + 4
	deps.Reg.Register(&TodoTool{})
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	// Non-PR request: the planning reminder branch stays out of the way, so the
	// re-anchor we observe is purely cadence-driven.
	if _, err := proc(context.Background(), "sess-m6-cadence", "task-cadence",
		"Tidy up the package.", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cadenceSeen := false
	for _, ev := range logs.reanchorEvents() {
		if w, ok := ev["wobble"].(bool); ok && !w {
			cadenceSeen = true
		}
	}
	if !cadenceSeen {
		t.Errorf("expected a cadence-driven re-anchor (wobble=false); events: %v", logs.reanchorEvents())
	}
	if !srv.anyRequestContains("Your current plan") {
		t.Error("cadence re-anchor should have re-surfaced the plan")
	}
	sessionTodos.clear("sess-m6-cadence")
}

// TestM6AbnormalExitCarriesTodo proves the spec's "abnormal exits enumerate
// remaining items": a run that writes a plan and then exhausts its turns records
// the still-open items on the max_turns termination event.
func TestM6AbnormalExitCarriesTodo(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("todo", `{"items":"[x] read files\n[ ] extract helper\n[ ] open the PR"}`),
		stubToolCall("noop", `{"n":"1"}`), // keep calling tools → never terminates
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 3 // small, so it hits max_turns before repetition (>=4 identical) trips
	deps.Reg.Register(&TodoTool{})
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-m6-abnormal", "task-abnormal",
		"Refactor and open a PR.", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ev := logs.TerminationEvent(TerminationMaxTurns)
	if ev == nil {
		t.Fatalf("expected a max_turns termination; reasons: %v", logs.TerminationReasons())
	}
	remain, ok := ev["todo_remain"].([]interface{})
	if !ok || len(remain) == 0 {
		t.Fatalf("abnormal exit must enumerate remaining todo items; got todo_remain=%v", ev["todo_remain"])
	}
	// The completed item must not be listed; the two open ones must be.
	joined := ""
	for _, r := range remain {
		joined += " " + fmt.Sprint(r)
	}
	if !strings.Contains(joined, "extract helper") || !strings.Contains(joined, "open the PR") {
		t.Errorf("remaining should list the open items, got: %v", remain)
	}
	if strings.Contains(joined, "read files") {
		t.Errorf("completed item must not appear in remaining: %v", remain)
	}
	sessionTodos.clear("sess-m6-abnormal")
}

// TestM6FailOpenQuestionIsTerminal proves the anti-dilution property: when the
// model fails open with a specific question, the gate accepts it as terminal —
// it is NOT nudged toward fabricating a PR.
func TestM6FailOpenQuestionIsTerminal(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("noop", `{"n":"1"}`),
		stubContent("QUESTION: the issue doesn't say which base branch to target — main or develop?"),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 6
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-m6-question", "task-m6-question",
		"Create a PR for the change. Report the PR URL.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(out, "QUESTION:") {
		t.Errorf("final content should be the fail-open question: %q", out)
	}
	if logs.hasLogMsg("completion_nudge_sent") {
		t.Error("a fail-open question must NOT be nudged toward a PR")
	}
	if logs.hasLogMsg("completion_gate_failed") {
		t.Error("a fail-open question must not be scored as a gate failure")
	}
	if !logs.hasLogMsg("completion_gate_passed") {
		t.Error("expected the gate to pass on a legitimate fail-open question")
	}
}

// alwaysFailPRTool is a create-pr that always 404s the way the live root cause
// did — the work branch was never pushed to origin.
type alwaysFailPRTool struct{ calls int64 }

func (t *alwaysFailPRTool) Name() string        { return "create-pr" }
func (t *alwaysFailPRTool) Description() string { return "test-only create-pr that always 404s" }
func (t *alwaysFailPRTool) Parameters() map[string]string {
	return map[string]string{"head": "branch", "repo": "repo"}
}
func (t *alwaysFailPRTool) Execute(map[string]interface{}) toolpkg.ToolResult {
	atomic.AddInt64(&t.calls, 1)
	return toolpkg.ToolResult{Error: `HTTP 404: branch "agent/x" may not exist on remote, or token lacks permission. Push the branch first, then retry.`}
}

// TestFailOpenEscalationOnStuckRetryLoop pins Fix #3 (the "not PR-or-bust"
// guardrail): when create-pr keeps failing the same way, the loop stops
// re-anchoring and pushes the model to fix-once-or-report-FAILED, so it escalates
// with a proposed solution instead of burning the deadline retrying.
func TestFailOpenEscalationOnStuckRetryLoop(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("create-pr", `{"repo":"repo","head":"agent/x"}`),
		stubToolCall("create-pr", `{"repo":"repo","head":"agent/x"}`),
		stubToolCall("create-pr", `{"repo":"repo","head":"agent/x"}`),
		stubContent("FAILED: the work branch was never pushed to origin, so create-pr 404s. Proposed fix: commit-and-push via git-commit before create-pr."),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 10
	deps.MaxToolRetries = 0 // one failure per model call → threshold maps to rounds
	pr := &alwaysFailPRTool{}
	deps.Reg.Register(pr)
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-failopen", "task-failopen",
		"Open a PR for the completed work. Report the PR URL.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !logs.hasLogMsg("fail_open_escalation") {
		t.Error("expected a fail_open_escalation once create-pr failed the same way repeatedly")
	}
	if !srv.anyRequestContains("STOP retrying") {
		t.Error("expected the fail-open escalation to be injected into a later request")
	}
	if !strings.Contains(out, "FAILED:") {
		t.Errorf("model should have failed open with a reasoned FAILED, got: %q", out)
	}
}

// TestFailureSignatureGroupsSameClass pins that variable bits (branch names,
// numbers, quotes) don't defeat the stuck-loop detection.
func TestFailureSignatureGroupsSameClass(t *testing.T) {
	a := failureSignature("create-pr", `HTTP 404: branch "agent/hf-111" may not exist on remote, or token lacks permission.`)
	b := failureSignature("create-pr", `HTTP 404: branch "agent/hf-222" may not exist on remote, or token lacks permission.`)
	if a != b {
		t.Fatalf("same failure class should share a signature: %q vs %q", a, b)
	}
	// A different tool with the same text is a different signature.
	if failureSignature("git-commit", `HTTP 404: branch "x" may not exist on remote`) == a {
		t.Fatal("different tools must not share a failure signature")
	}
	// A genuinely different error class is distinct.
	if failureSignature("create-pr", "connection refused") == a {
		t.Fatal("different error classes must not collide")
	}
}

// fakeReviewTool is a create-review that always succeeds — the reviewer's
// terminal action.
type fakeReviewTool struct{ calls int64 }

func (t *fakeReviewTool) Name() string        { return "create-review" }
func (t *fakeReviewTool) Description() string { return "test-only create-review" }
func (t *fakeReviewTool) Parameters() map[string]string {
	return map[string]string{"repo": "r", "index": "n", "state": "APPROVED|REQUEST_CHANGES", "body": "b"}
}
func (t *fakeReviewTool) Execute(map[string]interface{}) toolpkg.ToolResult {
	atomic.AddInt64(&t.calls, 1)
	return toolpkg.ToolResult{Output: "submitted APPROVED review on PR #7"}
}

// TestReviewerCompletionGateForcesVerdict pins the P2.7 no_review fix: a reviewer
// (completion=review) that stops with prose but no submitted verdict is nudged
// until it actually calls create-review — the review-loop analogue of the
// builder's PR gate. Without this the live reviewer ended no_review.
func TestReviewerCompletionGateForcesVerdict(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("noop", `{"n":"1"}`),                    // a tool call, so hadToolCalls is set
		stubContent("The change looks correct; tests pass."), // early stop — NO verdict submitted
		stubToolCall("create-review", `{"repo":"kit/hirdforge","index":"7","state":"APPROVED","body":"LGTM"}`),
		stubContent("Verdict submitted."),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 10
	deps.Completion = "review"
	rev := &fakeReviewTool{}
	deps.Reg.Register(rev)
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	_, err := proc(context.Background(), "sess-rev-gate", "task-rev-gate",
		"Review the PR diff in this envelope and submit your verdict.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !logs.hasLogMsg("completion_nudge_sent") {
		t.Error("a reviewer that stopped without a verdict must be nudged")
	}
	if atomic.LoadInt64(&rev.calls) == 0 {
		t.Error("the gate must push the reviewer to actually call create-review")
	}
	if !logs.hasLogMsg("completion_gate_passed") {
		t.Error("once the verdict was submitted the gate must pass")
	}
}
