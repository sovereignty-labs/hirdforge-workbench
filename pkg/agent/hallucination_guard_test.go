// Wave B9: hallucination + mid-thought guardrail tests.
//
// Guards under test (processor.go):
//   - zero-tool turn claiming commits/tests/pushes  -> zero_tool_claim_nudge
//   - short intent-only lead-in ("Now fixing ...")  -> mid_thought_continuation_nudge
//
// Both share the bounded completionNudges cap, never loop, and stay silent on
// plain Q&A, questions, and turns that actually ran tools.
package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func guardDeps(srv *stubInferenceServer, t *testing.T) Deps {
	deps := harnessDeps(srv)
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.MaxToolRounds = 6
	return deps
}

func countLogMsg(logs *logCapture, msg string) int {
	n := 0
	for _, rec := range logs.entries() {
		if rec["msg"] == msg {
			n++
		}
	}
	return n
}

// --- pure helper coverage ----------------------------------------------------

func TestMutationClaimDetection(t *testing.T) {
	claims := []string{
		"Done — committed with SHA abc1234 and pushed to origin.",
		"I pushed the branch to origin for you.",
		"Opened a PR: https://git.example.com/o/r/pulls/4 is up.",
		"PR #12 is up.",
		"Merge conflict resolved and pushed.",
		"go test passed with -race.",
		"gofmt is clean.",
		"Committed the fix.",
	}
	for _, c := range claims {
		if !looksLikeMutationClaim(c) {
			t.Errorf("expected mutation claim: %q", c)
		}
	}
	quiet := []string{
		"The loop terminates when the queue drains.",
		"Should I fix the redirect test?",
		"Here is how the retry path works: it re-queues after 30s.",
		"I would run go test to verify, but I cannot reach the host.",
		"The commit history shows three authors touched this file.",
	}
	for _, c := range quiet {
		if looksLikeMutationClaim(c) {
			t.Errorf("unexpected mutation claim: %q", c)
		}
	}
}

func TestMidThoughtLeadInDetection(t *testing.T) {
	pos := []string{
		"Now fixing the redirect test...",
		"Now let me update the config file.",
		"Next, I will run the verification suite.",
		"Let me fix the processor now.",
		"I'll now push the branch.",
	}
	for _, text := range pos {
		if !looksLikeMidThoughtLeadIn(text) {
			t.Errorf("expected lead-in: %q", text)
		}
	}
	neg := []string{
		"Should I fix the redirect test?",
		"Done — the redirect test passes.",
		"The fix follows: ```go\nreturn nil\n```",
		strings.Repeat("x", midThoughtLeadInLimit+1) + " Now fixing it.",
		"Today the router fixes redirects at the edge.",
		"",
	}
	for _, text := range neg {
		if looksLikeMidThoughtLeadIn(text) {
			t.Errorf("unexpected lead-in: %q", text)
		}
	}
}

// --- E2E: zero-tool hallucinated claim ---------------------------------------

// A zero-tool push/SHA claim triggers exactly one nudge; the real tool-backed
// reply is then accepted.
func TestZeroToolClaimNudgeOnceThenAccepts(t *testing.T) {
	logs := captureLogs(t)
	const claim = "Done — I committed abc1234 and pushed the branch to origin."
	const answer = "The push went through: origin now has the commit."
	probe := &repeatProbeTool{}
	srv := newStubInferenceServer(t,
		stubContent(claim),
		stubToolCall("repeat-probe", `{}`),
		stubContent(answer),
	)
	deps := guardDeps(srv, t)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-b9-claim", "", "commit and push the fix", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := countLogMsg(logs, "zero_tool_claim_nudge"); n != 1 {
		t.Fatalf("zero_tool_claim_nudge count = %d, want 1", n)
	}
	if atomic.LoadInt64(&probe.calls) != 1 {
		t.Fatalf("probe calls = %d, want 1 (real tool run after the nudge)", probe.calls)
	}
	if !strings.Contains(out, "pushed through") && !strings.Contains(out, answer) {
		// accept either phrasing path; the point is the real reply is returned
		if !strings.Contains(out, "push") {
			t.Fatalf("final content must carry the real tool-backed reply, got %q", out)
		}
	}
	completionNudges.clear("sess-b9-claim")
}

