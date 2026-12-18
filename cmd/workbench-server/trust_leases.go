package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// Wave 3.7 PR 2 — Worktree Trust Leases:
//
// In-memory, strictly scoped runtime grants that extend tieredPolicy +
// decisionStore without inventing a parallel permission system.
//
// Hard invariants enforced server-side:
//   - Exclusive worktree ONLY (workspace_strategy == "worktree" AND
//     workspace_ownership == "owned"). Never shared, root, review, external,
//     chat scratch, or companion worktrees.
//   - Only explicitly eligible held effects qualify; deny and Tomte scope
//     ALWAYS win before lease matching.
//   - Strict execution-time path revalidation via the shared canonical
//     pkg/tools.ResolveWorkspaceTarget resolver with symlink resolution:
//     strictly inside canonical worktree, never .git/, never symlink escapes,
//     never dangling symlinks, never sensitive/secret paths, never companions.
//   - Confined test leases ONLY when backed by a verified confined runner
//     (docker sandbox). Host-based / unconfined execution NEVER offers or
//     accepts test leases.
//   - Strict 6-field binding (operator_id, thread_id, session_id,
//     workspace_path, harness_id, access_mode) + monotonic per-thread policyGen
//     for ALL lease scopes. Zero inheritance across threads, child subagents,
//     mirrored approvals, sessions, operators, harnesses, or access modes.
//   - Strict lifecycle expiry: turn end, archive/delete, worktree handoff,
//     access_mode/harness policy change, TTL expiration, and server restart.

const (
	leaseScopeWorktreeEditsTurn  = "worktree_edits_turn"
	leaseScopeConfinedTestThread = "confined_test_thread"

	leaseTTLWorktreeEditsTurn  = 15 * time.Minute
	leaseTTLConfinedTestThread = 30 * time.Minute

	leaseMaxUsagesAudit    = 64
	defaultLocalOperatorID = "local-operator"
	systemAutomationOpID   = "system:automation"
	systemInternalOpID     = "system:internal"
)

type LeaseOption = storepkg.LeaseOption

type TrustLeaseUsage struct {
	TS      string `json:"ts"`
	Tool    string `json:"tool"`
	Summary string `json:"summary"`
	Outcome string `json:"outcome"`
}

type TrustLease struct {
	ID            string            `json:"id"`
	ThreadID      string            `json:"thread_id"`
	SessionID     string            `json:"session_id,omitempty"`
	OperatorID    string            `json:"operator_id"`
	WorkspacePath string            `json:"workspace_path"`
	HarnessID     string            `json:"harness_id"`
	AccessMode    string            `json:"access_mode"`
	Scope         string            `json:"scope"`
	CommandKey    string            `json:"command_key,omitempty"`
	CreatedAt     string            `json:"created_at"`
	ExpiresAt     string            `json:"expires_at"`
	RevokedAt     *string           `json:"revoked_at,omitempty"`
	UseCount      int               `json:"use_count"`
	Usages        []TrustLeaseUsage `json:"usages"`

	expiresAtTime time.Time
	policyGen     uint64
}

func (l TrustLease) clone() TrustLease {
	out := l
	if l.RevokedAt != nil {
		v := *l.RevokedAt
		out.RevokedAt = &v
	}
	if len(l.Usages) > 0 {
		out.Usages = append([]TrustLeaseUsage(nil), l.Usages...)
	} else {
		out.Usages = []TrustLeaseUsage{}
	}
	return out
}

type leaseGrantSpec struct {
	ThreadID      string
	SessionID     string
	OperatorID    string
	WorkspacePath string
	HarnessID     string
	AccessMode    string
	Scope         string
	CommandKey    string
	TTL           time.Duration
	PolicyGen     uint64
}

type leaseMatchRequest struct {
	ThreadID      string
	SessionID     string
	OperatorID    string
	WorkspacePath string // raw worktree path on the policy/thread
	HarnessID     string
	AccessMode    string
	Tool          string
	Rule          string
	Args          map[string]any
	ConfinedExec  bool
	Thread        Thread
	HasThread     bool
	// ThreadLookup, when set, is invoked under policyMu.RLock() inside TryUse
	// so thread policy revalidation and lease policyGen matching observe one
	// atomic snapshot with no mutation interleaving.
	ThreadLookup func(threadID string) (Thread, bool)
}

type leaseEventEmitter func(kind string, lease TrustLease, extra map[string]any)

type trustLeaseStore struct {
	// policyMu serializes thread policy/workspace/archive mutations (write lock)
	// against decision registration, lease grant preparation/activation, and
	// execution-time lease matching (read lock). Lock order is strictly:
	//   policyMu -> mu -> (none)
	// Event emission (emit) ALWAYS runs after releasing both locks.
	policyMu    sync.RWMutex
	mu          sync.Mutex
	leases      map[string]*TrustLease // lease_id -> active lease
	byThr       map[string][]string    // thread_id -> active lease_ids
	policyGen   map[string]uint64      // thread_id -> monotonic policy generation
	decisionGen map[string]uint64      // decision_id -> policyGen when held decision was registered
	now         func() time.Time
	emit        leaseEventEmitter
	// testAfterRevokeBeforeMutate is a test-only hook invoked under policyMu
	// strictly after policyGen++ & lease revocation and before fn() runs.
	testAfterRevokeBeforeMutate func(threadID string)
}

func newTrustLeaseStore(emit leaseEventEmitter) *trustLeaseStore {
	return &trustLeaseStore{
		leases:      map[string]*TrustLease{},
		byThr:       map[string][]string{},
		policyGen:   map[string]uint64{},
		decisionGen: map[string]uint64{},
		now:         time.Now,
		emit:        emit,
	}
}

func newLeaseID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ls_%d", time.Now().UnixNano())
	}
	return "ls_" + hex.EncodeToString(b[:])
}

func (s *trustLeaseStore) nowTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// PolicyGen returns the current monotonic policy generation for threadID.
func (s *trustLeaseStore) PolicyGen(threadID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.policyGen[threadID]
}

// RecordDecisionGenValue stores a pre-captured policyGen for decisionID.
// Called under decisionStore.regMu before the pending decision becomes visible
// to any caller of list/get.
func (s *trustLeaseStore) RecordDecisionGenValue(decisionID string, gen uint64) {
	if decisionID == "" {
		return
	}
	s.mu.Lock()
	s.decisionGen[decisionID] = gen
	s.mu.Unlock()
}

// DecisionGen returns the policyGen recorded when decisionID was held.
func (s *trustLeaseStore) DecisionGen(decisionID string) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gen, ok := s.decisionGen[decisionID]
	return gen, ok
}

// DropDecisionGen removes the tracked policyGen entry once a decision settles.
func (s *trustLeaseStore) DropDecisionGen(decisionID string) {
	if decisionID == "" {
		return
	}
	s.mu.Lock()
	delete(s.decisionGen, decisionID)
	s.mu.Unlock()
}

