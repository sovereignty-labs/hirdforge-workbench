// Reactive [Subagent Wake] push (H1-B): when a child thread — one created via
// thread_launch (LaunchedByThreadID) or the task tool (ParentThreadID) — ends a
// turn (finished, stopped, error, or a max_rounds termination) or raises a
// pending ask_user question, the parent thread is woken reactively with a
// crisp summary. It mirrors pr_monitor's dispatchPRWake pattern exactly:
// enqueue onto a running parent turn, otherwise start a durable turn
// inheriting the parent's own selectors and access_mode (never escalating).
//
// Dedupe is in-memory by (childThreadID, turnID, eventKind): a turn never
// fires duplicate wakes, and the question kind dedupes per pending question
// ID so a second distinct question still wakes. No store column is needed —
// the wake is a push notification, not durable state to recover.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// subagentWakePrefix is the deterministic server marker that classifies a
// system-injected subagent wake; it is declared in messages.go next to
// prMonitorWakePrefix so classifyMessageOrigin sees both.

// subagentWakeExcerptMax bounds the trimmed final-assistant excerpt carried
// inside a wake prompt.
const subagentWakeExcerptMax = 1200

// subagentWake is the in-memory (childThreadID, refID, eventKind) dedupe map
// so one turn never fires the same wake twice. Keys of a child whose evidence
// is gone are dropped (see maybeWakeParentThreadWithKeys), so the map stays
// bounded without a store column.
type subagentWake struct {
	mu sync.Mutex
	m  map[string]bool
}

// add claims the key: true when this is the first claim (the wake may fire),
// false when it was already claimed (a duplicate turn must not double-wake).
func (w *subagentWake) add(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string]bool{}
	}
	if w.m[key] {
		return false
	}
	w.m[key] = true
	return true
}

func (w *subagentWake) drop(keys []string) {
	if len(keys) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range keys {
		delete(w.m, key)
	}
}

// subagentWakeKeysOf lists the dedupe keys a child thread's current evidence
// still justifies: one per settled turn (finished/stopped/error), plus one per
// pending ask_user question. Keys a child's parent can no longer receive are
// released so the map cannot grow across the process's lifetime.
func (s *Server) subagentWakeKeysOf(threadID string) []string {
	keys := []string{}
	for _, t := range s.store.ListTurns(threadID) {
		if t.State == "finished" || t.State == "stopped" || t.State == "error" {
			keys = append(keys, threadID+"|"+t.ID+"|turn_end")
		}
	}
	for _, q := range s.store.ListPendingUserQuestions(threadID) {
		keys = append(keys, threadID+"|"+q.ID+"|question")
	}
	return keys
}

// maybeWakeParentThread delivers (or skips) the reactive wake for a child
// thread. It is called from the child's turn-end path (finalizeTurn) and from
// the ask_user creation path, and is safe to call repeatedly: the dedupe map
// decides whether this event was already pushed.
func (s *Server) maybeWakeParentThread(child Thread) {
	// Shutdown guard (CI race fix): a wake that runs while the server is
	// draining must not touch the store at all — its evidence scan would hit
	// a closed SQLite and panic (ListPendingUserQuestions: database is
	// closed). Close cancels bgContext before draining the wake goroutines
	// (wakeWG), so isShuttingDown() is the exact guard here.
	if s.isShuttingDown() {
		return
	}
	s.maybeWakeParentThreadWithKeys(child, s.subagentWakeKeysOf(child.ID))
}

