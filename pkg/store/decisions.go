package store

import (
	"database/sql"
	"encoding/json"
	"fmt"

	_ "modernc.org/sqlite"
)

// DecisionRecord is the approval-queue row (policy contract §3): the
// v1-Lockbox shape — record, decision, evidence. The JSON tags are the wire
// (the REST surface is unchanged by the Phase 4 swap). On disk the record
// maps onto approval_records (PHASE4_PERSISTENCE_SCHEMA_v1.md): tool+args
// fold into step_json, verdict into decision, outcome into evidence_json;
// tier/rule/reason/decided_reason/modified_args ride on their own columns.
type DecisionRecord struct {
	ID            string                 `json:"id"`
	ThreadID      string                 `json:"thread_id"`
	SessionID     string                 `json:"session_id"`
	Mode          string                 `json:"mode"`
	CreatedAt     string                 `json:"created_at"`
	Tool          string                 `json:"tool"`
	Args          map[string]interface{} `json:"args"`
	Tier          string                 `json:"tier"`
	Rule          string                 `json:"rule"`
	Reason        string                 `json:"reason"`
	Status        string                 `json:"status"`
	DecidedAt     *string                `json:"decided_at"`
	Verdict       *string                `json:"verdict"`
	DecidedReason *string                `json:"decided_reason"`
	ModifiedArgs  map[string]interface{} `json:"modified_args"`
	Outcome       *DecisionOutcome       `json:"outcome"`
	// AutoReview is the harness's auto-review metadata attached to this hold
	// for operator visibility (e.g. Antigravity _meta.antigravity.autoReview).
	// Strictly metadata: it never alters classification. Omitted when nil.
	AutoReview map[string]interface{} `json:"auto_review,omitempty"`
	// LeaseOptions lists server-verified trust lease scopes eligible for this
	// pending decision (populated dynamically on API responses, never persisted
	// in SQLite so server restarts never carry stale eligibility). Omitted when
	// empty or ineligible.
	LeaseOptions []LeaseOption `json:"lease_options,omitempty"`
}

// LeaseOption describes one server-approved trust lease scope that may be
// granted alongside approving a pending held decision.
type LeaseOption struct {
	Scope       string `json:"scope"`
	Label       string `json:"label"`
	TTLSeconds  int    `json:"ttl_seconds"`
	CommandKey  string `json:"command_key,omitempty"`
	Description string `json:"description,omitempty"`
}

// DecisionOutcome is the record's evidence field (contract §3): what the
// effect did when it resolved.
type DecisionOutcome struct {
	Ran       bool   `json:"ran"`
	ToolOK    bool   `json:"tool_ok,omitempty"`
	Summary   string `json:"summary,omitempty"`
	ToolError string `json:"tool_error,omitempty"`
}

// Decision verdicts and record statuses (contract §3, §4). The vocabulary is
// the durable record's; the server's in-memory constants mirror it.
const (
	DecisionVerdictApprove = "approve"
	DecisionVerdictReject  = "reject"
	DecisionVerdictModify  = "modify"
	DecisionVerdictExpired = "expired"

	DecisionStatusPending  = "pending"
	DecisionStatusApproved = "approved"
	DecisionStatusRejected = "rejected"
	DecisionStatusModified = "modified"
	DecisionStatusExpired  = "expired"
)

// DecisionStore is the durable approval-queue seam (Task 4.2): the
// append-only decision records on SQLite. The in-flight resolution channel
// (the blocked Decide's wait) is process-scoped and lives in the server, not
// here — a hold pending at crash is settled by recovery (Task 4.3), not by
// this interface.
//
// The append-only invariant is made DB-level: the row is inserted once at
// RegisterDecision with status='pending'; the terminal transition is a
// compare-and-set on status='pending' (DecideDecision / ExpireDecision), so
// a second decide is a Conflict even across a restart. SetDecisionOutcome is
// the one later, single-column write (the evidence fill).
type DecisionStore interface {
	RegisterDecision(rec DecisionRecord) (DecisionRecord, error)
	ListDecisions(threadID string) []DecisionRecord
	GetDecision(threadID, id string) (DecisionRecord, bool)
	DecideDecision(threadID, id, verdict, reason string, modified map[string]interface{}) (DecisionRecord, error)
	ExpireDecision(id string) (DecisionRecord, error)
	SetDecisionOutcome(id string, o DecisionOutcome) error
}

// statusForVerdict maps a verdict to the record's terminal status.
func statusForVerdict(verdict string) string {
	switch verdict {
	case DecisionVerdictApprove:
		return DecisionStatusApproved
	case DecisionVerdictReject:
		return DecisionStatusRejected
	case DecisionVerdictModify:
		return DecisionStatusModified
	case DecisionVerdictExpired:
		return DecisionStatusExpired
	}
	return verdict
}