// WithPolicyRead runs fn while holding policyMu.RLock(), guaranteeing that no
// thread policy mutation (WithPolicyMutation) is mid-flight between policyGen++
// and durable store commit while fn reads thread policy and policyGen.
func (s *trustLeaseStore) WithPolicyRead(fn func()) {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	fn()
}

// WithThreadWrite acquires policyMu.Lock() for the entire read-modify-write
// critical section of a thread update (e.g. PATCH /threads/{id}), ensuring a
// concurrent non-policy UpdateThread (such as a title-only rename) cannot read
// a stale Thread row and overwrite a committed access_mode/harness_id change.
// Calling revokePolicy() inside fn advances policyGen and revokes active leases
// while policyMu is held BEFORE UpdateThread commits; any resulting
// lease.revoked / lease.expired events are emitted strictly AFTER unlock.
func (s *trustLeaseStore) WithThreadWrite(threadID, reason string, fn func(revokePolicy func()) error) error {
	var (
		revoked []TrustLease
		expired []TrustLease
		emit    leaseEventEmitter
	)
	s.policyMu.Lock()
	revokePolicy := func() {
		r, e, em := s.revokeThreadNoEmit(threadID, s.nowTime())
		revoked = append(revoked, r...)
		expired = append(expired, e...)
		if em != nil {
			emit = em
		}
		if s.testAfterRevokeBeforeMutate != nil {
			s.testAfterRevokeBeforeMutate(threadID)
		}
	}
	err := fn(revokePolicy)
	s.policyMu.Unlock()

	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		for _, r := range revoked {
			emit("lease.revoked", r, map[string]any{"reason": reason})
		}
	}
	return err
}

// WithPolicyMutation holds policyMu.Lock() across:
//  1. advancing threadID's monotonic policyGen and revoking all active leases,
//  2. executing fn() (e.g. UpdateThread / ArchiveThread / PurgeThread) so no
//     concurrent decision registration, grant activation, or lease match can
//     observe the advanced policyGen alongside the old thread policy or vice
//     versa.
//
// Lease revocation/expiry events are emitted strictly after policyMu unlocks.
func (s *trustLeaseStore) WithPolicyMutation(threadID, reason string, fn func() error) error {
	return s.WithThreadWrite(threadID, reason, func(revokePolicy func()) error {
		revokePolicy()
		if fn != nil {
			return fn()
		}
		return nil
	})
}

func (s *trustLeaseStore) revokeThreadNoEmit(threadID string, now time.Time) ([]TrustLease, []TrustLease, leaseEventEmitter) {
	s.mu.Lock()
	s.policyGen[threadID]++
	expired := s.sweepExpiredLocked(threadID, now)
	ids := append([]string(nil), s.byThr[threadID]...)
	revoked := make([]TrustLease, 0, len(ids))
	ts := now.Format(time.RFC3339Nano)
	for _, id := range ids {
		l, ok := s.leases[id]
		if !ok {
			continue
		}
		l.RevokedAt = &ts
		revoked = append(revoked, l.clone())
		delete(s.leases, id)
	}
	delete(s.byThr, threadID)
	emit := s.emit
	s.mu.Unlock()
	return revoked, expired, emit
}

func clampLeaseTTL(scope string, ttl time.Duration) time.Duration {
	if scope == leaseScopeWorktreeEditsTurn {
		if ttl <= 0 || ttl > leaseTTLWorktreeEditsTurn {
			return leaseTTLWorktreeEditsTurn
		}
	} else if scope == leaseScopeConfinedTestThread {
		if ttl <= 0 || ttl > leaseTTLConfinedTestThread {
			return leaseTTLConfinedTestThread
		}
	}
	return ttl
}

// Grant activates a validated lease grant unconditionally using the thread's
// current policyGen (used by direct internal/test callers).
func (s *trustLeaseStore) Grant(spec leaseGrantSpec, decisionID string) TrustLease {
	s.policyMu.RLock()
	s.mu.Lock()
	spec.PolicyGen = s.policyGen[spec.ThreadID]
	s.mu.Unlock()
	now := s.nowTime()
	exp := now.Add(clampLeaseTTL(spec.Scope, spec.TTL))
	out, expired, emit, ok := s.grantIfGenNoEmit(spec, now, exp)
	s.policyMu.RUnlock()
	if !ok {
		return TrustLease{}
	}
	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		extra := map[string]any{}
		if decisionID != "" {
			extra["decision_id"] = decisionID
		}
		emit("lease.granted", out, extra)
	}
	return out
}

// GrantIfGen atomically checks that the thread's policyGen still matches
// spec.PolicyGen before activating the lease.
func (s *trustLeaseStore) GrantIfGen(spec leaseGrantSpec, decisionID string) (TrustLease, bool) {
	return s.GrantIfGenUnderPolicy(spec, decisionID, nil)
}

// GrantIfGenUnderPolicy holds policyMu.RLock() across BOTH verify() (which
// re-checks durable thread state) AND the atomic policyGen + lease activation,
// ensuring no concurrent WithPolicyMutation can interleave between reading the
// thread row and activating the lease.
func (s *trustLeaseStore) GrantIfGenUnderPolicy(spec leaseGrantSpec, decisionID string, verify func() bool) (TrustLease, bool) {
	now := s.nowTime()
	exp := now.Add(clampLeaseTTL(spec.Scope, spec.TTL))

	s.policyMu.RLock()
	if verify != nil && !verify() {
		s.policyMu.RUnlock()
		return TrustLease{}, false
	}
	out, expired, emit, ok := s.grantIfGenNoEmit(spec, now, exp)
	s.policyMu.RUnlock()

	if !ok {
		return TrustLease{}, false
	}
	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		extra := map[string]any{}
		if decisionID != "" {
			extra["decision_id"] = decisionID
		}
		emit("lease.granted", out, extra)
	}
	return out, true
}

