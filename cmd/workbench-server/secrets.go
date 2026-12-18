// P14 (D43) — Secrets (`request_secret` + one-time `secretRef`).
//
// Preserves D15 / Task 4.4's strict secret boundary:
//   - Secret values live ONLY in the OS keychain (under "secretref/<refId>")
//     during the short handoff window and are deleted immediately upon
//     consumption, expiry, or revocation.
//   - Zero secret bytes ever enter state.sqlite, events, WS frames,
//     transcripts, tool outputs, or server logs.
//   - If the OS keychain is unavailable, submit refuses loudly (503) with
//     zero plaintext fallback on disk or SQLite.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Ratified D43 §7 defaults.
const (
	secretDefaultTimeout      = 10 * time.Minute
	secretMinTimeout          = 1 * time.Second
	secretMaxTimeout          = 60 * time.Minute
	secretRefDefaultTTL       = 15 * time.Minute
	secretSweepInterval       = 60 * time.Second
	secretMaxPendingPerThread = 3
	secretMaxValueBytes       = 16 * 1024 // 16 KiB
	secretKeychainPrefix      = "secretref/"
)

// secretResolution is delivered to all blocked request_secret waiters for one
// secret request when it reaches a terminal state. Never carries secret bytes.
type secretResolution struct {
	Status     string
	RequestID  string
	SecretRef  string
	ExpiresAt  string
	Label      string
	ReuseScope string
	Reason     string
}

// secretStore owns the process-scoped waiter channels and testable clocks/TTLs
// for P14. Durable metadata lives in s.store (SQLite); secret bytes live only
// in s.keychain.
type secretStore struct {
	createMu sync.Mutex // serializes per-thread pending-cap check + create

	mu            sync.Mutex
	waiters       map[string][]chan secretResolution
	now           func() time.Time
	refTTL        time.Duration
	sweepInterval time.Duration
	minTimeout    time.Duration
	pendingCap    int
}

func newSecretStore() *secretStore {
	return &secretStore{
		waiters:       map[string][]chan secretResolution{},
		refTTL:        secretRefDefaultTTL,
		sweepInterval: secretSweepInterval,
		minTimeout:    secretMinTimeout,
		pendingCap:    secretMaxPendingPerThread,
	}
}