// stepJSON is the held effect as its stored column: {"tool":…, "args":…},
// plus "auto_review" only when the hold carries harness auto-review metadata
// (rows without it keep the identical two-key JSON).
func stepJSON(tool string, args map[string]interface{}, autoReview map[string]interface{}) (string, error) {
	step := map[string]interface{}{"tool": tool, "args": args}
	if len(autoReview) > 0 {
		step["auto_review"] = autoReview
	}
	raw, err := json.Marshal(step)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

const decisionCols = `id, thread_id, session_id, mode, created_at, step_json, tier, rule, reason, status, decided_at, decision, decided_reason, modified_args, evidence_json`

func scanDecision(sc interface{ Scan(...any) error }) (DecisionRecord, error) {
	var rec DecisionRecord
	var stepJSONCol, modifiedArgs, evidence sql.NullString
	var decidedAt, decision, decidedReason sql.NullString
	if err := sc.Scan(&rec.ID, &rec.ThreadID, &rec.SessionID, &rec.Mode, &rec.CreatedAt,
		&stepJSONCol, &rec.Tier, &rec.Rule, &rec.Reason, &rec.Status,
		&decidedAt, &decision, &decidedReason, &modifiedArgs, &evidence); err != nil {
		return DecisionRecord{}, err
	}
	if stepJSONCol.Valid {
		var step struct {
			Tool       string                 `json:"tool"`
			Args       map[string]interface{} `json:"args"`
			AutoReview map[string]interface{} `json:"auto_review,omitempty"`
		}
		if err := json.Unmarshal([]byte(stepJSONCol.String), &step); err != nil {
			return DecisionRecord{}, fmt.Errorf("decision %s step_json: %w", rec.ID, err)
		}
		rec.Tool = step.Tool
		rec.Args = step.Args
		if len(step.AutoReview) > 0 {
			rec.AutoReview = step.AutoReview
		}
	}
	if decidedAt.Valid {
		v := decidedAt.String
		rec.DecidedAt = &v
	}
	if decision.Valid {
		v := decision.String
		rec.Verdict = &v
	}
	if decidedReason.Valid {
		v := decidedReason.String
		rec.DecidedReason = &v
	}
	if modifiedArgs.Valid {
		if err := json.Unmarshal([]byte(modifiedArgs.String), &rec.ModifiedArgs); err != nil {
			return DecisionRecord{}, fmt.Errorf("decision %s modified_args: %w", rec.ID, err)
		}
	}
	if evidence.Valid {
		var o DecisionOutcome
		if err := json.Unmarshal([]byte(evidence.String), &o); err != nil {
			return DecisionRecord{}, fmt.Errorf("decision %s evidence_json: %w", rec.ID, err)
		}
		rec.Outcome = &o
	}
	return rec, nil
}

// NextDecisionID pre-mints a durable decision ID (d_<seq>_<hex8>) so callers
// that associate in-memory metadata (such as a trust-lease policy generation)
// with the decision can stamp it strictly BEFORE RegisterDecision inserts the
// row into SQLite.
func (d *DB) NextDecisionID() (string, error) {
	return d.nextID("d")
}

// RegisterDecision inserts one held effect as a pending row (the single
// insert of the record's life). If rec.ID is empty, an id is minted by the
// store (d_<seq>_<hex8> — the hex suffix is the cross-run collision guard) and
// created_at is stamped.
func (d *DB) RegisterDecision(rec DecisionRecord) (DecisionRecord, error) {
	if rec.ID == "" {
		id, err := d.nextID("d")
		if err != nil {
			return DecisionRecord{}, err
		}
		rec.ID = id
	}
	rec.CreatedAt = now()
	rec.Status = DecisionStatusPending
	sj, err := stepJSON(rec.Tool, rec.Args, rec.AutoReview)
	if err != nil {
		return DecisionRecord{}, Fault{Op: "register decision", Err: err}
	}
	_, err = d.db.Exec(`INSERT INTO approval_records(id, thread_id, session_id, mode, created_at, step_json, tier, rule, reason, status) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		rec.ID, rec.ThreadID, rec.SessionID, rec.Mode, rec.CreatedAt, sj, rec.Tier, rec.Rule, rec.Reason, rec.Status)
	if err != nil {
		return DecisionRecord{}, Fault{Op: "register decision", Err: err}
	}
	return rec, nil
}

// ListDecisions returns the thread's records in creation order (the queue's
// pending-first / decided-newest-first ordering is the server's, not the
// store's).
func (d *DB) ListDecisions(threadID string) []DecisionRecord {
	rows, err := d.db.Query(`SELECT `+decisionCols+` FROM approval_records WHERE thread_id=? ORDER BY created_at, id`, threadID)
	if err != nil {
		panic(Fault{Op: "list decisions " + threadID, Err: err})
	}
	defer rows.Close()
	out := []DecisionRecord{}
	for rows.Next() {
		rec, err := scanDecision(rows)
		if err != nil {
			panic(Fault{Op: "list decisions " + threadID, Err: err})
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list decisions " + threadID, Err: err})
	}
	return out
}

// ListPendingDecisions returns every record still pending — the ones a crash
// leaves unresolved (their blocked Decide died with the process). Task 4.3's
// recovery settles them as expired; a pending hold does not become a
// resumable cross-restart gate in v1.
func (d *DB) ListPendingDecisions() []DecisionRecord {
	rows, err := d.db.Query(`SELECT `+decisionCols+` FROM approval_records WHERE status=? ORDER BY created_at, id`, DecisionStatusPending)
	if err != nil {
		panic(Fault{Op: "list pending decisions", Err: err})
	}
	defer rows.Close()
	out := []DecisionRecord{}
	for rows.Next() {
		rec, err := scanDecision(rows)
		if err != nil {
			panic(Fault{Op: "list pending decisions", Err: err})
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list pending decisions", Err: err})
	}
	return out
}

// GetDecision returns one record of the thread; an unknown id (or an id of
// another thread) is not found.
func (d *DB) GetDecision(threadID, id string) (DecisionRecord, bool) {
	row := d.db.QueryRow(`SELECT `+decisionCols+` FROM approval_records WHERE id=? AND thread_id=?`, id, threadID)
	rec, err := scanDecision(row)
	if err == sql.ErrNoRows {
		return DecisionRecord{}, false
	}
	if err != nil {
		panic(Fault{Op: "get decision " + id, Err: err})
	}
	return rec, true
}

// DecideDecision is the record's single terminal transition: a
// compare-and-set on status='pending' (RowsAffected adjudicating) that sets
// status/decided_at/decision/decided_reason/modified_args exactly once. A
// second decide — a double-click, or a decision after a restart — sees
// status≠'pending' and is a Conflict. An unknown id (or an id of another
// thread) is NotFound.
func (d *DB) DecideDecision(threadID, id, verdict, reason string, modified map[string]interface{}) (DecisionRecord, error) {
	var modifiedArgs any
	if modified != nil {
		raw, err := json.Marshal(modified)
		if err != nil {
			return DecisionRecord{}, Fault{Op: "decide " + id, Err: err}
		}
		modifiedArgs = string(raw)
	}
	res, err := d.db.Exec(`UPDATE approval_records SET status=?, decided_at=?, decision=?, decided_reason=?, modified_args=? WHERE id=? AND thread_id=? AND status=?`,
		statusForVerdict(verdict), now(), verdict, nullStr(strPtr(reason)), modifiedArgs, id, threadID, DecisionStatusPending)
	if err != nil {
		return DecisionRecord{}, Fault{Op: "decide " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM approval_records WHERE id=? AND thread_id=?`, id, threadID).Scan(&exists); err != nil {
			return DecisionRecord{}, Fault{Op: "decide " + id, Err: err}
		}
		if exists == 0 {
			return DecisionRecord{}, NotFound("decision " + id)
		}
		return DecisionRecord{}, Conflict("decision already recorded")
	}
	row := d.db.QueryRow(`SELECT `+decisionCols+` FROM approval_records WHERE id=?`, id)
	rec, err := scanDecision(row)
	if err != nil {
		return DecisionRecord{}, Fault{Op: "decide " + id, Err: err}
	}
	return rec, nil
}

