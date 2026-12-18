package store

import (
	"database/sql"
	"strings"
)

// UserQuestion statuses (D46, P16 §2).
const (
	QuestionStatusPending   = "pending"
	QuestionStatusAnswered  = "answered"
	QuestionStatusCancelled = "cancelled"
	QuestionStatusTimedOut  = "timed_out"
	QuestionStatusExpired   = "expired"
)

// UserQuestion is a durable structured question raised by an agent via ask_user.
type UserQuestion struct {
	ID              string  `json:"id"` // uq_<seq>_<hex8>
	ThreadID        string  `json:"thread_id"`
	SessionID       string  `json:"session_id"`
	ClientRequestID *string `json:"client_request_id,omitempty"`
	QuestionsJSON   string  `json:"questions_json"`
	AnswersJSON     *string `json:"answers_json,omitempty"`
	Status          string  `json:"status"` // pending | answered | cancelled | timed_out | expired
	AnsweredBy      *string `json:"answered_by,omitempty"`
	CancelReason    *string `json:"cancel_reason,omitempty"`
	ExpiresAt       string  `json:"expires_at"`
	CreatedAt       string  `json:"created_at"`
	ResolvedAt      *string `json:"resolved_at,omitempty"`
}

// ThreadSendRecord records cross-thread message provenance (D46, P16 §3).
type ThreadSendRecord struct {
	ID              string  `json:"id"` // ts_<seq>_<hex8>
	SenderThreadID  string  `json:"sender_thread_id"`
	TargetThreadID  string  `json:"target_thread_id"`
	ClientRequestID *string `json:"client_request_id,omitempty"`
	Mode            string  `json:"mode"`     // auto | queue | steer | restart
	Delivery        string  `json:"delivery"` // started | queued | restarted
	TurnID          *string `json:"turn_id,omitempty"`
	MessageExcerpt  string  `json:"message_excerpt"`
	CreatedAt       string  `json:"created_at"`
}

const userQuestionCols = `id, thread_id, session_id, client_request_id, questions_json, answers_json, status, answered_by, cancel_reason, expires_at, created_at, resolved_at`

func scanUserQuestion(sc interface{ Scan(...any) error }) (UserQuestion, error) {
	var q UserQuestion
	var clientReq, answers, answeredBy, cancelReason, resolvedAt sql.NullString
	if err := sc.Scan(
		&q.ID, &q.ThreadID, &q.SessionID, &clientReq,
		&q.QuestionsJSON, &answers, &q.Status, &answeredBy, &cancelReason,
		&q.ExpiresAt, &q.CreatedAt, &resolvedAt,
	); err != nil {
		return UserQuestion{}, err
	}
	if clientReq.Valid {
		s := clientReq.String
		q.ClientRequestID = &s
	}
	if answers.Valid {
		s := answers.String
		q.AnswersJSON = &s
	}
	if answeredBy.Valid {
		s := answeredBy.String
		q.AnsweredBy = &s
	}
	if cancelReason.Valid {
		s := cancelReason.String
		q.CancelReason = &s
	}
	if resolvedAt.Valid {
		s := resolvedAt.String
		q.ResolvedAt = &s
	}
	return q, nil
}

// CreateUserQuestion inserts one pending user question row.
func (d *DB) CreateUserQuestion(q UserQuestion) (UserQuestion, error) {
	id, err := d.nextID("uq")
	if err != nil {
		return UserQuestion{}, Fault{Op: "mint user_question id", Err: err}
	}
	q.ID = id
	if q.Status == "" {
		q.Status = QuestionStatusPending
	}
	if q.CreatedAt == "" {
		q.CreatedAt = now()
	}
	var clientReq any
	if q.ClientRequestID != nil && strings.TrimSpace(*q.ClientRequestID) != "" {
		s := strings.TrimSpace(*q.ClientRequestID)
		q.ClientRequestID = &s
		clientReq = s
	}
	_, err = d.db.Exec(
		`INSERT INTO user_questions (`+userQuestionCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		q.ID, q.ThreadID, q.SessionID, clientReq,
		q.QuestionsJSON, q.AnswersJSON, q.Status, q.AnsweredBy, q.CancelReason,
		q.ExpiresAt, q.CreatedAt, q.ResolvedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return UserQuestion{}, Conflict("duplicate user_question client_request_id")
		}
		return UserQuestion{}, Fault{Op: "insert user_question", Err: err}
	}
	return q, nil
}

// GetUserQuestion returns one user question by ID.
func (d *DB) GetUserQuestion(id string) (UserQuestion, bool) {
	row := d.db.QueryRow(`SELECT `+userQuestionCols+` FROM user_questions WHERE id = ?`, id)
	q, err := scanUserQuestion(row)
	if err == sql.ErrNoRows {
		return UserQuestion{}, false
	}
	if err != nil {
		panic(Fault{Op: "get user_question " + id, Err: err})
	}
	return q, true
}