func (s *trustLeaseStore) grantIfGenNoEmit(spec leaseGrantSpec, now, exp time.Time) (TrustLease, []TrustLease, leaseEventEmitter, bool) {
	s.mu.Lock()
	if s.policyGen[spec.ThreadID] != spec.PolicyGen {
		s.mu.Unlock()
		return TrustLease{}, nil, nil, false
	}
	expired := s.sweepExpiredLocked(spec.ThreadID, now)
	// Deduplicate an existing active lease of the exact same binding/scope/command.
	var keep []string
	for _, id := range s.byThr[spec.ThreadID] {
		cur, ok := s.leases[id]
		if !ok {
			continue
		}
		if cur.Scope == spec.Scope &&
			cur.SessionID == spec.SessionID &&
			cur.OperatorID == spec.OperatorID &&
			cur.CommandKey == spec.CommandKey {
			delete(s.leases, id)
			continue
		}
		keep = append(keep, id)
	}
	lease := &TrustLease{
		ID:            newLeaseID(),
		ThreadID:      spec.ThreadID,
		SessionID:     spec.SessionID,
		OperatorID:    spec.OperatorID,
		WorkspacePath: spec.WorkspacePath,
		HarnessID:     spec.HarnessID,
		AccessMode:    spec.AccessMode,
		Scope:         spec.Scope,
		CommandKey:    spec.CommandKey,
		CreatedAt:     now.Format(time.RFC3339Nano),
		ExpiresAt:     exp.Format(time.RFC3339Nano),
		UseCount:      0,
		Usages:        []TrustLeaseUsage{},
		expiresAtTime: exp,
		policyGen:     spec.PolicyGen,
	}
	s.leases[lease.ID] = lease
	s.byThr[spec.ThreadID] = append(keep, lease.ID)
	out := lease.clone()
	emit := s.emit
	s.mu.Unlock()
	return out, expired, emit, true
}

// ListActive returns all currently active (non-revoked, non-expired) leases
// for threadID, lazily expiring any past-TTL leases first.
func (s *trustLeaseStore) ListActive(threadID string) []TrustLease {
	now := s.nowTime()
	s.mu.Lock()
	expired := s.sweepExpiredLocked(threadID, now)
	ids := s.byThr[threadID]
	out := make([]TrustLease, 0, len(ids))
	for _, id := range ids {
		if l, ok := s.leases[id]; ok {
			out = append(out, l.clone())
		}
	}
	emit := s.emit
	s.mu.Unlock()

	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
	}
	return out
}

// GetActive returns a single active lease on threadID.
func (s *trustLeaseStore) GetActive(threadID, leaseID string) (TrustLease, bool) {
	now := s.nowTime()
	s.mu.Lock()
	expired := s.sweepExpiredLocked(threadID, now)
	l, ok := s.leases[leaseID]
	var out TrustLease
	if ok && l.ThreadID == threadID {
		out = l.clone()
	} else {
		ok = false
	}
	emit := s.emit
	s.mu.Unlock()

	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
	}
	return out, ok
}

// Revoke immediately revokes one lease on threadID.
func (s *trustLeaseStore) Revoke(threadID, leaseID, reason string) (TrustLease, bool) {
	now := s.nowTime()
	s.mu.Lock()
	expired := s.sweepExpiredLocked(threadID, now)
	l, ok := s.leases[leaseID]
	if !ok || l.ThreadID != threadID {
		emit := s.emit
		s.mu.Unlock()
		if emit != nil {
			for _, ex := range expired {
				emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
			}
		}
		return TrustLease{}, false
	}
	ts := now.Format(time.RFC3339Nano)
	l.RevokedAt = &ts
	revoked := l.clone()
	delete(s.leases, leaseID)
	s.removeFromThreadLocked(threadID, leaseID)
	emit := s.emit
	s.mu.Unlock()

	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		emit("lease.revoked", revoked, map[string]any{"reason": reason})
	}
	return revoked, true
}

// RevokeThread atomically advances threadID's monotonic policyGen counter AND
// revokes all active leases on threadID (e.g. archive, delete, handoff,
// access_mode/harness policy change).
func (s *trustLeaseStore) RevokeThread(threadID, reason string) int {
	now := s.nowTime()
	s.policyMu.Lock()
	revoked, expired, emit := s.revokeThreadNoEmit(threadID, now)
	s.policyMu.Unlock()

	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		for _, r := range revoked {
			emit("lease.revoked", r, map[string]any{"reason": reason})
		}
	}
	return len(revoked)
}

// ExpireSession expires all session-bound leases bound to (threadID, sessionID)
// when that turn/session completes or fails.
func (s *trustLeaseStore) ExpireSession(threadID, sessionID, reason string) int {
	if sessionID == "" {
		return 0
	}
	now := s.nowTime()
	s.mu.Lock()
	ttlExpired := s.sweepExpiredLocked(threadID, now)
	ids := s.byThr[threadID]
	var keep []string
	var ended []TrustLease
	for _, id := range ids {
		l, ok := s.leases[id]
		if !ok {
			continue
		}
		if l.SessionID == sessionID {
			ended = append(ended, l.clone())
			delete(s.leases, id)
			continue
		}
		keep = append(keep, id)
	}
	if len(keep) == 0 {
		delete(s.byThr, threadID)
	} else {
		s.byThr[threadID] = keep
	}
	emit := s.emit
	s.mu.Unlock()

	if emit != nil {
		for _, ex := range ttlExpired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		for _, ex := range ended {
			emit("lease.expired", ex, map[string]any{"reason": reason})
		}
	}
	return len(ended)
}