func (st *secretStore) nowUTC() time.Time {
	st.mu.Lock()
	fn := st.now
	st.mu.Unlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (st *secretStore) nowRFC3339() string {
	return st.nowUTC().Format(time.RFC3339)
}

func (st *secretStore) getRefTTL() time.Duration {
	st.mu.Lock()
	d := st.refTTL
	st.mu.Unlock()
	if d <= 0 {
		return secretRefDefaultTTL
	}
	return d
}

func (st *secretStore) getSweepInterval() time.Duration {
	st.mu.Lock()
	d := st.sweepInterval
	st.mu.Unlock()
	if d <= 0 {
		return secretSweepInterval
	}
	return d
}

func (st *secretStore) getMinTimeout() time.Duration {
	st.mu.Lock()
	d := st.minTimeout
	st.mu.Unlock()
	if d <= 0 {
		return secretMinTimeout
	}
	return d
}

func (st *secretStore) getPendingCap() int {
	st.mu.Lock()
	n := st.pendingCap
	st.mu.Unlock()
	if n <= 0 {
		return secretMaxPendingPerThread
	}
	return n
}

func (st *secretStore) attach(reqID string) chan secretResolution {
	ch := make(chan secretResolution, 1)
	st.mu.Lock()
	st.waiters[reqID] = append(st.waiters[reqID], ch)
	st.mu.Unlock()
	return ch
}

func (st *secretStore) detach(reqID string, target chan secretResolution) {
	st.mu.Lock()
	defer st.mu.Unlock()
	list := st.waiters[reqID]
	for i, ch := range list {
		if ch == target {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(st.waiters, reqID)
	} else {
		st.waiters[reqID] = list
	}
}

func (st *secretStore) signal(reqID string, res secretResolution) {
	st.mu.Lock()
	list := st.waiters[reqID]
	delete(st.waiters, reqID)
	st.mu.Unlock()
	for _, ch := range list {
		select {
		case ch <- res:
		default:
		}
	}
}

// requestSecretInput is the validated input to Server.requestSecret.
type requestSecretInput struct {
	Label           string
	Reason          string
	Placeholder     string
	Reuse           string
	TimeoutMs       int64
	ClientRequestID string
}

// resolutionFromRecord maps an already-terminal SecretRequest row into the
// tool's return structure (used for clientRequestId retries and CAS races).
func (s *Server) resolutionFromRecord(rec storepkg.SecretRequest) secretResolution {
	reuseScope := rec.ReuseScope
	if reuseScope == "" {
		reuseScope = storepkg.SecretReuseOnce
	}
	res := secretResolution{
		Status:     rec.Status,
		RequestID:  rec.ID,
		Label:      rec.Label,
		ReuseScope: reuseScope,
	}
	if rec.CancelReason != nil {
		res.Reason = *rec.CancelReason
	}
	if rec.Status == storepkg.SecretRequestSubmitted && rec.SecretRefID != nil {
		res.SecretRef = *rec.SecretRefID
		if ref, ok := s.store.GetSecretRef(*rec.SecretRefID); ok {
			res.ExpiresAt = ref.ExpiresAt
		}
	}
	return res
}

// requestSecret creates (or attaches to via clientRequestId) a pending secret
// request and blocks until the operator submits, cancels, timeoutMs elapses,
// or ctx is cancelled. Never returns or logs the secret value.
func (s *Server) requestSecret(ctx context.Context, threadID, sessionID string, in requestSecretInput) (secretResolution, error) {
	label := strings.TrimSpace(in.Label)
	reason := strings.TrimSpace(in.Reason)
	if label == "" {
		return secretResolution{}, errInvalid("label is required")
	}
	if reason == "" {
		return secretResolution{}, errInvalid("reason is required")
	}
	reuseScope := strings.ToLower(strings.TrimSpace(in.Reuse))
	if reuseScope == "" {
		reuseScope = storepkg.SecretReuseOnce
	}
	switch reuseScope {
	case storepkg.SecretReuseOnce:
	case storepkg.SecretReuseTurn:
		if strings.TrimSpace(sessionID) == "" {
			return secretResolution{}, errInvalid(`reuse="turn" requires an active session`)
		}
	default:
		return secretResolution{}, errInvalid(`reuse must be "once" or "turn"`)
	}

	th, ok := s.store.GetThread(threadID)
	if !ok {
		return secretResolution{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return secretResolution{}, errConflict("thread " + threadID + " is archived")
	}

	timeout := secretDefaultTimeout
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
		minT := s.secrets.getMinTimeout()
		if timeout < minT || timeout > secretMaxTimeout {
			return secretResolution{}, errInvalid(fmt.Sprintf("timeoutMs must be between %dms and %dms", minT.Milliseconds(), secretMaxTimeout.Milliseconds()))
		}
	} else if in.TimeoutMs < 0 {
		return secretResolution{}, errInvalid("timeoutMs must be positive")
	}

	nowT := s.secrets.nowUTC()
	ts := nowT.Format(time.RFC3339)
	reqExp := nowT.Add(timeout).Format(time.RFC3339)
	clientReqID := strings.TrimSpace(in.ClientRequestID)

	var (
		rec      storepkg.SecretRequest
		existing bool
		ch       chan secretResolution
	)

	s.secrets.createMu.Lock()
	if clientReqID != "" {
		if found, ok := s.store.GetSecretRequestByClientID(threadID, clientReqID); ok {
			rec = found
			existing = true
		}
	}
	if !existing {
		pending, err := s.store.CountPendingSecretRequests(threadID)
		if err != nil {
			s.secrets.createMu.Unlock()
			return secretResolution{}, err
		}
		if capN := s.secrets.getPendingCap(); pending >= capN {
			s.secrets.createMu.Unlock()
			return secretResolution{}, errConflict(fmt.Sprintf("thread %s already has %d pending secret requests (max %d)", threadID, pending, capN))
		}
		var sesPtr, cidPtr *string
		if sessionID != "" {
			sesPtr = &sessionID
		}
		if clientReqID != "" {
			cidPtr = &clientReqID
		}
		created, wasExisting, err := s.store.CreateSecretRequest(storepkg.SecretRequest{
			ThreadID:        threadID,
			SessionID:       sesPtr,
			ClientRequestID: cidPtr,
			Label:           label,
			Reason:          reason,
			Placeholder:     strings.TrimSpace(in.Placeholder),
			ReuseScope:      reuseScope,
			Status:          storepkg.SecretRequestPending,
			ExpiresAt:       reqExp,
			CreatedAt:       ts,
		})
		if err != nil {
			s.secrets.createMu.Unlock()
			return secretResolution{}, err
		}
		rec = created
		existing = wasExisting
	}
	if rec.Status == storepkg.SecretRequestPending {
		ch = s.secrets.attach(rec.ID)
	}
	s.secrets.createMu.Unlock()

	if existing {
		// Re-check DB after attaching channel so we cannot miss a concurrent
		// submit/cancel that fired between lookup and attach.
		if latest, ok := s.store.GetSecretRequest(threadID, rec.ID); ok {
			rec = latest
		}
		if rec.Status != storepkg.SecretRequestPending {
			if ch != nil {
				s.secrets.detach(rec.ID, ch)
			}
			return s.resolutionFromRecord(rec), nil
		}
		// Compute remaining wait duration for the existing pending request.
		if parsedExp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil {
			if rem := parsedExp.Sub(s.secrets.nowUTC()); rem > 0 && rem < timeout {
				timeout = rem
			} else if rem <= 0 {
				timeout = time.Millisecond
			}
		}
	} else {
		payload := map[string]any{
			"request_id":  rec.ID,
			"label":       rec.Label,
			"reason":      rec.Reason,
			"placeholder": rec.Placeholder,
			"reuse_scope": rec.ReuseScope,
			"expires_at":  rec.ExpiresAt,
		}
		var sesPtr *string
		if sessionID != "" {
			sesPtr = &sessionID
		}
		s.emitThreadEvent(threadID, sesPtr, "secret.requested", payload)
		s.event("secret.requested", eventRefs{threadID: threadID, sessionID: sessionID}, payload)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res, nil
	case <-timer.C:
		s.secrets.detach(rec.ID, ch)
		resolved, err := s.store.ResolveSecretRequest(threadID, rec.ID, storepkg.SecretRequestTimedOut, "timed out waiting for operator", s.secrets.nowRFC3339())
		if err != nil {
			// Lost the CAS race to a concurrent submit or cancel: return the winner.
			if latest, ok := s.store.GetSecretRequest(threadID, rec.ID); ok {
				return s.resolutionFromRecord(latest), nil
			}
			return secretResolution{}, err
		}
		res := secretResolution{
			Status:    storepkg.SecretRequestTimedOut,
			RequestID: resolved.ID,
			Label:     resolved.Label,
		}
		s.emitSecretResolved(threadID, resolved.SessionID, resolved, "")
		s.secrets.signal(resolved.ID, res)
		return res, nil
	case <-ctx.Done():
		s.secrets.detach(rec.ID, ch)
		resolved, err := s.store.ResolveSecretRequest(threadID, rec.ID, storepkg.SecretRequestCancelled, "session stopped", s.secrets.nowRFC3339())
		if err != nil {
			if latest, ok := s.store.GetSecretRequest(threadID, rec.ID); ok {
				return s.resolutionFromRecord(latest), nil
			}
			return secretResolution{}, err
		}
		res := secretResolution{
			Status:    storepkg.SecretRequestCancelled,
			RequestID: resolved.ID,
			Label:     resolved.Label,
			Reason:    "session stopped",
		}
		s.emitSecretResolved(threadID, resolved.SessionID, resolved, "")
		s.secrets.signal(resolved.ID, res)
		return res, nil
	}
}

// submitSecretRequest stores value in the OS keychain FIRST (failing loudly
// with 503 if unavailable — strict D15/Task 4.4 posture), atomically commits
// the one-time secretRef metadata row in SQLite, and unblocks any waiting
// request_secret call. Never logs or persists value in SQLite or events.
func (s *Server) submitSecretRequest(threadID, reqID, value string) (storepkg.SecretRequest, storepkg.SecretRef, error) {
	if _, ok := s.store.GetThread(threadID); !ok {
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, errNotFound("thread " + threadID)
	}
	if len(value) == 0 {
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, errInvalid("value is required")
	}
	if len(value) > secretMaxValueBytes {
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, errInvalid(fmt.Sprintf("secret value exceeds maximum size of %d bytes", secretMaxValueBytes))
	}

	rec, ok := s.store.GetSecretRequest(threadID, reqID)
	if !ok {
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, errNotFound("secret request " + reqID)
	}
	if rec.Status != storepkg.SecretRequestPending {
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, errConflict("secret request " + reqID + " is already " + rec.Status)
	}

	refID, err := s.store.NextSecretRefID()
	if err != nil {
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, err
	}
	account := secretKeychainPrefix + refID

	// Strict D15: write to OS keychain first. If unavailable, fail loudly
	// (503) without touching SQLite or disk, redacting any leaked value bytes.
	if err := s.keychain.Set(account, value); err != nil {
		safeMsg := scrubSecret(err.Error(), value)
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, errUnavailable("keychain unavailable: " + safeMsg)
	}

	nowT := s.secrets.nowUTC()
	ts := nowT.Format(time.RFC3339)
	refExp := nowT.Add(s.secrets.getRefTTL()).Format(time.RFC3339)

	updatedReq, ref, err := s.store.SubmitSecretRequest(threadID, reqID, refID, account, refExp, ts)
	if err != nil {
		// Roll back keychain entry immediately so no orphan secret lingers.
		_ = s.keychain.Delete(account)
		return storepkg.SecretRequest{}, storepkg.SecretRef{}, err
	}

	s.emitSecretResolved(threadID, updatedReq.SessionID, updatedReq, ref.ExpiresAt)
	s.secrets.signal(updatedReq.ID, secretResolution{
		Status:     storepkg.SecretRequestSubmitted,
		RequestID:  updatedReq.ID,
		SecretRef:  ref.ID,
		ExpiresAt:  ref.ExpiresAt,
		Label:      updatedReq.Label,
		ReuseScope: ref.ReuseScope,
	})
	return updatedReq, ref, nil
}

// cancelSecretRequest transitions a pending secret request to cancelled and
// unblocks any waiting request_secret call.
func (s *Server) cancelSecretRequest(threadID, reqID, reason string) (storepkg.SecretRequest, error) {
	if _, ok := s.store.GetThread(threadID); !ok {
		return storepkg.SecretRequest{}, errNotFound("thread " + threadID)
	}
	resolved, err := s.store.ResolveSecretRequest(threadID, reqID, storepkg.SecretRequestCancelled, reason, s.secrets.nowRFC3339())
	if err != nil {
		return storepkg.SecretRequest{}, err
	}
	s.emitSecretResolved(threadID, resolved.SessionID, resolved, "")
	var r string
	if resolved.CancelReason != nil {
		r = *resolved.CancelReason
	}
	s.secrets.signal(resolved.ID, secretResolution{
		Status:    storepkg.SecretRequestCancelled,
		RequestID: resolved.ID,
		Label:     resolved.Label,
		Reason:    r,
	})
	return resolved, nil
}

// ConsumeSecretRef is the internal one-time consumption contract (P14 §1.1,
// consumed by P13 webhook signing and future secret-accepting tools).
//
// Atomically transitions secret_refs from available -> consumed via SQLite CAS,
// reads the staged value from the OS keychain, and IMMEDIATELY deletes the
// keychain slot. Thread-scoped and strictly single-use.
func (s *Server) ConsumeSecretRef(ctx context.Context, threadID, secretRef, consumerLabel string) (string, error) {
	_ = ctx
	threadID = strings.TrimSpace(threadID)
	secretRef = strings.TrimSpace(secretRef)
	consumerLabel = strings.TrimSpace(consumerLabel)
	if threadID == "" {
		return "", errInvalid("threadID is required")
	}
	if secretRef == "" {
		return "", errInvalid("secretRef is required")
	}
	if consumerLabel == "" {
		consumerLabel = "consumer"
	}

	ref, err := s.store.ConsumeSecretRef(threadID, secretRef, consumerLabel, s.secrets.nowRFC3339())
	if err != nil {
		// If ConsumeSecretRef detected a lazy expiry, clean up its keychain slot.
		if ref.KeychainAccount != "" && ref.State == storepkg.SecretRefExpired {
			_ = s.keychain.Delete(ref.KeychainAccount)
		}
		return "", err
	}

	val, kerr := s.keychain.Get(ref.KeychainAccount)
	// Always delete the staged keychain slot immediately (even on read fault)
	// so a one-time slot can never linger or be reused.
	_ = s.keychain.Delete(ref.KeychainAccount)
	if kerr != nil {
		return "", errUnavailable("keychain read for secretRef " + ref.ID + ": " + kerr.Error())
	}

	payload := map[string]any{
		"secret_ref_id": ref.ID,
		"consumed_by":   consumerLabel,
	}
	s.emitThreadEvent(threadID, nil, "secret.ref_consumed", payload)
	s.event("secret.ref_consumed", eventRefs{threadID: threadID}, payload)
	return val, nil
}

// useSecretRefForTurn resolves a secretRef for a guarded tool call inside
// (threadID, sessionID) (D56). Single-use refs are burned and deleted from the
// keychain immediately; turn-scoped refs remain available for the originating
// session until turn end, TTL expiry, or revocation.
func (s *Server) useSecretRefForTurn(ctx context.Context, threadID, sessionID, secretRef, consumerLabel string) (string, bool, error) {
	_ = ctx
	threadID = strings.TrimSpace(threadID)
	sessionID = strings.TrimSpace(sessionID)
	secretRef = strings.TrimSpace(secretRef)
	consumerLabel = strings.TrimSpace(consumerLabel)
	if threadID == "" {
		return "", false, errInvalid("threadID is required")
	}
	if secretRef == "" {
		return "", false, errInvalid("secretRef is required")
	}
	if consumerLabel == "" {
		consumerLabel = "host_exec"
	}

	ref, burned, err := s.store.UseSecretRefForTurn(threadID, sessionID, secretRef, consumerLabel, s.secrets.nowRFC3339())
	if err != nil {
		if ref.KeychainAccount != "" && ref.State == storepkg.SecretRefExpired {
			_ = s.keychain.Delete(ref.KeychainAccount)
		}
		return "", false, err
	}

	val, kerr := s.keychain.Get(ref.KeychainAccount)
	if burned {
		_ = s.keychain.Delete(ref.KeychainAccount)
	}
	if kerr != nil {
		return "", burned, errUnavailable("keychain read for secretRef " + ref.ID + ": " + kerr.Error())
	}

	if burned {
		payload := map[string]any{
			"secret_ref_id": ref.ID,
			"consumed_by":   consumerLabel,
		}
		s.emitThreadEvent(threadID, nil, "secret.ref_consumed", payload)
		s.event("secret.ref_consumed", eventRefs{threadID: threadID, sessionID: sessionID}, payload)
	} else {
		payload := map[string]any{
			"secret_ref_id": ref.ID,
			"used_by":       consumerLabel,
			"use_count":     ref.UseCount,
			"reuse_scope":   ref.ReuseScope,
		}
		s.emitThreadEvent(threadID, nil, "secret.ref_used", payload)
		s.event("secret.ref_used", eventRefs{threadID: threadID, sessionID: sessionID}, payload)
	}
	return val, burned, nil
}

// revokeSessionSecrets revokes all turn-scoped secretRefs leased to sessionID
// when its turn ends, deleting every staged keychain entry (D56).
func (s *Server) revokeSessionSecrets(sessionID, reason string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	revoked, err := s.store.RevokeSessionSecretRefs(sessionID, s.secrets.nowRFC3339())
	if err != nil {
		s.logf("secrets.revoke_session %s: %v", sessionID, err)
		return
	}
	if reason == "" {
		reason = "turn ended"
	}
	for _, ref := range revoked {
		_ = s.keychain.Delete(ref.KeychainAccount)
		payload := map[string]any{
			"secret_ref_id": ref.ID,
			"reason":        reason,
			"reuse_scope":   ref.ReuseScope,
		}
		s.emitThreadEvent(ref.ThreadID, nil, "secret.ref_revoked", payload)
		s.event("secret.ref_revoked", eventRefs{threadID: ref.ThreadID, sessionID: sessionID}, payload)
	}
}

// revokeSecretRef revokes an unconsumed secretRef and deletes its keychain slot.
func (s *Server) revokeSecretRef(threadID, refID, reason string) (storepkg.SecretRef, error) {
	if _, ok := s.store.GetThread(threadID); !ok {
		return storepkg.SecretRef{}, errNotFound("thread " + threadID)
	}
	ref, err := s.store.RevokeSecretRef(threadID, refID, s.secrets.nowRFC3339())
	if err != nil {
		return storepkg.SecretRef{}, err
	}
	_ = s.keychain.Delete(ref.KeychainAccount)
	if reason == "" {
		reason = "operator revoked"
	}
	payload := map[string]any{
		"secret_ref_id": ref.ID,
		"reason":        reason,
	}
	s.emitThreadEvent(threadID, nil, "secret.ref_revoked", payload)
	s.event("secret.ref_revoked", eventRefs{threadID: threadID}, payload)
	return ref, nil
}

// revokeThreadSecrets cancels any pending secret requests and revokes all
// available secretRefs on threadID (called when a thread is archived or
// deleted, per P14 §2.2), deleting every staged keychain entry.
func (s *Server) revokeThreadSecrets(threadID, reason string) {
	ts := s.secrets.nowRFC3339()
	for _, rec := range s.store.ListSecretRequests(threadID) {
		if rec.Status != storepkg.SecretRequestPending {
			continue
		}
		resolved, err := s.store.ResolveSecretRequest(threadID, rec.ID, storepkg.SecretRequestCancelled, reason, ts)
		if err != nil {
			continue
		}
		s.emitSecretResolved(threadID, resolved.SessionID, resolved, "")
		s.secrets.signal(resolved.ID, secretResolution{
			Status:    storepkg.SecretRequestCancelled,
			RequestID: resolved.ID,
			Label:     resolved.Label,
			Reason:    reason,
		})
	}
	revoked, err := s.store.RevokeAllThreadSecretRefs(threadID, ts)
	if err != nil {
		s.logf("secrets.revoke_thread %s: %v", threadID, err)
		return
	}
	for _, ref := range revoked {
		_ = s.keychain.Delete(ref.KeychainAccount)
		payload := map[string]any{
			"secret_ref_id": ref.ID,
			"reason":        reason,
		}
		s.emitThreadEvent(threadID, nil, "secret.ref_revoked", payload)
		s.event("secret.ref_revoked", eventRefs{threadID: threadID}, payload)
	}
}

// --- Startup recovery & background sweeper (P14 §4) -------------------------

func (s *Server) settleSecretRequestsOnRecovery() {
	ts := s.secrets.nowRFC3339()
	for _, rec := range s.store.ListPendingSecretRequests() {
		if _, err := s.store.ResolveSecretRequest(rec.ThreadID, rec.ID, storepkg.SecretRequestExpired, "server restarted", ts); err != nil {
			s.logf("persist.recovery.secret_request_settle_failed %s: %v", rec.ID, err)
			continue
		}
		var sesID string
		if rec.SessionID != nil {
			sesID = *rec.SessionID
		}
		s.event("persist.recovery.secret_request_expired",
			eventRefs{threadID: rec.ThreadID, sessionID: sesID},
			map[string]any{"request_id": rec.ID, "label": rec.Label})
	}
}

func (s *Server) revokeTurnSecretRefsOnRecovery() {
	revoked, err := s.store.RevokeAllTurnSecretRefs(s.secrets.nowRFC3339())
	if err != nil {
		s.logf("persist.recovery.turn_secret_refs_failed: %v", err)
		return
	}
	for _, ref := range revoked {
		_ = s.keychain.Delete(ref.KeychainAccount)
		var sesID string
		if ref.SessionID != nil {
			sesID = *ref.SessionID
		}
		payload := map[string]any{
			"secret_ref_id": ref.ID,
			"reason":        "server restarted",
			"reuse_scope":   ref.ReuseScope,
		}
		s.emitThreadEvent(ref.ThreadID, nil, "secret.ref_revoked", payload)
		s.event("persist.recovery.secret_ref_revoked",
			eventRefs{threadID: ref.ThreadID, sessionID: sesID},
			payload)
	}
}

func (s *Server) sweepExpiredSecretRefs() {
	// Guard against a closed DB: Close cancels bgCtx and drains this
	// goroutine before store.Close(), but a tick that already fired may be
	// mid-flight — never touch a closed store.
	if s.isShuttingDown() {
		return
	}
	expired, err := s.store.ExpireStaleSecretRefs(s.secrets.nowRFC3339())
	if err != nil {
		if s.isShuttingDown() {
			return // closed DB during shutdown, not a persist fault
		}
		s.logf("secrets.sweep_failed: %v", err)
		return
	}
	for _, ref := range expired {
		_ = s.keychain.Delete(ref.KeychainAccount)
		payload := map[string]any{
			"secret_ref_id": ref.ID,
			"reason":        "expired",
		}
		s.emitThreadEvent(ref.ThreadID, nil, "secret.ref_revoked", payload)
		s.event("secret.ref_expired", eventRefs{threadID: ref.ThreadID}, map[string]any{"secret_ref_id": ref.ID})
	}
}

func (s *Server) startSecretRefSweeper() {
	ctx := s.bgContext()
	interval := s.secrets.getSweepInterval()
	s.secretRefSweeperWG.Add(1)
	go func() {
		defer s.secretRefSweeperWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sweepExpiredSecretRefs()
			}
		}
	}()
}

