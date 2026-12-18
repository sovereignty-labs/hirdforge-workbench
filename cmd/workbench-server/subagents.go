package main

import (
	"net/http"
	"strings"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Subagent status values derived at read time onto Thread.SubagentStatus.
const (
	subagentStatusQueued    = "queued"
	subagentStatusRunning   = "running"
	subagentStatusHeld      = "held"
	subagentStatusWaiting   = "waiting"
	subagentStatusFailed    = "failed"
	subagentStatusCancelled = "cancelled"
	subagentStatusDone      = "done"
	subagentStatusIdle      = "idle"
)

// subagentFailureAttentionWindow bounds how long a failed subagent keeps
// surfacing in the active listing. A failure older than this is history, not
// an alert; it stays reachable through the full thread list and while selected.
const subagentFailureAttentionWindow = 30 * time.Minute

// isSubagentThread reports whether a thread was spawned by another thread via
// either task(...) (ParentThreadID) or thread_launch(...) (LaunchedByThreadID).
func isSubagentThread(th Thread) bool {
	return (th.ParentThreadID != nil && *th.ParentThreadID != "") ||
		(th.LaunchedByThreadID != nil && *th.LaunchedByThreadID != "")
}

func (s *Server) pendingDecisionCount(threadID string) int {
	if s.decisions == nil {
		return 0
	}
	n := 0
	for _, rec := range s.decisions.list(threadID) {
		if rec.Status == statusPending {
			n++
		}
	}
	return n
}

// annotateSubagentThread attaches derived subagent lifecycle metadata onto a
// Thread response without persisting redundant columns in SQLite.
func (s *Server) annotateSubagentThread(th Thread) Thread {
	th.PendingDecisionCount = s.pendingDecisionCount(th.ID)
	n, err := s.store.CountPendingSecretRequests(th.ID)
	if err != nil {
		panic(err)
	}
	th.PendingSecretCount = n

	th.IsSubagent = isSubagentThread(th)
	th.AutoHideOnComplete = th.IsSubagent
	if !th.IsSubagent {
		return th
	}

	var (
		ctState         string
		ctSessionID     string
		latestSessionID string
		ctUpdatedAt     string
		stoppedByOp     bool
		stoppedByStop   bool // server shutdown / restart interrupted the session
		finishedAt      string
	)
	if th.ParentThreadID != nil && *th.ParentThreadID != "" {
		if ct, ok := s.store.GetChildTaskByChildThread(th.ID); ok {
			ctState = ct.State
			ctUpdatedAt = ct.UpdatedAt
			ctSessionID = ct.ChildSessionID
			if ct.SquadRole != "" {
				th.SquadRole = ct.SquadRole
			}
			if ct.Model != "" {
				th.LastSessionModel = ct.Model
			}
		}
	}

	if th.Session != nil {
		latestSessionID = th.Session.ID
		th.LastSessionStatus = th.Session.Status
		if th.Session.Model != "" {
			th.LastSessionModel = th.Session.Model
		}
	} else if ses, ok := s.store.LatestSession(th.ID); ok {
		latestSessionID = ses.ID
		th.LastSessionStatus = ses.Status
		if th.LastSessionModel == "" && ses.Model != "" {
			th.LastSessionModel = ses.Model
		}
		stoppedByOp = wasStoppedByOperator(ses)
		stoppedByStop = wasStoppedByServerShutdown(ses)
		if ses.Status == "error" {
			switch {
			case ses.FinishedAt != nil && *ses.FinishedAt != "":
				finishedAt = *ses.FinishedAt
			case ctUpdatedAt != "":
				finishedAt = ctUpdatedAt
			default:
				finishedAt = ses.StartedAt
			}
		}
	}

	_, liveSlot := s.runningSession(th.ID)
	sessionRunning := liveSlot || (th.Session != nil &&
		th.Session.Status != "finished" &&
		th.Session.Status != "error" &&
		th.Session.Status != "cancelled")
	// A session the operator stopped, or that a deploy/restart interrupted, is
	// cancelled: nothing broke in the work itself, so it must not pin a red
	// failed pill.
	interrupted := stoppedByOp || stoppedByStop
	followUpErrored := th.LastSessionStatus == "error" && !interrupted &&
		(ctSessionID == "" || latestSessionID == "" || latestSessionID != ctSessionID)

	// Safety-first precedence: holds, questions/secrets, active work, and
	// failures always surface ahead of terminal clean completion.
	switch {
	case th.PendingDecisionCount > 0:
		th.SubagentStatus = subagentStatusHeld
	case th.PendingQuestionCount > 0 || th.PendingSecretCount > 0:
		th.SubagentStatus = subagentStatusWaiting
	case sessionRunning:
		th.SubagentStatus = subagentStatusRunning
	case ctState == storepkg.ChildTaskRunning:
		th.SubagentStatus = subagentStatusRunning
	case ctState == storepkg.ChildTaskQueued || th.QueuedMessageCount > 0:
		th.SubagentStatus = subagentStatusQueued
	case ctState == storepkg.ChildTaskFailed && interrupted && latestSessionID != "" && latestSessionID == ctSessionID:
		// The task is failed only because its own session was interrupted.
		th.SubagentStatus = subagentStatusCancelled
	case ctState == storepkg.ChildTaskFailed || followUpErrored:
		th.SubagentStatus = subagentStatusFailed
	case ctState == storepkg.ChildTaskCancelled:
		th.SubagentStatus = subagentStatusCancelled
	case ctState == storepkg.ChildTaskDone:
		th.SubagentStatus = subagentStatusDone
	case th.LastSessionStatus == "error":
		if interrupted {
			th.SubagentStatus = subagentStatusCancelled
		} else {
			th.SubagentStatus = subagentStatusFailed
		}
	case th.LastSessionStatus == "finished":
		th.SubagentStatus = subagentStatusDone
	default:
		th.SubagentStatus = subagentStatusIdle
	}

	if th.SubagentStatus == subagentStatusFailed {
		switch {
		case finishedAt != "":
			th.LastSessionFinishedAt = finishedAt
		case ctUpdatedAt != "":
			th.LastSessionFinishedAt = ctUpdatedAt
		}
	}

	return th
}

// wasStoppedByServerShutdown reports a session that ended because the server
// shut down (the loop's error is prefixed "stopped by server shutdown") or
// that recovery settled after a crash/restart ("session interrupted by server
// restart"). Like wasStoppedByOperator, the durable row text is the ground
// truth because the in-process flags die with the process.
func wasStoppedByServerShutdown(stored Session) bool {
	if stored.Status == "finished" || stored.Error == nil {
		return false
	}
	msg := strings.TrimSpace(*stored.Error)
	return strings.HasPrefix(msg, "stopped by server shutdown") ||
		msg == "session interrupted by server restart"
}

// isSubagentActiveOrAttention reports whether a subagent should stay visible in
// active listings: queued/running/held/waiting work, a recent failure (within
// subagentFailureAttentionWindow), or any permission hold, secret request, or
// user question.
func isSubagentActiveOrAttention(th Thread) bool {
	if th.PendingQuestionCount > 0 || th.PendingDecisionCount > 0 || th.PendingSecretCount > 0 {
		return true
	}
	switch th.SubagentStatus {
	case subagentStatusQueued, subagentStatusRunning, subagentStatusHeld, subagentStatusWaiting:
		return true
	case subagentStatusFailed:
		return isFreshSubagentFailure(th, time.Now())
	default:
		return false
	}
}

// isFreshSubagentFailure reports whether a failed subagent's failure falls
// inside the attention window. The reference time is LastSessionFinishedAt,
// falling back to CreatedAt; with no parseable timestamp at all the failure is
// treated as fresh (a failure we cannot date is not safe to hide).
func isFreshSubagentFailure(th Thread, now time.Time) bool {
	for _, raw := range []string{th.LastSessionFinishedAt, th.CreatedAt} {
		if raw == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			continue
		}
		return now.Sub(ts) <= subagentFailureAttentionWindow
	}
	return true
}

