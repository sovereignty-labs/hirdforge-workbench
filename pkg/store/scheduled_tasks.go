// P13 (D44) persistence: scheduled_tasks and scheduled_task_runs (schema v10).
//
// Strict D15 invariant: zero raw webhook URL tokens or HMAC signing secrets
// ever enter state.sqlite. Only webhook_token_hash (hex SHA-256) and
// webhook_keychain_account ("webhook/" || id) are persisted.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// Schedule types (P13 §1.1, §3.1).
const (
	ScheduleTypeInterval  = "interval"
	ScheduleTypeFixedTime = "fixed_time"
	ScheduleTypeWebhook   = "webhook"
)

// ScheduledTaskRun triggers (P13 §3.2).
const (
	ScheduleTriggerInterval  = "interval"
	ScheduleTriggerFixedTime = "fixed_time"
	ScheduleTriggerWebhook   = "webhook"
	ScheduleTriggerManual    = "manual"
)

// ScheduledTaskRun states (P13 §2.2).
const (
	ScheduleRunPending    = "pending"
	ScheduleRunDispatched = "dispatched"
	ScheduleRunSkipped    = "skipped"
	ScheduleRunFailed     = "failed"
)

// ScheduledTask is one durable recurring or webhook-triggered task.
type ScheduledTask struct {
	ID                  string  `json:"id"`
	ProjectID           string  `json:"project_id"`
	BoundThreadID       *string `json:"bound_thread_id,omitempty"`
	BindToCurrentThread bool    `json:"bind_to_current_thread"`
	ClientRequestID     *string `json:"client_request_id,omitempty"`
	Title               string  `json:"title"`
	Prompt              string  `json:"prompt"`
	ScheduleType        string  `json:"schedule_type"`
	ScheduleJSON        string  `json:"schedule_json"`
	Enabled             bool    `json:"enabled"`
	ModelOverride       *string `json:"model_override,omitempty"`
	EndpointID          *string `json:"endpoint_id,omitempty"`
	Effort              *string `json:"effort,omitempty"`
	AccessMode          string  `json:"access_mode"`
	HarnessID           string  `json:"harness_id"`
	// CreatedByThreadID snapshots the thread that created the task (v28,
	// Wave B1 / Audit #4 P0-1). Dispatch clamps the task's stale access_mode
	// against this thread's current mode; NULL on pre-v28 rows.
	CreatedByThreadID      *string `json:"created_by_thread_id,omitempty"`
	WebhookTokenHash       *string `json:"-"`
	WebhookSigHeader       *string `json:"webhook_sig_header,omitempty"`
	WebhookSigEncoding     *string `json:"webhook_sig_encoding,omitempty"`
	WebhookSigPrefix       *string `json:"webhook_sig_prefix,omitempty"`
	WebhookKeychainAccount *string `json:"-"`
	NextRunAt              *string `json:"next_run_at,omitempty"`
	LastRunAt              *string `json:"last_run_at,omitempty"`
	LastRunStatus          *string `json:"last_run_status,omitempty"`
	LastRunError           *string `json:"last_run_error,omitempty"`
	RunCount               int     `json:"run_count"`
	CreatedAt              string  `json:"created_at"`
	UpdatedAt              string  `json:"updated_at"`
}

// SignatureConfigured reports whether HMAC verification is active for this task.
func (t ScheduledTask) SignatureConfigured() bool {
	return t.WebhookKeychainAccount != nil && *t.WebhookKeychainAccount != "" &&
		t.WebhookSigHeader != nil && *t.WebhookSigHeader != ""
}

// WebhookMaxDeliveryAgeMinutes returns the task's configured webhook replay
// window, or 0 when unset (callers apply their own default). The value lives
// inside schedule_json; a malformed row reads as 0.
func (t ScheduledTask) WebhookMaxDeliveryAgeMinutes() int {
	var spec struct {
		MaxDeliveryAgeMinutes int `json:"maxDeliveryAgeMinutes"`
	}
	if json.Unmarshal([]byte(t.ScheduleJSON), &spec) != nil {
		return 0
	}
	return spec.MaxDeliveryAgeMinutes
}