// drainSecretRefSweeper waits for the sweeper goroutine to return. Called
// from closeLocked BEFORE store.Close() so a mid-sweep store query can never
// land on a closed database.
func (s *Server) drainSecretRefSweeper() {
	done := make(chan struct{})
	go func() {
		s.secretRefSweeperWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(serverShutdownTimeout):
		s.logf("shutdown.secrets_sweeper_not_settled: sweeper did not finish within %s", serverShutdownTimeout)
	}
}

func (s *Server) emitSecretResolved(threadID string, sessionID *string, rec storepkg.SecretRequest, refExpiresAt string) {
	payload := map[string]any{
		"request_id": rec.ID,
		"status":     rec.Status,
	}
	if rec.SecretRefID != nil {
		payload["secret_ref_id"] = *rec.SecretRefID
	}
	if refExpiresAt != "" {
		payload["expires_at"] = refExpiresAt
	}
	if rec.CancelReason != nil {
		payload["reason"] = *rec.CancelReason
	}
	var sid string
	if sessionID != nil {
		sid = *sessionID
	}
	s.emitThreadEvent(threadID, sessionID, "secret.resolved", payload)
	s.event("secret.resolved", eventRefs{threadID: threadID, sessionID: sid}, payload)
}

// --- Operator REST handlers (P14 §1.2, behind /api/* auth) ------------------

