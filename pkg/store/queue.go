package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// QueuedMessage modes and statuses (D49, P19).
const (
	QueueModeQueue = "queue"
	QueueModeSteer = "steer"

	QueueStatusPending   = "pending"
	QueueStatusDelivered = "delivered"
	QueueStatusCancelled = "cancelled"
)

// QueuedMessage is one durable, editable follow-up message waiting on a thread.
type QueuedMessage struct {
	ID        string `json:"id"` // qm_<seq>_<hex8>
	ThreadID  string `json:"thread_id"`
	Position  int    `json:"position"`
	Text      string `json:"text"`
	Mode      string `json:"mode"`   // queue | steer
	Status    string `json:"status"` // pending | delivered | cancelled
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

const queuedMessageCols = `id, thread_id, position, text, mode, status, created_at, updated_at`

func scanQueuedMessage(sc interface{ Scan(...any) error }) (QueuedMessage, error) {
	var q QueuedMessage
	if err := sc.Scan(&q.ID, &q.ThreadID, &q.Position, &q.Text, &q.Mode, &q.Status, &q.CreatedAt, &q.UpdatedAt); err != nil {
		return QueuedMessage{}, err
	}
	return q, nil
}

// EnqueueMessage appends a pending follow-up message to a thread's durable queue.
func (d *DB) EnqueueMessage(threadID, text, mode string) (QueuedMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return QueuedMessage{}, fmt.Errorf("queued message text is required")
	}
	if mode == "" {
		mode = QueueModeQueue
	}
	if mode != QueueModeQueue && mode != QueueModeSteer {
		return QueuedMessage{}, fmt.Errorf("invalid queue mode %q", mode)
	}
	id, err := d.nextID("qm")
	if err != nil {
		return QueuedMessage{}, err
	}
	ts := now()

	tx, err := d.db.Begin()
	if err != nil {
		return QueuedMessage{}, Fault{Op: "enqueue message", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	var maxPos sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(position) FROM queued_messages WHERE thread_id=? AND status=?`, threadID, QueueStatusPending).Scan(&maxPos); err != nil {
		return QueuedMessage{}, Fault{Op: "enqueue message max pos", Err: err}
	}
	pos := 1
	if maxPos.Valid {
		pos = int(maxPos.Int64) + 1
	}
	qm := QueuedMessage{
		ID:        id,
		ThreadID:  threadID,
		Position:  pos,
		Text:      text,
		Mode:      mode,
		Status:    QueueStatusPending,
		CreatedAt: ts,
		UpdatedAt: ts,
	}
	if _, err := tx.Exec(
		`INSERT INTO queued_messages(id, thread_id, position, text, mode, status, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		qm.ID, qm.ThreadID, qm.Position, qm.Text, qm.Mode, qm.Status, qm.CreatedAt, qm.UpdatedAt,
	); err != nil {
		return QueuedMessage{}, Fault{Op: "enqueue message insert", Err: err}
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, Fault{Op: "enqueue message commit", Err: err}
	}
	return qm, nil
}

// ListQueuedMessages returns queued messages for a thread ordered by position ASC, created_at ASC.
// When includeAll is false, only status='pending' rows are returned.
func (d *DB) ListQueuedMessages(threadID string, includeAll bool) []QueuedMessage {
	q := `SELECT ` + queuedMessageCols + ` FROM queued_messages WHERE thread_id=?`
	var args []any
	args = append(args, threadID)
	if !includeAll {
		q += ` AND status=?`
		args = append(args, QueueStatusPending)
	}
	q += ` ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, position ASC, created_at ASC, id ASC`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		panic(Fault{Op: "list queued messages", Err: err})
	}
	defer rows.Close()
	out := []QueuedMessage{}
	for rows.Next() {
		item, err := scanQueuedMessage(rows)
		if err != nil {
			panic(Fault{Op: "list queued messages scan", Err: err})
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list queued messages rows", Err: err})
	}
	return out
}

// GetQueuedMessage looks up one queued message by id.
func (d *DB) GetQueuedMessage(id string) (QueuedMessage, bool) {
	row := d.db.QueryRow(`SELECT `+queuedMessageCols+` FROM queued_messages WHERE id=?`, id)
	qm, err := scanQueuedMessage(row)
	if err == sql.ErrNoRows {
		return QueuedMessage{}, false
	}
	if err != nil {
		panic(Fault{Op: "get queued message " + id, Err: err})
	}
	return qm, true
}

// EditQueuedMessage updates text on a pending queued message.
func (d *DB) EditQueuedMessage(threadID, id, text string) (QueuedMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return QueuedMessage{}, fmt.Errorf("text is required")
	}
	cur, ok := d.GetQueuedMessage(id)
	if !ok || cur.ThreadID != threadID {
		return QueuedMessage{}, NotFound("queued message " + id)
	}
	if cur.Status != QueueStatusPending {
		return QueuedMessage{}, Conflict("queued message " + id + " is already " + cur.Status)
	}
	ts := now()
	res, err := d.db.Exec(
		`UPDATE queued_messages SET text=?, updated_at=? WHERE id=? AND thread_id=? AND status=?`,
		text, ts, id, threadID, QueueStatusPending,
	)
	if err != nil {
		return QueuedMessage{}, Fault{Op: "edit queued message " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return QueuedMessage{}, Conflict("queued message " + id + " is no longer pending")
	}
	cur.Text = text
	cur.UpdatedAt = ts
	return cur, nil
}

// CancelQueuedMessage transitions a pending queued message to cancelled (CAS).
func (d *DB) CancelQueuedMessage(threadID, id string) (QueuedMessage, error) {
	cur, ok := d.GetQueuedMessage(id)
	if !ok || cur.ThreadID != threadID {
		return QueuedMessage{}, NotFound("queued message " + id)
	}
	if cur.Status != QueueStatusPending {
		return QueuedMessage{}, Conflict("queued message " + id + " is already " + cur.Status)
	}
	ts := now()
	res, err := d.db.Exec(
		`UPDATE queued_messages SET status=?, updated_at=? WHERE id=? AND thread_id=? AND status=?`,
		QueueStatusCancelled, ts, id, threadID, QueueStatusPending,
	)
	if err != nil {
		return QueuedMessage{}, Fault{Op: "cancel queued message " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return QueuedMessage{}, Conflict("queued message " + id + " is no longer pending")
	}
	cur.Status = QueueStatusCancelled
	cur.UpdatedAt = ts
	return cur, nil
}

// PromoteQueuedMessageToSteer switches a pending queued message to mode='steer'.
func (d *DB) PromoteQueuedMessageToSteer(threadID, id string) (QueuedMessage, error) {
	cur, ok := d.GetQueuedMessage(id)
	if !ok || cur.ThreadID != threadID {
		return QueuedMessage{}, NotFound("queued message " + id)
	}
	if cur.Status != QueueStatusPending {
		return QueuedMessage{}, Conflict("queued message " + id + " is already " + cur.Status)
	}
	ts := now()
	res, err := d.db.Exec(
		`UPDATE queued_messages SET mode=?, updated_at=? WHERE id=? AND thread_id=? AND status=?`,
		QueueModeSteer, ts, id, threadID, QueueStatusPending,
	)
	if err != nil {
		return QueuedMessage{}, Fault{Op: "promote queued message " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return QueuedMessage{}, Conflict("queued message " + id + " is no longer pending")
	}
	cur.Mode = QueueModeSteer
	cur.UpdatedAt = ts
	return cur, nil
}

// ReorderQueuedMessages reorders pending queued messages for a thread atomically.
// Every id in orderedIDs must exist, belong to threadID, and be pending.
// Any remaining pending items not listed in orderedIDs keep their relative order after them.
func (d *DB) ReorderQueuedMessages(threadID string, orderedIDs []string) ([]QueuedMessage, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "reorder queued messages", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT `+queuedMessageCols+` FROM queued_messages WHERE thread_id=? AND status=? ORDER BY position ASC, created_at ASC, id ASC`,
		threadID, QueueStatusPending,
	)
	if err != nil {
		return nil, Fault{Op: "reorder queued messages list", Err: err}
	}
	byID := map[string]QueuedMessage{}
	var existingOrder []string
	for rows.Next() {
		qm, err := scanQueuedMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, Fault{Op: "reorder queued messages scan", Err: err}
		}
		byID[qm.ID] = qm
		existingOrder = append(existingOrder, qm.ID)
	}
	_ = rows.Close()

	seen := map[string]bool{}
	finalOrder := make([]string, 0, len(existingOrder))
	for _, id := range orderedIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		if _, ok := byID[id]; !ok {
			return nil, NotFound("pending queued message " + id)
		}
		seen[id] = true
		finalOrder = append(finalOrder, id)
	}
	for _, id := range existingOrder {
		if !seen[id] {
			finalOrder = append(finalOrder, id)
		}
	}

	ts := now()
	out := make([]QueuedMessage, 0, len(finalOrder))
	for i, id := range finalOrder {
		pos := i + 1
		if _, err := tx.Exec(
			`UPDATE queued_messages SET position=?, updated_at=? WHERE id=? AND thread_id=? AND status=?`,
			pos, ts, id, threadID, QueueStatusPending,
		); err != nil {
			return nil, Fault{Op: "reorder queued messages update", Err: err}
		}
		qm := byID[id]
		qm.Position = pos
		qm.UpdatedAt = ts
		out = append(out, qm)
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "reorder queued messages commit", Err: err}
	}
	return out, nil
}

// DrainSteerQueuedMessages atomically transitions all pending mode='steer'
// messages for threadID to delivered and returns them in queue order.
func (d *DB) DrainSteerQueuedMessages(threadID string) ([]QueuedMessage, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, Fault{Op: "drain steer queued messages", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT `+queuedMessageCols+` FROM queued_messages WHERE thread_id=? AND status=? AND mode=? ORDER BY position ASC, created_at ASC, id ASC`,
		threadID, QueueStatusPending, QueueModeSteer,
	)
	if err != nil {
		return nil, Fault{Op: "drain steer queued messages query", Err: err}
	}
	var out []QueuedMessage
	for rows.Next() {
		qm, err := scanQueuedMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, Fault{Op: "drain steer queued messages scan", Err: err}
		}
		out = append(out, qm)
	}
	_ = rows.Close()
	if len(out) == 0 {
		return nil, nil
	}
	ts := now()
	delivered := make([]QueuedMessage, 0, len(out))
	for i := range out {
		res, err := tx.Exec(
			`UPDATE queued_messages SET status=?, updated_at=? WHERE id=? AND status=?`,
			QueueStatusDelivered, ts, out[i].ID, QueueStatusPending,
		)
		if err != nil {
			return nil, Fault{Op: "drain steer queued messages update", Err: err}
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			// Row was cancelled/edited/claimed concurrently — CAS skips it cleanly.
			continue
		}
		out[i].Status = QueueStatusDelivered
		out[i].UpdatedAt = ts
		delivered = append(delivered, out[i])
	}
	if err := tx.Commit(); err != nil {
		return nil, Fault{Op: "drain steer queued messages commit", Err: err}
	}
	return delivered, nil
}

// PopNextQueuedMessage atomically claims the first pending queued message
// (ordered by position ASC) as delivered and returns it. Used when a turn
// finishes cleanly to kick off the next follow-up turn while leaving later
// queued items editable.
func (d *DB) PopNextQueuedMessage(threadID string) (QueuedMessage, bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "pop next queued message", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(
		`SELECT `+queuedMessageCols+` FROM queued_messages WHERE thread_id=? AND status=? ORDER BY position ASC, created_at ASC, id ASC LIMIT 1`,
		threadID, QueueStatusPending,
	)
	qm, err := scanQueuedMessage(row)
	if err == sql.ErrNoRows {
		return QueuedMessage{}, false, nil
	}
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "pop next queued message scan", Err: err}
	}
	ts := now()
	res, err := tx.Exec(
		`UPDATE queued_messages SET status=?, updated_at=? WHERE id=? AND status=?`,
		QueueStatusDelivered, ts, qm.ID, QueueStatusPending,
	)
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "pop next queued message update", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return QueuedMessage{}, false, nil
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, false, Fault{Op: "pop next queued message commit", Err: err}
	}
	qm.Status = QueueStatusDelivered
	qm.UpdatedAt = ts
	return qm, true, nil
}