func (s *Server) maybeWakeParentThreadWithKeys(child Thread, liveKeys []string) {
	// Same guard again: this entry point also runs after the parent lookup,
	// and every store read below must be refused during shutdown.
	if s.isShuttingDown() {
		return
	}
	parentID := ""
	if child.ParentThreadID != nil {
		parentID = *child.ParentThreadID
	}
	if parentID == "" && child.LaunchedByThreadID != nil {
		parentID = *child.LaunchedByThreadID
	}
	// Non-child threads wake nothing; a wake of a missing or archived parent
	// never recurses — nothing is delivered, and the child's dedupe keys are
	// released so the map stays bounded.
	if parentID == "" {
		s.subagentWake.drop(liveKeys)
		return
	}
	if parent, ok := s.store.GetThread(parentID); !ok || parent.ArchivedAt != nil {
		s.subagentWake.drop(liveKeys)
		return
	}

	// Pending questions first: they are the parent's decision point and
	// outrank a concurrent turn end for the same child.
	for _, q := range s.store.ListPendingUserQuestions(child.ID) {
		if s.subagentWake.add(child.ID + "|" + q.ID + "|question") {
			s.dispatchSubagentWake(child.ID, parentID,
				s.formatSubagentWakeQuestionPrompt(child, q), "question", q.ID)
			return
		}
	}
	// Otherwise inspect ONLY the latest settled turn (turns are ordered
	// oldest-to-newest by started_at ASC, rowid ASC). Scanning oldest-first
	// would claim Turn 0 after a restart or multi-turn child, quoting stale
	// Turn 0 text instead of the latest completed reply. Settled turns' keys
	// are never dropped here: an already-claimed latest turn stays claimed
	// across repeated evaluations, and older turns 0..N-1 never re-fire.
	turns := s.store.ListTurns(child.ID)
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		if t.State != "finished" && t.State != "stopped" && t.State != "error" {
			continue
		}
		if s.subagentWake.add(child.ID + "|" + t.ID + "|turn_end") {
			if i > 0 {
				older := make([]string, 0, i)
				for j := 0; j < i; j++ {
					older = append(older, child.ID+"|"+turns[j].ID+"|turn_end")
				}
				s.subagentWake.drop(older)
			}
			excerpt := s.subagentTurnExcerpt(child.ID, t.ID)
			s.dispatchSubagentWake(child.ID, parentID,
				s.formatSubagentWakePrompt(child, t.State, t.Model, excerpt), "turn_end", t.ID)
		}
		return
	}
}

// subagentTurnExcerpt is the trimmed final assistant message of a child's
// turn (up to subagentWakeExcerptMax bytes), or a short placeholder when the
// turn produced no assistant text.
func (s *Server) subagentTurnExcerpt(childThreadID, turnID string) string {
	var last string
	for _, m := range s.store.ListMessagesByTurn(turnID) {
		if m.Role == "assistant" && strings.TrimSpace(m.Text) != "" {
			last = strings.TrimSpace(m.Text)
		}
	}
	if last == "" {
		return "(no assistant output recorded)"
	}
	return clipSummary(last, subagentWakeExcerptMax)
}

// formatSubagentWakePrompt renders the H1-B wake contract:
//
//	[Subagent Wake] Child thread <id> ("<title>", model=<model>, branch=<branch>) <status>:
//	<trimmed excerpt>
func (s *Server) formatSubagentWakePrompt(child Thread, status, model, excerpt string) string {
	title := child.Title
	if title == "" {
		title = "untitled"
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = "(unknown)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s Child thread %s (\"%s\", model=%s, branch=%s) %s:\n%s",
		subagentWakePrefix, child.ID, clipSummary(title, 120), model, child.Branch, status, clipSummary(excerpt, subagentWakeExcerptMax))
	return b.String()
}