// ExpireDecision settles a pending hold as "no decision in time" (contract
// §8) — the same CAS as DecideDecision, with the expired verdict. It loses
// the race to an operator decision that reached the store first (a no-op
// Conflict then, adjudicated by the CAS). Task 4.3's startup recovery
// settles every crash-pending hold through this method.
func (d *DB) ExpireDecision(id string) (DecisionRecord, error) {
	res, err := d.db.Exec(`UPDATE approval_records SET status=?, decided_at=?, decision=?, decided_reason=? WHERE id=? AND status=?`,
		DecisionStatusExpired, now(), DecisionVerdictExpired, "no decision in time", id, DecisionStatusPending)
	if err != nil {
		return DecisionRecord{}, Fault{Op: "expire " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM approval_records WHERE id=?`, id).Scan(&exists); err != nil {
			return DecisionRecord{}, Fault{Op: "expire " + id, Err: err}
		}
		if exists == 0 {
			return DecisionRecord{}, NotFound("decision " + id)
		}
		return DecisionRecord{}, Conflict("decision already recorded")
	}
	row := d.db.QueryRow(`SELECT `+decisionCols+` FROM approval_records WHERE id=?`, id)
	rec, err := scanDecision(row)
	if err != nil {
		return DecisionRecord{}, Fault{Op: "expire " + id, Err: err}
	}
	return rec, nil
}

// SetDecisionOutcome fills the record's evidence column (contract §3): the
// one later, single-column write, by the session host when the effect
// resolves. A missing record is a no-op (the in-memory reference behaved the
// same); a fault is loud.
func (d *DB) SetDecisionOutcome(id string, o DecisionOutcome) error {
	raw, err := json.Marshal(o)
	if err != nil {
		return Fault{Op: "set outcome " + id, Err: err}
	}
	if _, err := d.db.Exec(`UPDATE approval_records SET evidence_json=? WHERE id=?`, string(raw), id); err != nil {
		return Fault{Op: "set outcome " + id, Err: err}
	}
	return nil
}
