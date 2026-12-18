//go:build linux

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

// apiError is a typed HTTP failure.
type apiError struct {
	Status int
	Code   string
	Msg    string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Msg }

func apiErr(status int, code, msg string) *apiError { return &apiError{status, code, msg} }

// Proposal is opsd's own immutable copy of a request plus its lifecycle state.
// Proposals live in memory only; a restart drops them (§3.6).
type Proposal struct {
	ID, Digest, Short string
	DigestRaw         []byte
	Req               hostexec.CreateRequest // command etc.; Req.Cwd is the resolved cwd
	CwdDefault        bool
	CreatedAt         time.Time
	ExpiresAt         time.Time
	Peer              PeerCred

	Provenance []string
	Git        string

	tokenHash [32]byte

	// mutable, guarded by Opsd.mu
	State        string
	ConfirmedAt  time.Time
	RejectReason string
	nonce        []byte
	nonceExp     time.Time
	changed      chan struct{}
}

// Opsd is the daemon core shared by the control, admin and web surfaces.
type Opsd struct {
	cfg     *Config
	ids     map[string]*Identity
	audit   *Audit
	creds   *CredStore
	wa      *WebAuthn
	runner  Runner
	cwd     *cwdChecker
	version string
	now     func() time.Time
	// ctx is cancelled on shutdown; running commands are killed.
	ctx context.Context

	mu      sync.Mutex
	props   map[string]*Proposal
	created []time.Time
	running int

	enrollChal *enrollChallenge
}

type enrollChallenge struct {
	tokenHash [32]byte
	challenge []byte
	userID    []byte
	exp       time.Time
}

func NewOpsd(ctx context.Context, cfg *Config, ids map[string]*Identity, a *Audit, creds *CredStore, r Runner, version string) *Opsd {
	return &Opsd{
		cfg: cfg, ids: ids, audit: a, creds: creds, runner: r, version: version, ctx: ctx,
		wa:  &WebAuthn{RPID: cfg.RPID, Origin: cfg.Origin, Creds: creds},
		cwd: &cwdChecker{denyUIDs: cfg.DenyCwdOwnerUIDs, denyPrefixes: cfg.DenyCwdPrefixes, agentGroups: systemAgentGroups(cfg.DenyCwdOwnerUIDs)},
		now: time.Now, props: map[string]*Proposal{},
	}
}

// auditf logs a non-critical event; failures are loud on stderr.
func (o *Opsd) auditf(event string, fields map[string]any) int64 {
	seq, err := o.audit.Append(event, fields)
	if err != nil {
		log.Printf("AUDIT WRITE FAILED event=%s: %v", event, err)
	}
	return seq
}

func randB32() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

func (o *Opsd) notifyLocked(p *Proposal) {
	close(p.changed)
	p.changed = make(chan struct{})
}

// expireLocked applies lazy expiry (also called by the sweeper).
func (o *Opsd) expireLocked(p *Proposal, now time.Time) {
	switch p.State {
	case hostexec.StateAwaiting:
		if !now.Before(p.ExpiresAt) {
			p.State = hostexec.StateExpired
			o.auditf("proposal.expired", map[string]any{"id": p.ID, "digest": p.Digest, "reason": "not confirmed within proposal TTL"})
			o.notifyLocked(p)
		}
	case hostexec.StateConfirmed:
		if now.Sub(p.ConfirmedAt) > o.cfg.confirmWindow {
			p.State = hostexec.StateExpired
			o.auditf("proposal.expired", map[string]any{"id": p.ID, "digest": p.Digest, "reason": "confirmation window elapsed without execute"})
			o.notifyLocked(p)
		}
	}
}

// Sweep expires stale proposals and forgets old terminal ones.
func (o *Opsd) Sweep() {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	for id, p := range o.props {
		o.expireLocked(p, now)
		if p.State != hostexec.StateAwaiting && p.State != hostexec.StateConfirmed && p.State != hostexec.StateRunning &&
			now.Sub(p.ExpiresAt) > time.Hour {
			delete(o.props, id)
		}
	}
}