// TryUse checks whether any active lease on req.ThreadID matches and authorizes
// this held effect, re-validating EVERY hard security boundary at execution time:
//   - exclusive worktree ownership & non-archived thread
//   - canonical path resolution shared with pkg/tools/file.go
//   - exact 6-field binding (operator_id, thread_id, session_id, workspace_path,
//     harness_id, access_mode) for ALL lease scopes
//   - monotonic per-thread policyGen equality under lock
//
// On match it atomically increments use_count, records the bounded usage entry,
// emits lease.used, and returns (lease, true).
func (s *trustLeaseStore) TryUse(req leaseMatchRequest) (TrustLease, bool) {
	if isNeverLeasableTool(req.Tool) {
		return TrustLease{}, false
	}
	if strings.TrimSpace(req.OperatorID) == "" || strings.TrimSpace(req.SessionID) == "" {
		return TrustLease{}, false
	}
	canonWS, err := canonicalWorktreePath(req.WorkspacePath)
	if err != nil {
		return TrustLease{}, false
	}

	// Pre-validate effect eligibility before acquiring any store lock.
	var wantScope string
	var summary string
	var cmdKey string

	switch {
	case (req.Tool == "edit" && req.Rule == ruleEditInside) || (req.Tool == "write" && req.Rule == ruleWriteInside):
		rawPath := argString(req.Args, "path")
		relPath, err := validateLeaseEditPath(canonWS, req.WorkspacePath, rawPath)
		if err != nil {
			return TrustLease{}, false
		}
		wantScope = leaseScopeWorktreeEditsTurn
		summary = relPath
	case req.Tool == "exec" && req.Rule == ruleExecBuilds:
		if !req.ConfinedExec {
			return TrustLease{}, false
		}
		cmd := strings.TrimSpace(argString(req.Args, "command"))
		if !isConfinedTestCommandEligible(cmd, req.WorkspacePath) {
			return TrustLease{}, false
		}
		wantScope = leaseScopeConfinedTestThread
		cmdKey = cmd
		summary = cmd
	default:
		return TrustLease{}, false
	}

	now := s.nowTime()
	// Hold policyMu.RLock() across live thread policy lookup AND lease matching
	// so no concurrent WithPolicyMutation can split policyGen++ from UpdateThread.
	s.policyMu.RLock()
	th := req.Thread
	hasThread := req.HasThread
	if req.ThreadLookup != nil {
		lookedUp, ok := req.ThreadLookup(req.ThreadID)
		if !ok {
			s.policyMu.RUnlock()
			return TrustLease{}, false
		}
		th = lookedUp
		hasThread = true
	}
	if hasThread {
		if ok, _ := threadEligibleForLease(th); !ok {
			s.policyMu.RUnlock()
			return TrustLease{}, false
		}
		if th.AccessMode != req.AccessMode {
			s.policyMu.RUnlock()
			return TrustLease{}, false
		}
		thHarness := th.HarnessID
		if thHarness == "" {
			thHarness = harness.NativeID
		}
		if thHarness != req.HarnessID {
			s.policyMu.RUnlock()
			return TrustLease{}, false
		}
		thCanon, err := canonicalWorktreePath(th.WorktreePath)
		if err != nil || thCanon != canonWS {
			s.policyMu.RUnlock()
			return TrustLease{}, false
		}
	}

	s.mu.Lock()
	currentGen := s.policyGen[req.ThreadID]
	expired := s.sweepExpiredLocked(req.ThreadID, now)
	var matched *TrustLease
	for _, id := range s.byThr[req.ThreadID] {
		l, ok := s.leases[id]
		if !ok || l.RevokedAt != nil {
			continue
		}
		// Strict 6-field equality + monotonic policyGen for ALL scopes.
		if l.policyGen != currentGen ||
			l.ThreadID != req.ThreadID ||
			l.SessionID != req.SessionID ||
			l.OperatorID != req.OperatorID ||
			l.WorkspacePath != canonWS ||
			l.HarnessID != req.HarnessID ||
			l.AccessMode != req.AccessMode ||
			l.Scope != wantScope {
			continue
		}
		if wantScope == leaseScopeConfinedTestThread && l.CommandKey != cmdKey {
			continue
		}
		matched = l
		break
	}
	var out TrustLease
	var usage TrustLeaseUsage
	if matched != nil {
		matched.UseCount++
		usage = TrustLeaseUsage{
			TS:      now.Format(time.RFC3339Nano),
			Tool:    req.Tool,
			Summary: summary,
			Outcome: "allowed",
		}
		matched.Usages = append(matched.Usages, usage)
		if len(matched.Usages) > leaseMaxUsagesAudit {
			matched.Usages = append([]TrustLeaseUsage(nil), matched.Usages[len(matched.Usages)-leaseMaxUsagesAudit:]...)
		}
		out = matched.clone()
	}
	emit := s.emit
	s.mu.Unlock()
	s.policyMu.RUnlock()

	if emit != nil {
		for _, ex := range expired {
			emit("lease.expired", ex, map[string]any{"reason": "ttl_expired"})
		}
		if matched != nil {
			emit("lease.used", out, map[string]any{
				"tool":    usage.Tool,
				"summary": usage.Summary,
				"outcome": usage.Outcome,
			})
		}
	}
	return out, matched != nil
}

func (s *trustLeaseStore) sweepExpiredLocked(threadID string, now time.Time) []TrustLease {
	ids := s.byThr[threadID]
	if len(ids) == 0 {
		return nil
	}
	var keep []string
	var expired []TrustLease
	for _, id := range ids {
		l, ok := s.leases[id]
		if !ok {
			continue
		}
		if !now.Before(l.expiresAtTime) {
			expired = append(expired, l.clone())
			delete(s.leases, id)
			continue
		}
		keep = append(keep, id)
	}
	if len(keep) == 0 {
		delete(s.byThr, threadID)
	} else {
		s.byThr[threadID] = keep
	}
	return expired
}

func (s *trustLeaseStore) removeFromThreadLocked(threadID, leaseID string) {
	ids := s.byThr[threadID]
	if len(ids) == 0 {
		return
	}
	keep := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != leaseID {
			keep = append(keep, id)
		}
	}
	if len(keep) == 0 {
		delete(s.byThr, threadID)
	} else {
		s.byThr[threadID] = keep
	}
}

// --- Eligibility, containment, and hard security boundaries ------------------

// isNeverLeasableTool is a defense-in-depth deny-list of tools that may NEVER
// be covered by or grant a trust lease under any circumstance.
func isNeverLeasableTool(tool string) bool {
	t := strings.ToLower(strings.TrimSpace(tool))
	if t == "" {
		return true
	}
	if strings.HasPrefix(t, "tomte_") || strings.HasPrefix(t, "acp.") {
		return true
	}
	switch t {
	case "push-branch",
		"open-pull-request",
		"merge-to-base",
		hostExecToolName,
		requestSecretToolName,
		worktreeHandoffToolName,
		threadLaunchToolName,
		threadForkToolName,
		threadMergeBackToolName,
		threadSendToolName,
		threadInterruptToolName,
		promoteToProjectToolName,
		scheduleTaskToolName,
		updateScheduledTaskToolName,
		deleteScheduledTaskToolName,
		runScheduledTaskNowToolName,
		startLoopToolName,
		cancelLoopToolName,
		"delete",
		"rm",
		"http",
		"browser-navigate",
		"browser-click",
		"browser-type":
		return true
	}
	return false
}

// threadEligibleForLease enforces the exclusive-worktree boundary: ONLY a live
// thread with workspace_strategy == "worktree" AND workspace_ownership == "owned"
// qualifies. Shared, root, review, external, archived, or non-git threads NEVER
// qualify.
func threadEligibleForLease(th Thread) (bool, string) {
	if th.ArchivedAt != nil {
		return false, "archived thread is not eligible for trust leases"
	}
	if strings.TrimSpace(th.WorktreePath) == "" {
		return false, "thread has no worktree"
	}
	if th.WorkspaceStrategy != storepkg.WorkspaceStrategyWorktree {
		return false, "trust leases require an exclusive worktree (strategy: " + th.WorkspaceStrategy + ")"
	}
	if th.WorkspaceOwnership != storepkg.WorkspaceOwnershipOwned {
		return false, "trust leases require an exclusively owned worktree (ownership: " + th.WorkspaceOwnership + ")"
	}
	if _, err := canonicalWorktreePath(th.WorktreePath); err != nil {
		return false, "worktree path is unavailable: " + err.Error()
	}
	return true, ""
}

// canonicalWorktreePath resolves ws to its canonical on-disk directory path.
func canonicalWorktreePath(ws string) (string, error) {
	ws = strings.TrimSpace(ws)
	if ws == "" {
		return "", fmt.Errorf("empty workspace path")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(ws))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path is not a directory")
	}
	return filepath.Clean(resolved), nil
}