// secretRequestView is the sanitized REST representation of a secret request.
// Per §1.2, secret values are NEVER included and secret_ref_id is omitted once
// its one-time ref has been consumed, expired, or revoked.
type secretRequestView struct {
	ID           string  `json:"id"`
	ThreadID     string  `json:"thread_id"`
	Label        string  `json:"label"`
	Reason       string  `json:"reason"`
	Placeholder  string  `json:"placeholder"`
	ReuseScope   string  `json:"reuse_scope"`
	Status       string  `json:"status"`
	SecretRefID  *string `json:"secret_ref_id,omitempty"`
	CancelReason *string `json:"cancel_reason,omitempty"`
	ExpiresAt    string  `json:"expires_at"`
	CreatedAt    string  `json:"created_at"`
	ResolvedAt   *string `json:"resolved_at,omitempty"`
}

func toSecretRequestView(rec storepkg.SecretRequest, refAvailable bool) secretRequestView {
	v := secretRequestView{
		ID:           rec.ID,
		ThreadID:     rec.ThreadID,
		Label:        rec.Label,
		Reason:       rec.Reason,
		Placeholder:  rec.Placeholder,
		ReuseScope:   rec.ReuseScope,
		Status:       rec.Status,
		CancelReason: rec.CancelReason,
		ExpiresAt:    rec.ExpiresAt,
		CreatedAt:    rec.CreatedAt,
		ResolvedAt:   rec.ResolvedAt,
	}
	if refAvailable && rec.SecretRefID != nil {
		id := *rec.SecretRefID
		v.SecretRefID = &id
	}
	return v
}

