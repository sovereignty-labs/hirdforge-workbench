// Held-transition [Subagent Wake] push (Wave B9): a child thread that raises a
// pending approval hold (policy held step) transitions into "held" — its turn
// blocks inside policy Decide until the operator decides or the session ctx
// cancels. Without a push the parent orchestrator would never know: it would
// have to poll thread_list to discover the held worker. When a hold is
// REGISTERED on a child thread, the parent is woken reactively with a crisp
// "is held awaiting operator approval" summary.
//
// Dedupe reuses thread_wake's in-memory subagentWake map, keyed per pending
// decision id (childID|decisionID|hold), so one hold event never fires twice
// no matter how many times maybeWakeParentThread re-scans the child. When the
// hold is decided (or expires) its key is dropped, so a later hold on the same
// thread still wakes. The wake is a push notification, never durable state.
package main

import (
	"fmt"
	"strings"
)

// subagentHoldWakeKind is the dispatch/dedupe event kind for a held-transition
// wake (thread_wake's turn_end and question kinds keep their own namespaces).
const subagentHoldWakeKind = "hold"

// notifyParentOfHeldDecision wakes a child thread's parent when the hold just
// registered on it. Non-child threads (no ParentThreadID / LaunchedByThreadID)
// wake nothing — fast path, matching the turn-end wake contract. Errors in the
// store lookup are non-fatal: the hold itself stands, only the notification is
// skipped (the wake is push best-effort, never durable state).
func (s *Server) notifyParentOfHeldDecision(threadID string, rec DecisionRecord) {
	if s == nil || s.isShuttingDown() {
		return
	}
	child, ok := s.store.GetThread(threadID)
	if !ok {
		return
	}
	parentID := ""
	if child.ParentThreadID != nil {
		parentID = *child.ParentThreadID
	}
	if parentID == "" && child.LaunchedByThreadID != nil {
		parentID = *child.LaunchedByThreadID
	}
	if parentID == "" {
		return
	}
	if parent, ok := s.store.GetThread(parentID); !ok || parent.ArchivedAt != nil {
		return
	}
	// Per-decision dedupe: one registered hold wakes once, however many times
	// the child's wake evaluation re-scans its evidence.
	if !s.subagentWake.add(rec.ID + "|" + subagentHoldWakeKind) {
		return
	}
	s.dispatchSubagentWake(child.ID, parentID,
		s.formatSubagentWakeHeldPrompt(child, rec), subagentHoldWakeKind, rec.ID)
}

// formatSubagentWakeHeldPrompt renders the held-transition wake contract:
//
//	[Subagent Wake] Child thread <id> ("<title>", model=<model>, branch=<branch>) held awaiting operator approval (decision <decisionID>):
//	- [tool <tool> / rule <rule>] <reason>
func (s *Server) formatSubagentWakeHeldPrompt(child Thread, rec DecisionRecord) string {
	title := child.Title
	if title == "" {
		title = "untitled"
	}
	model := "(default)"
	if child.ModelOverride != nil && strings.TrimSpace(*child.ModelOverride) != "" {
		model = *child.ModelOverride
	}
	reason := strings.TrimSpace(rec.Reason)
	if reason == "" {
		reason = "no reason recorded"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s Child thread %s (\"%s\", model=%s, branch=%s) is %s awaiting operator approval (decision %s):\n- [tool %s / rule %s] %s",
		subagentWakePrefix, child.ID, clipSummary(title, 120), model, child.Branch,
		"held", rec.ID, rec.Tool, rec.Rule, clipSummary(reason, subagentWakeExcerptMax))
	return b.String()
}

// dropHoldWakeKey releases the dedupe key of one hold so the map stays bounded.
func (s *Server) dropHoldWakeKey(decisionID string) {
	s.subagentWake.drop([]string{decisionID + "|" + subagentHoldWakeKind})
}
