package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ChildTask is the durable async child-task record (D41, P11 §3): what a
// `task` call creates, and what `task_status` and `task_cancel` read. It is
// the parent's handle on a child that keeps running after the tool call
// returned — the record outlives the call, the session, and the process, so
// a restart does not orphan a child the parent can no longer name.
//
// The child is still a real thread + session (Phase 5's shape is unchanged);
// this row is the linkage plus the state machine's persisted state, not a
// second execution engine. ChildThreadID/ChildSessionID are on the record
// because cancel and status must address the child after the parent's call is
// gone — a handle that only lived in the tool call would be a handle after a
// restart in name only.
type ChildTask struct {
	ID              string `json:"id"` // ct_<seq>_<hex8>
	ParentThreadID  string `json:"parent_thread_id"`
	ParentSessionID string `json:"parent_session_id"`
	ProjectID       string `json:"project_id"`
	ChildThreadID   string `json:"child_thread_id"`
	ChildSessionID  string `json:"child_session_id,omitempty"`
	Prompt          string `json:"prompt"`
	State           string `json:"state"` // queued | running | done | cancelled | failed
	Result          string `json:"result,omitempty"`
	Model           string `json:"model,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	WorktreePath    string `json:"worktree_path"`
	Branch          string `json:"branch"`
	StoppedBy       string `json:"stopped_by,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`

	// v18 (P7.1): structured delegation & handoff fields.
	SquadRole    string   `json:"squad_role,omitempty"`
	HarnessID    string   `json:"harness_id,omitempty"`
	CommitSHA    string   `json:"commit_sha,omitempty"`
	FilesChanged []string `json:"files_changed,omitempty"`

	// v19 (P9.1): durable child-apply state — the parent HEAD an operator
	// apply landed (the last cherry-picked commit) and when. Empty = never
	// applied through the apply path.
	AppliedSHA string `json:"applied_sha,omitempty"`
	AppliedAt  string `json:"applied_at,omitempty"`
}

// The state machine (P11 §2, load-bearing). queued → running → done |
// cancelled | failed; queued → cancelled when cancel beats the start;
// queued → failed when session start fails or a restart settles an unstarted
// child. done/cancelled/failed are terminal: no transition out of them, ever.
const (
	ChildTaskQueued    = "queued"
	ChildTaskRunning   = "running"
	ChildTaskDone      = "done"
	ChildTaskCancelled = "cancelled"
	ChildTaskFailed    = "failed"
)

// ChildTaskTerminal reports whether a state is terminal.
func ChildTaskTerminal(state string) bool {
	return state == ChildTaskDone || state == ChildTaskCancelled || state == ChildTaskFailed
}

// ChildTaskActive counts against the parent's concurrency cap (P11 §7.1):
// a child that has not reached a terminal state is still holding a slot.
func ChildTaskActive(state string) bool {
	return state == ChildTaskQueued || state == ChildTaskRunning
}

// validChildTaskTransition encodes the §2 state-machine edges. Enforcing it
// here keeps illegal edges (e.g. queued→done, running→queued, terminal→anything,
// or unknown state names) out of the durable store regardless of caller.
func validChildTaskTransition(from, to string) bool {
	switch from {
	case ChildTaskQueued:
		return to == ChildTaskRunning || to == ChildTaskCancelled || to == ChildTaskFailed
	case ChildTaskRunning:
		return to == ChildTaskDone || to == ChildTaskCancelled || to == ChildTaskFailed
	default:
		return false
	}
}

// ChildTaskTransition carries the fields a state change may also write. A nil
// field is left as stored; only the fields the transition actually knows about
// are written, so a late transition cannot blank out evidence an earlier one
// recorded.
type ChildTaskTransition struct {
	ChildSessionID *string
	Model          *string
	Endpoint       *string
	Result         *string
	StoppedBy      *string
	HarnessID      *string
	CommitSHA      *string
	// FilesChanged: nil leaves the stored value; non-nil writes a JSON array
	// (an empty non-nil slice writes `[]`).
	FilesChanged *[]string
}

const childTaskCols = `id, parent_thread_id, parent_session_id, project_id, child_thread_id, child_session_id, prompt, state, result, model, endpoint, worktree_path, branch, stopped_by, created_at, updated_at, squad_role, harness_id, commit_sha, files_changed_json, applied_sha, applied_at`

// ErrMalformedFilesChanged marks a scan whose ONLY defect is an undecodable
// files_changed_json. scanChildTask still returns the otherwise-complete
// record (FilesChanged nil) alongside it so recovery can settle the row and
// free its concurrency slot instead of leaving it active forever.
var ErrMalformedFilesChanged = fmt.Errorf("malformed files_changed_json")