// ScheduledTaskRun is one durable execution attempt of a ScheduledTask.
type ScheduledTaskRun struct {
	ID             string  `json:"id"`
	TaskID         string  `json:"task_id"`
	ProjectID      string  `json:"project_id"`
	ThreadID       *string `json:"thread_id,omitempty"`
	TurnID         *string `json:"turn_id,omitempty"`
	Trigger        string  `json:"trigger"`
	DedupeKey      string  `json:"dedupe_key"`
	State          string  `json:"state"`
	RenderedPrompt string  `json:"rendered_prompt"`
	Error          *string `json:"error,omitempty"`
	ScheduledFor   *string `json:"scheduled_for,omitempty"`
	CreatedAt      string  `json:"created_at"`
	DispatchedAt   *string `json:"dispatched_at,omitempty"`
}

const scheduledTaskCols = `id, project_id, bound_thread_id, bind_to_current_thread, client_request_id, title, prompt, schedule_type, schedule_json, enabled, model_override, endpoint_id, effort, access_mode, harness_id, webhook_token_hash, webhook_sig_header, webhook_sig_encoding, webhook_sig_prefix, webhook_keychain_account, next_run_at, last_run_at, last_run_status, last_run_error, run_count, created_at, updated_at, created_by_thread_id`

func scanScheduledTask(sc interface{ Scan(...any) error }) (ScheduledTask, error) {
	var t ScheduledTask
	var bindInt, enabledInt int
	var boundThread, clientReq, modelOverride, endpointID, effort sql.NullString
	var whHash, whHeader, whEnc, whPrefix, whKeychain sql.NullString
	var nextRun, lastRun, lastStatus, lastErr sql.NullString
	var createdBy sql.NullString

	if err := sc.Scan(
		&t.ID, &t.ProjectID, &boundThread, &bindInt, &clientReq,
		&t.Title, &t.Prompt, &t.ScheduleType, &t.ScheduleJSON, &enabledInt,
		&modelOverride, &endpointID, &effort, &t.AccessMode, &t.HarnessID,
		&whHash, &whHeader, &whEnc, &whPrefix, &whKeychain,
		&nextRun, &lastRun, &lastStatus, &lastErr, &t.RunCount,
		&t.CreatedAt, &t.UpdatedAt, &createdBy,
	); err != nil {
		return ScheduledTask{}, err
	}
	t.BindToCurrentThread = bindInt != 0
	t.CreatedByThreadID = nullStrPtr(createdBy)
	t.Enabled = enabledInt != 0
	setNullStr := func(ns sql.NullString, dst **string) {
		if ns.Valid {
			v := ns.String
			*dst = &v
		}
	}
	setNullStr(boundThread, &t.BoundThreadID)
	setNullStr(clientReq, &t.ClientRequestID)
	setNullStr(modelOverride, &t.ModelOverride)
	setNullStr(endpointID, &t.EndpointID)
	setNullStr(effort, &t.Effort)
	setNullStr(whHash, &t.WebhookTokenHash)
	setNullStr(whHeader, &t.WebhookSigHeader)
	setNullStr(whEnc, &t.WebhookSigEncoding)
	setNullStr(whPrefix, &t.WebhookSigPrefix)
	setNullStr(whKeychain, &t.WebhookKeychainAccount)
	setNullStr(nextRun, &t.NextRunAt)
	setNullStr(lastRun, &t.LastRunAt)
	setNullStr(lastStatus, &t.LastRunStatus)
	setNullStr(lastErr, &t.LastRunError)
	return t, nil
}

const scheduledRunCols = `id, task_id, project_id, thread_id, turn_id, trigger, dedupe_key, state, rendered_prompt, error, scheduled_for, created_at, dispatched_at`

