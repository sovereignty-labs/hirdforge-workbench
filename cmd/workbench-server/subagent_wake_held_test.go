// Wave B9: the held-transition [Subagent Wake] push. A child thread that
// registers a policy held step must wake its parent reactively so the
// orchestrator never polls thread_list to discover a held worker — and the
// same hold event must never fire twice (dedupe per decision id).
package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// newHeldWakeHarness builds a subagent harness whose inference endpoint is a
// stub, so wake delivery can start the parent's follow-up turn and the parent
// actually receives the [Subagent Wake] user message.
func newHeldWakeHarness(t *testing.T) *subagentTestHarness {
	t.Helper()
	stub := newStubModel(t, 0, scriptedReply{content: "parent acknowledged hold"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	return &subagentTestHarness{t: t, srv: h.srv}
}

// TestSubagentWakeHeldChildWakesParent pins the held-transition contract: a
// child thread with a pending approval hold fires exactly one [Subagent Wake]
// to its parent, clearly stating the "held" status.
func TestSubagentWakeHeldChildWakesParent(t *testing.T) {
	h := newHeldWakeHarness(t)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo)
	pid := str(proj, "id")
	parentID := str(h.createThread(pid, map[string]any{"title": "Orchestrator"}), "id")

	childRes, err := h.srv.launchTopLevelThread(context.Background(), parentID, launchThreadInput{
		Title:     "Worker",
		ProjectID: pid,
	})
	if err != nil {
		t.Fatalf("launchTopLevelThread: %v", err)
	}
	childID := childRes.Thread.ID

	rec, _, err := h.srv.decisions.register(
		childID, "s_held_1", modeStandard, "host_exec",
		map[string]interface{}{"command": "git push origin main"},
		tierHeld, ruleHostExec, "requires operator approval",
	)
	if err != nil {
		t.Fatalf("register held decision: %v", err)
	}

	// The held-transition hook fires synchronously on the register path.
	h.srv.notifyParentOfHeldDecision(childID, *rec)

	wakes := waitForWakeUserMessages(t, h.srv, parentID, 1)
	if len(wakes) < 1 {
		t.Fatalf("parent never woke: %d wakes", len(wakes))
	}
	text := strings.TrimSpace(wakes[0].Text)
	if !strings.HasPrefix(text, subagentWakePrefix) {
		t.Errorf("wake must carry the [%s] marker, got: %q", subagentWakePrefix, text)
	}
	if !strings.Contains(text, "held") {
		t.Errorf("wake must state the held status, got: %q", text)
	}
	if !strings.Contains(text, childID) {
		t.Errorf("wake must name the child thread %s, got: %q", childID, text)
	}
	if !strings.Contains(text, rec.ID) {
		t.Errorf("wake must name the decision %s, got: %q", rec.ID, text)
	}

	// Dedupe: a second notify for the SAME decision id must not double-wake.
	h.srv.notifyParentOfHeldDecision(childID, *rec)
	time.Sleep(150 * time.Millisecond)
	if n := countWakeUserMessages(h.srv, parentID); n != 1 {
		t.Errorf("same hold must wake exactly once, got %d wakes:\n%s", n, allWakeTexts(h.srv, parentID))
	}
}

// TestSubagentWakeHeldWakeSkipsNonChild pins the fast path: a thread that is
// not a child (no parent linkage) never wakes anyone, hold or not.
func TestSubagentWakeHeldWakeSkipsNonChild(t *testing.T) {
	h := newHeldWakeHarness(t)
	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo), "id")
	topID := str(h.createThread(pid, map[string]any{"title": "Top-level"}), "id")

	rec, _, err := h.srv.decisions.register(
		topID, "s_top_1", modeStandard, "host_exec",
		map[string]interface{}{"command": "git push origin main"},
		tierHeld, ruleHostExec, "requires operator approval",
	)
	if err != nil {
		t.Fatalf("register held decision: %v", err)
	}
	h.srv.notifyParentOfHeldDecision(topID, *rec)
	time.Sleep(150 * time.Millisecond)
	if n := countWakeUserMessages(h.srv, topID); n != 0 {
		t.Errorf("non-child thread must not wake itself, got %d wakes", n)
	}
}

// allWakeTexts renders every wake message the parent received, for failure output.
func allWakeTexts(srv *Server, parentID string) string {
	var b strings.Builder
	for _, m := range srv.store.ListMessages(parentID) {
		if m.Role == "user" && strings.HasPrefix(strings.TrimSpace(m.Text), subagentWakePrefix) {
			b.WriteString(m.Text + "\n---\n")
		}
	}
	return b.String()
}