func scanChildTask(sc interface{ Scan(...any) error }) (ChildTask, error) {
	var c ChildTask
	var childSes, result, model, endpoint, stopped, squadRole, harnessID, commitSHA, filesJSON, appliedSHA, appliedAt sql.NullString
	if err := sc.Scan(&c.ID, &c.ParentThreadID, &c.ParentSessionID, &c.ProjectID,
		&c.ChildThreadID, &childSes, &c.Prompt, &c.State, &result, &model, &endpoint,
		&c.WorktreePath, &c.Branch, &stopped, &c.CreatedAt, &c.UpdatedAt,
		&squadRole, &harnessID, &commitSHA, &filesJSON, &appliedSHA, &appliedAt); err != nil {
		return ChildTask{}, err
	}
	if childSes.Valid {
		v := childSes.String
		c.ChildSessionID = v
	}
	if result.Valid {
		v := result.String
		c.Result = v
	}
	if model.Valid {
		v := model.String
		c.Model = v
	}
	if endpoint.Valid {
		v := endpoint.String
		c.Endpoint = v
	}
	if stopped.Valid {
		v := stopped.String
		c.StoppedBy = v
	}
	c.SquadRole = squadRole.String
	c.HarnessID = harnessID.String
	c.CommitSHA = commitSHA.String
	c.AppliedSHA = appliedSHA.String
	c.AppliedAt = appliedAt.String
	if filesJSON.Valid && filesJSON.String != "" {
		if err := json.Unmarshal([]byte(filesJSON.String), &c.FilesChanged); err != nil {
			c.FilesChanged = nil
			return c, fmt.Errorf("child task %s: %w: %v", c.ID, ErrMalformedFilesChanged, err)
		}
	}
	return c, nil
}

