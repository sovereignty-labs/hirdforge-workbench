package hostexec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// Protocol is the control-socket protocol version (D57 §4.3).
const Protocol = 1

// Request states (§4.3 state machine).
const (
	StateAwaiting  = "awaiting_confirmation"
	StateConfirmed = "confirmed"
	StateRejected  = "rejected"
	StateExpired   = "expired"
	StateCancelled = "cancelled"
	StateRunning   = "running"
	StateFinished  = "finished"
)

// Error codes carried in {"error":{"code":…}}.
const (
	CodeInvalid           = "invalid"
	CodeRefused           = "refused"
	CodeTooManyPending    = "too_many_pending"
	CodeRateLimited       = "rate_limited"
	CodeNoApprover        = "no_approver_enrolled"
	CodeBadExecToken      = "bad_exec_token"
	CodeNotFound          = "not_found"
	CodeSecretKeyMismatch = "secret_keys_mismatch"
	CodeNotConfirmed      = "not_confirmed"
	CodeAlreadyExecuted   = "already_executed"
	CodeConfirmationStale = "confirmation_stale"
	CodeCapacity          = "capacity"
	CodeBadState          = "bad_state"
	CodePeerRefused       = "peer_refused"
)

// ExecTokenHeader carries the per-request submitter token.
const ExecTokenHeader = "X-Opsd-Exec-Token"

type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type RunAsInfo struct {
	UID    int      `json:"uid"`
	Groups []string `json:"groups"`
}

type HealthResponse struct {
	OK          bool                 `json:"ok"`
	Protocol    int                  `json:"protocol"`
	Version     string               `json:"version"`
	ApproverURL string               `json:"approver_url"`
	Enrolled    int                  `json:"enrolled"`
	RunAs       map[string]RunAsInfo `json:"run_as"`
}

type RequestContext struct {
	ThreadID    string `json:"thread_id,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	ThreadTitle string `json:"thread_title,omitempty"`
}

type CreateRequest struct {
	Protocol      int            `json:"protocol"`
	Command       string         `json:"command"`
	Cwd           string         `json:"cwd,omitempty"`
	RunAs         string         `json:"run_as"`
	TimeoutMS     int64          `json:"timeout_ms"`
	SecretEnvKeys []string       `json:"secret_env_keys"`
	Context       RequestContext `json:"context"`
}

type CreateResponse struct {
	ID         string `json:"id"`
	Digest     string `json:"digest"`
	Short      string `json:"short"`
	State      string `json:"state"`
	ConfirmURL string `json:"confirm_url"`
	ExpiresAt  string `json:"expires_at"`
	ExecToken  string `json:"exec_token"`
}

type StatusResponse struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	ConfirmedAt  string `json:"confirmed_at,omitempty"`
	RejectReason string `json:"reject_reason,omitempty"`
}

type ExecuteRequest struct {
	SecretEnv map[string]string `json:"secret_env"`
}

type ExecuteResponse struct {
	ID         string `json:"id"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Truncated  bool   `json:"truncated"`
	TimedOut   bool   `json:"timed_out"`
	DurationMS int64  `json:"duration_ms"`
	RunAs      string `json:"run_as"`
	UID        int    `json:"uid"`
	Cwd        string `json:"cwd"`
	AuditSeq   int64  `json:"audit_seq"`
}

type CancelResponse struct {
	State string `json:"state"`
}

// DigestInput is the digest preimage. Determinism comes from this fixed field
// order, not from map-key sorting (§4.3).
type DigestInput struct {
	Protocol      int      `json:"protocol"`
	ID            string   `json:"id"`
	Command       string   `json:"command"`
	Cwd           string   `json:"cwd"`
	RunAs         string   `json:"run_as"`
	TimeoutMS     int64    `json:"timeout_ms"`
	SecretEnvKeys []string `json:"secret_env_keys"`
	CreatedAt     string   `json:"created_at"`
	ExpiresAt     string   `json:"expires_at"`
}

// Digest returns "sha256:<hex>" over the JSON encoding of d. SecretEnvKeys is
// sorted (on a copy) and never nil so the encoding is canonical.
func (d DigestInput) Digest() string {
	keys := append([]string{}, d.SecretEnvKeys...)
	sort.Strings(keys)
	d.SecretEnvKeys = keys
	b, _ := json.Marshal(d)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// DigestBytes returns the raw 32-byte digest for a "sha256:<hex>" string.
func DigestBytes(digest string) ([]byte, bool) {
	const p = "sha256:"
	if len(digest) != len(p)+64 || digest[:len(p)] != p {
		return nil, false
	}
	b, err := hex.DecodeString(digest[len(p):])
	if err != nil {
		return nil, false
	}
	return b, true
}

// Short is the first 8 hex of the digest, formatted xxxx-xxxx, shown on both
// UIs so the operator can match the Workbench card to the ops page.
func Short(digest string) string {
	const p = "sha256:"
	if len(digest) < len(p)+8 {
		return ""
	}
	h := digest[len(p) : len(p)+8]
	return h[:4] + "-" + h[4:]
}
