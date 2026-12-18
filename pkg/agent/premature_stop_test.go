package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

// --- pure helper coverage ---------------------------------------------------

func TestLooksLikeMidTaskHandoffPositive(t *testing.T) {
	positives := []string{
		"Gates pass. Committing and opening the PR.",
		"All green — now committing the change.",
		"Next I will commit and push the branch.",
		"Let me commit the fix now.",
		"Proceeding to run the test suite.",
		"Fix looks good. about to push to origin.",
	}
	for _, text := range positives {
		if !looksLikeMidTaskHandoff(text) {
			t.Errorf("expected handoff: %q", text)
		}
	}
}

func TestLooksLikeMidTaskHandoffNegative(t *testing.T) {
	negatives := []string{
		"",
		"The answer is 42 because the loop terminates when the queue drains.",
		"Committed. The PR is at https://git.example.com/o/r/pulls/3.",
		"I will leave the commit to you.",
		strings.Repeat("x", midTaskHandoffLimit+1) + " now committing",
	}
	for _, text := range negatives {
		if looksLikeMidTaskHandoff(text) {
			t.Errorf("unexpected handoff: %q", text)
		}
	}
}

func TestLooksLikeUnverifiedActionClaimPositive(t *testing.T) {
	user := "Please create a PR for the fix."
	claims := []string{
		"Done. Committed 3f2a1c9d4e5 and opened the PR.",
		"Pushed the branch stage/exec-timeout-and-agent-guardrails.",
		"PR #42 is up with the guardrail fix.",
		"Updated with commit abc1234abcd123.",
		"All tests passed.",
		"Edited main.go to fix the loop.",
	}
	for _, reply := range claims {
		if !looksLikeUnverifiedActionClaim(user, reply) {
			t.Errorf("expected unverified claim: %q", reply)
		}
	}
}

func TestLooksLikeUnverifiedActionClaimNegative(t *testing.T) {
	// A plain Q&A request never triggers, even with artifact-looking text.
	if looksLikeUnverifiedActionClaim("what does this function do?", "Edited main.go earlier; here is the flow.") {
		t.Error("plain Q&A must not trigger")
	}
	// No claim in the reply.
	if looksLikeUnverifiedActionClaim("create a PR for the fix", "Here is the patch I would apply.") {
		t.Error("reply without an artifact claim must not trigger")
	}
	if looksLikeUnverifiedActionClaim("create a PR", "") {
		t.Error("empty reply must not trigger")
	}
}

func TestPrematureStopGuardLogic(t *testing.T) {
	handoff := "Gates pass. Committing and opening the PR."
	user := "Please create a PR for the fix."
	claim := "Done. Committed 3f2a1c9d4e5 and opened the PR."

	// Mid-task stop after tools.
	if !prematureStopGuard(true, false, "unrelated prompt", handoff) {
		t.Error("mid-task handoff after tool calls must nudge")
	}
	// Already nudged: never again.
	if prematureStopGuard(true, true, "unrelated prompt", handoff) {
		t.Error("guard must cap at one nudge")
	}
	// Zero-tool-call fabricated claim on an actionable request.
	if !prematureStopGuard(false, false, user, claim) {
		t.Error("fabricated claim must nudge")
	}
	// Same claim but the request does not demand completion.
	if prematureStopGuard(false, false, "what is 2+2?", claim) {
		t.Error("claim on a non-actionable request must not nudge")
	}
	// Normal summaries never trigger.
	if prematureStopGuard(true, false, user, "Committed. PR is up.") {
		t.Error("completed summary must not nudge")
	}
	if prematureStopGuard(false, false, user, "The fix would touch main.go.") {
		t.Error("hypothetical answer must not nudge")
	}
	// Empty reply never triggers.
	if prematureStopGuard(false, false, user, "   ") {
		t.Error("empty reply must not nudge")
	}
}

// --- stub loop E2E ----------------------------------------------------------

// A mid-task promise after tools gets exactly one nudge, then the model's
// tool call completes the turn.
func TestPrematureStopNudgesMidTaskHandoffOnce(t *testing.T) {
	logs := captureLogs(t)
	const promise = "Gates pass. Committing and opening the PR."
	const answer = "Done. PR #7 is open."
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent(promise),
		stubToolCall("repeat-probe", `{}`),
		stubContent(answer),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.MaxToolRounds = 6

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-premature-1", "", "commit and open the PR", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt64(&probe.calls) != 2 {
		t.Fatalf("probe calls = %d, want 2 (pre-stop + post-nudge)", probe.calls)
	}
	if !logs.hasLogMsg("premature_stop_nudge") {
		t.Fatal("expected premature_stop_nudge")
	}
	if strings.Count(out, "premature") > 0 {
		t.Errorf("nudge text must not leak into the answer: %q", out)
	}
	if !strings.Contains(out, answer) {
		t.Fatalf("final content = %q, want the completed answer", out)
	}
}

// A zero-tool-call fabricated commit claim gets exactly one nudge; after the
// nudge even another no-tool stop is accepted (strictly bounded to 1).
func TestPrematureStopBoundedToOneNudge(t *testing.T) {
	logs := captureLogs(t)
	const claim = "Done. Committed 3f2a1c9d4e5 and pushed the branch."
	const final = "The work is complete: gates pass and the PR is merged."
	srv := newStubInferenceServer(t,
		stubContent(claim),
		stubContent(final),
		stubContent(final), // repeats if the loop over-fires
	)
	deps := harnessDeps(srv)
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.MaxToolRounds = 6

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-premature-2", "", "Please create a PR for the fix.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !logs.hasLogMsg("premature_stop_nudge") {
		t.Fatal("expected premature_stop_nudge")
	}
	// Exactly one nudge: a third request must never be made for the nudge.
	nudges := 0
	for _, rec := range logs.entries() {
		if rec["msg"] == "premature_stop_nudge" {
			nudges++
		}
	}
	if nudges != 1 {
		t.Fatalf("premature_stop_nudge count = %d, want exactly 1", nudges)
	}
	if !strings.Contains(out, final) {
		t.Fatalf("final content = %q, want the accepted stop", out)
	}
	// Two inference turns: the claim, then the post-nudge stop. The streaming
	// regeneration adds a third wire call (tool_loop_content_fallback), which
	// predates this guardrail.
	if srv.callCount() < 2 || srv.callCount() > 3 {
		t.Fatalf("inference calls = %d, want 2 (claim, nudge -> accepted stop)", srv.callCount())
	}
}

// Plain Q&A and normal completion summaries never false-trigger.
func TestPrematureStopQuietOnNormalTurns(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubContent("The loop terminates when the queue drains."),
	)
	deps := harnessDeps(srv)
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-qa", "", "how does the loop terminate?", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if logs.hasLogMsg("premature_stop_nudge") {
		t.Fatal("plain Q&A must not nudge")
	}
	// Initial turn plus the streaming regeneration (pre-existing behavior).
	if srv.callCount() < 1 || srv.callCount() > 2 {
		t.Fatalf("inference calls = %d, want 1 or 2", srv.callCount())
	}
}