// CreateChildTask inserts the record in its initial `queued` state (P11 §1:
// `task` returns {taskId, state:"queued"} — the row exists before the child
// session does, so a spawn that dies mid-start is still a record the parent
// can see and cancel). The id is minted here (ct_<seq>_<hex8>, the same shape
// as every other kind) and both timestamps are stamped.
func (d *DB) CreateChildTask(c ChildTask) (ChildTask, error) {
	id, err := d.nextID("ct")
	if err != nil {
		return ChildTask{}, err
	}
	c.ID = id
	if c.State == "" {
		c.State = ChildTaskQueued
	}
	c.CreatedAt = now()
	c.UpdatedAt = c.CreatedAt
	var filesJSON any
	if c.FilesChanged != nil {
		b, merr := json.Marshal(c.FilesChanged)
		if merr != nil {
			return ChildTask{}, Fault{Op: "create child task", Err: merr}
		}
		filesJSON = string(b)
	}
	_, err = d.db.Exec(`INSERT INTO child_tasks(id,parent_thread_id,parent_session_id,project_id,child_thread_id,child_session_id,prompt,state,result,model,endpoint,worktree_path,branch,stopped_by,created_at,updated_at,squad_role,harness_id,commit_sha,files_changed_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.ParentThreadID, c.ParentSessionID, c.ProjectID, c.ChildThreadID,
		nullStr(strPtr(c.ChildSessionID)), c.Prompt, c.State,
		nullStr(strPtr(c.Result)), nullStr(strPtr(c.Model)),
		nullStr(strPtr(c.Endpoint)), c.WorktreePath, c.Branch,
		nullStr(strPtr(c.StoppedBy)), c.CreatedAt, c.UpdatedAt,
		nullStr(strPtr(c.SquadRole)), nullStr(strPtr(c.HarnessID)),
		nullStr(strPtr(c.CommitSHA)), filesJSON)
	if err != nil {
		return ChildTask{}, Fault{Op: "create child task", Err: err}
	}
	return c, nil
}

// GetChildTask returns one record by id.
func (d *DB) GetChildTask(id string) (ChildTask, bool) {
	row := d.db.QueryRow(`SELECT `+childTaskCols+` FROM child_tasks WHERE id=?`, id)
	c, err := scanChildTask(row)
	if err == sql.ErrNoRows {
		return ChildTask{}, false
	}
	if err != nil {
		panic(Fault{Op: "get child task " + id, Err: err})
	}
	return c, true
}

// GetChildTaskSafe is GetChildTask for settlement paths that must still be
// able to close a row whose files_changed_json is corrupt: in that case it
// returns the otherwise-intact record (ok=true, FilesChanged nil) together
// with an error wrapping ErrMalformedFilesChanged. Any other scan failure
// returns ok=false with the error.
func (d *DB) GetChildTaskSafe(id string) (ChildTask, bool, error) {
	row := d.db.QueryRow(`SELECT `+childTaskCols+` FROM child_tasks WHERE id=?`, id)
	c, err := scanChildTask(row)
	if err == sql.ErrNoRows {
		return ChildTask{}, false, nil
	}
	if err != nil {
		if errors.Is(err, ErrMalformedFilesChanged) {
			return c, true, err
		}
		return ChildTask{}, false, err
	}
	return c, true, nil
}

// GetChildTaskByChildThread returns the most recent child_task record whose
// child_thread_id matches the given thread ID. Malformed files_changed_json
// degrades to FilesChanged=nil while preserving the rest of the record.
func (d *DB) GetChildTaskByChildThread(childThreadID string) (ChildTask, bool) {
	row := d.db.QueryRow(`SELECT `+childTaskCols+` FROM child_tasks WHERE child_thread_id=? ORDER BY created_at DESC, id DESC LIMIT 1`, childThreadID)
	c, err := scanChildTask(row)
	if err == sql.ErrNoRows {
		return ChildTask{}, false
	}
	if err != nil {
		if errors.Is(err, ErrMalformedFilesChanged) {
			return c, true
		}
		panic(Fault{Op: "get child task by child thread " + childThreadID, Err: err})
	}
	return c, true
}

// ListChildTasks returns a parent's child tasks in creation order (oldest
// first — the order the parent spawned them in).
func (d *DB) ListChildTasks(parentThreadID string) []ChildTask {
	return d.queryChildTasks(`SELECT `+childTaskCols+` FROM child_tasks WHERE parent_thread_id=? ORDER BY created_at, id`, parentThreadID)
}

// ListChildTasksByState returns every record in one state — the recovery path
// reads queued/running to settle what a restart left mid-flight.
func (d *DB) ListChildTasksByState(state string) []ChildTask {
	return d.queryChildTasks(`SELECT `+childTaskCols+` FROM child_tasks WHERE state=? ORDER BY created_at, id`, state)
}

// ListChildTasksByStateSafe is ListChildTasksByState for the startup recovery
// path: a row that fails to scan (e.g. a corrupt files_changed_json) is
// reported in errs — never skipped silently — and the remaining healthy rows
// are still returned, so one bad row cannot panic and block server startup.
// A row whose ONLY defect is a corrupt files_changed_json is returned too
// (FilesChanged nil) so recovery can settle it and free its cap slot.
// A failure of the query itself is returned as the sole error.
func (d *DB) ListChildTasksByStateSafe(state string) ([]ChildTask, []error) {
	return d.queryChildTasksSafe("state "+state, `SELECT `+childTaskCols+` FROM child_tasks WHERE state=? ORDER BY created_at, id`, state)
}

// ListChildTasksByParentSafe is ListChildTasks for read paths that must not
// 500 on one bad row (GET /threads/{id}/tasks): a row whose only defect is a
// corrupt files_changed_json is still returned (FilesChanged nil) and its
// error is reported in errs; an unscannable row is reported and skipped.
func (d *DB) ListChildTasksByParentSafe(parentThreadID string) ([]ChildTask, []error) {
	return d.queryChildTasksSafe("parent "+parentThreadID, `SELECT `+childTaskCols+` FROM child_tasks WHERE parent_thread_id=? ORDER BY created_at, id`, parentThreadID)
}

func (d *DB) queryChildTasksSafe(what, q string, args ...any) ([]ChildTask, []error) {
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, []error{fmt.Errorf("list child tasks (%s): %w", what, err)}
	}
	defer rows.Close()
	out := []ChildTask{}
	var errs []error
	for rows.Next() {
		c, err := scanChildTask(rows)
		if err != nil {
			errs = append(errs, err)
			// Only a files_changed_json decode failure leaves a usable
			// record; any other scan failure has nothing to return.
			if !errors.Is(err, ErrMalformedFilesChanged) {
				continue
			}
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		errs = append(errs, fmt.Errorf("list child tasks (%s): %w", what, err))
	}
	return out, errs
}

func (d *DB) queryChildTasks(q string, args ...any) []ChildTask {
	rows, err := d.db.Query(q, args...)
	if err != nil {
		panic(Fault{Op: "list child tasks", Err: err})
	}
	defer rows.Close()
	out := []ChildTask{}
	for rows.Next() {
		c, err := scanChildTask(rows)
		if err != nil {
			panic(Fault{Op: "list child tasks", Err: err})
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list child tasks", Err: err})
	}
	return out
}

// CountActiveChildTasks is the concurrency cap's read (P11 §7.1): how many of
// the parent's children are still queued or running. It is a store read, not
// an in-memory counter, so the cap holds across a restart and across two
// parent sessions on the same thread.
func (d *DB) CountActiveChildTasks(parentThreadID string) int {
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM child_tasks WHERE parent_thread_id=? AND state IN (?,?)`,
		parentThreadID, ChildTaskQueued, ChildTaskRunning).Scan(&n); err != nil {
		panic(Fault{Op: "count child tasks " + parentThreadID, Err: err})
	}
	return n
}