// validateLeaseEditPath enforces strict execution-time containment for file
// edit/write lease eligibility and matching using pkg/tools.ResolveWorkspaceTarget
// so lease validation and file tool execution ALWAYS resolve the EXACT same
// target path (no whitespace-trimming or workspace-basename-stripping drift):
//   - target resolves via toolpkg.ResolveWorkspaceTarget strictly inside ws
//     (not root itself, no "..", no "~", no NUL)
//   - every existing symlink component along the exact target path must resolve
//     cleanly (dangling symlinks are rejected) and stay strictly inside canonicalWS
//   - resolved path must stay strictly inside canonicalWS (never companion repos
//     or host paths outside the exclusive worktree)
//   - neither lexical nor resolved path may enter .git/ or touch sensitive/secret
//     paths (.env*, *.pem, *.key, id_rsa*, ssh/cloud creds, etc.)
func validateLeaseEditPath(canonicalWS, ws, rawPath string) (string, error) {
	if rawPath == "" || strings.TrimSpace(rawPath) == "" ||
		strings.HasPrefix(rawPath, "~") || strings.HasPrefix(strings.TrimSpace(rawPath), "~") ||
		strings.ContainsRune(rawPath, 0) {
		return "", fmt.Errorf("invalid target path")
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return "", err
	}
	absWS = filepath.Clean(absWS)

	// Shared canonical resolver with pkg/tools/file.go: preserves exact
	// whitespace and applies identical workspace-basename prefix stripping.
	abs, err := toolpkg.ResolveWorkspaceTarget(absWS, rawPath)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if !strictlyUnderRoot(absWS, abs) {
		return "", fmt.Errorf("path is outside exclusive worktree")
	}
	lexRel, err := filepath.Rel(absWS, abs)
	if err != nil || lexRel == "." || lexRel == ".." || strings.HasPrefix(lexRel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes worktree root")
	}
	if hasForbiddenLeaseSegment(lexRel) {
		return "", fmt.Errorf("path targets forbidden directory or file")
	}
	if isSensitiveLeasePath(lexRel) || agentpolicy.SecretFragment(rawPath) != "" || agentpolicy.SecretFragment(abs) != "" {
		return "", fmt.Errorf("path targets sensitive or secret file")
	}

	// Walk every path segment under absWS on the EXACT target path to catch
	// symlinks (including dangling symlinks and whitespace-named symlinks!)
	// escaping canonicalWS or redirecting into .git / secrets.
	parts := strings.Split(filepath.ToSlash(lexRel), "/")
	cur := absWS
	for _, part := range parts {
		trimmedPart := strings.TrimSpace(part)
		if part == "" || trimmedPart == "" || part == "." || part == ".." ||
			strings.EqualFold(part, ".git") || strings.EqualFold(trimmedPart, ".git") {
			return "", fmt.Errorf("forbidden path segment")
		}
		cur = filepath.Join(cur, part)
		fi, statErr := os.Lstat(cur)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				break // remainder does not exist yet
			}
			return "", statErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				return "", fmt.Errorf("unresolvable or dangling symlink rejected")
			}
			target = filepath.Clean(target)
			if !strictlyUnderRoot(canonicalWS, target) {
				return "", fmt.Errorf("symlink escapes exclusive worktree")
			}
			symRel, relErr := filepath.Rel(canonicalWS, target)
			if relErr != nil || hasForbiddenLeaseSegment(symRel) || isSensitiveLeasePath(symRel) || agentpolicy.SecretFragment(target) != "" {
				return "", fmt.Errorf("symlink resolves to forbidden or sensitive path")
			}
		}
	}

	resolved := filepath.Clean(evalNearestAncestor(abs))
	if !strictlyUnderRoot(canonicalWS, resolved) {
		return "", fmt.Errorf("resolved path escapes exclusive worktree")
	}
	resolvedRel, err := filepath.Rel(canonicalWS, resolved)
	if err != nil || resolvedRel == "." || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("resolved path escapes exclusive worktree")
	}
	if hasForbiddenLeaseSegment(resolvedRel) {
		return "", fmt.Errorf("resolved path targets forbidden directory")
	}
	if isSensitiveLeasePath(resolvedRel) || agentpolicy.SecretFragment(resolved) != "" {
		return "", fmt.Errorf("resolved path targets sensitive or secret file")
	}
	return filepath.ToSlash(resolvedRel), nil
}

func strictlyUnderRoot(canonicalRoot, candidate string) bool {
	if canonicalRoot == "" || candidate == "" || candidate == canonicalRoot {
		return false
	}
	return strings.HasPrefix(candidate, canonicalRoot+string(os.PathSeparator))
}

func hasForbiddenLeaseSegment(rel string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		for _, candidate := range []string{strings.ToLower(seg), strings.ToLower(strings.TrimSpace(seg))} {
			switch candidate {
			case "", ".", "..", ".git", ".ssh", ".gnupg", ".aws", ".kube", ".docker":
				return true
			}
		}
	}
	return false
}

func isSensitiveLeasePath(rel string) bool {
	slash := filepath.ToSlash(rel)
	rawBase := filepath.Base(slash)
	for _, base := range []string{strings.ToLower(rawBase), strings.ToLower(strings.TrimSpace(rawBase))} {
		if base == "" {
			return true
		}
		// .env, .env.local, .env.production, .envrc, etc.
		if base == ".env" || strings.HasPrefix(base, ".env.") || base == ".envrc" {
			return true
		}
		// Private keys and keystores.
		for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".kdbx", ".pkcs12"} {
			if strings.HasSuffix(base, ext) {
				return true
			}
		}
		// SSH key prefixes.
		for _, pref := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa"} {
			if base == pref || strings.HasPrefix(base, pref+".") || strings.HasPrefix(base, pref+"_") {
				return true
			}
		}
		// Known credential filenames.
		switch base {
		case "authorized_keys", "known_hosts", ".npmrc", ".pypirc", ".netrc", ".htpasswd",
			"credentials", "credentials.json", "secrets.yaml", "secrets.yml", "secrets.json",
			"master.key", "state.sqlite", "auth.json", ".git-credentials":
			return true
		}
	}
	return false
}

// isConfinedTestCommandEligible checks that a held build/test exec command is a
// single clean command with no shell chaining, redirection, command
// substitution, git push, or destructive patterns.
func isConfinedTestCommandEligible(cmd, ws string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	if strings.ContainsAny(cmd, ";|&`$()<>\n\r") {
		return false
	}
	if mentionsGitPush(cmd) || execCatastrophic(cmd) != "" {
		return false
	}
	tier, rule, _ := classifyExec(modeManaged, cmd, ws)
	return tier == tierHeld && rule == ruleExecBuilds
}

// --- Operator identity context & queued-turn propagation helpers -------------

type operatorIDCtxKey struct{}

func withOperatorID(ctx context.Context, operatorID string) context.Context {
	op := strings.TrimSpace(operatorID)
	if op == "" {
		return ctx
	}
	return context.WithValue(ctx, operatorIDCtxKey{}, op)
}