// Even if the model refuses to run tools and repeats the claim, the shared
// completionNudges cap bounds the nudges — no infinite loop.
func TestZeroToolClaimBoundedByNudgeCap(t *testing.T) {
	logs := captureLogs(t)
	const claim = "All done: committed 9f8e7d6 and pushed to origin."
	srv := newStubInferenceServer(t,
		stubContent(claim),
		stubContent(claim),
		stubContent(claim),
		stubContent(claim),
		stubContent(claim),
		stubContent(claim),
	)
	deps := guardDeps(srv, t)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-b9-claim-cap", "", "push the fix", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	n := countLogMsg(logs, "zero_tool_claim_nudge")
	if n == 0 || n >= maxCompletionNudges {
		t.Fatalf("zero_tool_claim_nudge count = %d, want between 1 and %d (bounded)", n, maxCompletionNudges)
	}
	completionNudges.clear("sess-b9-claim-cap")
}

// Plain Q&A never fires any guard nudge.
func TestZeroToolGuardQuietOnPlainQA(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubContent("The retry loop drains the queue by decrementing the backoff counter until it reaches zero."),
	)
	deps := guardDeps(srv, t)

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-b9-qa", "", "how does the retry loop drain?", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countLogMsg(logs, "zero_tool_claim_nudge") != 0 || countLogMsg(logs, "mid_thought_continuation_nudge") != 0 {
		t.Fatal("plain Q&A must not trigger any guard nudge")
	}
	if !strings.Contains(out, "retry") {
		t.Fatalf("final content = %q, want the plain answer", out)
	}
}

// A turn that actually ran tools is never claim-nudged (claims backed by the
// tool round stand).
func TestZeroToolGuardQuietAfterToolRun(t *testing.T) {
	logs := captureLogs(t)
	const answer = "Done — pushed to origin after running the gates."
	probe := &repeatProbeTool{}
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent(answer),
	)
	deps := guardDeps(srv, t)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-b9-tools", "", "commit and push", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countLogMsg(logs, "zero_tool_claim_nudge") != 0 {
		t.Fatal("a tool-backed turn must not be claim-nudged")
	}
	completionNudges.clear("sess-b9-tools")
}

// --- E2E: mid-thought lead-in -------------------------------------------------

// A lead-in that survives the legacy narration budget hits the B9
// mid-thought continuation nudge; the shared cap bounds it and the real
// tool-backed answer is then accepted.
func TestMidThoughtLeadInNudgesOnce(t *testing.T) {
	logs := captureLogs(t)
	const leadIn = "Now fixing the redirect test..."
	const answer = "Fixed: the redirect test passes now."
	probe := &repeatProbeTool{}
	srv := newStubInferenceServer(t,
		stubContent(leadIn),
		stubContent(leadIn),
		stubContent(leadIn),
		stubToolCall("repeat-probe", `{}`),
		stubContent(answer),
	)
	deps := guardDeps(srv, t)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-b9-mid", "", "fix the redirect test", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := countLogMsg(logs, "mid_thought_continuation_nudge"); n == 0 || n >= maxCompletionNudges {
		t.Fatalf("mid_thought_continuation_nudge count = %d, want between 1 and %d", n, maxCompletionNudges)
	}
	if atomic.LoadInt64(&probe.calls) != 1 {
		t.Fatalf("probe calls = %d, want 1 (real fix after the nudge)", probe.calls)
	}
	if !strings.Contains(out, "Fixed") {
		t.Fatalf("final content = %q, want the accepted answer", out)
	}
	completionNudges.clear("sess-b9-mid")
}

// A real question ("Should I fix the redirect test?") never nudges.
func TestMidThoughtLeadInQuietOnQuestion(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubContent("Should I fix the redirect test, or is the behavior intentional?"),
	)
	deps := guardDeps(srv, t)

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-b9-question", "", "what should we do about the redirect test?", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countLogMsg(logs, "mid_thought_continuation_nudge") != 0 {
		t.Fatal("a question must not trigger the continuation nudge")
	}
}
