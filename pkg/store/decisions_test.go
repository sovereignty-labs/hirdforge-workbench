package store

import (
	"path/filepath"
	"testing"
)

// isConflictErr reports whether err is the store's Conflict (the 409).
func isConflictErr(err error) bool {
	var c Conflict
	return asConflict(err, &c)
}

// pendingDecision is a ready-to-register held record (the exec.push hold).
func pendingDecision(threadID, sessionID string) DecisionRecord {
	return DecisionRecord{
		ThreadID:  threadID,
		SessionID: sessionID,
		Mode:      "standard",
		Tool:      "exec",
		Args:      map[string]interface{}{"command": "git push origin main"},
		Tier:      "held",
		Rule:      "exec.push",
		Reason:    "git push — remote write",
	}
}

// TestDecisionRoundTripAcrossRestart pins the Task 4.2 acceptance line: a
// decision recorded in run N is readable in run N+1 with the same
// verdict/args/outcome.
func TestDecisionRoundTripAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// approve (with the evidence fill), reject (with a reason), modify (with
	// a full replacement of args).
	app, err := db.RegisterDecision(pendingDecision("t1", "s1"))
	if err != nil {
		t.Fatalf("register approve: %v", err)
	}
	if _, err := db.DecideDecision("t1", app.ID, DecisionVerdictApprove, "", nil); err != nil {
		t.Fatalf("decide approve: %v", err)
	}
	if err := db.SetDecisionOutcome(app.ID, DecisionOutcome{Ran: true, ToolOK: true, Summary: "pushed"}); err != nil {
		t.Fatalf("set outcome: %v", err)
	}
	rej, err := db.RegisterDecision(pendingDecision("t1", "s1"))
	if err != nil {
		t.Fatalf("register reject: %v", err)
	}
	if _, err := db.DecideDecision("t1", rej.ID, DecisionVerdictReject, "no push to main", nil); err != nil {
		t.Fatalf("decide reject: %v", err)
	}
	mod, err := db.RegisterDecision(pendingDecision("t1", "s1"))
	if err != nil {
		t.Fatalf("register modify: %v", err)
	}
	edited := map[string]interface{}{"command": "git push origin wb/p1/t1"}
	if _, err := db.DecideDecision("t1", mod.ID, DecisionVerdictModify, "", edited); err != nil {
		t.Fatalf("decide modify: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen on the same file: identical reads.
	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	got, ok := db2.GetDecision("t1", app.ID)
	if !ok {
		t.Fatal("approved record must be readable after restart")
	}
	if got.Status != DecisionStatusApproved || got.Verdict == nil || *got.Verdict != DecisionVerdictApprove || got.DecidedAt == nil {
		t.Errorf("approved record = %+v", got)
	}
	if got.Tool != "exec" || got.Args["command"] != "git push origin main" {
		t.Errorf("approved record step = %s %v, want the original tool/args", got.Tool, got.Args)
	}
	if got.Outcome == nil || !got.Outcome.Ran || !got.Outcome.ToolOK || got.Outcome.Summary != "pushed" {
		t.Errorf("approved record outcome = %+v, want the evidence fill", got.Outcome)
	}
	if got.Mode != "standard" || got.Tier != "held" || got.Rule != "exec.push" || got.Reason == "" {
		t.Errorf("approved record evidence = %+v", got)
	}

	got, ok = db2.GetDecision("t1", rej.ID)
	if !ok {
		t.Fatal("rejected record must be readable after restart")
	}
	if got.Status != DecisionStatusRejected || got.Verdict == nil || *got.Verdict != DecisionVerdictReject {
		t.Errorf("rejected record = %+v", got)
	}
	if got.DecidedReason == nil || *got.DecidedReason != "no push to main" {
		t.Errorf("rejected record reason = %+v, want the operator's words", got.DecidedReason)
	}
	if got.Outcome != nil {
		t.Errorf("rejected record outcome = %+v, want none (the effect never ran)", got.Outcome)
	}

	got, ok = db2.GetDecision("t1", mod.ID)
	if !ok {
		t.Fatal("modified record must be readable after restart")
	}
	if got.Status != DecisionStatusModified || got.Verdict == nil || *got.Verdict != DecisionVerdictModify {
		t.Errorf("modified record = %+v", got)
	}
	// The recorded args are the original; the edit lives in modified_args.
	if got.Args["command"] != "git push origin main" {
		t.Errorf("modified record args = %v, want the original", got.Args)
	}
	if got.ModifiedArgs == nil || got.ModifiedArgs["command"] != "git push origin wb/p1/t1" {
		t.Errorf("modified record modified_args = %v, want the full replacement", got.ModifiedArgs)
	}

	// Creation order is preserved across the restart.
	recs := db2.ListDecisions("t1")
	if len(recs) != 3 || recs[0].ID != app.ID || recs[1].ID != rej.ID || recs[2].ID != mod.ID {
		t.Errorf("list order = %v, want approve, reject, modify", idsOf(recs))
	}
}

func idsOf(recs []DecisionRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.ID
	}
	return out
}

