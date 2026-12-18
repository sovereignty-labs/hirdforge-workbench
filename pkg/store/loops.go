// Bounded loop runs (Phase 3 loop engine persistence):
//   - loop_runs: one row per loop run (kind, status, budget, stop reason)
//   - loop_iterations: the per-phase iteration log of a run
//
// LoopsSchemaDDL is exported so the schema migration in store.go can adopt it
// verbatim; EnsureLoopsSchema applies it idempotently so this layer is usable
// (and testable) before that wiring lands.
package store

import (
	"database/sql"
	"errors"
)

// LoopsSchemaDDL creates the loop tables and indexes. Every statement is
// idempotent (IF NOT EXISTS).
var LoopsSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS loop_runs (
		id                 TEXT PRIMARY KEY,
		thread_id          TEXT NOT NULL,
		kind               TEXT NOT NULL,
		status             TEXT NOT NULL,
		goal               TEXT NOT NULL DEFAULT '',
		verify_command     TEXT NOT NULL DEFAULT '',
		max_iterations     INTEGER NOT NULL,
		current_iteration  INTEGER NOT NULL DEFAULT 0,
		max_wall_clock_sec INTEGER NOT NULL DEFAULT 900,
		reason             TEXT NOT NULL DEFAULT '',
		created_at         TEXT NOT NULL,
		started_at         TEXT,
		finished_at        TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS loop_iterations (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		loop_id     TEXT NOT NULL,
		iteration   INTEGER NOT NULL,
		phase       TEXT NOT NULL,
		passed      INTEGER NOT NULL DEFAULT 0,
		summary     TEXT NOT NULL DEFAULT '',
		error       TEXT NOT NULL DEFAULT '',
		started_at  TEXT NOT NULL,
		finished_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_loop_runs_thread ON loop_runs(thread_id, created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_loop_iterations_loop ON loop_iterations(loop_id, iteration)`,
}

const defaultLoopWallClockSec = 900

// LoopRun is one persisted loop run.
type LoopRun struct {
	ID               string  `json:"id"`
	ThreadID         string  `json:"thread_id"`
	Kind             string  `json:"kind"`
	Status           string  `json:"status"`
	Goal             string  `json:"goal,omitempty"`
	VerifyCommand    string  `json:"verify_command,omitempty"`
	ReviewHarness    string  `json:"review_harness,omitempty"`
	ReviewModel      string  `json:"review_model,omitempty"`
	MaxIterations    int     `json:"max_iterations"`
	CurrentIteration int     `json:"current_iteration"`
	MaxWallClockSec  int     `json:"max_wall_clock_sec"`
	Reason           string  `json:"reason,omitempty"`
	CreatedAt        string  `json:"created_at"`
	StartedAt        *string `json:"started_at,omitempty"`
	FinishedAt       *string `json:"finished_at,omitempty"`
}

// LoopIteration is one persisted iteration phase of a loop run.
type LoopIteration struct {
	ID         int64  `json:"id"`
	LoopID     string `json:"loop_id"`
	Iteration  int    `json:"iteration"`
	Phase      string `json:"phase"`
	Passed     bool   `json:"passed"`
	Summary    string `json:"summary,omitempty"`
	Error      string `json:"error,omitempty"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
}

// EnsureLoopsSchema applies LoopsSchemaDDL idempotently.
func (d *DB) EnsureLoopsSchema() error {
	for _, stmt := range LoopsSchemaDDL {
		if _, err := d.db.Exec(stmt); err != nil {
			return Fault{Op: "ensure loops schema", Err: err}
		}
	}
	return nil
}

// CreateLoopRun inserts a run. An empty ID is minted, Status defaults to
// "pending", CreatedAt to now, MaxWallClockSec to 900. A duplicate ID is a
// Conflict.
func (d *DB) CreateLoopRun(r LoopRun) (LoopRun, error) {
	if r.ThreadID == "" || r.Kind == "" {
		return LoopRun{}, Conflict("loop run needs thread_id and kind")
	}
	if r.ID == "" {
		id, err := d.nextID("loop")
		if err != nil {
			return LoopRun{}, err
		}
		r.ID = id
	}
	if r.Status == "" {
		r.Status = "pending"
	}
	if r.CreatedAt == "" {
		r.CreatedAt = now()
	}
	if r.MaxWallClockSec <= 0 {
		r.MaxWallClockSec = defaultLoopWallClockSec
	}
	var exists int
	switch err := d.db.QueryRow(`SELECT 1 FROM loop_runs WHERE id = ?`, r.ID).Scan(&exists); {
	case err == nil:
		return LoopRun{}, Conflict("loop run " + r.ID + " already exists")
	case !errors.Is(err, sql.ErrNoRows):
		return LoopRun{}, Fault{Op: "create loop run", Err: err}
	}
	_, err := d.db.Exec(
		`INSERT INTO loop_runs (id, thread_id, kind, status, goal, verify_command, max_iterations,
			current_iteration, max_wall_clock_sec, reason, created_at, started_at, finished_at,
			review_harness, review_model)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ThreadID, r.Kind, r.Status, r.Goal, r.VerifyCommand, r.MaxIterations,
		r.CurrentIteration, r.MaxWallClockSec, r.Reason, r.CreatedAt, nullStr(r.StartedAt), nullStr(r.FinishedAt),
		r.ReviewHarness, r.ReviewModel,
	)
	if err != nil {
		return LoopRun{}, Fault{Op: "create loop run", Err: err}
	}
	return r, nil
}

// UpdateLoopRun sets a run's status, iteration counter, reason, and (when
// non-nil) finished_at. A missing run is NotFound.
func (d *DB) UpdateLoopRun(id, status string, currentIter int, reason string, finishedAt *string) error {
	res, err := d.db.Exec(
		`UPDATE loop_runs
		 SET status = ?, current_iteration = ?, reason = ?, finished_at = COALESCE(?, finished_at)
		 WHERE id = ?`,
		status, currentIter, reason, nullStr(finishedAt), id,
	)
	if err != nil {
		return Fault{Op: "update loop run", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("loop run " + id)
	}
	return nil
}

// InterruptStaleLoopRuns marks every loop run still pending or running as
// failed with reason and a finished_at stamp, and returns the affected rows
// (post-update). It is the startup recovery sweep: a loop lives in a goroutine
// that dies with the process, so any non-terminal row found at boot is an
// orphan that would otherwise read "running" forever.
func (d *DB) InterruptStaleLoopRuns(reason string) ([]LoopRun, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "interrupt stale loop runs", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`SELECT ` + loopRunCols + ` FROM loop_runs WHERE status IN ('pending', 'running') ORDER BY created_at ASC, rowid ASC`)
	if err != nil {
		return nil, Fault{Op: "interrupt stale loop runs query", Err: err}
	}
	var stale []LoopRun
	for rows.Next() {
		r, err := scanLoopRun(rows)
		if err != nil {
			_ = rows.Close()
			return nil, Fault{Op: "interrupt stale loop runs scan", Err: err}
		}
		stale = append(stale, r)
	}
	if err := rows.Close(); err != nil {
		return nil, Fault{Op: "interrupt stale loop runs scan", Err: err}
	}
	if len(stale) == 0 {
		return nil, nil
	}
	finished := now()
	for i := range stale {
		if _, err := tx.Exec(
			`UPDATE loop_runs SET status = 'failed', reason = ?, finished_at = ? WHERE id = ?`,
			reason, finished, stale[i].ID); err != nil {
			return nil, Fault{Op: "interrupt stale loop runs update", Err: err}
		}
		stale[i].Status = "failed"
		stale[i].Reason = reason
		stale[i].FinishedAt = &finished
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "interrupt stale loop runs commit", Err: err}
	}
	return stale, nil
}

const loopRunCols = `id, thread_id, kind, status, goal, verify_command, max_iterations,
	current_iteration, max_wall_clock_sec, reason, created_at, started_at, finished_at, review_harness, review_model`

type rowScanner interface{ Scan(dest ...any) error }

func scanLoopRun(s rowScanner) (LoopRun, error) {
	var r LoopRun
	var started, finished sql.NullString
	if err := s.Scan(&r.ID, &r.ThreadID, &r.Kind, &r.Status, &r.Goal, &r.VerifyCommand, &r.MaxIterations,
		&r.CurrentIteration, &r.MaxWallClockSec, &r.Reason, &r.CreatedAt, &started, &finished, &r.ReviewHarness, &r.ReviewModel); err != nil {
		return LoopRun{}, err
	}
	if started.Valid {
		r.StartedAt = &started.String
	}
	if finished.Valid {
		r.FinishedAt = &finished.String
	}
	return r, nil
}

// GetLoopRun returns one run; a missing run is NotFound.
func (d *DB) GetLoopRun(id string) (LoopRun, error) {
	r, err := scanLoopRun(d.db.QueryRow(`SELECT `+loopRunCols+` FROM loop_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return LoopRun{}, NotFound("loop run " + id)
	}
	if err != nil {
		return LoopRun{}, Fault{Op: "get loop run", Err: err}
	}
	return r, nil
}

// ListLoopRuns returns a thread's runs, newest first. limit <= 0 means 50.
func (d *DB) ListLoopRuns(threadID string, limit int) ([]LoopRun, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.db.Query(
		`SELECT `+loopRunCols+` FROM loop_runs WHERE thread_id = ?
		 ORDER BY created_at DESC, rowid DESC LIMIT ?`, threadID, limit)
	if err != nil {
		return nil, Fault{Op: "list loop runs", Err: err}
	}
	defer rows.Close()
	out := []LoopRun{}
	for rows.Next() {
		r, err := scanLoopRun(rows)
		if err != nil {
			return nil, Fault{Op: "scan loop run", Err: err}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, Fault{Op: "list loop runs", Err: err}
	}
	return out, nil
}

// AppendLoopIteration records one iteration phase. The parent run must exist
// (NotFound otherwise) so orphan rows can't accumulate.
func (d *DB) AppendLoopIteration(it LoopIteration) error {
	if it.StartedAt == "" {
		it.StartedAt = now()
	}
	if it.FinishedAt == "" {
		it.FinishedAt = it.StartedAt
	}
	passed := 0
	if it.Passed {
		passed = 1
	}
	res, err := d.db.Exec(
		`INSERT INTO loop_iterations (loop_id, iteration, phase, passed, summary, error, started_at, finished_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM loop_runs WHERE id = ?)`,
		it.LoopID, it.Iteration, it.Phase, passed, it.Summary, it.Error, it.StartedAt, it.FinishedAt, it.LoopID,
	)
	if err != nil {
		return Fault{Op: "append loop iteration", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("loop run " + it.LoopID)
	}
	return nil
}

// ListLoopIterations returns a run's iteration log in order.
func (d *DB) ListLoopIterations(loopID string) ([]LoopIteration, error) {
	rows, err := d.db.Query(
		`SELECT id, loop_id, iteration, phase, passed, summary, error, started_at, finished_at
		 FROM loop_iterations WHERE loop_id = ? ORDER BY iteration ASC, id ASC`, loopID)
	if err != nil {
		return nil, Fault{Op: "list loop iterations", Err: err}
	}
	defer rows.Close()
	out := []LoopIteration{}
	for rows.Next() {
		var it LoopIteration
		var passed int
		if err := rows.Scan(&it.ID, &it.LoopID, &it.Iteration, &it.Phase, &passed, &it.Summary, &it.Error,
			&it.StartedAt, &it.FinishedAt); err != nil {
			return nil, Fault{Op: "scan loop iteration", Err: err}
		}
		it.Passed = passed != 0
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, Fault{Op: "list loop iterations", Err: err}
	}
	return out, nil
}

// DeleteThreadLoops removes every loop run (and its iterations) of a thread,
// atomically. Deleting nothing is not an error.
func (d *DB) DeleteThreadLoops(threadID string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return Fault{Op: "delete thread loops", Err: err}
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(
		`DELETE FROM loop_iterations WHERE loop_id IN (SELECT id FROM loop_runs WHERE thread_id = ?)`, threadID); err != nil {
		return Fault{Op: "delete thread loop iterations", Err: err}
	}
	if _, err := tx.Exec(`DELETE FROM loop_runs WHERE thread_id = ?`, threadID); err != nil {
		return Fault{Op: "delete thread loop runs", Err: err}
	}
	if err := tx.Commit(); err != nil {
		return Fault{Op: "delete thread loops", Err: err}
	}
	return nil
}
