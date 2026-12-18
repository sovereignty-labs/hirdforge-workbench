package main

import (
	"time"
)

// recover settles the crash residue on startup (Task 4.3), then runs the
// orphan scan. It is the v2 adaptation of the v1 donor's recovery design
// (TASK4_3_RECOVERY_DESIGN.md): reconciliation with the moved world (the
// orphan scan against the persisted threads) plus a resume policy (which
// persisted states settle, which resume). The v1 donor's stage-branch /
// Lockbox / quarantine machinery has no v2 counterpart — the v2 store's
// forward-only schema gate (Task 4.1) is the validation-on-read.
//
// The resume policy, per the Phase 4 spec:
//   - A session that was running/stopping at crash cannot resume its
//     in-flight model call. It is settled to error loudly (a
//     persist.recovery.session_interrupted event), never left running.
//     "Restart mid-session resumes" means the durable state survives so the
//     operator reopens the thread, sees the interrupted session, and starts a
//     new one — not that the in-flight turn replays.
//   - A hold pending at crash has no blocked Decide after a restart (its
//     goroutine died with the process). It is settled as expired loudly
//     ("no decision in time", contract §8); a pending hold does not become a
//     resumable cross-restart gate in v1.
//   - Everything else (projects, threads, the session list, the decided
//     records) resumes exactly as persisted.
//   - Phase 5: a parent blocked in `task` is settled by the two rules
//     above (its session → error, the child's hold → expired) plus one
//     loud `task_orphaned` event naming parent + child (stop-and-ask #3:
//     no new settlement, no replay, no reaping — the story is pushed,
//     not reconstructed).
func (s *Server) recover() {
	s.settleInterruptedSessions()
	// P11 (D41): the child-task records settle *after* the sessions, because
	// the session rows settled above are what tell each record how its child
	// ended. Then the TTL sweep runs once at boot, so a record older than the
	// TTL is gone before anything can read it.
	s.settleChildTasksOnRecovery()
	s.pruneChildTasks()
	s.settlePendingHolds()
	s.settleInterruptedLoops()
	s.settleSecretRequestsOnRecovery()
	s.revokeTurnSecretRefsOnRecovery()
	s.settleUserQuestionsOnRecovery()
	s.sweepExpiredSecretRefs()
	s.recoverScheduledTasks()
	s.markOrphanedTasks()
	s.scanOrphans()
}

// markOrphanedTasks emits one loud task_orphaned event per parent↔child
// link whose parent died with a non-terminal task linkage and whose child
// has no live session at boot (Phase 5, Task 5.3). The linkage signal is
// the child's live-session summary: a child thread whose summary names a
// session that recovery just settled (or that is gone) had a parent
// waiting on it. Both rows are already settled by the rules above; this
// adds the story, not a settlement.
func (s *Server) markOrphanedTasks() {
	for _, ses := range s.store.ListSessionsByStatus("error") {
		if ses.FinishedAt == nil {
			continue
		}
		// Only sessions that died in THIS boot's settlement name a fresh
		// orphan: a parent errored long ago already had its story told.
		// The marker is the interrupted text (4.3's settlement message).
		if ses.Error == nil || *ses.Error != "session interrupted by server restart" {
			continue
		}
		th, ok := s.store.GetThread(ses.ThreadID)
		if !ok {
			continue
		}
		for _, child := range s.store.ListChildThreads(th.ID) {
			if child.Session != nil {
				continue // a live summary here means a live child — settled above, but not orphaned
			}
			s.event("task_orphaned",
				eventRefs{threadID: th.ID, sessionID: ses.ID},
				map[string]any{"child_thread": child.ID})
		}
	}
}

// settleInterruptedSessions settles every non-terminal session (running or
// stopping at crash) to error, loudly. The thread's live-session summary is
// cleared (the session is no longer running); the full record stays queryable.
func (s *Server) settleInterruptedSessions() {
	for _, ses := range s.store.ListNonTerminalSessions() {
		stored, ok := s.store.GetSession(ses.ID)
		if !ok {
			// Vanished between the list and the get: nothing to settle.
			continue
		}
		now := time.Now().UTC().Format(time.RFC3339)
		msg := "session interrupted by server restart"
		stored.Status = "error"
		stored.Error = &msg
		stored.FinishedAt = &now
		if err := s.store.UpdateSession(stored); err != nil {
			s.logf("persist.recovery.session_settle_failed %s: %v", ses.ID, err)
			continue
		}
		// The session is no longer running: clear the thread's live summary
		// (contract: null while no session runs).
		if err := s.store.SetThreadSession(ses.ThreadID, SessionSummary{}); err != nil {
			s.logf("persist.recovery.session_settle_failed %s: %v", ses.ID, err)
		}
		s.event("persist.recovery.session_interrupted",
			eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
			map[string]any{"status": "error"})
		// The turn the session was executing (Task 9.3) settles with it:
		// a turn left running by the crash is error, loudly — never left
		// running.
		if err := s.settleInterruptedTurn(ses.ThreadID, ses.ID); err != nil {
			s.logf("persist.recovery.turn_settle_failed %s: %v", ses.ID, err)
		}
	}
}

// settleInterruptedTurn settles the running turn a settled session was
// executing (Task 9.3): the crash left it running, and the session's rule
// (interrupted → error) is the turn's rule. No assistant message exists
// (the loop died mid-run), so the transcript keeps the user's message and
// the turn's terminal state.
func (s *Server) settleInterruptedTurn(threadID, sessionID string) error {
	for _, t := range s.store.ListTurns(threadID) {
		if t.State != "running" || t.SessionID == nil || *t.SessionID != sessionID {
			continue
		}
		now := time.Now().UTC().Format(time.RFC3339)
		t.State = "error"
		t.FinishedAt = &now
		if err := s.store.UpdateTurn(t); err != nil {
			return err
		}
		s.event("persist.recovery.turn_interrupted",
			eventRefs{threadID: threadID, sessionID: sessionID},
			map[string]any{"turn": t.ID})
	}
	return nil
}

// loopInterruptedReason is the reason stamped on a loop run the crash left
// non-terminal.
const loopInterruptedReason = "loop interrupted by server restart"

// settleInterruptedLoops marks every loop run left pending/running by the
// crash as failed, loudly (one persist.recovery.loop_interrupted event per
// row). The loop's goroutine died with the process; recover runs before the
// loop engine exists, so every non-terminal row here is by definition an
// orphan.
func (s *Server) settleInterruptedLoops() {
	runs, err := s.store.InterruptStaleLoopRuns(loopInterruptedReason)
	if err != nil {
		s.logf("persist.recovery.loop_settle_failed: %v", err)
		return
	}
	for _, r := range runs {
		s.event("persist.recovery.loop_interrupted",
			eventRefs{threadID: r.ThreadID},
			map[string]any{"loop_id": r.ID})
	}
}

// settlePendingHolds settles every pending decision as expired, loudly. The
// blocked Decide is gone (its goroutine died with the process); the record
// stands as "no decision in time" (contract §8).
func (s *Server) settlePendingHolds() {
	for _, rec := range s.store.ListPendingDecisions() {
		if _, err := s.store.ExpireDecision(rec.ID); err != nil {
			s.logf("persist.recovery.hold_settle_failed %s: %v", rec.ID, err)
			continue
		}
		s.event("persist.recovery.hold_expired",
			eventRefs{threadID: rec.ThreadID, sessionID: rec.SessionID},
			map[string]any{"decision_id": rec.ID})
	}
}