// GetUserQuestionByClientID returns an existing question matching (thread_id, client_request_id).
func (d *DB) GetUserQuestionByClientID(threadID, clientRequestID string) (UserQuestion, bool) {
	clientRequestID = strings.TrimSpace(clientRequestID)
	if clientRequestID == "" {
		return UserQuestion{}, false
	}
	row := d.db.QueryRow(
		`SELECT `+userQuestionCols+` FROM user_questions WHERE thread_id = ? AND client_request_id = ?`,
		threadID, clientRequestID,
	)
	q, err := scanUserQuestion(row)
	if err == sql.ErrNoRows {
		return UserQuestion{}, false
	}
	if err != nil {
		panic(Fault{Op: "get user_question by client id", Err: err})
	}
	return q, true
}

// ListUserQuestions returns questions for a thread: pending oldest-first, then
// resolved newest-first, capped at limit (default 50).
func (d *DB) ListUserQuestions(threadID string, limit int) []UserQuestion {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.db.Query(
		`SELECT `+userQuestionCols+` FROM user_questions
		 WHERE thread_id = ?
		 ORDER BY
		   CASE WHEN status = 'pending' THEN 0 ELSE 1 END ASC,
		   CASE WHEN status = 'pending' THEN created_at END ASC,
		   CASE WHEN status != 'pending' THEN COALESCE(resolved_at, created_at) END DESC,
		   id DESC
		 LIMIT ?`,
		threadID, limit,
	)
	if err != nil {
		panic(Fault{Op: "list user_questions " + threadID, Err: err})
	}
	defer rows.Close()
	out := []UserQuestion{}
	for rows.Next() {
		q, err := scanUserQuestion(rows)
		if err != nil {
			panic(Fault{Op: "scan user_question", Err: err})
		}
		out = append(out, q)
	}
	return out
}

// ListPendingUserQuestions returns all pending questions on a thread (or across
// all threads when threadID == ""), ordered oldest-first.
func (d *DB) ListPendingUserQuestions(threadID string) []UserQuestion {
	var (
		rows *sql.Rows
		err  error
	)
	if threadID == "" {
		rows, err = d.db.Query(
			`SELECT ` + userQuestionCols + ` FROM user_questions WHERE status = 'pending' ORDER BY created_at ASC, id ASC`,
		)
	} else {
		rows, err = d.db.Query(
			`SELECT `+userQuestionCols+` FROM user_questions WHERE thread_id = ? AND status = 'pending' ORDER BY created_at ASC, id ASC`,
			threadID,
		)
	}
	if err != nil {
		panic(Fault{Op: "list pending user_questions", Err: err})
	}
	defer rows.Close()
	out := []UserQuestion{}
	for rows.Next() {
		q, err := scanUserQuestion(rows)
		if err != nil {
			panic(Fault{Op: "scan pending user_question", Err: err})
		}
		out = append(out, q)
	}
	return out
}

