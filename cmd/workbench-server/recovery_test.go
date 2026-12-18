package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// crashResidue opens a store on dir and leaves the crash residue a SIGKILL
// would: a running session (with its thread's live summary) and a pending
// hold. It returns the ids for the assertions.
func crashResidue(t *testing.T, dir string) (projID, threadID, sessionID, decisionID string) {
	t.Helper()
	db, err := storepkg.New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	proj, err := db.CreateProject(storepkg.Project{Path: "/x", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	th, err := db.CreateThread(storepkg.Thread{ProjectID: proj.ID, Title: "t", Branch: "wb/x", BaseBranch: "main", WorktreePath: "/wt"})
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	ses, err := db.CreateSession(storepkg.Session{ThreadID: th.ID, Status: "running", Task: "do it", Model: "qwen", Mode: "standard"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := db.SetThreadSession(th.ID, storepkg.SessionSummary{ID: ses.ID, Status: "running", StartedAt: ses.StartedAt, Model: "qwen"}); err != nil {
		t.Fatalf("set live session: %v", err)
	}
	rec, err := db.RegisterDecision(storepkg.DecisionRecord{
		ThreadID: th.ID, SessionID: ses.ID, Mode: "standard",
		Tool: "exec", Args: map[string]interface{}{"command": "git push origin main"},
		Tier: "held", Rule: "exec.push", Reason: "git push — remote write",
	})
	if err != nil {
		t.Fatalf("register decision: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return proj.ID, th.ID, ses.ID, rec.ID
}

// TestRecoverySettlesCrashResidue pins the Task 4.3 resume policy: a session
// running at crash is settled to error loudly (never left running), its
// thread's live summary is cleared, and a hold pending at crash is settled as
// expired loudly. The durable state (project, thread, the record) survives.
func TestRecoverySettlesCrashResidue(t *testing.T) {
	dir := t.TempDir()
	projID, threadID, sessionID, decisionID := crashResidue(t, dir)

	// Restart on the same data dir: recovery settles the residue.
	h := newTestServerWithDir(t, dir)

	// The session is settled to error (never left running).
	ses, ok := h.srv.store.GetSession(sessionID)
	if !ok {
		t.Fatal("the session must survive the restart")
	}
	if ses.Status != "error" {
		t.Errorf("session status = %s, want error (never left running)", ses.Status)
	}
	if ses.Error == nil || !strings.Contains(*ses.Error, "interrupted") {
		t.Errorf("session error = %v, want the interruption named", ses.Error)
	}
	if ses.FinishedAt == nil {
		t.Error("the settled session must carry finished_at")
	}

	// The thread's live session summary is cleared (a new session can start).
	th, _ := h.srv.store.GetThread(threadID)
	if th.Session != nil {
		t.Errorf("thread live session = %+v, want nil (cleared)", th.Session)
	}

	// The pending hold is settled as expired ("no decision in time").
	hold, ok := h.srv.store.GetDecision(threadID, decisionID)
	if !ok {
		t.Fatal("the decision record must survive the restart")
	}
	if hold.Status != statusExpired {
		t.Errorf("hold status = %s, want expired", hold.Status)
	}
	if hold.Verdict == nil || *hold.Verdict != decisionExpired {
		t.Errorf("hold verdict = %v, want expired", hold.Verdict)
	}
	if hold.DecidedReason == nil || *hold.DecidedReason != "no decision in time" {
		t.Errorf("hold reason = %v, want the contract's words", hold.DecidedReason)
	}

	// The durable state survives: the project and thread are intact.
	if _, ok := h.srv.store.GetProject(projID); !ok {
		t.Error("the project must survive the restart")
	}
	if th.ArchivedAt != nil {
		t.Error("the thread must not be archived by recovery")
	}

	// Both settlements are loud (in the durable event log).
	waitForEvent(t, h, "persist.recovery.session_interrupted")
	waitForEvent(t, h, "persist.recovery.hold_expired")
}

// TestRecoveryOrphanReconciliation pins the Task 4.3 orphan line: a worktree
// whose <pID>/<tID> matches a live persisted thread is not an orphan (not
// double-counted after a restart); a worktree with no matching live thread is
// surfaced.
func TestRecoveryOrphanReconciliation(t *testing.T) {
	dir := t.TempDir()
	projID, threadID, _, _ := crashResidue(t, dir)

	// A worktree matching the live thread (not an orphan) and a dead worktree
	// (no matching thread — an orphan).
	liveWT := filepath.Join(dir, "worktrees", projID, threadID)
	deadWT := filepath.Join(dir, "worktrees", "p_999", "t_999")
	if err := os.MkdirAll(liveWT, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(deadWT, 0o700); err != nil {
		t.Fatal(err)
	}

	h := newTestServerWithDir(t, dir)

	code, body := h.reqJSON(http.MethodGet, "/api/v1/orphans", nil)
	if code != http.StatusOK {
		t.Fatalf("GET orphans: status = %d", code)
	}
	list, _ := body["orphans"].([]any)
	if len(list) != 1 {
		t.Fatalf("orphans = %v, want exactly the dead worktree (the live one is not double-counted)", list)
	}
	orphan := list[0].(map[string]any)
	if orphan["path"] != deadWT {
		t.Errorf("orphan path = %v, want the dead worktree %s", orphan["path"], deadWT)
	}
}

// TestRecoveryResumesDecidedRecords: a decided record (terminal) resumes
// exactly as persisted — recovery does not touch it (only pending holds are
// settled).
func TestRecoveryResumesDecidedRecords(t *testing.T) {
	dir := t.TempDir()
	db, err := storepkg.New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	proj, _ := db.CreateProject(storepkg.Project{Path: "/x", IsGitRepo: true, DefaultModel: "qwen"})
	th, _ := db.CreateThread(storepkg.Thread{ProjectID: proj.ID, Title: "t", Branch: "wb/x", BaseBranch: "main", WorktreePath: "/wt"})
	ses, _ := db.CreateSession(storepkg.Session{ThreadID: th.ID, Status: "running", Task: "do it", Model: "qwen", Mode: "standard"})
	rec, _ := db.RegisterDecision(storepkg.DecisionRecord{
		ThreadID: th.ID, SessionID: ses.ID, Mode: "standard",
		Tool: "exec", Args: map[string]interface{}{"command": "git push"},
		Tier: "held", Rule: "exec.push", Reason: "r",
	})
	// Decide it (terminal) before the crash: the record is the audit trail.
	if _, err := db.DecideDecision(th.ID, rec.ID, decisionApprove, "", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if err := db.SetDecisionOutcome(rec.ID, storepkg.DecisionOutcome{Ran: true, ToolOK: true, Summary: "pushed"}); err != nil {
		t.Fatalf("set outcome: %v", err)
	}
	_ = db.Close()

	h := newTestServerWithDir(t, dir)

	// The decided record resumes exactly as persisted (not re-settled).
	hold, ok := h.srv.store.GetDecision(th.ID, rec.ID)
	if !ok {
		t.Fatal("the decided record must survive the restart")
	}
	if hold.Status != statusApproved || hold.Verdict == nil || *hold.Verdict != decisionApprove {
		t.Errorf("decided record = %+v, want unchanged approved", hold)
	}
	if hold.Outcome == nil || !hold.Outcome.Ran || hold.Outcome.Summary != "pushed" {
		t.Errorf("decided record outcome = %+v, want the evidence intact", hold.Outcome)
	}
}