func operatorIDFromCtx(ctx context.Context) (string, bool) {
	if ctx != nil {
		if op, ok := ctx.Value(operatorIDCtxKey{}).(string); ok && strings.TrimSpace(op) != "" {
			return op, true
		}
	}
	return "", false
}

// requestOperatorID resolves the authenticated operator identity for an HTTP
// request:
//   - multi-user principal ("user:<id>") when signed in via multi-user auth
//   - "" (unauthenticated/unknown) when multi-user mode is enabled without a
//     valid user principal — NEVER falls back to "local-operator" in multi-user
//     mode
//   - "local-operator" strictly in single-user / loopback / bearer-token mode
func (s *Server) requestOperatorID(r *http.Request) string {
	if r != nil {
		if _, u, ok := s.multiUserPrincipalRaw(r); ok && strings.TrimSpace(u.ID) != "" {
			return "user:" + u.ID
		}
	}
	if s.multiUsersEnabled() {
		return ""
	}
	return defaultLocalOperatorID
}

// resolveSessionOperatorID determines the authoritative operator principal for
// a newly launched session, explicitly distinguishing automated/system
// principals and restricting the "local-operator" fallback strictly to
// single-user mode.
func (s *Server) resolveSessionOperatorID(ctx context.Context, origin automationOrigin) string {
	if op, ok := operatorIDFromCtx(ctx); ok {
		return op
	}
	if !origin.isZero() {
		return systemAutomationOpID
	}
	if s.multiUsersEnabled() {
		return systemInternalOpID
	}
	return defaultLocalOperatorID
}

type queueOperatorEntry struct {
	threadID   string
	operatorID string
}

// queueOperatorStore preserves the authenticated submitting operator across
// queued follow-up messages (in-memory, mirroring autoOrigins without altering
// SQLite schemaVersion). On server restart any surviving queued item has no
// entry and resolves to system:internal in multi-user mode (fail-closed).
type queueOperatorStore struct {
	mu    sync.Mutex
	items map[string]queueOperatorEntry
}

func (s *Server) setQueueOperator(itemID, threadID, operatorID string) {
	op := strings.TrimSpace(operatorID)
	if itemID == "" || op == "" {
		return
	}
	s.queueOperators.mu.Lock()
	if s.queueOperators.items == nil {
		s.queueOperators.items = map[string]queueOperatorEntry{}
	}
	s.queueOperators.items[itemID] = queueOperatorEntry{threadID: threadID, operatorID: op}
	s.queueOperators.mu.Unlock()
}

func (s *Server) takeQueueOperator(itemID string) string {
	if itemID == "" {
		return ""
	}
	s.queueOperators.mu.Lock()
	entry, ok := s.queueOperators.items[itemID]
	if ok {
		delete(s.queueOperators.items, itemID)
	}
	s.queueOperators.mu.Unlock()
	return entry.operatorID
}

func (s *Server) dropQueueOperatorsForThread(threadID string) {
	if threadID == "" {
		return
	}
	s.queueOperators.mu.Lock()
	for id, entry := range s.queueOperators.items {
		if entry.threadID == threadID {
			delete(s.queueOperators.items, id)
		}
	}
	s.queueOperators.mu.Unlock()
}

// enqueueQueuedMessage atomically persists a queued message and associates its
// submitting operator identity under s.queueOpMu so a concurrently finishing
// session calling popNextQueuedMessageWithOperator can NEVER observe a missing
// operator identity.
func (s *Server) enqueueQueuedMessage(threadID, text, mode, operatorID string) (storepkg.QueuedMessage, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()
	qm, err := s.store.EnqueueMessage(threadID, text, mode)
	if err != nil {
		return storepkg.QueuedMessage{}, err
	}
	s.setQueueOperator(qm.ID, threadID, operatorID)
	return qm, nil
}

// popNextQueuedMessageWithOperator atomically pops the next pending queued
// message and takes its submitting operator identity under s.queueOpMu.
func (s *Server) popNextQueuedMessageWithOperator(threadID string) (storepkg.QueuedMessage, string, bool, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()
	qm, ok, err := s.store.PopNextQueuedMessage(threadID)
	if err != nil || !ok {
		return qm, "", ok, err
	}
	opID := s.takeQueueOperator(qm.ID)
	return qm, opID, true, nil
}

// claimQueuedMessageWithOperator atomically claims a specific pending queued
// message (used by loops) and takes its submitting operator identity under
// s.queueOpMu.
func (s *Server) claimQueuedMessageWithOperator(id string) (storepkg.QueuedMessage, string, bool, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()
	qm, ok, err := s.store.ClaimQueuedMessageByID(id)
	if err != nil || !ok {
		return qm, "", ok, err
	}
	opID := s.takeQueueOperator(qm.ID)
	return qm, opID, true, nil
}

// restoreQueuedMessageWithOperator atomically restores a previously claimed or
// popped queued message back to pending AND re-associates its submitting
// operator identity (and automation origin) under s.queueOpMu so no concurrent
// popNextQueuedMessageWithOperator or claimQueuedMessageWithOperator can ever
// observe the restored pending message without its operator identity.
func (s *Server) restoreQueuedMessageWithOperator(threadID, itemID string, origin automationOrigin, operatorID string) (storepkg.QueuedMessage, bool, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()
	restored, ok, err := s.store.RestoreQueuedMessagePending(itemID)
	if err != nil || !ok {
		return restored, ok, err
	}
	s.setQueueOrigin(restored.ID, origin)
	s.setQueueOperator(restored.ID, threadID, operatorID)
	return restored, true, nil
}

// cancelQueuedMessageWithOperator atomically cancels a pending queued message
// and cleans up its submitting operator identity (and origin) under s.queueOpMu
// ONLY when this caller wins the cancellation.
func (s *Server) cancelQueuedMessageWithOperator(threadID, itemID string) (storepkg.QueuedMessage, error) {
	s.queueOpMu.Lock()
	defer s.queueOpMu.Unlock()
	qm, err := s.store.CancelQueuedMessage(threadID, itemID)
	if err != nil {
		return storepkg.QueuedMessage{}, err
	}
	s.takeQueueOrigin(qm.ID)
	s.takeQueueOperator(qm.ID)
	return qm, nil
}

// isConfinedExecRunner reports whether exec for harnessID is backed by a
// verified confined sandbox runner (docker container). Unconfined host exec
// ALWAYS returns false so test leases are never offered or accepted on host.
func (s *Server) isConfinedExecRunner(harnessID string) bool {
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	return s.cfg.ExecSandboxMode == "docker" && harnessID == harness.NativeID
}

// --- Server integration helpers & HTTP endpoints -----------------------------

