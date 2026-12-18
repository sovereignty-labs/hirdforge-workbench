// P14 (D43) persistence: secret_requests and secret_refs (schema v9).
//
// Strict D15 / Task 4.4 invariant: neither table has a secret-value column;
// zero secret bytes ever enter state.sqlite. secret_refs stores only a
// keychain_account pointer ("secretref/" || id) plus one-time CAS state.
package store

import (
	"database/sql"
	"errors"
	"strings"
)

// SecretRequest statuses (P14 §2.1). Terminal states never transition again.
const (
	SecretRequestPending   = "pending"
	SecretRequestSubmitted = "submitted"
	SecretRequestCancelled = "cancelled"
	SecretRequestTimedOut  = "timed_out"
	SecretRequestExpired   = "expired"
)

// SecretRef states (P14 §2.2). For reuse_scope="once", available -> terminal
// happens at most once via SQLite CAS. For reuse_scope="turn" (D56), a ref may
// be used multiple times by the originating (thread_id, session_id) until the
// turn ends, expires, or is revoked.
const (
	SecretRefAvailable = "available"
	SecretRefConsumed  = "consumed"
	SecretRefExpired   = "expired"
	SecretRefRevoked   = "revoked"
)

// SecretReuse scopes (D56).
const (
	SecretReuseOnce = "once"
	SecretReuseTurn = "turn"
)

// SecretRequest is one durable request_secret prompt card (metadata only).
type SecretRequest struct {
	ID              string  `json:"id"`
	ThreadID        string  `json:"thread_id"`
	SessionID       *string `json:"session_id,omitempty"`
	ClientRequestID *string `json:"client_request_id,omitempty"`
	Label           string  `json:"label"`
	Reason          string  `json:"reason"`
	Placeholder     string  `json:"placeholder"`
	ReuseScope      string  `json:"reuse_scope"`
	Status          string  `json:"status"`
	SecretRefID     *string `json:"secret_ref_id,omitempty"`
	CancelReason    *string `json:"cancel_reason,omitempty"`
	ExpiresAt       string  `json:"expires_at"`
	CreatedAt       string  `json:"created_at"`
	ResolvedAt      *string `json:"resolved_at,omitempty"`
}

// SecretRef is one durable one-time secret handoff pointer (metadata only).
// KeychainAccount is an internal OS-keychain lookup key, never serialized on
// the wire.
type SecretRef struct {
	ID              string  `json:"id"`
	RequestID       string  `json:"request_id"`
	ThreadID        string  `json:"thread_id"`
	Label           string  `json:"label"`
	KeychainAccount string  `json:"-"`
	ReuseScope      string  `json:"reuse_scope"`
	SessionID       *string `json:"session_id,omitempty"`
	State           string  `json:"state"`
	UseCount        int     `json:"use_count"`
	ConsumedBy      *string `json:"consumed_by,omitempty"`
	ExpiresAt       string  `json:"expires_at"`
	CreatedAt       string  `json:"created_at"`
	ConsumedAt      *string `json:"consumed_at,omitempty"`
}

const secretRequestCols = `id, thread_id, session_id, client_request_id, label, reason, placeholder, reuse_scope, status, secret_ref_id, cancel_reason, expires_at, created_at, resolved_at`

func scanSecretRequest(sc interface{ Scan(...any) error }) (SecretRequest, error) {
	var r SecretRequest
	var sessionID, clientReqID, secretRefID, cancelReason, resolvedAt sql.NullString
	if err := sc.Scan(
		&r.ID, &r.ThreadID, &sessionID, &clientReqID,
		&r.Label, &r.Reason, &r.Placeholder, &r.ReuseScope, &r.Status,
		&secretRefID, &cancelReason, &r.ExpiresAt, &r.CreatedAt, &resolvedAt,
	); err != nil {
		return SecretRequest{}, err
	}
	if r.ReuseScope == "" {
		r.ReuseScope = SecretReuseOnce
	}
	if sessionID.Valid {
		v := sessionID.String
		r.SessionID = &v
	}
	if clientReqID.Valid {
		v := clientReqID.String
		r.ClientRequestID = &v
	}
	if secretRefID.Valid {
		v := secretRefID.String
		r.SecretRefID = &v
	}
	if cancelReason.Valid {
		v := cancelReason.String
		r.CancelReason = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.String
		r.ResolvedAt = &v
	}
	return r, nil
}