func scanScheduledRun(sc interface{ Scan(...any) error }) (ScheduledTaskRun, error) {
	var r ScheduledTaskRun
	var threadID, turnID, errStr, schedFor, dispatchedAt sql.NullString
	if err := sc.Scan(
		&r.ID, &r.TaskID, &r.ProjectID, &threadID, &turnID,
		&r.Trigger, &r.DedupeKey, &r.State, &r.RenderedPrompt,
		&errStr, &schedFor, &r.CreatedAt, &dispatchedAt,
	); err != nil {
		return ScheduledTaskRun{}, err
	}
	if threadID.Valid {
		v := threadID.String
		r.ThreadID = &v
	}
	if turnID.Valid {
		v := turnID.String
		r.TurnID = &v
	}
	if errStr.Valid {
		v := errStr.String
		r.Error = &v
	}
	if schedFor.Valid {
		v := schedFor.String
		r.ScheduledFor = &v
	}
	if dispatchedAt.Valid {
		v := dispatchedAt.String
		r.DispatchedAt = &v
	}
	return r, nil
}

// NextScheduledTaskID mints a unique st_<seq>_<hex8> identifier up front so
// signed webhooks can stage their keychain entry under "webhook/<id>" before
// inserting the SQLite row.
func (d *DB) NextScheduledTaskID() (string, error) {
	return d.nextID("st")
}