// emitLeaseEvent writes both the durable audit event and the live thread WS
// frame for a trust lease transition (lease.granted / lease.used /
// lease.revoked / lease.expired).
func (s *Server) emitLeaseEvent(kind string, lease TrustLease, extra map[string]any) {
	payload := map[string]any{
		"lease_id":       lease.ID,
		"thread_id":      lease.ThreadID,
		"scope":          lease.Scope,
		"operator_id":    lease.OperatorID,
		"workspace_path": lease.WorkspacePath,
		"harness_id":     lease.HarnessID,
		"access_mode":    lease.AccessMode,
		"expires_at":     lease.ExpiresAt,
		"use_count":      lease.UseCount,
	}
	if lease.SessionID != "" {
		payload["session_id"] = lease.SessionID
	}
	if lease.CommandKey != "" {
		payload["command_key"] = lease.CommandKey
	}
	if lease.RevokedAt != nil {
		payload["revoked_at"] = *lease.RevokedAt
	}
	for k, v := range extra {
		payload[k] = v
	}
	var sid *string
	if lease.SessionID != "" {
		v := lease.SessionID
		sid = &v
	}
	s.event(kind, eventRefs{threadID: lease.ThreadID, sessionID: lease.SessionID}, payload)
	s.emitThreadEvent(lease.ThreadID, sid, kind, payload)
}

func (s *Server) revokeThreadLeases(threadID, reason string) {
	if s.leases == nil {
		return
	}
	s.leases.RevokeThread(threadID, reason)
}

// withThreadWrite holds policyMu.Lock() across a full thread read-modify-write
// (GetThread -> mutate -> optional policyGen++/revoke -> UpdateThread),
// emitting lease revocation events only after releasing the lock.
func (s *Server) withThreadWrite(threadID, reason string, fn func(revokePolicy func()) error) error {
	if s.leases == nil {
		if fn == nil {
			return nil
		}
		return fn(func() {})
	}
	return s.leases.WithThreadWrite(threadID, reason, fn)
}

// withThreadPolicyMutation atomically advances threadID's policyGen, revokes
// active leases, and executes fn (such as UpdateThread / ArchiveThread /
// PurgeThread) while holding policyMu.Lock() so no decision registration,
// lease activation, or lease match can observe a split (policyGen, Thread).
func (s *Server) withThreadPolicyMutation(threadID, reason string, fn func() error) error {
	if s.leases == nil {
		if fn == nil {
			return nil
		}
		return fn()
	}
	return s.leases.WithPolicyMutation(threadID, reason, fn)
}

func (s *Server) expireSessionLeases(threadID, sessionID, reason string) {
	if s.leases == nil {
		return
	}
	s.leases.ExpireSession(threadID, sessionID, reason)
}

// eligibleLeaseOptionsForEffect computes the server-authoritative lease options
// for a pending held effect on th. The UI NEVER guesses eligibility — it renders
// lease controls strictly from this slice.
func (s *Server) eligibleLeaseOptionsForEffect(th Thread, harnessID, mode, tool, rule string, args map[string]any) []LeaseOption {
	if isNeverLeasableTool(tool) {
		return nil
	}
	if mode != modeStandard && mode != modeManaged {
		return nil
	}
	if th.AccessMode != "" && th.AccessMode != mode {
		return nil
	}
	if ok, _ := threadEligibleForLease(th); !ok {
		return nil
	}
	canonWS, err := canonicalWorktreePath(th.WorktreePath)
	if err != nil {
		return nil
	}
	if harnessID == "" {
		harnessID = th.HarnessID
	}
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	thHarness := th.HarnessID
	if thHarness == "" {
		thHarness = harness.NativeID
	}
	if thHarness != harnessID {
		return nil
	}

	var opts []LeaseOption
	if (tool == "edit" && rule == ruleEditInside) || (tool == "write" && rule == ruleWriteInside) {
		if _, err := validateLeaseEditPath(canonWS, th.WorktreePath, argString(args, "path")); err == nil {
			opts = append(opts, LeaseOption{
				Scope:       leaseScopeWorktreeEditsTurn,
				Label:       "Allow edits this turn (15m max)",
				TTLSeconds:  int(leaseTTLWorktreeEditsTurn / time.Second),
				Description: "Bound to this exclusive worktree · auto-expires when turn ends",
			})
		}
	}
	if tool == "exec" && rule == ruleExecBuilds && s.isConfinedExecRunner(harnessID) {
		cmd := strings.TrimSpace(argString(args, "command"))
		if isConfinedTestCommandEligible(cmd, th.WorktreePath) {
			opts = append(opts, LeaseOption{
				Scope:       leaseScopeConfinedTestThread,
				Label:       "Allow this confined test (30m max)",
				TTLSeconds:  int(leaseTTLConfinedTestThread / time.Second),
				CommandKey:  cmd,
				Description: "Bound to confined runner · exact command only · this turn (30m max)",
			})
		}
	}
	return opts
}

// leaseOptionsForDecision returns server-verified lease options for a pending
// non-mirrored decision record on th.
func (s *Server) leaseOptionsForDecision(th Thread, rec DecisionRecord) []LeaseOption {
	if rec.Status != statusPending || rec.ThreadID != th.ID {
		return nil
	}
	var opts []LeaseOption
	check := func() {
		liveTh := th
		if fresh, ok := s.store.GetThread(th.ID); ok {
			liveTh = fresh
		}
		if s.leases != nil {
			if recGen, ok := s.leases.DecisionGen(rec.ID); !ok || recGen != s.leases.PolicyGen(liveTh.ID) {
				return
			}
		}
		harnessID := liveTh.HarnessID
		if h := s.sessionHostByID(rec.SessionID); h != nil && h.harnessID != "" {
			harnessID = h.harnessID
		}
		opts = s.eligibleLeaseOptionsForEffect(liveTh, harnessID, rec.Mode, rec.Tool, rec.Rule, rec.Args)
	}
	if s.leases != nil {
		s.leases.WithPolicyRead(check)
	} else {
		check()
	}
	return opts
}