const secretRefCols = `id, request_id, thread_id, label, keychain_account, reuse_scope, session_id, state, use_count, consumed_by, expires_at, created_at, consumed_at`

func scanSecretRef(sc interface{ Scan(...any) error }) (SecretRef, error) {
	var r SecretRef
	var sessionID, consumedBy, consumedAt sql.NullString
	if err := sc.Scan(
		&r.ID, &r.RequestID, &r.ThreadID, &r.Label, &r.KeychainAccount,
		&r.ReuseScope, &sessionID, &r.State, &r.UseCount, &consumedBy,
		&r.ExpiresAt, &r.CreatedAt, &consumedAt,
	); err != nil {
		return SecretRef{}, err
	}
	if r.ReuseScope == "" {
		r.ReuseScope = SecretReuseOnce
	}
	if sessionID.Valid {
		v := sessionID.String
		r.SessionID = &v
	}
	if consumedBy.Valid {
		v := consumedBy.String
		r.ConsumedBy = &v
	}
	if consumedAt.Valid {
		v := consumedAt.String
		r.ConsumedAt = &v
	}
	return r, nil
}

// NextSecretRefID mints a unique sref_<seq>_<hex8> identifier so the server
// can stage the secret into the OS keychain *before* committing the SQLite
// metadata row (D15: zero SQLite rows created if keychain Set fails).
func (d *DB) NextSecretRefID() (string, error) {
	return d.nextID("sref")
}

// CreateSecretRequest inserts a pending secret request or returns the
// existing row when (thread_id, client_request_id) matches (idempotency).
func (d *DB) CreateSecretRequest(req SecretRequest) (SecretRequest, bool, error) {
	if req.ClientRequestID != nil {
		trimmed := strings.TrimSpace(*req.ClientRequestID)
		if trimmed == "" {
			req.ClientRequestID = nil
		} else {
			req.ClientRequestID = &trimmed
			existing, err := scanSecretRequest(d.db.QueryRow(
				`SELECT `+secretRequestCols+` FROM secret_requests WHERE thread_id=? AND client_request_id=?`,
				req.ThreadID, trimmed,
			))
			if err == nil {
				return existing, true, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return SecretRequest{}, false, Fault{Op: "lookup secret request by client_request_id", Err: err}
			}
		}
	}

	id, err := d.nextID("sr")
	if err != nil {
		return SecretRequest{}, false, err
	}
	req.ID = id
	if req.ReuseScope == "" {
		req.ReuseScope = SecretReuseOnce
	}
	if req.Status == "" {
		req.Status = SecretRequestPending
	}
	if req.CreatedAt == "" {
		req.CreatedAt = now()
	}

	_, err = d.db.Exec(
		`INSERT INTO secret_requests (`+secretRequestCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		req.ID, req.ThreadID, nullStr(req.SessionID), nullStr(req.ClientRequestID),
		req.Label, req.Reason, req.Placeholder, req.ReuseScope, req.Status,
		nullStr(req.SecretRefID), nullStr(req.CancelReason),
		req.ExpiresAt, req.CreatedAt, nullStr(req.ResolvedAt),
	)
	if err != nil {
		if isUniqueViolation(err) && req.ClientRequestID != nil {
			existing, rerr := scanSecretRequest(d.db.QueryRow(
				`SELECT `+secretRequestCols+` FROM secret_requests WHERE thread_id=? AND client_request_id=?`,
				req.ThreadID, *req.ClientRequestID,
			))
			if rerr == nil {
				return existing, true, nil
			}
		}
		return SecretRequest{}, false, Fault{Op: "create secret request", Err: err}
	}
	return req, false, nil
}