func parseQueryBool(raw string) (val bool, present bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, false
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes":
		return true, true
	case "0", "false", "no":
		return false, true
	default:
		return false, false
	}
}

// filterThreadsBySubagentQuery applies optional include_subagents and
// include_active_subagents query parameters on GET /api/v1/projects/{id}/threads.
// When neither parameter is supplied, the full project thread slice is returned
// unchanged for backwards compatibility with existing callers and tests.
func filterThreadsBySubagentQuery(list []Thread, r *http.Request) []Thread {
	if r == nil {
		return list
	}
	q := r.URL.Query()
	incAll, hasIncAll := parseQueryBool(q.Get("include_subagents"))
	incActive, hasIncActive := parseQueryBool(q.Get("include_active_subagents"))
	if !hasIncAll && !hasIncActive {
		return list
	}
	if hasIncAll && incAll {
		return list
	}

	keepActiveOnly := (hasIncAll && !incAll && hasIncActive && incActive) ||
		(!hasIncAll && hasIncActive && incActive)
	dropAllSubagents := hasIncAll && !incAll && (!hasIncActive || !incActive)

	if !keepActiveOnly && !dropAllSubagents {
		return list
	}

	out := make([]Thread, 0, len(list))
	for _, th := range list {
		if !th.IsSubagent {
			out = append(out, th)
			continue
		}
		if keepActiveOnly && th.ArchivedAt == nil && isSubagentActiveOrAttention(th) {
			out = append(out, th)
		}
	}
	return out
}