func (s *Server) handleListSecretRequests(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	refs := s.store.ListThreadSecretRefs(threadID)
	avail := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref.State == storepkg.SecretRefAvailable {
			avail[ref.ID] = true
		}
	}
	recs := s.store.ListSecretRequests(threadID)
	out := make([]secretRequestView, 0, len(recs))
	for _, rec := range recs {
		isAvail := rec.SecretRefID != nil && avail[*rec.SecretRefID]
		out = append(out, toSecretRequestView(rec, isAvail))
	}
	writeJSON(w, http.StatusOK, map[string]any{"secret_requests": out})
}

func (s *Server) handleSubmitSecretRequest(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	reqID := r.PathValue("reqId")
	// Limit request body size so an oversized accidental paste is rejected
	// cleanly before decoding, and never echo raw body bytes in errors.
	body := http.MaxBytesReader(w, r.Body, secretMaxValueBytes*2+4096)
	var req struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			mapAPIError(w, errInvalid(fmt.Sprintf("secret value exceeds maximum size of %d bytes", secretMaxValueBytes)))
			return
		}
		mapAPIError(w, errInvalid("invalid JSON body"))
		return
	}
	updated, ref, err := s.submitSecretRequest(threadID, reqID, req.Value)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"request":    toSecretRequestView(updated, true),
		"secret_ref": ref,
	})
}

func (s *Server) handleCancelSecretRequest(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	reqID := r.PathValue("reqId")
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	resolved, err := s.cancelSecretRequest(threadID, reqID, req.Reason)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"request": toSecretRequestView(resolved, false),
	})
}

func (s *Server) handleRevokeSecretRef(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	refID := r.PathValue("refId")
	ref, err := s.revokeSecretRef(threadID, refID, "operator revoked")
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"secret_ref": ref,
	})
}