// prepareLeaseGrant validates a client-requested lease grant on a pending
// decision BEFORE the decision CAS executes, capturing an atomic (Thread,
// policyGen, decisionGen) snapshot under policyMu.RLock() and returning the
// exact server-derived leaseGrantSpec or an error if any boundary fails.
func (s *Server) prepareLeaseGrant(th Thread, rec DecisionRecord, scope, operatorID string) (leaseGrantSpec, error) {
	scope = strings.TrimSpace(scope)
	if scope != leaseScopeWorktreeEditsTurn && scope != leaseScopeConfinedTestThread {
		return leaseGrantSpec{}, errInvalid("unsupported trust lease scope: " + scope)
	}
	if strings.TrimSpace(operatorID) == "" {
		return leaseGrantSpec{}, errForbidden("authenticated operator identity required to grant a trust lease")
	}
	if rec.ThreadID != th.ID {
		return leaseGrantSpec{}, errInvalid("trust leases cannot be granted on mirrored child approvals")
	}
	if isNeverLeasableTool(rec.Tool) {
		return leaseGrantSpec{}, errInvalid("tool " + rec.Tool + " is never eligible for a trust lease")
	}
	if rec.Mode != modeStandard && rec.Mode != modeManaged {
		return leaseGrantSpec{}, errInvalid("trust leases are only applicable in standard or managed mode")
	}
	if strings.TrimSpace(rec.SessionID) == "" {
		return leaseGrantSpec{}, errInvalid("trust lease requires a turn session")
	}

	var currentGen uint64
	var liveTh Thread
	var snapErr error
	readSnap := func() {
		fresh, ok := s.store.GetThread(th.ID)
		if !ok {
			snapErr = errNotFound("thread " + th.ID)
			return
		}
		liveTh = fresh
		if ok, why := threadEligibleForLease(liveTh); !ok {
			snapErr = errInvalid(why)
			return
		}
		if liveTh.AccessMode != "" && liveTh.AccessMode != rec.Mode {
			snapErr = errInvalid("thread access_mode changed since this decision was held")
			return
		}
		if s.leases != nil {
			currentGen = s.leases.PolicyGen(liveTh.ID)
			if recGen, ok := s.leases.DecisionGen(rec.ID); !ok || recGen != currentGen {
				snapErr = errInvalid("thread policy changed since this decision was held")
				return
			}
		}
	}
	if s.leases != nil {
		s.leases.WithPolicyRead(readSnap)
	} else {
		readSnap()
	}
	if snapErr != nil {
		return leaseGrantSpec{}, snapErr
	}
	th = liveTh

	harnessID := th.HarnessID
	if h := s.sessionHostByID(rec.SessionID); h != nil {
		if h.operatorID == "" || h.operatorID != operatorID {
			return leaseGrantSpec{}, errForbidden("trust lease operator does not match the session operator")
		}
		if h.harnessID != "" {
			harnessID = h.harnessID
		}
	}
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	thHarness := th.HarnessID
	if thHarness == "" {
		thHarness = harness.NativeID
	}
	if thHarness != harnessID {
		return leaseGrantSpec{}, errInvalid("thread harness_id changed since this decision was held")
	}

	canonWS, err := canonicalWorktreePath(th.WorktreePath)
	if err != nil {
		return leaseGrantSpec{}, errInvalid("worktree path unavailable: " + err.Error())
	}

	switch scope {
	case leaseScopeWorktreeEditsTurn:
		if !((rec.Tool == "edit" && rec.Rule == ruleEditInside) || (rec.Tool == "write" && rec.Rule == ruleWriteInside)) {
			return leaseGrantSpec{}, errInvalid("worktree edit lease is only eligible for in-worktree edit or write decisions")
		}
		if _, err := validateLeaseEditPath(canonWS, th.WorktreePath, argString(rec.Args, "path")); err != nil {
			return leaseGrantSpec{}, errInvalid("path not eligible for worktree edit lease: " + err.Error())
		}
		return leaseGrantSpec{
			ThreadID:      th.ID,
			SessionID:     rec.SessionID,
			OperatorID:    operatorID,
			WorkspacePath: canonWS,
			HarnessID:     harnessID,
			AccessMode:    rec.Mode,
			Scope:         leaseScopeWorktreeEditsTurn,
			TTL:           leaseTTLWorktreeEditsTurn,
			PolicyGen:     currentGen,
		}, nil

	case leaseScopeConfinedTestThread:
		if !s.isConfinedExecRunner(harnessID) {
			return leaseGrantSpec{}, errInvalid("confined test leases require a verified confined sandbox runner")
		}
		if rec.Tool != "exec" || rec.Rule != ruleExecBuilds {
			return leaseGrantSpec{}, errInvalid("confined test lease is only eligible for held build/test commands")
		}
		cmd := strings.TrimSpace(argString(rec.Args, "command"))
		if !isConfinedTestCommandEligible(cmd, th.WorktreePath) {
			return leaseGrantSpec{}, errInvalid("command is not eligible for a confined test lease")
		}
		return leaseGrantSpec{
			ThreadID:      th.ID,
			SessionID:     rec.SessionID,
			OperatorID:    operatorID,
			WorkspacePath: canonWS,
			HarnessID:     harnessID,
			AccessMode:    rec.Mode,
			Scope:         leaseScopeConfinedTestThread,
			CommandKey:    cmd,
			TTL:           leaseTTLConfinedTestThread,
			PolicyGen:     currentGen,
		}, nil
	}
	return leaseGrantSpec{}, errInvalid("unsupported trust lease scope: " + scope)
}

func (s *Server) sessionHostByID(sessionID string) *sessionHost {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	return s.hosts[sessionID]
}

// handleListThreadLeases serves GET /api/v1/threads/{id}/leases.
func (s *Server) handleListThreadLeases(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	eligible, reason := threadEligibleForLease(th)
	leases := s.leases.ListActive(threadID)
	if leases == nil {
		leases = []TrustLease{}
	}
	// Filter to the requesting operator in multi-user mode unless owner/admin,
	// while single-user mode matches defaultLocalOperatorID.
	opID := s.requestOperatorID(r)
	isPrivileged := false
	if _, u, ok := s.multiUserPrincipalRaw(r); ok {
		isPrivileged = slices.Contains([]string{"owner", "admin"}, u.Role)
	}
	if !isPrivileged {
		filtered := make([]TrustLease, 0, len(leases))
		for _, l := range leases {
			if opID != "" && l.OperatorID == opID {
				filtered = append(filtered, l)
			}
		}
		leases = filtered
	}
	resp := map[string]any{
		"thread_id": threadID,
		"eligible":  eligible,
		"leases":    leases,
	}
	if !eligible && reason != "" {
		resp["ineligible_reason"] = reason
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleRevokeThreadLease serves DELETE /api/v1/threads/{id}/leases/{lease_id}.
func (s *Server) handleRevokeThreadLease(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	leaseID := r.PathValue("lease_id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	cur, ok := s.leases.GetActive(threadID, leaseID)
	if !ok {
		mapAPIError(w, errNotFound("lease "+leaseID))
		return
	}
	opID := s.requestOperatorID(r)
	isPrivileged := false
	if _, u, ok := s.multiUserPrincipalRaw(r); ok {
		isPrivileged = slices.Contains([]string{"owner", "admin"}, u.Role)
	}
	if !isPrivileged && (opID == "" || cur.OperatorID != opID) {
		mapAPIError(w, errForbidden("cannot revoke another operator's trust lease"))
		return
	}
	revoked, ok := s.leases.Revoke(threadID, leaseID, "operator_revoked")
	if !ok {
		mapAPIError(w, errNotFound("lease "+leaseID))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"revoked": true,
		"lease":   revoked,
	})
}