// CountPendingUserQuestions returns the number of currently pending questions on a thread.
func (d *DB) CountPendingUserQuestions(threadID string) int {
	var n int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM user_questions WHERE thread_id = ? AND status = 'pending'`,
		threadID,
	).Scan(&n); err != nil {
		panic(Fault{Op: "count pending user_questions " + threadID, Err: err})
	}
	return n
}

// CountPendingUserQuestionsBatch returns pending question counts for multiple
// threads in chunked queries. Matches CountPendingUserQuestions semantics.
func (d *DB) CountPendingUserQuestionsBatch(threadIDs []string) map[string]int {
	out := map[string]int{}
	if len(threadIDs) == 0 {
		return out
	}
	const batchSize = 400
	for i := 0; i < len(threadIDs); i += batchSize {
		end := i + batchSize
		if end > len(threadIDs) {
			end = len(threadIDs)
		}
		chunk := threadIDs[i:end]
		args := make([]any, len(chunk))
		for j, tid := range chunk {
			args[j] = tid
		}
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		rows, err := d.db.Query(
			`SELECT thread_id, COUNT(*) FROM user_questions WHERE status = 'pending' AND thread_id IN (`+placeholders+`) GROUP BY thread_id`,
			args...,
		)
		if err != nil {
			panic(Fault{Op: "count pending user_questions batch", Err: err})
		}
		for rows.Next() {
			var tid string
			var n int
			if err := rows.Scan(&tid, &n); err != nil {
				rows.Close()
				panic(Fault{Op: "scan pending user_questions batch", Err: err})
			}
			out[tid] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			panic(Fault{Op: "count pending user_questions batch", Err: err})
		}
	}
	return out
}

// AnswerUserQuestion transitions pending -> answered via CAS.
func (d *DB) AnswerUserQuestion(id, answersJSON, answeredBy, resolvedAt string) (UserQuestion, error) {
	if resolvedAt == "" {
		resolvedAt = now()
	}
	res, err := d.db.Exec(
		`UPDATE user_questions
		 SET status = ?, answers_json = ?, answered_by = ?, resolved_at = ?
		 WHERE id = ? AND status = ?`,
		QuestionStatusAnswered, answersJSON, answeredBy, resolvedAt, id, QuestionStatusPending,
	)
	if err != nil {
		return UserQuestion{}, Fault{Op: "answer user_question " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		cur, ok := d.GetUserQuestion(id)
		if !ok {
			return UserQuestion{}, NotFound("user question " + id)
		}
		return UserQuestion{}, Conflict("user question " + id + " is already " + cur.Status)
	}
	q, _ := d.GetUserQuestion(id)
	return q, nil
}

// ResolveUserQuestionTerminal transitions pending -> cancelled | timed_out | expired via CAS.
func (d *DB) ResolveUserQuestionTerminal(id, status, reason, resolvedAt string) (UserQuestion, error) {
	if resolvedAt == "" {
		resolvedAt = now()
	}
	var reasonArg any
	if strings.TrimSpace(reason) != "" {
		reasonArg = strings.TrimSpace(reason)
	}
	res, err := d.db.Exec(
		`UPDATE user_questions
		 SET status = ?, cancel_reason = COALESCE(?, cancel_reason), resolved_at = ?
		 WHERE id = ? AND status = ?`,
		status, reasonArg, resolvedAt, id, QuestionStatusPending,
	)
	if err != nil {
		return UserQuestion{}, Fault{Op: "resolve user_question " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		cur, ok := d.GetUserQuestion(id)
		if !ok {
			return UserQuestion{}, NotFound("user question " + id)
		}
		return UserQuestion{}, Conflict("user question " + id + " is already " + cur.Status)
	}
	q, _ := d.GetUserQuestion(id)
	return q, nil
}

// --- thread_sends provenance ------------------------------------------------

const threadSendCols = `id, sender_thread_id, target_thread_id, client_request_id, mode, delivery, turn_id, message_excerpt, created_at`

func scanThreadSend(sc interface{ Scan(...any) error }) (ThreadSendRecord, error) {
	var r ThreadSendRecord
	var clientReq, turnID sql.NullString
	if err := sc.Scan(
		&r.ID, &r.SenderThreadID, &r.TargetThreadID, &clientReq,
		&r.Mode, &r.Delivery, &turnID, &r.MessageExcerpt, &r.CreatedAt,
	); err != nil {
		return ThreadSendRecord{}, err
	}
	if clientReq.Valid {
		s := clientReq.String
		r.ClientRequestID = &s
	}
	if turnID.Valid {
		s := turnID.String
		r.TurnID = &s
	}
	return r, nil
}

// CreateThreadSend inserts a durable cross-thread send provenance row.
func (d *DB) CreateThreadSend(r ThreadSendRecord) (ThreadSendRecord, error) {
	id, err := d.nextID("ts")
	if err != nil {
		return ThreadSendRecord{}, Fault{Op: "mint thread_send id", Err: err}
	}
	r.ID = id
	if r.CreatedAt == "" {
		r.CreatedAt = now()
	}
	var clientReq any
	if r.ClientRequestID != nil && strings.TrimSpace(*r.ClientRequestID) != "" {
		s := strings.TrimSpace(*r.ClientRequestID)
		r.ClientRequestID = &s
		clientReq = s
	}
	_, err = d.db.Exec(
		`INSERT INTO thread_sends (`+threadSendCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		r.ID, r.SenderThreadID, r.TargetThreadID, clientReq,
		r.Mode, r.Delivery, r.TurnID, r.MessageExcerpt, r.CreatedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ThreadSendRecord{}, Conflict("duplicate thread_send client_request_id")
		}
		return ThreadSendRecord{}, Fault{Op: "insert thread_send", Err: err}
	}
	return r, nil
}

// GetThreadSendByClientID returns an existing send matching (sender, target, client_request_id).
func (d *DB) GetThreadSendByClientID(senderThreadID, targetThreadID, clientRequestID string) (ThreadSendRecord, bool) {
	clientRequestID = strings.TrimSpace(clientRequestID)
	if clientRequestID == "" {
		return ThreadSendRecord{}, false
	}
	row := d.db.QueryRow(
		`SELECT `+threadSendCols+` FROM thread_sends WHERE sender_thread_id = ? AND target_thread_id = ? AND client_request_id = ?`,
		senderThreadID, targetThreadID, clientRequestID,
	)
	r, err := scanThreadSend(row)
	if err == sql.ErrNoRows {
		return ThreadSendRecord{}, false
	}
	if err != nil {
		panic(Fault{Op: "get thread_send by client id", Err: err})
	}
	return r, true
}

// ListThreadSends returns cross-thread sends received by targetThreadID, newest first.
func (d *DB) ListThreadSends(targetThreadID string, limit int) []ThreadSendRecord {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.db.Query(
		`SELECT `+threadSendCols+` FROM thread_sends WHERE target_thread_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		targetThreadID, limit,
	)
	if err != nil {
		panic(Fault{Op: "list thread_sends " + targetThreadID, Err: err})
	}
	defer rows.Close()
	out := []ThreadSendRecord{}
	for rows.Next() {
		r, err := scanThreadSend(rows)
		if err != nil {
			panic(Fault{Op: "scan thread_send", Err: err})
		}
		out = append(out, r)
	}
	return out
}