// formatSubagentWakeQuestionPrompt renders the wake for a pending ask_user
// question raised by a child.
func (s *Server) formatSubagentWakeQuestionPrompt(child Thread, q storepkg.UserQuestion) string {
	title := child.Title
	if title == "" {
		title = "untitled"
	}
	model := "(default)"
	if child.ModelOverride != nil && strings.TrimSpace(*child.ModelOverride) != "" {
		model = *child.ModelOverride
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s Child thread %s (\"%s\", model=%s, branch=%s) is waiting on a question:\n%s",
		subagentWakePrefix, child.ID, clipSummary(title, 120), model, child.Branch, summarizePendingQuestion(q))
	return b.String()
}

// summarizePendingQuestion renders a pending question's text compactly.
func summarizePendingQuestion(q storepkg.UserQuestion) string {
	var items []struct {
		ID      string `json:"id"`
		Header  string `json:"header"`
		Questio string `json:"question"`
	}
	if err := json.Unmarshal([]byte(q.QuestionsJSON), &items); err != nil || len(items) == 0 {
		return clipSummary(strings.TrimSpace(q.QuestionsJSON), subagentWakeExcerptMax)
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		head := strings.TrimSpace(it.Header)
		if head == "" {
			head = strings.TrimSpace(it.ID)
		}
		lines = append(lines, clipSummary("- ["+head+"] "+strings.TrimSpace(it.Questio), 240))
	}
	return strings.Join(lines, "\n")
}

// dispatchSubagentWake delivers one wake to the parent, mirroring
// dispatchPRWake: enqueue a FIFO queue item onto a running parent turn
// (mode=queue — never a steer, so an in-flight operator turn is never
// clobbered), otherwise start a full durable turn inheriting the parent's own
// selectors and access_mode.
// Delivery is non-blocking for the child: the work rides the server's
// background context in its own goroutine.
func (s *Server) dispatchSubagentWake(childID, parentID, prompt, kind, refID string) {
	if prompt == "" {
		return
	}
	s.event("subagent.wake_dispatched", eventRefs{threadID: childID}, map[string]any{
		"parent_thread": parentID, "kind": kind, "ref": refID,
	})
	s.spawnWakeDelivery(parentID, prompt, childID, kind)
}

// spawnWakeEvaluation starts a maybeWakeParentThread goroutine tracked on
// wakeWG so Close can drain it before store.Close() (the CI race fix: the
// goroutine's evidence scan must never outlive the DB).
func (s *Server) spawnWakeEvaluation(th Thread) {
	if s.wakeClosing() {
		return
	}
	s.wakeWG.Add(1)
	go func() {
		defer s.wakeWG.Done()
		s.maybeWakeParentThread(th)
	}()
}

// spawnWakeDelivery starts the delivery goroutine and tracks it on wakeWG:
// Close drains wakeWG BEFORE store.Close(), so it is structurally impossible
// for a wake goroutine to touch a closed SQLite DB.
func (s *Server) spawnWakeDelivery(parentID, prompt, childID, kind string) {
	if s.wakeClosing() {
		return
	}
	s.wakeWG.Add(1)
	go func() {
		defer s.wakeWG.Done()
		s.deliverSubagentWake(parentID, prompt, childID, kind)
	}()
}

func (s *Server) deliverSubagentWake(parentID, prompt, childID, kind string) {
	ctx := s.bgContext()
	if ctx.Err() != nil {
		return
	}
	// Re-check the parent at delivery time: it may have been archived between
	// the claim and the goroutine.
	if parent, ok := s.store.GetThread(parentID); !ok || parent.ArchivedAt != nil {
		s.event("subagent.wake_skipped", eventRefs{threadID: childID}, map[string]any{
			"parent_thread": parentID, "reason": "archived or missing",
		})
		return
	}
	// 1. Parent busy (or racing an operator message or closing host for the
	// slot): enqueue as a FIFO queue item (mode=queue), waiting briefly if a
	// previous host is mid-close -> finishSession(), otherwise start a durable
	// turn inheriting the parent's own selectors (never escalating).
	_, enqueued, _, err := s.enqueueOrStartBackgroundWake(ctx, parentID, prompt)
	if enqueued {
		s.event("subagent.wake_enqueued", eventRefs{threadID: childID}, map[string]any{
			"parent_thread": parentID, "kind": kind,
		})
		return
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.event("subagent.wake_failed", eventRefs{threadID: childID}, map[string]any{
			"parent_thread": parentID, "error": err.Error(),
		})
	}
}

// waitHostSettled waits briefly for a closing/stopping host on threadID to
// finish settling so a wake landing in the host.close() -> finishSession()
// window does not race startTurn and fail with "already has a running".
func (s *Server) waitHostSettled(ctx context.Context, threadID string, timeout time.Duration) bool {
	host := s.liveHost(threadID)
	if host == nil || host.isActive() || host.settled == nil {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-host.settled:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// enqueueOrStartBackgroundWake delivers a background wake to threadID using
// mode=queue when a turn is active, waiting out a closing host's settle window
// if needed, and falling back to startTurn (and FIFO enqueue on concurrent-start
// conflict).
func (s *Server) enqueueOrStartBackgroundWake(ctx context.Context, threadID, prompt string) (Session, bool, string, error) {
	if _, ok := s.tryEnqueueWithMode(threadID, prompt, storepkg.QueueModeQueue, ""); ok {
		turnID, _, _ := s.runningTurn(threadID)
		return Session{}, true, turnID, nil
	}
	if !s.waitHostSettled(ctx, threadID, 10*time.Second) {
		return Session{}, false, "", ctx.Err()
	}
	if _, ok := s.tryEnqueueWithMode(threadID, prompt, storepkg.QueueModeQueue, ""); ok {
		turnID, _, _ := s.runningTurn(threadID)
		return Session{}, true, turnID, nil
	}
	ses, err := s.startTurn(ctx, threadID, prompt, "", "", nil)
	if err != nil {
		var ce errConflict
		if errors.As(err, &ce) && strings.Contains(err.Error(), "already has a running") {
			if _, ok := s.tryEnqueueWithMode(threadID, prompt, storepkg.QueueModeQueue, ""); ok {
				turnID, _, _ := s.runningTurn(threadID)
				return Session{}, true, turnID, nil
			}
			if s.waitHostSettled(ctx, threadID, 10*time.Second) {
				if _, ok := s.tryEnqueueWithMode(threadID, prompt, storepkg.QueueModeQueue, ""); ok {
					turnID, _, _ := s.runningTurn(threadID)
					return Session{}, true, turnID, nil
				}
				ses, err = s.startTurn(ctx, threadID, prompt, "", "", nil)
			} else {
				return Session{}, false, "", ctx.Err()
			}
		}
	}
	return ses, false, "", err
}
