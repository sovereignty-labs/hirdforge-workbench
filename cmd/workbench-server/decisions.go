package main

import (
	"net/http"
	"strings"
	"sync"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// DecisionRecord and DecisionOutcome live in pkg/store (Phase 4, Task 4.2):
// the durable approval-queue row on SQLite, aliased here so every existing
// reference (handlers, policy, tests) stays source-identical.

// Decision verdicts and record statuses (contract §3, §4). The values mirror
// pkg/store's durable vocabulary (pinned by test against it).
const (
	decisionApprove = storepkg.DecisionVerdictApprove
	decisionReject  = storepkg.DecisionVerdictReject
	decisionModify  = storepkg.DecisionVerdictModify
	decisionExpired = storepkg.DecisionVerdictExpired

	statusPending  = storepkg.DecisionStatusPending
	statusApproved = storepkg.DecisionStatusApproved
	statusRejected = storepkg.DecisionStatusRejected
	statusModified = storepkg.DecisionStatusModified
	statusExpired  = storepkg.DecisionStatusExpired
)

// decisionResolution is the single terminal transition of one hold,
// delivered to the blocked Decide.
type decisionResolution struct {
	Verdict      string
	Reason       string
	ModifiedArgs map[string]interface{}
	DecidedAt    string
}

// decisionStore is the server's approval queue (contract §3): the durable
// records live in pkg/store (SQLite, append-only — the terminal transition
// is a compare-and-set on status='pending', so a second decide is a conflict
// even across a restart); this layer owns what is process-scoped — the
// in-flight resolution channels the blocked Decide waits on. A hold pending
// at crash has no channel after a restart; Task 4.3's recovery settles it as
// expired loudly, so a stale pending row is never decidable in practice.
type decisionStore struct {
	mu                 sync.Mutex
	dstore             storepkg.DecisionStore
	chans              map[string]chan decisionResolution // in-flight holds of this run
	withPolicyRead     func(fn func())
	prepareDecisionGen func(decisionID, threadID, sessionID, mode string) bool
	onResolve          func(decisionID string)
}

func newDecisionStore(dstore storepkg.DecisionStore) *decisionStore {
	return &decisionStore{dstore: dstore, chans: map[string]chan decisionResolution{}}
}

// register records one held effect and returns the record with its
// resolution channel: exactly one resolution ever arrives (contract §3:
// status moves pending → terminal exactly once).
func (s *decisionStore) register(threadID, sessionID, mode, tool string, args map[string]interface{}, tier, rule, reason string) (*DecisionRecord, <-chan decisionResolution, error) {
	return s.registerWithAutoReview(threadID, sessionID, mode, tool, args, tier, rule, reason, nil)
}

// registerWithAutoReview is register plus the harness auto-review metadata
// (strictly for operator visibility — it never alters classification): the
// record carries AutoReview so the REST surface and the durable row show it.
func (s *decisionStore) registerWithAutoReview(threadID, sessionID, mode, tool string, args map[string]interface{}, tier, rule, reason string, autoReview map[string]interface{}) (*DecisionRecord, <-chan decisionResolution, error) {
	// Pre-mint the decision ID so we can stamp its policyGen AND register its
	// resolution channel strictly BEFORE RegisterDecision writes the row to
	// SQLite. Even direct SQLite readers (e.g. tomtes.go:getTomteDetail) can
	// therefore NEVER observe a pending decision before its generation exists.
	var preID string
	if idGen, ok := s.dstore.(interface{ NextDecisionID() (string, error) }); ok {
		id, err := idGen.NextDecisionID()
		if err != nil {
			return nil, nil, err
		}
		preID = id
	}

	run := func() (*DecisionRecord, <-chan decisionResolution, error) {
		stamped := false
		if preID != "" && s.prepareDecisionGen != nil {
			stamped = s.prepareDecisionGen(preID, threadID, sessionID, mode)
		}
		var ch chan decisionResolution
		if preID != "" {
			ch = make(chan decisionResolution, 1)
			s.mu.Lock()
			s.chans[preID] = ch
			s.mu.Unlock()
		}
		stored, err := s.dstore.RegisterDecision(DecisionRecord{
			ID:       preID,
			ThreadID: threadID, SessionID: sessionID, Mode: mode,
			Tool: tool, Args: args, Tier: tier, Rule: rule, Reason: reason,
			Status:     statusPending,
			AutoReview: autoReview,
		})
		if err != nil {
			if preID != "" {
				s.mu.Lock()
				delete(s.chans, preID)
				s.mu.Unlock()
				if stamped && s.onResolve != nil {
					s.onResolve(preID)
				}
			}
			return nil, nil, err
		}
		if preID == "" {
			if s.prepareDecisionGen != nil {
				s.prepareDecisionGen(stored.ID, threadID, sessionID, mode)
			}
			ch = make(chan decisionResolution, 1)
			s.mu.Lock()
			s.chans[stored.ID] = ch
			s.mu.Unlock()
		}
		return &stored, ch, nil
	}

	if s.withPolicyRead != nil {
		var rec *DecisionRecord
		var ch <-chan decisionResolution
		var err error
		s.withPolicyRead(func() {
			rec, ch, err = run()
		})
		return rec, ch, err
	}
	return run()
}

// list returns the thread's queue (contract §7): pending first (oldest
// first), then decided (newest first).
func (s *decisionStore) list(threadID string) []DecisionRecord {
	recs := s.dstore.ListDecisions(threadID)
	var pending, decided []DecisionRecord
	for _, r := range recs {
		if r.Status == statusPending {
			pending = append(pending, r)
		} else {
			decided = append(decided, r)
		}
	}
	for i, j := 0, len(decided)-1; i < j; i, j = i+1, j-1 {
		decided[i], decided[j] = decided[j], decided[i]
	}
	out := append(pending, decided...)
	if out == nil {
		return []DecisionRecord{}
	}
	return out
}

// get returns one record of the thread; an unknown id (or an id of another
// thread) is not found.
func (s *decisionStore) get(threadID, id string) (DecisionRecord, bool) {
	return s.dstore.GetDecision(threadID, id)
}

// decide records the operator's verdict on a pending hold (contract §7):
// reason is required on reject; modified_args is required on modify and is a
// full replacement of args — what runs is exactly what is recorded. The
// durable transition is the store's CAS on status='pending'; a decision on a
// non-pending record is a conflict (a double-click is not a double-approval,
// across a restart included), an unknown id a 404. The winner of the CAS
// signals the in-flight hold (when this run created it).
func (s *decisionStore) decide(threadID, id, verdict, reason string, modified map[string]interface{}) (DecisionRecord, error) {
	return s.decideWithHook(threadID, id, verdict, reason, modified, nil)
}

// decideWithHook executes the pending-decision CAS and invokes afterCAS ONLY
// after the durable CAS succeeds and strictly BEFORE signalling the waiting
// policy goroutine. Wave 3.7 uses afterCAS to activate a trust lease so a
// racing 409 conflict never creates a lease and the waiting operation never
// resumes before the lease is active.
func (s *decisionStore) decideWithHook(threadID, id, verdict, reason string, modified map[string]interface{}, afterCAS func(DecisionRecord)) (DecisionRecord, error) {
	switch verdict {
	case decisionApprove, decisionReject, decisionModify:
	default:
		return DecisionRecord{}, errInvalid("verdict must be approve, reject, or modify")
	}
	if verdict == decisionReject && strings.TrimSpace(reason) == "" {
		return DecisionRecord{}, errInvalid("reason is required to reject")
	}
	if verdict == decisionModify && modified == nil {
		return DecisionRecord{}, errInvalid("modified_args is required to modify")
	}
	rec, err := s.dstore.DecideDecision(threadID, id, verdict, reason, modified)
	if err != nil {
		return DecisionRecord{}, err
	}
	if afterCAS != nil {
		afterCAS(rec)
	}
	if s.onResolve != nil {
		s.onResolve(id)
	}
	s.signal(id, decisionResolution{Verdict: verdict, Reason: reason, ModifiedArgs: modified, DecidedAt: *rec.DecidedAt})
	return rec, nil
}

// expire settles a pending hold as "no decision in time" (contract §8): the
// session's ctx canceled. It loses the race to an operator decision that
// reached the store first — the operator's verdict then stands and is the
// one Decide resolves with.
func (s *decisionStore) expire(id string) {
	rec, err := s.dstore.ExpireDecision(id)
	if err != nil {
		return // lost the race, or the record is gone: no-op, as before
	}
	if s.onResolve != nil {
		s.onResolve(id)
	}
	s.signal(id, decisionResolution{Verdict: decisionExpired, Reason: "no decision in time", DecidedAt: *rec.DecidedAt})
}

// setOutcome fills the record's evidence field (contract §3): once, when the
// effect resolves.
func (s *decisionStore) setOutcome(id string, o DecisionOutcome) {
	_ = s.dstore.SetDecisionOutcome(id, o)
}

// signal delivers the hold's single resolution to the blocked Decide (when
// this run created the hold) and drops the channel: exactly one resolution
// ever arrives.
func (s *decisionStore) signal(id string, res decisionResolution) {
	s.mu.Lock()
	ch, ok := s.chans[id]
	delete(s.chans, id)
	s.mu.Unlock()
	if ok {
		ch <- res
	}
}

// --- approval queue REST (policy contract §7) ---------------------------------

type decisionRequest struct {
	Verdict      string                 `json:"verdict"`
	Reason       string                 `json:"reason"`
	ModifiedArgs map[string]interface{} `json:"modified_args"`
	// Grant (Wave 3.7) optionally activates a server-verified Worktree Trust
	// Lease (e.g. "worktree_edits_turn") alongside verdict="approve". Ignored
	// when empty; rejected with 400 when ineligible or paired with non-approve.
	Grant string `json:"grant,omitempty"`
}

type decideResponse struct {
	DecisionRecord
	Lease *TrustLease `json:"lease,omitempty"`
}

// handleListHeld serves GET /api/v1/threads/{thread_id}/held →
// {"decisions": [DecisionRecord, …]} — pending first (oldest first), then
// decided (newest first) (contract §7). The queue is the thread's queue:
// held steps are per-session, sessions are per-thread (one running session
// per thread). Phase 5: a parent thread's queue ALSO carries the mirrored
// escalation entries of its child threads' pending holds (each tagged
// escalated_from, decided once via the shared row — stop-and-ask #2), so
// the operator watching only the parent can unblock the child.
func (s *Server) handleListHeld(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("thread_id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	writeJSON(w, http.StatusOK, map[string][]DecisionRecord{"decisions": s.heldWithEscalations(threadID)})
}

// heldWithEscalations is the thread's own queue plus the mirrored pending
// holds of its child threads (Phase 5, Task 5.2, stop-and-ask #2): the
// operator watching the parent sees the child's hold and can decide it
// here — the decision lands on the shared row (one CAS), unblocking the
// blocked child. Decided child holds are NOT mirrored (the child's thread
// is the full-fidelity surface; the mirror is for action, not history).
// Ordering: own queue first (contract order), then escalations oldest
// first. Only live (non-archived) children's pending holds mirror — an
// archived child's holds are its own history.
func (s *Server) heldWithEscalations(threadID string) []DecisionRecord {
	th, hasThread := s.store.GetThread(threadID)
	out := s.decisions.list(threadID)
	if hasThread {
		for i := range out {
			if out[i].Status == statusPending {
				out[i].LeaseOptions = s.leaseOptionsForDecision(th, out[i])
			}
		}
	}
	for _, child := range s.store.ListChildThreads(threadID) {
		if child.ArchivedAt != nil {
			continue
		}
		for _, rec := range s.decisions.list(child.ID) {
			if rec.Status != statusPending {
				continue
			}
			mirror := rec
			mirror.Reason = "[child " + child.ID + "] " + rec.Reason
			// Zero inheritance: mirrored child holds are NEVER eligible for
			// trust lease grants from the parent surface.
			mirror.LeaseOptions = nil
			out = append(out, mirror)
		}
	}
	return out
}

// handleDecide serves POST /api/v1/threads/{thread_id}/held/{decision_id}/
// decision (contract §7): verdict approve|reject|modify; reason is required
// on reject (it is shown to the model as the denial); modified_args is
// required on modify and is a full replacement of args — what runs is
// exactly what is recorded. The decision is what unblocks the session's
// blocked Decide. A decision on a non-pending record is 409 (a double-click
// is not a double-approval); an unknown id is 404.
func (s *Server) handleDecide(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("thread_id")
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	var req decisionRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	decisionID := r.PathValue("decision_id")
	grantScope := strings.TrimSpace(req.Grant)

	// Wave 3.7: validate any requested trust lease grant BEFORE touching the
	// pending decision row. A grant is ONLY permitted with verdict="approve" on
	// a direct (non-mirrored) pending decision whose thread, tool, path, and
	// operator satisfy every server-side boundary.
	var grantSpec *leaseGrantSpec
	if grantScope != "" {
		if req.Verdict != decisionApprove {
			mapAPIError(w, errInvalid("trust lease grant requires verdict=approve"))
			return
		}
		cur, found := s.decisions.get(threadID, decisionID)
		if !found {
			if _, escalated := s.resolveEscalatedDecide(threadID, decisionID); escalated {
				mapAPIError(w, errInvalid("trust leases cannot be granted on mirrored child approvals"))
				return
			}
			mapAPIError(w, errNotFound("decision "+decisionID))
			return
		}
		if cur.Status != statusPending {
			mapAPIError(w, errConflict("decision "+decisionID+" is already "+cur.Status))
			return
		}
		spec, err := s.prepareLeaseGrant(th, cur, grantScope, s.requestOperatorID(r))
		if err != nil {
			mapAPIError(w, err)
			return
		}
		grantSpec = &spec
	}

	var grantedLease *TrustLease
	var afterCAS func(DecisionRecord)
	if grantSpec != nil && s.leases != nil {
		spec := *grantSpec
		afterCAS = func(decided DecisionRecord) {
			// Hold policyMu.RLock() across BOTH fresh thread policy re-check
			// AND atomic policyGen + lease activation so no concurrent
			// WithPolicyMutation (PATCH access_mode/harness, archive, handoff)
			// can interleave between GetThread and GrantIfGen.
			if l, activated := s.leases.GrantIfGenUnderPolicy(spec, decided.ID, func() bool {
				freshTh, exists := s.store.GetThread(threadID)
				if !exists {
					return false
				}
				if ok, _ := threadEligibleForLease(freshTh); !ok {
					return false
				}
				if freshTh.AccessMode != "" && freshTh.AccessMode != spec.AccessMode {
					return false
				}
				freshHarness := freshTh.HarnessID
				if freshHarness == "" {
					freshHarness = harness.NativeID
				}
				if freshHarness != spec.HarnessID {
					return false
				}
				canonWS, err := canonicalWorktreePath(freshTh.WorktreePath)
				if err != nil || canonWS != spec.WorkspacePath {
					return false
				}
				return true
			}); activated {
				grantedLease = &l
			}
		}
	}

	rec, err := s.decisions.decideWithHook(threadID, decisionID, req.Verdict, req.Reason, req.ModifiedArgs, afterCAS)
	if err != nil {
		// Phase 5: the id may be a mirrored child hold decided from the
		// parent queue — resolve it on the child's own queue (same row,
		// same CAS: one decision, whichever surface it arrives at).
		if grantScope == "" {
			if escalated, ok := s.resolveEscalatedDecide(threadID, decisionID); ok {
				rec, err = s.decisions.decide(escalated, decisionID, req.Verdict, req.Reason, req.ModifiedArgs)
				if err != nil {
					mapAPIError(w, err)
					return
				}
				s.event("decision.recorded", eventRefs{threadID: escalated, sessionID: rec.SessionID},
					map[string]any{"decision_id": rec.ID, "verdict": req.Verdict, "via_parent": threadID})
				writeJSON(w, http.StatusOK, rec)
				return
			}
		}
		mapAPIError(w, err)
		return
	}
	evPayload := map[string]any{"decision_id": rec.ID, "verdict": req.Verdict}
	if grantedLease != nil {
		evPayload["grant"] = grantedLease.Scope
		evPayload["lease_id"] = grantedLease.ID
	}
	s.event("decision.recorded", eventRefs{threadID: threadID, sessionID: rec.SessionID}, evPayload)
	writeJSON(w, http.StatusOK, decideResponse{DecisionRecord: rec, Lease: grantedLease})
}

// resolveEscalatedDecide maps a decision id decided at a parent queue to
// the child thread that owns it (Phase 5, Task 5.2): the id must be a
// pending hold on a live child of threadID. Anything else is not an
// escalation — the original error stands (404/409 from the first attempt).
func (s *Server) resolveEscalatedDecide(threadID, decisionID string) (string, bool) {
	for _, child := range s.store.ListChildThreads(threadID) {
		if child.ArchivedAt != nil {
			continue
		}
		if rec, ok := s.decisions.get(child.ID, decisionID); ok && rec.Status == statusPending {
			return child.ID, true
		}
	}
	return "", false
}