func (o *Opsd) get(id string) (*Proposal, bool) {
	p, ok := o.props[id]
	if ok {
		o.expireLocked(p, o.now())
	}
	return p, ok
}

func (p *Proposal) tokenOK(tok string) bool {
	h := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare(h[:], p.tokenHash[:]) == 1
}

// Propose validates and records a request (§3.1–§3.4, §3.6).
func (o *Opsd) Propose(req hostexec.CreateRequest, peer PeerCred) (*Proposal, string, *apiError) {
	refuse := func(status int, code, why string) (*Proposal, string, *apiError) {
		o.auditf("proposal.refused", map[string]any{"reason": why, "run_as": req.RunAs, "command": req.Command, "cwd": req.Cwd, "peer_uid": peer.UID, "peer_pid": peer.PID})
		return nil, "", apiErr(status, code, why)
	}
	if req.Protocol != hostexec.Protocol {
		return refuse(400, hostexec.CodeInvalid, "unsupported protocol version")
	}
	if len(o.creds.Active()) == 0 {
		return refuse(503, hostexec.CodeNoApprover, "no approver credential is enrolled")
	}
	// An empty run_as request defaults to the configured non-root identity
	// (the "kit" entry, whatever system user it pins); a request that names an
	// identity must be one opsd actually pins.
	if req.RunAs == "" {
		if hostexec.ValidRunAs(hostexec.RunAsKit) {
			req.RunAs = hostexec.RunAsKit
		} else {
			for name := range o.ids {
				if name != hostexec.RunAsRoot {
					req.RunAs = name
					break
				}
			}
		}
		if req.RunAs == "" || o.ids[req.RunAs] == nil {
			return refuse(400, hostexec.CodeInvalid, "no run_as identity is configured")
		}
	}
	if !hostexec.ValidRunAs(req.RunAs) || o.ids[req.RunAs] == nil {
		return refuse(400, hostexec.CodeInvalid, "run_as must be kit or root")
	}
	if err := hostexec.ValidateCommand(req.Command); err != nil {
		return refuse(400, hostexec.CodeInvalid, err.Error())
	}
	if req.Cwd != "" {
		if err := hostexec.ValidateDisplayPath(req.Cwd); err != nil {
			return refuse(400, hostexec.CodeInvalid, err.Error())
		}
	}
	// Caller-claimed context is shown on the page and in the audit log; it is
	// informational, so unsafe characters are replaced rather than refused.
	req.Context.ThreadID = hostexec.SanitizeDisplay(req.Context.ThreadID)
	req.Context.SessionID = hostexec.SanitizeDisplay(req.Context.SessionID)
	req.Context.ThreadTitle = hostexec.SanitizeDisplay(req.Context.ThreadTitle)
	dur, err := hostexec.ValidateTimeoutMS(req.TimeoutMS)
	if err != nil {
		return refuse(400, hostexec.CodeInvalid, err.Error())
	}
	req.TimeoutMS = dur.Milliseconds()
	keys := append([]string{}, req.SecretEnvKeys...)
	if err := hostexec.ValidateSecretEnvKeys(keys); err != nil {
		return refuse(400, hostexec.CodeInvalid, err.Error())
	}
	if why := hostexec.CatastrophicElevated(req.Command, req.Cwd); why != "" {
		return refuse(403, hostexec.CodeRefused, "refused: "+why)
	}
	id := o.ids[req.RunAs]
	cwd, cwdDefault := req.Cwd, false
	if cwd == "" {
		cwd, cwdDefault = id.Home, true
	} else {
		resolved, why := o.cwd.Check(cwd)
		if why != "" {
			return refuse(403, hostexec.CodeRefused, "refused: "+why)
		}
		// The resolved path (symlinks followed) is what is shown and run.
		if err := hostexec.ValidateDisplayPath(resolved); err != nil {
			return refuse(400, hostexec.CodeInvalid, err.Error())
		}
		cwd = resolved
		if why := hostexec.CatastrophicElevated(req.Command, cwd); why != "" {
			return refuse(403, hostexec.CodeRefused, "refused: "+why)
		}
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	pending := 0
	for _, q := range o.props {
		o.expireLocked(q, now)
		if q.State == hostexec.StateAwaiting || q.State == hostexec.StateConfirmed {
			pending++
		}
	}
	if pending >= o.cfg.MaxPending {
		o.mu.Unlock()
		_, _, e := refuse(429, hostexec.CodeTooManyPending, fmt.Sprintf("too many pending proposals (max %d)", o.cfg.MaxPending))
		o.mu.Lock()
		return nil, "", e
	}
	kept := o.created[:0]
	for _, t := range o.created {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	o.created = kept
	if len(o.created) >= o.cfg.MaxProposalsPerHour {
		o.mu.Unlock()
		_, _, e := refuse(429, hostexec.CodeRateLimited, fmt.Sprintf("proposal rate limit (%d/hour)", o.cfg.MaxProposalsPerHour))
		o.mu.Lock()
		return nil, "", e
	}

	p := &Proposal{
		ID: "opr_" + randB32(), CwdDefault: cwdDefault, CreatedAt: now.UTC(), Peer: peer,
		State: hostexec.StateAwaiting, changed: make(chan struct{}),
	}
	p.ExpiresAt = p.CreatedAt.Add(o.cfg.proposalTTL)
	req.Cwd, req.SecretEnvKeys = cwd, keys
	req.Protocol = hostexec.Protocol
	p.Req = req
	p.Digest = hostexec.DigestInput{
		Protocol: hostexec.Protocol, ID: p.ID, Command: req.Command, Cwd: cwd, RunAs: req.RunAs,
		TimeoutMS: req.TimeoutMS, SecretEnvKeys: keys,
		CreatedAt: p.CreatedAt.Format(time.RFC3339Nano), ExpiresAt: p.ExpiresAt.Format(time.RFC3339Nano),
	}.Digest()
	p.DigestRaw, _ = hostexec.DigestBytes(p.Digest)
	p.Short = hostexec.Short(p.Digest)
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	token := base64.RawURLEncoding.EncodeToString(tok)
	p.tokenHash = sha256.Sum256([]byte(token))
	p.Provenance = o.cwd.provenanceFlags(req.Command)
	p.Git = gitCommit(cwd)

	if _, err := o.audit.Append("proposal.created", map[string]any{
		"id": p.ID, "digest": p.Digest, "command": req.Command, "cwd": cwd, "run_as": req.RunAs,
		"timeout_ms": req.TimeoutMS, "secret_env_keys": keys,
		"claimed_context": req.Context, "peer_uid": peer.UID, "peer_pid": peer.PID, "peer_exe": peerExe(peer.PID),
	}); err != nil {
		return nil, "", apiErr(500, "audit_failed", "audit log write failed; proposal not accepted")
	}
	o.props[p.ID] = p
	o.created = append(o.created, now)
	return p, token, nil
}

// issueChallenge creates the single-use, 120 s nonce bound to (id, digest).
func (o *Opsd) issueChallenge(id string) ([]byte, *apiError) {
	o.mu.Lock()
	defer o.mu.Unlock()
	p, ok := o.get(id)
	if !ok {
		return nil, apiErr(404, hostexec.CodeNotFound, "no such request")
	}
	if p.State != hostexec.StateAwaiting {
		return nil, apiErr(409, hostexec.CodeBadState, "request is "+p.State)
	}
	n := make([]byte, 32)
	_, _ = rand.Read(n)
	p.nonce, p.nonceExp = n, o.now().Add(120*time.Second)
	return challengeFor(p.DigestRaw, n), nil
}

// takeChallenge consumes the nonce (single use, even when verification fails).
func (o *Opsd) takeChallenge(p *Proposal) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, exp := p.nonce, p.nonceExp
	p.nonce = nil
	if n == nil {
		return nil, fail("nonce_missing_or_used")
	}
	if !o.now().Before(exp) {
		return nil, fail("nonce_expired")
	}
	return challengeFor(p.DigestRaw, n), nil
}

// ApproveWeb verifies a WebAuthn assertion and confirms the proposal.
func (o *Opsd) ApproveWeb(id, credID string, a Assertion, remote string) *apiError {
	o.mu.Lock()
	p, ok := o.get(id)
	var state string
	if ok {
		state = p.State
	}
	o.mu.Unlock()
	if !ok {
		return apiErr(404, hostexec.CodeNotFound, "no such request")
	}
	if state != hostexec.StateAwaiting {
		return apiErr(409, hostexec.CodeBadState, "request is "+state)
	}
	chal, err := o.takeChallenge(p)
	var sc uint32
	if err == nil {
		sc, err = o.wa.VerifyAssertion(credID, a, chal)
	}
	if err != nil {
		o.auditf("confirm.failed", map[string]any{"id": id, "digest": p.Digest, "credential_id": credID, "reason": describe(err), "remote": remote})
		return apiErr(403, "assertion_invalid", "assertion rejected")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expireLocked(p, o.now())
	if p.State != hostexec.StateAwaiting {
		return apiErr(409, hostexec.CodeBadState, "request is "+p.State)
	}
	if _, err := o.audit.Append("confirm.approved", map[string]any{
		"id": id, "digest": p.Digest, "via": "web", "credential_id": credID, "sign_count": sc, "remote": remote,
		"authenticator_data": base64.StdEncoding.EncodeToString(a.AuthData),
		"client_data_json":   base64.StdEncoding.EncodeToString(a.ClientDataJSON),
		"signature":          base64.StdEncoding.EncodeToString(a.Signature),
	}); err != nil {
		return apiErr(500, "audit_failed", "audit log write failed; not confirmed")
	}
	p.State, p.ConfirmedAt = hostexec.StateConfirmed, o.now()
	o.notifyLocked(p)
	return nil
}

// ApproveCLI is the break-glass root path (admin.sock).
func (o *Opsd) ApproveCLI(id string) *apiError {
	o.mu.Lock()
	defer o.mu.Unlock()
	p, ok := o.get(id)
	if !ok {
		return apiErr(404, hostexec.CodeNotFound, "no such request")
	}
	if p.State != hostexec.StateAwaiting {
		return apiErr(409, hostexec.CodeBadState, "request is "+p.State)
	}
	if _, err := o.audit.Append("confirm.approved", map[string]any{"id": id, "digest": p.Digest, "via": "cli"}); err != nil {
		return apiErr(500, "audit_failed", "audit log write failed; not confirmed")
	}
	p.State, p.ConfirmedAt = hostexec.StateConfirmed, o.now()
	o.notifyLocked(p)
	return nil
}

// Reject needs no assertion (denial is safe) and is audited.
func (o *Opsd) Reject(id, reason, remote string) *apiError {
	if len(reason) > 200 {
		reason = reason[:200]
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	p, ok := o.get(id)
	if !ok {
		return apiErr(404, hostexec.CodeNotFound, "no such request")
	}
	if p.State != hostexec.StateAwaiting {
		return apiErr(409, hostexec.CodeBadState, "request is "+p.State)
	}
	p.State, p.RejectReason = hostexec.StateRejected, reason
	o.auditf("confirm.rejected", map[string]any{"id": id, "digest": p.Digest, "reason": reason, "remote": remote})
	o.notifyLocked(p)
	return nil
}

// Cancel is DELETE /v1/requests/{id}.
func (o *Opsd) Cancel(id, tok string) *apiError {
	o.mu.Lock()
	defer o.mu.Unlock()
	p, ok := o.get(id)
	if !ok {
		return apiErr(404, hostexec.CodeNotFound, "no such request")
	}
	if !p.tokenOK(tok) {
		return apiErr(403, hostexec.CodeBadExecToken, "bad exec token")
	}
	if p.State != hostexec.StateAwaiting && p.State != hostexec.StateConfirmed {
		return apiErr(409, hostexec.CodeBadState, "request is "+p.State)
	}
	p.State = hostexec.StateCancelled
	o.auditf("proposal.cancelled", map[string]any{"id": id, "digest": p.Digest})
	o.notifyLocked(p)
	return nil
}

func redactedStream(s string) map[string]any {
	sum := sha256.Sum256([]byte(s))
	return map[string]any{"sha256": fmt.Sprintf("%x", sum), "bytes": len(s)}
}

// Execute runs a confirmed proposal exactly once.
//
// The run is bound to both the daemon (shutdown) and the caller's request:
// when workbench-server goes away mid-run (operator Stop, session cancel,
// server restart) the command and its cgroup are killed instead of running
// on unattended until its timeout.
func (o *Opsd) Execute(ctx context.Context, id, tok string, body hostexec.ExecuteRequest) (*hostexec.ExecuteResponse, *apiError) {
	o.mu.Lock()
	p, ok := o.get(id)
	if !ok {
		o.mu.Unlock()
		return nil, apiErr(404, hostexec.CodeNotFound, "no such request")
	}
	if !p.tokenOK(tok) {
		o.mu.Unlock()
		return nil, apiErr(403, hostexec.CodeBadExecToken, "bad exec token")
	}
	if e := execStateErr(p); e != nil {
		o.mu.Unlock()
		return nil, e
	}
	o.mu.Unlock()

	// Validate before the CAS so a bad body never burns the confirmation.
	if err := hostexec.ValidateSecretEnvValues(p.Req.SecretEnvKeys, body.SecretEnv); err != nil {
		code := hostexec.CodeSecretKeyMismatch
		if !strings.Contains(err.Error(), "do not match") {
			code = hostexec.CodeInvalid
		}
		return nil, apiErr(400, code, err.Error())
	}

	o.mu.Lock()
	o.expireLocked(p, o.now())
	if e := execStateErr(p); e != nil {
		o.mu.Unlock()
		return nil, e
	}
	if o.running >= o.cfg.MaxRunning {
		o.mu.Unlock()
		return nil, apiErr(503, hostexec.CodeCapacity, "too many concurrent runs")
	}
	p.State = hostexec.StateRunning // atomic CAS confirmed -> running
	o.running++
	o.notifyLocked(p)
	o.mu.Unlock()

	ident := o.ids[p.Req.RunAs]
	finish := func() {
		o.mu.Lock()
		p.State = hostexec.StateFinished
		o.running--
		o.notifyLocked(p)
		o.mu.Unlock()
	}
	runCtx, cancelRun := context.WithCancel(o.ctx)
	defer cancelRun()
	if ctx != nil {
		stop := context.AfterFunc(ctx, cancelRun)
		defer stop()
	}
	res, err := o.runner.Run(runCtx, RunSpec{
		ID: p.ID, Command: p.Req.Command, Cwd: p.Req.Cwd, Identity: ident,
		Timeout: time.Duration(p.Req.TimeoutMS) * time.Millisecond, Secrets: body.SecretEnv,
		OnStart: func(pid int, cg string) {
			o.auditf("exec.started", map[string]any{"id": p.ID, "digest": p.Digest, "pid": pid, "uid": ident.UID, "gid": ident.GID, "groups": ident.Groups, "cgroup": cg})
		},
	})
	if err != nil {
		msg := hostexec.Redact(err.Error(), body.SecretEnv)
		seq := o.auditf("exec.finished", map[string]any{"id": p.ID, "exit_code": -1, "error": msg})
		finish()
		return nil, apiErr(500, "exec_failed", fmt.Sprintf("%s (audit_seq %d)", msg, seq))
	}
	stdout := hostexec.Redact(res.Stdout, body.SecretEnv)
	stderr := hostexec.Redact(res.Stderr, body.SecretEnv)
	fields := map[string]any{
		"id": p.ID, "exit_code": res.ExitCode, "timed_out": res.TimedOut, "duration_ms": res.DurationMS,
		"stdout": redactedStream(stdout), "stderr": redactedStream(stderr), "truncated": res.Truncated,
	}
	if res.TeardownErr != "" {
		fields["teardown_error"] = res.TeardownErr
	}
	if ctx != nil && ctx.Err() != nil && o.ctx.Err() == nil {
		fields["caller_disconnected"] = true
	}
	seq := o.auditf("exec.finished", fields)
	finish()
	return &hostexec.ExecuteResponse{
		ID: p.ID, ExitCode: res.ExitCode, Stdout: stdout, Stderr: stderr, Truncated: res.Truncated,
		TimedOut: res.TimedOut, DurationMS: res.DurationMS, RunAs: p.Req.RunAs, UID: int(ident.UID),
		Cwd: p.Req.Cwd, AuditSeq: seq,
	}, nil
}

func execStateErr(p *Proposal) *apiError {
	switch p.State {
	case hostexec.StateConfirmed:
		return nil
	case hostexec.StateExpired:
		if !p.ConfirmedAt.IsZero() {
			return apiErr(410, hostexec.CodeConfirmationStale, "confirmation window elapsed")
		}
		return apiErr(409, hostexec.CodeNotConfirmed, "request expired without confirmation")
	case hostexec.StateRunning, hostexec.StateFinished:
		return apiErr(409, hostexec.CodeAlreadyExecuted, "request already executed")
	default:
		return apiErr(409, hostexec.CodeNotConfirmed, "request is "+p.State+", not confirmed")
	}
}

// Status returns a snapshot, long-polling while awaiting_confirmation.
func (o *Opsd) Status(ctx context.Context, id, tok string, wait time.Duration) (*hostexec.StatusResponse, *apiError) {
	var timer <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	for {
		o.mu.Lock()
		p, ok := o.get(id)
		if !ok {
			o.mu.Unlock()
			return nil, apiErr(404, hostexec.CodeNotFound, "no such request")
		}
		if !p.tokenOK(tok) {
			o.mu.Unlock()
			return nil, apiErr(403, hostexec.CodeBadExecToken, "bad exec token")
		}
		st := &hostexec.StatusResponse{ID: p.ID, State: p.State, RejectReason: p.RejectReason}
		if !p.ConfirmedAt.IsZero() {
			st.ConfirmedAt = p.ConfirmedAt.UTC().Format(time.RFC3339Nano)
		}
		ch := p.changed
		o.mu.Unlock()
		if st.State != hostexec.StateAwaiting || timer == nil {
			return st, nil
		}
		select {
		case <-ch:
		case <-timer:
			return st, nil
		case <-ctx.Done():
			return st, nil
		}
	}
}

// ---- JSON helpers ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIErr(w http.ResponseWriter, e *apiError) {
	writeJSON(w, e.Status, hostexec.ErrorBody{Error: hostexec.ErrorDetail{Code: e.Code, Message: e.Msg}})
}

const maxBody = 256 << 10

func decodeBody(w http.ResponseWriter, r *http.Request, v any) *apiError {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return apiErr(400, hostexec.CodeInvalid, "invalid JSON body: "+err.Error())
	}
	if dec.More() {
		return apiErr(400, hostexec.CodeInvalid, "trailing data after JSON body")
	}
	return nil
}

var errNotImplemented = errors.New("not implemented")

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