// TestDecisionAppendOnlyAcrossRestart pins the append-only invariant: a
// second decide on a terminal record is a conflict even across a restart, and
// the record is not rewritten.
func TestDecisionAppendOnlyAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec, err := db.RegisterDecision(pendingDecision("t1", "s1"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := db.DecideDecision("t1", rec.ID, DecisionVerdictApprove, "", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	if _, err := db2.DecideDecision("t1", rec.ID, DecisionVerdictReject, "too late", nil); err == nil {
		t.Fatal("a second decide across a restart must be a conflict")
	} else if !isConflictErr(err) {
		t.Fatalf("second decide error = %v, want Conflict", err)
	}
	got, _ := db2.GetDecision("t1", rec.ID)
	if got.Status != DecisionStatusApproved || got.Verdict == nil || *got.Verdict != DecisionVerdictApprove {
		t.Errorf("record after cross-restart double-decide = %+v, want unchanged approved", got)
	}
}

// TestDecisionCASInRun pins the in-run CAS: the terminal transition happens
// exactly once; expire and decide lose to each other cleanly.
func TestDecisionCASInRun(t *testing.T) {
	db := newTestDB(t)

	rec, err := db.RegisterDecision(pendingDecision("t1", "s1"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := db.DecideDecision("t1", rec.ID, DecisionVerdictApprove, "", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if _, err := db.DecideDecision("t1", rec.ID, DecisionVerdictReject, "x", nil); !isConflictErr(err) {
		t.Errorf("second decide = %v, want Conflict", err)
	}
	// Expire on a decided record is a no-op conflict; on an unknown id a
	// not-found.
	if _, err := db.ExpireDecision(rec.ID); !isConflictErr(err) {
		t.Errorf("expire on decided = %v, want Conflict", err)
	}
	if _, err := db.ExpireDecision("d_99_none"); err == nil {
		t.Error("expire on an unknown id must be an error")
	}

	// Expire settles a pending hold; a later decide loses the race.
	pend, err := db.RegisterDecision(pendingDecision("t1", "s1"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	exp, err := db.ExpireDecision(pend.ID)
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if exp.Status != DecisionStatusExpired || exp.Verdict == nil || *exp.Verdict != DecisionVerdictExpired {
		t.Errorf("expired record = %+v", exp)
	}
	if exp.DecidedReason == nil || *exp.DecidedReason != "no decision in time" {
		t.Errorf("expired record reason = %+v, want the contract's words", exp.DecidedReason)
	}
	if _, err := db.DecideDecision("t1", pend.ID, DecisionVerdictApprove, "", nil); !isConflictErr(err) {
		t.Errorf("decide after expire = %v, want Conflict", err)
	}
}

// TestDecisionGetThreadScope: an id of another thread is not found from this
// thread (the queue is the thread's queue).
func TestDecisionGetThreadScope(t *testing.T) {
	db := newTestDB(t)
	a, _ := db.RegisterDecision(pendingDecision("t1", "s1"))
	b, _ := db.RegisterDecision(pendingDecision("t2", "s2"))
	if _, ok := db.GetDecision("t1", b.ID); ok {
		t.Error("a foreign-thread id must not be found from t1")
	}
	if _, ok := db.GetDecision("t2", b.ID); !ok {
		t.Error("t2's record must be found from t2")
	}
	if recs := db.ListDecisions("t1"); len(recs) != 1 || recs[0].ID != a.ID {
		t.Errorf("t1 queue = %v, want only a", idsOf(recs))
	}
}

// TestDecisionSetOutcomeIsThePostDecisionFill: the evidence column is the one
// later write; a missing record is a no-op (the in-memory reference behaved
// the same).
func TestDecisionSetOutcomeIsThePostDecisionFill(t *testing.T) {
	db := newTestDB(t)
	rec, _ := db.RegisterDecision(pendingDecision("t1", "s1"))
	if _, err := db.DecideDecision("t1", rec.ID, DecisionVerdictApprove, "", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if err := db.SetDecisionOutcome(rec.ID, DecisionOutcome{Ran: true, ToolOK: true, Summary: "ok"}); err != nil {
		t.Fatalf("set outcome: %v", err)
	}
	got, _ := db.GetDecision("t1", rec.ID)
	if got.Outcome == nil || !got.Outcome.Ran || !got.Outcome.ToolOK || got.Outcome.Summary != "ok" {
		t.Errorf("outcome = %+v, want the fill", got.Outcome)
	}
	// A missing record is a no-op, not an error.
	if err := db.SetDecisionOutcome("d_99_none", DecisionOutcome{Ran: true}); err != nil {
		t.Errorf("set outcome on a missing record = %v, want a no-op", err)
	}
}
