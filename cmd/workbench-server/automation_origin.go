package main

import (
	"context"
	"sync"
)

// Automation provenance (Phase 3 recursion guard).
//
// The automations engine refuses to fire on an event that an automation
// itself produced (origin_rule_id / automation_depth on the event). That guard
// is only real if the server actually stamps those fields onto every event an
// automation causes. Three hops can carry an automation's effect:
//
//	automation -> queued message -> (popped) session -> turn.ended / session.stopped
//	automation -> loop            -> loop.* events, and the loop's own sessions
//
// autoOrigins tracks the origin per hop in memory (it is a liveness marker for
// in-flight work, not durable state: a restart settles every loop and session,
// see recover()). Entries are removed on every terminal path so the maps stay
// bounded.
type automationOrigin struct {
	ruleID string
	depth  int
	// threadID is bookkeeping for queued-message entries only (so a thread's
	// pending items can be forgotten without a DB read); it is never stamped.
	threadID string
}

func (o automationOrigin) isZero() bool { return o.ruleID == "" && o.depth == 0 }

// higher returns whichever origin is deeper (ties keep o): a session that
// descends from two automation-produced hops carries the deeper provenance.
func (o automationOrigin) higher(other automationOrigin) automationOrigin {
	if other.depth > o.depth || (o.isZero() && !other.isZero()) {
		return other
	}
	return o
}

// stamp adds the provenance keys to an event payload when the origin is set.
// The payload is returned (allocated when nil) so callers can chain.
func (o automationOrigin) stamp(payload map[string]any) map[string]any {
	if o.isZero() {
		return payload
	}
	if payload == nil {
		payload = map[string]any{}
	}
	payload["origin_rule_id"] = o.ruleID
	payload["automation_depth"] = o.depth
	return payload
}

// originKind selects one of the tracker's three maps.
type originKind int

const (
	originLoop originKind = iota
	originQueue
	originSession
)

// automationOrigins is the thread-safe tracker embedded in Server. Every
// access (including the map selection) happens under mu.
type automationOrigins struct {
	mu       sync.Mutex
	loops    map[string]automationOrigin // loop id -> origin
	queue    map[string]automationOrigin // queued message id -> origin
	sessions map[string]automationOrigin // session id -> origin
}

// bucket returns the map for k, allocating it. Caller holds mu.
func (a *automationOrigins) bucket(k originKind) map[string]automationOrigin {
	switch k {
	case originLoop:
		if a.loops == nil {
			a.loops = map[string]automationOrigin{}
		}
		return a.loops
	case originQueue:
		if a.queue == nil {
			a.queue = map[string]automationOrigin{}
		}
		return a.queue
	default:
		if a.sessions == nil {
			a.sessions = map[string]automationOrigin{}
		}
		return a.sessions
	}
}

func (a *automationOrigins) set(k originKind, id string, o automationOrigin) {
	if id == "" || o.isZero() {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.bucket(k)[id] = o
}

func (a *automationOrigins) get(k originKind, id string) automationOrigin {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bucket(k)[id]
}

func (a *automationOrigins) take(k originKind, id string) automationOrigin {
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.bucket(k)
	o := b[id]
	delete(b, id)
	return o
}

// size reports the number of live entries (tests assert cleanup).
func (a *automationOrigins) size(k originKind) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.bucket(k))
}

func (s *Server) setLoopOrigin(loopID string, o automationOrigin) {
	s.autoOrigins.set(originLoop, loopID, o)
}

func (s *Server) loopOrigin(loopID string) automationOrigin {
	return s.autoOrigins.get(originLoop, loopID)
}

func (s *Server) dropLoopOrigin(loopID string) { s.autoOrigins.take(originLoop, loopID) }

func (s *Server) setQueueOrigin(itemID string, o automationOrigin) {
	s.autoOrigins.set(originQueue, itemID, o)
}

// takeQueueOrigin removes and returns a queued message's origin (zero when
// the message was not automation-produced).
func (s *Server) takeQueueOrigin(itemID string) automationOrigin {
	return s.autoOrigins.take(originQueue, itemID)
}

// dropQueueOriginsForThread forgets the origin of every pending queued
// message on the thread (cancelled en masse on stop/archive/fork).
func (s *Server) dropQueueOriginsForThread(threadID string) {
	a := &s.autoOrigins
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, o := range a.queue {
		if o.threadID == threadID {
			delete(a.queue, id)
		}
	}
}

func (s *Server) setSessionOrigin(sessionID string, o automationOrigin) {
	s.autoOrigins.set(originSession, sessionID, o)
}

func (s *Server) sessionOrigin(sessionID string) automationOrigin {
	return s.autoOrigins.get(originSession, sessionID)
}

func (s *Server) dropSessionOrigin(sessionID string) { s.autoOrigins.take(originSession, sessionID) }

// cancelPendingQueued cancels every pending queued message on a thread and
// forgets their provenance, so a cancelled automation item never leaks an
// origin entry.
func (s *Server) cancelPendingQueued(threadID string) (int, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()
	s.dropQueueOriginsForThread(threadID)
	s.dropQueueOperatorsForThread(threadID)
	return s.store.CancelAllPendingQueuedMessages(threadID)
}

// isBackgroundWakeQueueText reports whether a queued message's text carries a
// deterministic background wake marker ([Subagent Wake] or [PR Monitor Wake]).
// Identifying wakes durably from the stored message text (rather than relying on
// the in-memory queueOperators map) survives server restarts and prevents
// non-wake items (post-restart operator items, scheduler, interop) from being
// misclassified as background wakes.
func isBackgroundWakeQueueText(text string) bool {
	origin := classifyMessageOrigin(text, false, "")
	return origin == messageOriginSubWake || origin == messageOriginPRWake
}

// cancelPendingOperatorQueued cancels every pending non-wake queued message on
// a thread while preserving durable background wakes ([Subagent Wake] /
// [PR Monitor Wake]). An operator Stop therefore drops the operator's own
// follow-ups (TestStopDropsQueuedFollowUp), post-restart operator items, and
// non-wake callers without clobbering a wake that raced the stopped turn.
// Holding s.queueOpMu serializes the scan and DB cancellation with concurrent
// enqueues/pops, and in-memory operator/origin entries are removed only after
// CancelQueuedMessage succeeds.
func (s *Server) cancelPendingOperatorQueued(threadID string) (int, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()

	n := 0
	var firstErr error
	for _, qm := range s.store.ListQueuedMessages(threadID, false) {
		if isBackgroundWakeQueueText(qm.Text) {
			continue
		}
		if _, err := s.store.CancelQueuedMessage(threadID, qm.ID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s.takeQueueOrigin(qm.ID)
		s.takeQueueOperator(qm.ID)
		n++
	}
	return n, firstErr
}

// originCtxKey carries an automationOrigin through startTurn's context so the
// session launched for a turn is stamped before its goroutine starts (no
// window where the session can end before its origin is recorded).
type originCtxKey struct{}

func withAutomationOrigin(ctx context.Context, o automationOrigin) context.Context {
	if o.isZero() {
		return ctx
	}
	return context.WithValue(ctx, originCtxKey{}, o)
}

func automationOriginFrom(ctx context.Context) automationOrigin {
	o, _ := ctx.Value(originCtxKey{}).(automationOrigin)
	return o
}