// TransitionChildTask is the record's state change: a compare-and-set on the
// state it is expected to be in, exactly like DecideDecision's CAS on
// status='pending'. Two writers racing for one child (the supervisor and a
// cancel, or a supervisor and the timeout watchdog) resolve in the DB: the
// first wins, the second gets Conflict, and the record never lands in two
// terminal states. An unknown id is NotFound.
//
// The caller supplies the from-state; illegal transitions (including any exit
// from a terminal state, skipping running to done, or rewinding running to
// queued) are refused here rather than left to callers.
func (d *DB) TransitionChildTask(id, fromState, toState string, upd ChildTaskTransition) (ChildTask, error) {
	if ChildTaskTerminal(fromState) {
		return ChildTask{}, Conflict("child task " + id + " is terminal in state " + fromState)
	}
	if !validChildTaskTransition(fromState, toState) {
		return ChildTask{}, Conflict("child task " + id + " cannot transition " + fromState + " -> " + toState)
	}
	set := []string{"state=?", "updated_at=?"}
	args := []any{toState, now()}
	for _, f := range []struct {
		col string
		val *string
	}{
		{"child_session_id", upd.ChildSessionID},
		{"model", upd.Model},
		{"endpoint", upd.Endpoint},
		{"result", upd.Result},
		{"stopped_by", upd.StoppedBy},
		{"harness_id", upd.HarnessID},
		{"commit_sha", upd.CommitSHA},
	} {
		if f.val != nil {
			set = append(set, f.col+"=?")
			args = append(args, *f.val)
		}
	}
	if upd.FilesChanged != nil {
		files := *upd.FilesChanged
		if files == nil {
			files = []string{}
		}
		b, merr := json.Marshal(files)
		if merr != nil {
			return ChildTask{}, Fault{Op: "transition child task " + id, Err: merr}
		}
		set = append(set, "files_changed_json=?")
		args = append(args, string(b))
	}
	args = append(args, id, fromState)
	res, err := d.db.Exec(`UPDATE child_tasks SET `+strings.Join(set, ", ")+` WHERE id=? AND state=?`, args...)
	if err != nil {
		return ChildTask{}, Fault{Op: "transition child task " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM child_tasks WHERE id=?`, id).Scan(&exists); err != nil {
			return ChildTask{}, Fault{Op: "transition child task " + id, Err: err}
		}
		if exists == 0 {
			return ChildTask{}, NotFound("child task " + id)
		}
		return ChildTask{}, Conflict("child task " + id + " is no longer in state " + fromState)
	}
	row := d.db.QueryRow(`SELECT `+childTaskCols+` FROM child_tasks WHERE id=?`, id)
	c, err := scanChildTask(row)
	if err != nil {
		return ChildTask{}, Fault{Op: "transition child task " + id, Err: err}
	}
	return c, nil
}

// MarkChildTaskApplied records a landed operator apply (P9.1): the parent HEAD
// the cherry-pick produced and the time. It is a plain write on a done record
// (apply is only ever offered for done tasks) and never changes state; a later
// apply overwrites the pair (the record holds the most recent landing). An
// unknown id is NotFound.
func (d *DB) MarkChildTaskApplied(id, appliedSHA string) (ChildTask, error) {
	ts := now()
	res, err := d.db.Exec(`UPDATE child_tasks SET applied_sha=?, applied_at=?, updated_at=? WHERE id=?`,
		appliedSHA, ts, ts, id)
	if err != nil {
		return ChildTask{}, Fault{Op: "mark child task applied " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ChildTask{}, NotFound("child task " + id)
	}
	c, ok, gerr := d.GetChildTaskSafe(id)
	if !ok {
		if gerr == nil {
			gerr = fmt.Errorf("row vanished after update")
		}
		return ChildTask{}, Fault{Op: "mark child task applied " + id, Err: gerr}
	}
	// A malformed files_changed_json (gerr wraps ErrMalformedFilesChanged) is
	// not this write's concern: the applied columns landed and the record is
	// otherwise intact.
	return c, nil
}

// PruneChildTasks enforces the result TTL (P11 §7.3): a terminal record whose
// updated_at is older than the TTL is deleted, and the count is returned so
// the sweep is reportable rather than silent. Active records are never
// touched, however old — a child that has run for a week is still running,
// and deleting its record would strand it.
func (d *DB) PruneChildTasks(ttl time.Duration) (int, error) {
	cutoff := time.Now().UTC().Add(-ttl).Format(time.RFC3339)
	res, err := d.db.Exec(`DELETE FROM child_tasks WHERE state IN (?,?,?) AND updated_at < ?`,
		ChildTaskDone, ChildTaskCancelled, ChildTaskFailed, cutoff)
	if err != nil {
		return 0, Fault{Op: "prune child tasks", Err: err}
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, Fault{Op: "prune child tasks", Err: err}
	}
	return int(n), nil
}