// GetSecretRequestByClientID returns an existing secret request matching
// (thread_id, client_request_id), if any.
func (d *DB) GetSecretRequestByClientID(threadID, clientRequestID string) (SecretRequest, bool) {
	trimmed := strings.TrimSpace(clientRequestID)
	if trimmed == "" {
		return SecretRequest{}, false
	}
	rec, err := scanSecretRequest(d.db.QueryRow(
		`SELECT `+secretRequestCols+` FROM secret_requests WHERE thread_id=? AND client_request_id=?`,
		threadID, trimmed,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRequest{}, false
	}
	if err != nil {
		panic(Fault{Op: "get secret request by client_request_id", Err: err})
	}
	return rec, true
}

// GetSecretRequest returns a thread-scoped secret request.
func (d *DB) GetSecretRequest(threadID, id string) (SecretRequest, bool) {
	rec, err := scanSecretRequest(d.db.QueryRow(
		`SELECT `+secretRequestCols+` FROM secret_requests WHERE id=? AND thread_id=?`,
		id, threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRequest{}, false
	}
	if err != nil {
		panic(Fault{Op: "get secret request " + id, Err: err})
	}
	return rec, true
}

// ListSecretRequests returns a thread's secret requests: pending first
// (oldest first), then resolved (newest first).
func (d *DB) ListSecretRequests(threadID string) []SecretRequest {
	rows, err := d.db.Query(
		`SELECT `+secretRequestCols+` FROM secret_requests WHERE thread_id=? ORDER BY created_at ASC, id ASC`,
		threadID,
	)
	if err != nil {
		panic(Fault{Op: "list secret requests " + threadID, Err: err})
	}
	defer rows.Close()
	var pending, resolved []SecretRequest
	for rows.Next() {
		r, err := scanSecretRequest(rows)
		if err != nil {
			panic(Fault{Op: "list secret requests " + threadID, Err: err})
		}
		if r.Status == SecretRequestPending {
			pending = append(pending, r)
		} else {
			resolved = append(resolved, r)
		}
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list secret requests " + threadID, Err: err})
	}
	for i, j := 0, len(resolved)-1; i < j; i, j = i+1, j-1 {
		resolved[i], resolved[j] = resolved[j], resolved[i]
	}
	out := append(pending, resolved...)
	if out == nil {
		return []SecretRequest{}
	}
	return out
}

// CountPendingSecretRequests returns the number of currently pending secret
// requests on threadID (used to enforce D43 §7.4's max-3 cap).
func (d *DB) CountPendingSecretRequests(threadID string) (int, error) {
	var n int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM secret_requests WHERE thread_id=? AND status=?`,
		threadID, SecretRequestPending,
	).Scan(&n); err != nil {
		return 0, Fault{Op: "count pending secret requests " + threadID, Err: err}
	}
	return n, nil
}

// ListPendingSecretRequests returns every pending secret request across all
// threads (used by startup recovery to settle crash-orphaned prompts).
func (d *DB) ListPendingSecretRequests() []SecretRequest {
	rows, err := d.db.Query(
		`SELECT `+secretRequestCols+` FROM secret_requests WHERE status=? ORDER BY created_at ASC, id ASC`,
		SecretRequestPending,
	)
	if err != nil {
		panic(Fault{Op: "list pending secret requests", Err: err})
	}
	defer rows.Close()
	out := []SecretRequest{}
	for rows.Next() {
		r, err := scanSecretRequest(rows)
		if err != nil {
			panic(Fault{Op: "list pending secret requests", Err: err})
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list pending secret requests", Err: err})
	}
	return out
}

// SubmitSecretRequest atomically transitions a pending secret_request to
// submitted and inserts its one-time secret_refs metadata row (state =
// 'available'). The caller MUST have already stored the secret value in the
// OS keychain under keychainAccount and MUST delete keychainAccount if this
// method returns an error.
func (d *DB) SubmitSecretRequest(threadID, reqID, refID, keychainAccount, refExpiresAt, ts string) (SecretRequest, SecretRef, error) {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return SecretRequest{}, SecretRef{}, Fault{Op: "submit secret request " + reqID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rec, err := scanSecretRequest(tx.QueryRow(
		`SELECT `+secretRequestCols+` FROM secret_requests WHERE id=? AND thread_id=?`,
		reqID, threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRequest{}, SecretRef{}, NotFound("secret request " + reqID)
	}
	if err != nil {
		return SecretRequest{}, SecretRef{}, Fault{Op: "submit secret request " + reqID, Err: err}
	}

	res, err := tx.Exec(
		`UPDATE secret_requests SET status=?, secret_ref_id=?, resolved_at=? WHERE id=? AND thread_id=? AND status=?`,
		SecretRequestSubmitted, refID, ts, reqID, threadID, SecretRequestPending,
	)
	if err != nil {
		return SecretRequest{}, SecretRef{}, Fault{Op: "submit secret request " + reqID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return SecretRequest{}, SecretRef{}, Conflict("secret request " + reqID + " is already " + rec.Status)
	}

	reuseScope := rec.ReuseScope
	if reuseScope == "" {
		reuseScope = SecretReuseOnce
	}
	ref := SecretRef{
		ID:              refID,
		RequestID:       reqID,
		ThreadID:        threadID,
		Label:           rec.Label,
		KeychainAccount: keychainAccount,
		ReuseScope:      reuseScope,
		SessionID:       rec.SessionID,
		State:           SecretRefAvailable,
		UseCount:        0,
		ExpiresAt:       refExpiresAt,
		CreatedAt:       ts,
	}
	if _, err := tx.Exec(
		`INSERT INTO secret_refs (`+secretRefCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		ref.ID, ref.RequestID, ref.ThreadID, ref.Label, ref.KeychainAccount,
		ref.ReuseScope, nullStr(ref.SessionID), ref.State, ref.UseCount, nil,
		ref.ExpiresAt, ref.CreatedAt, nil,
	); err != nil {
		return SecretRequest{}, SecretRef{}, Fault{Op: "insert secret ref " + refID, Err: err}
	}

	if err := tx.Commit(); err != nil {
		return SecretRequest{}, SecretRef{}, Fault{Op: "commit submit secret request " + reqID, Err: err}
	}

	rec.Status = SecretRequestSubmitted
	rec.SecretRefID = &refID
	rec.ResolvedAt = &ts
	return rec, ref, nil
}

// ResolveSecretRequest performs the CAS transition pending -> targetStatus
// (cancelled | timed_out | expired). Returns NotFound if absent or Conflict
// if already in a terminal state.
func (d *DB) ResolveSecretRequest(threadID, reqID, targetStatus, cancelReason, ts string) (SecretRequest, error) {
	switch targetStatus {
	case SecretRequestCancelled, SecretRequestTimedOut, SecretRequestExpired:
	default:
		return SecretRequest{}, Conflict("invalid secret request target status: " + targetStatus)
	}
	if ts == "" {
		ts = now()
	}

	tx, err := d.db.Begin()
	if err != nil {
		return SecretRequest{}, Fault{Op: "resolve secret request " + reqID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rec, err := scanSecretRequest(tx.QueryRow(
		`SELECT `+secretRequestCols+` FROM secret_requests WHERE id=? AND thread_id=?`,
		reqID, threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRequest{}, NotFound("secret request " + reqID)
	}
	if err != nil {
		return SecretRequest{}, Fault{Op: "resolve secret request " + reqID, Err: err}
	}

	var reasonPtr *string
	if strings.TrimSpace(cancelReason) != "" {
		r := strings.TrimSpace(cancelReason)
		reasonPtr = &r
	}
	res, err := tx.Exec(
		`UPDATE secret_requests SET status=?, cancel_reason=?, resolved_at=? WHERE id=? AND thread_id=? AND status=?`,
		targetStatus, nullStr(reasonPtr), ts, reqID, threadID, SecretRequestPending,
	)
	if err != nil {
		return SecretRequest{}, Fault{Op: "resolve secret request " + reqID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return SecretRequest{}, Conflict("secret request " + reqID + " is already " + rec.Status)
	}
	if err := tx.Commit(); err != nil {
		return SecretRequest{}, Fault{Op: "commit resolve secret request " + reqID, Err: err}
	}

	rec.Status = targetStatus
	rec.CancelReason = reasonPtr
	rec.ResolvedAt = &ts
	return rec, nil
}

// GetSecretRef returns a secret_refs row by id.
func (d *DB) GetSecretRef(refID string) (SecretRef, bool) {
	ref, err := scanSecretRef(d.db.QueryRow(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE id=?`,
		refID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRef{}, false
	}
	if err != nil {
		panic(Fault{Op: "get secret ref " + refID, Err: err})
	}
	return ref, true
}

// ListThreadSecretRefs returns all secret_refs rows for threadID.
func (d *DB) ListThreadSecretRefs(threadID string) []SecretRef {
	rows, err := d.db.Query(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE thread_id=? ORDER BY created_at DESC, id DESC`,
		threadID,
	)
	if err != nil {
		panic(Fault{Op: "list thread secret refs " + threadID, Err: err})
	}
	defer rows.Close()
	out := []SecretRef{}
	for rows.Next() {
		r, err := scanSecretRef(rows)
		if err != nil {
			panic(Fault{Op: "list thread secret refs " + threadID, Err: err})
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list thread secret refs " + threadID, Err: err})
	}
	return out
}

// ConsumeSecretRef atomically transitions a thread-scoped secretRef from
// available -> consumed via SQLite CAS (P14 §2.2). Guarantees at most one
// caller ever succeeds even under concurrent races.
//
// If the ref is available but already past expires_at, ConsumeSecretRef
// lazily marks it expired in SQLite and returns the row alongside a Conflict
// error so the caller can immediately delete its keychain slot.
func (d *DB) ConsumeSecretRef(threadID, refID, consumedBy, nowTS string) (SecretRef, error) {
	if nowTS == "" {
		nowTS = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return SecretRef{}, Fault{Op: "consume secret ref " + refID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE secret_refs SET state=?, consumed_by=?, consumed_at=?, use_count=use_count+1 WHERE id=? AND thread_id=? AND state=? AND expires_at > ?`,
		SecretRefConsumed, consumedBy, nowTS, refID, threadID, SecretRefAvailable, nowTS,
	)
	if err != nil {
		return SecretRef{}, Fault{Op: "consume secret ref " + refID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 1 {
		ref, err := scanSecretRef(tx.QueryRow(`SELECT `+secretRefCols+` FROM secret_refs WHERE id=?`, refID))
		if err != nil {
			return SecretRef{}, Fault{Op: "read consumed secret ref " + refID, Err: err}
		}
		if err := tx.Commit(); err != nil {
			return SecretRef{}, Fault{Op: "commit consume secret ref " + refID, Err: err}
		}
		return ref, nil
	}

	// CAS did not match: inspect why so the error is loud and exact.
	existing, err := scanSecretRef(tx.QueryRow(`SELECT `+secretRefCols+` FROM secret_refs WHERE id=?`, refID))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRef{}, NotFound("secretRef " + refID + " not found")
	}
	if err != nil {
		return SecretRef{}, Fault{Op: "inspect secret ref " + refID, Err: err}
	}
	if existing.ThreadID != threadID {
		return SecretRef{}, Conflict("secretRef " + refID + " does not belong to thread " + threadID)
	}
	if existing.State == SecretRefAvailable && existing.ExpiresAt <= nowTS {
		if _, err := tx.Exec(
			`UPDATE secret_refs SET state=?, consumed_at=? WHERE id=? AND state=?`,
			SecretRefExpired, nowTS, refID, SecretRefAvailable,
		); err != nil {
			return SecretRef{}, Fault{Op: "lazy expire secret ref " + refID, Err: err}
		}
		if err := tx.Commit(); err != nil {
			return SecretRef{}, Fault{Op: "commit lazy expire secret ref " + refID, Err: err}
		}
		existing.State = SecretRefExpired
		existing.ConsumedAt = &nowTS
		return existing, Conflict("secretRef " + refID + " expired")
	}
	switch existing.State {
	case SecretRefConsumed:
		return SecretRef{}, Conflict("secretRef " + refID + " already consumed")
	case SecretRefExpired:
		return SecretRef{}, Conflict("secretRef " + refID + " expired")
	case SecretRefRevoked:
		return SecretRef{}, Conflict("secretRef " + refID + " revoked")
	default:
		return SecretRef{}, Conflict("secretRef " + refID + " unavailable (" + existing.State + ")")
	}
}

// RevokeSecretRef atomically transitions a thread's available secretRef to
// revoked and returns the row (including KeychainAccount so the caller can
// delete it from the OS keychain).
func (d *DB) RevokeSecretRef(threadID, refID, ts string) (SecretRef, error) {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return SecretRef{}, Fault{Op: "revoke secret ref " + refID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanSecretRef(tx.QueryRow(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE id=? AND thread_id=?`,
		refID, threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRef{}, NotFound("secretRef " + refID)
	}
	if err != nil {
		return SecretRef{}, Fault{Op: "revoke secret ref " + refID, Err: err}
	}

	res, err := tx.Exec(
		`UPDATE secret_refs SET state=?, consumed_at=? WHERE id=? AND thread_id=? AND state=?`,
		SecretRefRevoked, ts, refID, threadID, SecretRefAvailable,
	)
	if err != nil {
		return SecretRef{}, Fault{Op: "revoke secret ref " + refID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return SecretRef{}, Conflict("secretRef " + refID + " is already " + existing.State)
	}
	if err := tx.Commit(); err != nil {
		return SecretRef{}, Fault{Op: "commit revoke secret ref " + refID, Err: err}
	}
	existing.State = SecretRefRevoked
	existing.ConsumedAt = &ts
	return existing, nil
}

// RevokeAllThreadSecretRefs transitions every available secretRef on threadID
// to revoked (called on thread archive/delete) and returns the revoked rows so
// the caller can delete their OS keychain entries.
func (d *DB) RevokeAllThreadSecretRefs(threadID, ts string) ([]SecretRef, error) {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "revoke thread secret refs " + threadID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE thread_id=? AND state=?`,
		threadID, SecretRefAvailable,
	)
	if err != nil {
		return nil, Fault{Op: "query thread secret refs " + threadID, Err: err}
	}
	var toRevoke []SecretRef
	for rows.Next() {
		r, err := scanSecretRef(rows)
		if err != nil {
			rows.Close()
			return nil, Fault{Op: "scan thread secret ref " + threadID, Err: err}
		}
		r.State = SecretRefRevoked
		r.ConsumedAt = &ts
		toRevoke = append(toRevoke, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, Fault{Op: "iterate thread secret refs " + threadID, Err: err}
	}
	rows.Close()

	if len(toRevoke) > 0 {
		if _, err := tx.Exec(
			`UPDATE secret_refs SET state=?, consumed_at=? WHERE thread_id=? AND state=?`,
			SecretRefRevoked, ts, threadID, SecretRefAvailable,
		); err != nil {
			return nil, Fault{Op: "update thread secret refs " + threadID, Err: err}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "commit revoke thread secret refs " + threadID, Err: err}
	}
	return toRevoke, nil
}

// ExpireStaleSecretRefs transitions all available secretRefs whose expires_at
// <= nowTS to expired and returns them so the caller can delete their OS
// keychain entries.
func (d *DB) ExpireStaleSecretRefs(nowTS string) ([]SecretRef, error) {
	if nowTS == "" {
		nowTS = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "expire stale secret refs", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE state=? AND expires_at <= ?`,
		SecretRefAvailable, nowTS,
	)
	if err != nil {
		return nil, Fault{Op: "query stale secret refs", Err: err}
	}
	var expired []SecretRef
	for rows.Next() {
		r, err := scanSecretRef(rows)
		if err != nil {
			rows.Close()
			return nil, Fault{Op: "scan stale secret ref", Err: err}
		}
		r.State = SecretRefExpired
		r.ConsumedAt = &nowTS
		expired = append(expired, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, Fault{Op: "iterate stale secret refs", Err: err}
	}
	rows.Close()

	if len(expired) > 0 {
		if _, err := tx.Exec(
			`UPDATE secret_refs SET state=?, consumed_at=? WHERE state=? AND expires_at <= ?`,
			SecretRefExpired, nowTS, SecretRefAvailable, nowTS,
		); err != nil {
			return nil, Fault{Op: "update stale secret refs", Err: err}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "commit expire stale secret refs", Err: err}
	}
	return expired, nil
}

// UseSecretRefForTurn resolves a secretRef for a tool call inside (threadID, sessionID).
//
//   - For reuse_scope="once": atomically transitions available -> consumed via
//     SQLite CAS and returns burned=true so the caller deletes the keychain slot
//     immediately.
//   - For reuse_scope="turn": verifies session_id matches sessionID, increments
//     use_count while keeping state='available', and returns burned=false so the
//     secret remains usable across approved calls within the same turn until the
//     turn ends, TTL expires, or it is revoked.
//
// If the ref is available but already past expires_at, it is lazily marked
// expired and returned alongside burned=true and a Conflict error so the caller
// can immediately delete its keychain slot.
func (d *DB) UseSecretRefForTurn(threadID, sessionID, refID, usedBy, nowTS string) (SecretRef, bool, error) {
	if nowTS == "" {
		nowTS = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return SecretRef{}, false, Fault{Op: "use secret ref " + refID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanSecretRef(tx.QueryRow(`SELECT `+secretRefCols+` FROM secret_refs WHERE id=?`, refID))
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRef{}, false, NotFound("secretRef " + refID + " not found")
	}
	if err != nil {
		return SecretRef{}, false, Fault{Op: "inspect secret ref " + refID, Err: err}
	}
	if existing.ThreadID != threadID {
		return SecretRef{}, false, Conflict("secretRef " + refID + " does not belong to thread " + threadID)
	}
	if existing.State == SecretRefAvailable && existing.ExpiresAt <= nowTS {
		if _, err := tx.Exec(
			`UPDATE secret_refs SET state=?, consumed_at=? WHERE id=? AND state=?`,
			SecretRefExpired, nowTS, refID, SecretRefAvailable,
		); err != nil {
			return SecretRef{}, false, Fault{Op: "lazy expire secret ref " + refID, Err: err}
		}
		if err := tx.Commit(); err != nil {
			return SecretRef{}, false, Fault{Op: "commit lazy expire secret ref " + refID, Err: err}
		}
		existing.State = SecretRefExpired
		existing.ConsumedAt = &nowTS
		return existing, true, Conflict("secretRef " + refID + " expired")
	}
	if existing.State != SecretRefAvailable {
		switch existing.State {
		case SecretRefConsumed:
			return SecretRef{}, false, Conflict("secretRef " + refID + " already consumed")
		case SecretRefExpired:
			return SecretRef{}, false, Conflict("secretRef " + refID + " expired")
		case SecretRefRevoked:
			return SecretRef{}, false, Conflict("secretRef " + refID + " revoked")
		default:
			return SecretRef{}, false, Conflict("secretRef " + refID + " unavailable (" + existing.State + ")")
		}
	}

	if existing.ReuseScope == SecretReuseTurn {
		if sessionID == "" || existing.SessionID == nil || *existing.SessionID != sessionID {
			return SecretRef{}, false, Conflict("secretRef " + refID + " is leased to a different session")
		}
		res, err := tx.Exec(
			`UPDATE secret_refs SET consumed_by=?, consumed_at=?, use_count=use_count+1 WHERE id=? AND thread_id=? AND session_id=? AND state=? AND expires_at > ?`,
			usedBy, nowTS, refID, threadID, sessionID, SecretRefAvailable, nowTS,
		)
		if err != nil {
			return SecretRef{}, false, Fault{Op: "use turn secret ref " + refID, Err: err}
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return SecretRef{}, false, Conflict("secretRef " + refID + " unavailable")
		}
		ref, err := scanSecretRef(tx.QueryRow(`SELECT `+secretRefCols+` FROM secret_refs WHERE id=?`, refID))
		if err != nil {
			return SecretRef{}, false, Fault{Op: "read used turn secret ref " + refID, Err: err}
		}
		if err := tx.Commit(); err != nil {
			return SecretRef{}, false, Fault{Op: "commit use turn secret ref " + refID, Err: err}
		}
		return ref, false, nil
	}

	res, err := tx.Exec(
		`UPDATE secret_refs SET state=?, consumed_by=?, consumed_at=?, use_count=use_count+1 WHERE id=? AND thread_id=? AND state=? AND expires_at > ?`,
		SecretRefConsumed, usedBy, nowTS, refID, threadID, SecretRefAvailable, nowTS,
	)
	if err != nil {
		return SecretRef{}, false, Fault{Op: "consume secret ref " + refID, Err: err}
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return SecretRef{}, false, Conflict("secretRef " + refID + " already consumed")
	}
	ref, err := scanSecretRef(tx.QueryRow(`SELECT `+secretRefCols+` FROM secret_refs WHERE id=?`, refID))
	if err != nil {
		return SecretRef{}, false, Fault{Op: "read consumed secret ref " + refID, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return SecretRef{}, false, Fault{Op: "commit consume secret ref " + refID, Err: err}
	}
	return ref, true, nil
}

// RevokeSessionSecretRefs transitions every available turn-scoped secretRef
// bound to sessionID to revoked (called when a turn/session ends) and returns
// the revoked rows so the caller can delete their OS keychain entries.
func (d *DB) RevokeSessionSecretRefs(sessionID, ts string) ([]SecretRef, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "revoke session secret refs " + sessionID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE session_id=? AND reuse_scope=? AND state=?`,
		sessionID, SecretReuseTurn, SecretRefAvailable,
	)
	if err != nil {
		return nil, Fault{Op: "query session secret refs " + sessionID, Err: err}
	}
	var toRevoke []SecretRef
	for rows.Next() {
		r, err := scanSecretRef(rows)
		if err != nil {
			rows.Close()
			return nil, Fault{Op: "scan session secret ref " + sessionID, Err: err}
		}
		r.State = SecretRefRevoked
		r.ConsumedAt = &ts
		toRevoke = append(toRevoke, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, Fault{Op: "iterate session secret refs " + sessionID, Err: err}
	}
	rows.Close()

	if len(toRevoke) > 0 {
		if _, err := tx.Exec(
			`UPDATE secret_refs SET state=?, consumed_at=? WHERE session_id=? AND reuse_scope=? AND state=?`,
			SecretRefRevoked, ts, sessionID, SecretReuseTurn, SecretRefAvailable,
		); err != nil {
			return nil, Fault{Op: "update session secret refs " + sessionID, Err: err}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "commit revoke session secret refs " + sessionID, Err: err}
	}
	return toRevoke, nil
}

// RevokeAllTurnSecretRefs transitions every available turn-scoped secretRef to
// revoked (called on startup recovery after a server restart, since no turn
// survives a process restart) and returns them so the caller can delete their
// OS keychain entries.
func (d *DB) RevokeAllTurnSecretRefs(ts string) ([]SecretRef, error) {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "revoke all turn secret refs", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT `+secretRefCols+` FROM secret_refs WHERE reuse_scope=? AND state=?`,
		SecretReuseTurn, SecretRefAvailable,
	)
	if err != nil {
		return nil, Fault{Op: "query all turn secret refs", Err: err}
	}
	var toRevoke []SecretRef
	for rows.Next() {
		r, err := scanSecretRef(rows)
		if err != nil {
			rows.Close()
			return nil, Fault{Op: "scan turn secret ref", Err: err}
		}
		r.State = SecretRefRevoked
		r.ConsumedAt = &ts
		toRevoke = append(toRevoke, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, Fault{Op: "iterate turn secret refs", Err: err}
	}
	rows.Close()

	if len(toRevoke) > 0 {
		if _, err := tx.Exec(
			`UPDATE secret_refs SET state=?, consumed_at=? WHERE reuse_scope=? AND state=?`,
			SecretRefRevoked, ts, SecretReuseTurn, SecretRefAvailable,
		); err != nil {
			return nil, Fault{Op: "update turn secret refs", Err: err}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "commit revoke all turn secret refs", Err: err}
	}
	return toRevoke, nil
}