// ClaimQueuedMessageByID atomically marks one specific pending queued message
// delivered and returns it (as stored at claim time, so an edit that landed
// after the caller peeked is visible in the returned Text). ok=false means the
// message is no longer pending (cancelled, delivered elsewhere) or does not
// exist — the caller must treat that as an explicit error, never fall back to
// popping a different item.
func (d *DB) ClaimQueuedMessageByID(id string) (QueuedMessage, bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "claim queued message by id", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	ts := now()
	res, err := tx.Exec(
		`UPDATE queued_messages SET status=?, updated_at=? WHERE id=? AND status=?`,
		QueueStatusDelivered, ts, id, QueueStatusPending,
	)
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "claim queued message by id update", Err: err}
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return QueuedMessage{}, false, nil
	}
	qm, err := scanQueuedMessage(tx.QueryRow(
		`SELECT `+queuedMessageCols+` FROM queued_messages WHERE id=?`, id))
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "claim queued message by id scan", Err: err}
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, false, Fault{Op: "claim queued message by id commit", Err: err}
	}
	return qm, true, nil
}

// RestoreQueuedMessagePending atomically flips a delivered queued message back
// to pending (graceful shutdown: an item popped just before the server began
// draining, whose follow-up turn the launch then refused, must survive the
// restart as pending rather than stay delivered and be lost). ok=false means
// the row was not delivered (already pending, cancelled, or missing) and is
// left untouched.
func (d *DB) RestoreQueuedMessagePending(id string) (QueuedMessage, bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "restore queued message pending", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE queued_messages SET status=?, updated_at=? WHERE id=? AND status=?`,
		QueueStatusPending, now(), id, QueueStatusDelivered,
	)
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "restore queued message pending update", Err: err}
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return QueuedMessage{}, false, nil
	}
	qm, err := scanQueuedMessage(tx.QueryRow(
		`SELECT `+queuedMessageCols+` FROM queued_messages WHERE id=?`, id))
	if err != nil {
		return QueuedMessage{}, false, Fault{Op: "restore queued message pending scan", Err: err}
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, false, Fault{Op: "restore queued message pending commit", Err: err}
	}
	return qm, true, nil
}

// CancelAllPendingQueuedMessages cancels every pending queued message on a
// thread (called on thread archive or delete).
func (d *DB) CancelAllPendingQueuedMessages(threadID string) (int, error) {
	res, err := d.db.Exec(
		`UPDATE queued_messages SET status=?, updated_at=? WHERE thread_id=? AND status=?`,
		QueueStatusCancelled, now(), threadID, QueueStatusPending,
	)
	if err != nil {
		return 0, Fault{Op: "cancel all pending queued messages", Err: err}
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CountPendingQueuedMessages returns the pending follow-up queue count for one thread.
func (d *DB) CountPendingQueuedMessages(threadID string) int {
	var n int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM queued_messages WHERE thread_id=? AND status=?`,
		threadID, QueueStatusPending,
	).Scan(&n); err != nil {
		panic(Fault{Op: "count pending queued messages", Err: err})
	}
	return n
}

// PendingQueuedMessageCounts returns thread_id -> pending count across all threads.
func (d *DB) PendingQueuedMessageCounts() map[string]int {
	rows, err := d.db.Query(`SELECT thread_id, COUNT(*) FROM queued_messages WHERE status=? GROUP BY thread_id`, QueueStatusPending)
	if err != nil {
		panic(Fault{Op: "pending queued message counts", Err: err})
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var tid string
		var n int
		if err := rows.Scan(&tid, &n); err != nil {
			panic(Fault{Op: "pending queued message counts scan", Err: err})
		}
		out[tid] = n
	}
	return out
}
