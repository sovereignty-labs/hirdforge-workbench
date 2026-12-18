package main

import (
	"errors"
	"path/filepath"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// isConflict / isNotFound recognize both error vocabularies: the server's
// typed errors and the store's (Phase 4: the durable store's Conflict /
// NotFound flow through the service layer; mapAPIError maps both at the HTTP
// seam).
func isConflict(err error) bool {
	var e errConflict
	if errors.As(err, &e) {
		return true
	}
	var sc storepkg.Conflict
	return errors.As(err, &sc)
}

// testDurableStore opens a throwaway SQLite decision store (the durable half
// of the server's decisionStore; Phase 4, Task 4.2).
func testDurableStore(t *testing.T) storepkg.DecisionStore {
	t.Helper()
	db, err := storepkg.New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func isInvalid(err error) bool {
	var e errInvalid
	return errors.As(err, &e)
}

func isNotFound(err error) bool {
	var e errNotFound
	if errors.As(err, &e) {
		return true
	}
	var sn storepkg.NotFound
	return errors.As(err, &sn)
}

// --- decision store (policy contract §3, §7) ----------------------------------

// The record's JSON is the contract shape (v1-Lockbox): decision fields null
// while pending, present once decided.
func TestDecisionRecordContractShape(t *testing.T) {
	s := newDecisionStore(testDurableStore(t))
	rec, _, err := s.register("t1", "s1", modeStandard, "exec",
		map[string]interface{}{"command": "git push origin main"}, tierHeld, ruleExecPush, reasonExecPush)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.ID) == 0 || rec.ID[:2] != "d_" {
		t.Fatalf("record id = %q, want d_… (D39 2a pattern)", rec.ID)
	}
	if rec.Status != statusPending || rec.DecidedAt != nil || rec.Verdict != nil || rec.Outcome != nil {
		t.Errorf("pending record = %+v, want null decision fields", rec)
	}
	if rec.ThreadID != "t1" || rec.SessionID != "s1" || rec.Mode != modeStandard {
		t.Errorf("record evidence = %+v, want thread/session/mode recorded", rec)
	}
}

func TestDecisionStoreLifecycle(t *testing.T) {
	s := newDecisionStore(testDurableStore(t))
	args := map[string]interface{}{"command": "git push origin main"}

	pend, done, err := s.register("t1", "s1", modeStandard, "exec", args, tierHeld, ruleExecPush, reasonExecPush)
	if err != nil {
		t.Fatal(err)
	}

	// Approve settles the record exactly once…
	dec, err := s.decide("t1", pend.ID, decisionApprove, "", nil)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if dec.Status != statusApproved || dec.Verdict == nil || *dec.Verdict != decisionApprove || dec.DecidedAt == nil {
		t.Errorf("approved record = %+v", dec)
	}
	select {
	case res := <-done:
		if res.Verdict != decisionApprove || res.DecidedAt == "" {
			t.Errorf("resolution = %+v", res)
		}
	default:
		t.Fatal("the blocked Decide's channel was not signalled")
	}

	// …a second decision is a conflict (a double-click is not a double-
	// approval), and the record is not rewritten.
	if _, err := s.decide("t1", pend.ID, decisionApprove, "", nil); !isConflict(err) {
		t.Errorf("second decide error = %v, want conflict", err)
	}
	again, _ := s.get("t1", pend.ID)
	if again.Status != statusApproved || again.Verdict == nil || *again.Verdict != decisionApprove {
		t.Errorf("record after double-decide = %+v, want unchanged", again)
	}

	// Expire on a decided record is a no-op.
	s.expire(pend.ID)
	if got, _ := s.get("t1", pend.ID); got.Status != statusApproved {
		t.Errorf("expire on decided = %s, want unchanged approved", got.Status)
	}
}

func TestDecisionStoreValidation(t *testing.T) {
	s := newDecisionStore(testDurableStore(t))
	pend, _, _ := s.register("t1", "s1", modeStandard, "exec", map[string]interface{}{}, tierHeld, ruleExecPush, reasonExecPush)

	// reject requires a reason (it is shown to the model).
	if _, err := s.decide("t1", pend.ID, decisionReject, "", nil); !isInvalid(err) {
		t.Errorf("reject without reason = %v, want invalid", err)
	}
	// modify requires modified_args (a full replacement of args).
	if _, err := s.decide("t1", pend.ID, decisionModify, "", nil); !isInvalid(err) {
		t.Errorf("modify without args = %v, want invalid", err)
	}
	// unknown verdict is invalid.
	if _, err := s.decide("t1", pend.ID, "maybe", "", nil); !isInvalid(err) {
		t.Errorf("unknown verdict = %v, want invalid", err)
	}
	// unknown id is a 404; another thread's id is a 404 from this thread.
	if _, err := s.decide("t1", "d_999_none", decisionApprove, "", nil); !isNotFound(err) {
		t.Errorf("unknown id = %v, want not found", err)
	}
	other, _, _ := s.register("t2", "s2", modeStandard, "exec", map[string]interface{}{}, tierHeld, ruleExecPush, reasonExecPush)
	if _, err := s.decide("t1", other.ID, decisionApprove, "", nil); !isNotFound(err) {
		t.Errorf("foreign-thread id = %v, want not found", err)
	}
}

// Reject with a reason and modify with args record the operator's words and
// the exact args that will run (contract §7: what runs is exactly what is
// recorded).
func TestDecisionStoreRejectAndModifyRecord(t *testing.T) {
	s := newDecisionStore(testDurableStore(t))
	rej, _, _ := s.register("t1", "s1", modeStandard, "exec", map[string]interface{}{"command": "git push"}, tierHeld, ruleExecPush, reasonExecPush)
	rec, err := s.decide("t1", rej.ID, decisionReject, "no push to main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != statusRejected || rec.DecidedReason == nil || *rec.DecidedReason != "no push to main" {
		t.Errorf("rejected record = %+v", rec)
	}

	mod, _, _ := s.register("t1", "s1", modeStandard, "exec", map[string]interface{}{"command": "git push origin main"}, tierHeld, ruleExecPush, reasonExecPush)
	edited := map[string]interface{}{"command": "git push origin wb/p1/t1"}
	rec, err = s.decide("t1", mod.ID, decisionModify, "", edited)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != statusModified || rec.ModifiedArgs == nil || rec.ModifiedArgs["command"] != "git push origin wb/p1/t1" {
		t.Errorf("modified record = %+v", rec)
	}
	// The recorded args are the full replacement, not a merge: the original
	// command is what is recorded in args, the edit in modified_args.
	if rec.Args["command"] != "git push origin main" {
		t.Errorf("record args = %v, want the original", rec.Args)
	}
}

// Queue ordering (contract §7): pending first (oldest first), then decided
// (newest first).
func TestDecisionStoreListOrdering(t *testing.T) {
	s := newDecisionStore(testDurableStore(t))
	a, _, _ := s.register("t1", "s1", modeStandard, "exec", map[string]interface{}{}, tierHeld, ruleExecPush, reasonExecPush)
	b, _, _ := s.register("t1", "s1", modeStandard, "exec", map[string]interface{}{}, tierHeld, ruleExecPush, reasonExecPush)
	c, _, _ := s.register("t1", "s1", modeStandard, "exec", map[string]interface{}{}, tierHeld, ruleExecPush, reasonExecPush)
	s.decide("t1", c.ID, decisionApprove, "", nil)
	s.decide("t1", a.ID, decisionApprove, "", nil) // decided newest-first: c then a

	got := s.list("t1")
	want := []string{b.ID, c.ID, a.ID} // b pending; decided newest first: c, a
	if len(got) != len(want) {
		t.Fatalf("list = %v, want %v", ids(got), want)
	}
	for i := range want {
		if got[i].ID != want[i] {
			t.Errorf("list order = %v, want %v", ids(got), want)
			break
		}
	}

	// A thread sees only its own queue; an empty queue is an empty list.
	if got := s.list("t2"); len(got) != 0 {
		t.Errorf("foreign thread queue = %+v, want empty", got)
	}
}

func ids(recs []DecisionRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.ID
	}
	return out
}

// Records outlive their session row for the process lifetime (contract §3):
// the store has no session-scoped removal.
func TestDecisionRecordOutlivesSession(t *testing.T) {
	s := newDecisionStore(testDurableStore(t))
	rec, _, _ := s.register("t1", "s99", modeStandard, "exec", map[string]interface{}{}, tierHeld, ruleExecPush, reasonExecPush)
	s.decide("t1", rec.ID, decisionReject, "gone", nil)
	if _, ok := s.get("t1", rec.ID); !ok {
		t.Fatal("record must remain queryable after its session is gone")
	}
}