// GetScheduledTaskByClientID returns an existing task matching (project_id, client_request_id).
func (d *DB) GetScheduledTaskByClientID(projectID, clientRequestID string) (ScheduledTask, bool) {
	trimmed := strings.TrimSpace(clientRequestID)
	if trimmed == "" {
		return ScheduledTask{}, false
	}
	t, err := scanScheduledTask(d.db.QueryRow(
		`SELECT `+scheduledTaskCols+` FROM scheduled_tasks WHERE project_id=? AND client_request_id=?`,
		projectID, trimmed,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledTask{}, false
	}
	if err != nil {
		panic(Fault{Op: "get scheduled task by client_request_id", Err: err})
	}
	return t, true
}

// CreateScheduledTask inserts a new scheduled task or returns an existing task
// when (project_id, client_request_id) matches (idempotency).
func (d *DB) CreateScheduledTask(task ScheduledTask) (ScheduledTask, bool, error) {
	if task.ClientRequestID != nil {
		trimmed := strings.TrimSpace(*task.ClientRequestID)
		if trimmed == "" {
			task.ClientRequestID = nil
		} else {
			task.ClientRequestID = &trimmed
			if existing, ok := d.GetScheduledTaskByClientID(task.ProjectID, trimmed); ok {
				return existing, true, nil
			}
		}
	}

	if task.ID == "" {
		id, err := d.nextID("st")
		if err != nil {
			return ScheduledTask{}, false, err
		}
		task.ID = id
	}
	if task.AccessMode == "" {
		task.AccessMode = "standard"
	}
	if task.HarnessID == "" {
		task.HarnessID = "native"
	}
	ts := now()
	if task.CreatedAt == "" {
		task.CreatedAt = ts
	}
	if task.UpdatedAt == "" {
		task.UpdatedAt = task.CreatedAt
	}

	_, err := d.db.Exec(
		`INSERT INTO scheduled_tasks (`+scheduledTaskCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		task.ID, task.ProjectID, nullStr(task.BoundThreadID), boolInt(task.BindToCurrentThread), nullStr(task.ClientRequestID),
		task.Title, task.Prompt, task.ScheduleType, task.ScheduleJSON, boolInt(task.Enabled),
		nullStr(task.ModelOverride), nullStr(task.EndpointID), nullStr(task.Effort), task.AccessMode, task.HarnessID,
		nullStr(task.WebhookTokenHash), nullStr(task.WebhookSigHeader), nullStr(task.WebhookSigEncoding), nullStr(task.WebhookSigPrefix), nullStr(task.WebhookKeychainAccount),
		nullStr(task.NextRunAt), nullStr(task.LastRunAt), nullStr(task.LastRunStatus), nullStr(task.LastRunError), task.RunCount,
		task.CreatedAt, task.UpdatedAt, nullStr(task.CreatedByThreadID),
	)
	if err != nil {
		if isUniqueViolation(err) && task.ClientRequestID != nil {
			if existing, ok := d.GetScheduledTaskByClientID(task.ProjectID, *task.ClientRequestID); ok {
				return existing, true, nil
			}
		}
		return ScheduledTask{}, false, Fault{Op: "create scheduled task", Err: err}
	}
	return task, false, nil
}

// GetScheduledTask returns a scheduled task by id.
func (d *DB) GetScheduledTask(id string) (ScheduledTask, bool) {
	t, err := scanScheduledTask(d.db.QueryRow(
		`SELECT `+scheduledTaskCols+` FROM scheduled_tasks WHERE id=?`,
		id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledTask{}, false
	}
	if err != nil {
		panic(Fault{Op: "get scheduled task " + id, Err: err})
	}
	return t, true
}

// GetScheduledTaskByWebhookHash looks up a webhook task by its SHA-256 token hash.
func (d *DB) GetScheduledTaskByWebhookHash(tokenHash string) (ScheduledTask, bool) {
	t, err := scanScheduledTask(d.db.QueryRow(
		`SELECT `+scheduledTaskCols+` FROM scheduled_tasks WHERE webhook_token_hash=?`,
		tokenHash,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledTask{}, false
	}
	if err != nil {
		panic(Fault{Op: "get scheduled task by webhook hash", Err: err})
	}
	return t, true
}

// ListScheduledTasks lists scheduled tasks for projectID (or all tasks when projectID == "").
func (d *DB) ListScheduledTasks(projectID string) []ScheduledTask {
	var (
		rows *sql.Rows
		err  error
	)
	if projectID == "" {
		rows, err = d.db.Query(`SELECT ` + scheduledTaskCols + ` FROM scheduled_tasks ORDER BY created_at ASC, id ASC`)
	} else {
		rows, err = d.db.Query(`SELECT `+scheduledTaskCols+` FROM scheduled_tasks WHERE project_id=? ORDER BY created_at ASC, id ASC`, projectID)
	}
	if err != nil {
		panic(Fault{Op: "list scheduled tasks", Err: err})
	}
	defer rows.Close()
	out := []ScheduledTask{}
	for rows.Next() {
		t, err := scanScheduledTask(rows)
		if err != nil {
			panic(Fault{Op: "list scheduled tasks", Err: err})
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list scheduled tasks", Err: err})
	}
	return out
}

// CountScheduledTasks returns (tasks in projectID, total tasks server-wide).
func (d *DB) CountScheduledTasks(projectID string) (int, int, error) {
	var projN, totalN int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM scheduled_tasks WHERE project_id=?`, projectID).Scan(&projN); err != nil {
		return 0, 0, Fault{Op: "count project scheduled tasks", Err: err}
	}
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM scheduled_tasks`).Scan(&totalN); err != nil {
		return 0, 0, Fault{Op: "count total scheduled tasks", Err: err}
	}
	return projN, totalN, nil
}

// UpdateScheduledTask persists editable fields and scheduling metadata of a task.
func (d *DB) UpdateScheduledTask(task ScheduledTask) (ScheduledTask, error) {
	if task.UpdatedAt == "" {
		task.UpdatedAt = now()
	}
	res, err := d.db.Exec(
		`UPDATE scheduled_tasks SET
			bound_thread_id=?, bind_to_current_thread=?, title=?, prompt=?,
			schedule_type=?, schedule_json=?, enabled=?,
			webhook_token_hash=?, webhook_sig_header=?, webhook_sig_encoding=?,
			webhook_sig_prefix=?, webhook_keychain_account=?,
			next_run_at=?, updated_at=?
		WHERE id=?`,
		nullStr(task.BoundThreadID), boolInt(task.BindToCurrentThread), task.Title, task.Prompt,
		task.ScheduleType, task.ScheduleJSON, boolInt(task.Enabled),
		nullStr(task.WebhookTokenHash), nullStr(task.WebhookSigHeader), nullStr(task.WebhookSigEncoding),
		nullStr(task.WebhookSigPrefix), nullStr(task.WebhookKeychainAccount),
		nullStr(task.NextRunAt), task.UpdatedAt,
		task.ID,
	)
	if err != nil {
		return ScheduledTask{}, Fault{Op: "update scheduled task " + task.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ScheduledTask{}, NotFound("scheduled task " + task.ID)
	}
	updated, ok := d.GetScheduledTask(task.ID)
	if !ok {
		return ScheduledTask{}, NotFound("scheduled task " + task.ID)
	}
	return updated, nil
}

// UpdateScheduledTaskBinding points a task at its bound thread (bound_thread_id
// + bind_to_current_thread) in one write — used by createScheduledTask when
// CreateScheduledThread spawns the task's dedicated kind="scheduled" thread
// after the task row already exists. Other fields are untouched.
func (d *DB) UpdateScheduledTaskBinding(id string, boundThreadID *string, bind bool) error {
	res, err := d.db.Exec(
		`UPDATE scheduled_tasks SET bound_thread_id=?, bind_to_current_thread=?, updated_at=? WHERE id=?`,
		nullStr(boundThreadID), boolInt(bind), now(), id,
	)
	if err != nil {
		return Fault{Op: "bind scheduled task " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("scheduled task " + id)
	}
	return nil
}

// DeleteScheduledTask removes the task row (historical scheduled_task_runs are
// kept for audit) and returns the removed row so the caller can delete any
// associated keychain entry.
func (d *DB) DeleteScheduledTask(id string) (ScheduledTask, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return ScheduledTask{}, Fault{Op: "delete scheduled task " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanScheduledTask(tx.QueryRow(`SELECT `+scheduledTaskCols+` FROM scheduled_tasks WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledTask{}, NotFound("scheduled task " + id)
	}
	if err != nil {
		return ScheduledTask{}, Fault{Op: "delete scheduled task " + id, Err: err}
	}
	if _, err := tx.Exec(`DELETE FROM scheduled_tasks WHERE id=?`, id); err != nil {
		return ScheduledTask{}, Fault{Op: "delete scheduled task " + id, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return ScheduledTask{}, Fault{Op: "commit delete scheduled task " + id, Err: err}
	}
	return existing, nil
}

// ListDueScheduledTasks returns enabled timer tasks whose next_run_at <= nowTS.
func (d *DB) ListDueScheduledTasks(nowTS string, limit int) []ScheduledTask {
	if limit <= 0 {
		limit = 32
	}
	rows, err := d.db.Query(
		`SELECT `+scheduledTaskCols+` FROM scheduled_tasks
		 WHERE enabled = 1 AND schedule_type IN (?, ?) AND next_run_at IS NOT NULL AND next_run_at <= ?
		 ORDER BY next_run_at ASC, id ASC LIMIT ?`,
		ScheduleTypeInterval, ScheduleTypeFixedTime, nowTS, limit,
	)
	if err != nil {
		panic(Fault{Op: "list due scheduled tasks", Err: err})
	}
	defer rows.Close()
	out := []ScheduledTask{}
	for rows.Next() {
		t, err := scanScheduledTask(rows)
		if err != nil {
			panic(Fault{Op: "list due scheduled tasks", Err: err})
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list due scheduled tasks", Err: err})
	}
	return out
}

// AdvanceOverdueScheduledTasks advances all enabled overdue timer tasks
// (next_run_at <= nowTS) strictly to the next future slot without creating
// catch-up runs (D44 §7.1: 0 catch-up on boot).
func (d *DB) AdvanceOverdueScheduledTasks(nowTS string, nextFn func(ScheduledTask) string) (int, error) {
	due := d.ListDueScheduledTasks(nowTS, 1000)
	advanced := 0
	for _, task := range due {
		nextSlot := nextFn(task)
		if nextSlot == "" {
			continue
		}
		res, err := d.db.Exec(
			`UPDATE scheduled_tasks SET next_run_at=?, updated_at=? WHERE id=? AND enabled=1 AND next_run_at=?`,
			nextSlot, nowTS, task.ID, *task.NextRunAt,
		)
		if err != nil {
			return advanced, Fault{Op: "advance overdue scheduled task " + task.ID, Err: err}
		}
		if n, _ := res.RowsAffected(); n > 0 {
			advanced++
		}
	}
	return advanced, nil
}

// ClaimScheduledTaskTick atomically advances next_run_at (CAS on
// expectedNextRun) and inserts one pending scheduled_task_runs row keyed by
// dedupe_key. Returns claimed=false if another worker already claimed this
// slot or the dedupe_key already exists.
func (d *DB) ClaimScheduledTaskTick(taskID, expectedNextRun, newNextRun string, run ScheduledTaskRun) (ScheduledTaskRun, bool, error) {
	runID, err := d.nextID("srn")
	if err != nil {
		return ScheduledTaskRun{}, false, err
	}
	run.ID = runID
	if run.State == "" {
		run.State = ScheduleRunPending
	}
	if run.CreatedAt == "" {
		run.CreatedAt = now()
	}

	tx, err := d.db.Begin()
	if err != nil {
		return ScheduledTaskRun{}, false, Fault{Op: "claim scheduled tick " + taskID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE scheduled_tasks SET next_run_at=?, updated_at=? WHERE id=? AND enabled=1 AND next_run_at=?`,
		newNextRun, run.CreatedAt, taskID, expectedNextRun,
	)
	if err != nil {
		return ScheduledTaskRun{}, false, Fault{Op: "advance scheduled task " + taskID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ScheduledTaskRun{}, false, nil
	}

	_, err = tx.Exec(
		`INSERT INTO scheduled_task_runs (`+scheduledRunCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		run.ID, run.TaskID, run.ProjectID, nullStr(run.ThreadID), nullStr(run.TurnID),
		run.Trigger, run.DedupeKey, run.State, run.RenderedPrompt,
		nullStr(run.Error), nullStr(run.ScheduledFor), run.CreatedAt, nullStr(run.DispatchedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			// Dedupe hit: commit next_run_at advance so the task moves forward,
			// without dispatching a duplicate run.
			if cerr := tx.Commit(); cerr != nil {
				return ScheduledTaskRun{}, false, Fault{Op: "commit dedupe advance " + taskID, Err: cerr}
			}
			return ScheduledTaskRun{}, false, nil
		}
		return ScheduledTaskRun{}, false, Fault{Op: "insert scheduled run " + taskID, Err: err}
	}

	if err := tx.Commit(); err != nil {
		return ScheduledTaskRun{}, false, Fault{Op: "commit claim scheduled tick " + taskID, Err: err}
	}
	return run, true, nil
}

// CreateScheduledTaskRun inserts a pending run for webhook or manual triggers.
// Returns created=false on a duplicate (task_id, dedupe_key).
func (d *DB) CreateScheduledTaskRun(run ScheduledTaskRun) (ScheduledTaskRun, bool, error) {
	runID, err := d.nextID("srn")
	if err != nil {
		return ScheduledTaskRun{}, false, err
	}
	run.ID = runID
	if run.State == "" {
		run.State = ScheduleRunPending
	}
	if run.CreatedAt == "" {
		run.CreatedAt = now()
	}

	_, err = d.db.Exec(
		`INSERT INTO scheduled_task_runs (`+scheduledRunCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		run.ID, run.TaskID, run.ProjectID, nullStr(run.ThreadID), nullStr(run.TurnID),
		run.Trigger, run.DedupeKey, run.State, run.RenderedPrompt,
		nullStr(run.Error), nullStr(run.ScheduledFor), run.CreatedAt, nullStr(run.DispatchedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return ScheduledTaskRun{}, false, nil
		}
		return ScheduledTaskRun{}, false, Fault{Op: "create scheduled task run", Err: err}
	}
	return run, true, nil
}

// ListPendingScheduledRuns returns all pending scheduled_task_runs across all
// tasks (used by startup recovery).
func (d *DB) ListPendingScheduledRuns() []ScheduledTaskRun {
	rows, err := d.db.Query(
		`SELECT `+scheduledRunCols+` FROM scheduled_task_runs WHERE state=? ORDER BY created_at ASC, id ASC`,
		ScheduleRunPending,
	)
	if err != nil {
		panic(Fault{Op: "list pending scheduled runs", Err: err})
	}
	defer rows.Close()
	out := []ScheduledTaskRun{}
	for rows.Next() {
		r, err := scanScheduledRun(rows)
		if err != nil {
			panic(Fault{Op: "list pending scheduled runs", Err: err})
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list pending scheduled runs", Err: err})
	}
	return out
}

// ListScheduledTaskRuns returns recent runs for taskID (newest first).
func (d *DB) ListScheduledTaskRuns(taskID string, limit int) []ScheduledTaskRun {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.db.Query(
		`SELECT `+scheduledRunCols+` FROM scheduled_task_runs WHERE task_id=? ORDER BY created_at DESC, id DESC LIMIT ?`,
		taskID, limit,
	)
	if err != nil {
		panic(Fault{Op: "list scheduled runs " + taskID, Err: err})
	}
	defer rows.Close()
	out := []ScheduledTaskRun{}
	for rows.Next() {
		r, err := scanScheduledRun(rows)
		if err != nil {
			panic(Fault{Op: "list scheduled runs " + taskID, Err: err})
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list scheduled runs " + taskID, Err: err})
	}
	return out
}

// MarkScheduledRunDispatched transitions a pending run to dispatched and
// updates the parent task's run stats atomically.
func (d *DB) MarkScheduledRunDispatched(runID, taskID, threadID, turnID, ts string) error {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return Fault{Op: "mark scheduled run dispatched " + runID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`UPDATE scheduled_task_runs SET state=?, thread_id=?, turn_id=?, error=NULL, dispatched_at=? WHERE id=?`,
		ScheduleRunDispatched, strPtr(threadID), strPtr(turnID), ts, runID,
	); err != nil {
		return Fault{Op: "mark scheduled run dispatched " + runID, Err: err}
	}
	if _, err := tx.Exec(
		`UPDATE scheduled_tasks SET last_run_at=?, last_run_status=?, last_run_error=NULL, run_count=run_count+1, updated_at=? WHERE id=?`,
		ts, ScheduleRunDispatched, ts, taskID,
	); err != nil {
		return Fault{Op: "update task stats dispatched " + taskID, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return Fault{Op: "commit mark scheduled run dispatched " + runID, Err: err}
	}
	return nil
}

// MarkScheduledRunSkipped transitions a pending run to skipped with a reason.
func (d *DB) MarkScheduledRunSkipped(runID, taskID, reason, ts string) error {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return Fault{Op: "mark scheduled run skipped " + runID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`UPDATE scheduled_task_runs SET state=?, error=?, dispatched_at=? WHERE id=?`,
		ScheduleRunSkipped, strPtr(reason), ts, runID,
	); err != nil {
		return Fault{Op: "mark scheduled run skipped " + runID, Err: err}
	}
	if _, err := tx.Exec(
		`UPDATE scheduled_tasks SET last_run_at=?, last_run_status=?, last_run_error=?, updated_at=? WHERE id=?`,
		ts, ScheduleRunSkipped, strPtr(reason), ts, taskID,
	); err != nil {
		return Fault{Op: "update task stats skipped " + taskID, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return Fault{Op: "commit mark scheduled run skipped " + runID, Err: err}
	}
	return nil
}

// MarkScheduledRunFailed transitions a pending run to failed with an error.
func (d *DB) MarkScheduledRunFailed(runID, taskID, errMsg, ts string) error {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return Fault{Op: "mark scheduled run failed " + runID, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`UPDATE scheduled_task_runs SET state=?, error=?, dispatched_at=? WHERE id=?`,
		ScheduleRunFailed, strPtr(errMsg), ts, runID,
	); err != nil {
		return Fault{Op: "mark scheduled run failed " + runID, Err: err}
	}
	if _, err := tx.Exec(
		`UPDATE scheduled_tasks SET last_run_at=?, last_run_status=?, last_run_error=?, updated_at=? WHERE id=?`,
		ts, ScheduleRunFailed, strPtr(errMsg), ts, taskID,
	); err != nil {
		return Fault{Op: "update task stats failed " + taskID, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return Fault{Op: "commit mark scheduled run failed " + runID, Err: err}
	}
	return nil
}

// PruneOldScheduledRuns deletes non-pending run history older than cutoffTS
// (D44 §7.3: 30-day retention).
func (d *DB) PruneOldScheduledRuns(cutoffTS string) (int64, error) {
	res, err := d.db.Exec(
		`DELETE FROM scheduled_task_runs WHERE state != ? AND created_at < ?`,
		ScheduleRunPending, cutoffTS,
	)
	if err != nil {
		return 0, Fault{Op: "prune old scheduled runs", Err: err}
	}
	n, _ := res.RowsAffected()
	return n, nil
}
