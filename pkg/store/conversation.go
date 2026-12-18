// Package store — the Phase 9 conversation objects (Task 9.2 schema, Task
// 9.3 accessors): inference_endpoints, turns, and messages. The thread is
// the conversation unit; a turn is one operator prompt plus the loop until
// the agent yields, and messages are the durable user/assistant transcript.
//
// These accessors are on *DB (not the Store interface): the server programs
// against *DB directly, and the in-memory reference store does not host
// conversations.
package store

import (
	"database/sql"
)

// InferenceEndpoint is a connected OpenAI-compatible endpoint (Task 9.2
// schema; Task 9.4 populates it). AuthRef is a keychain account (or the
// "none" sentinel when the endpoint needs no key) — never the key itself;
// the key lives in the OS keychain, never in SQLite.
type InferenceEndpoint struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	BaseURL    string  `json:"base_url"`
	AuthRef    string  `json:"auth_ref"`
	CreatedAt  string  `json:"created_at"`
	ArchivedAt *string `json:"archived_at"`
}

// TurnReceiptFile summarizes one file changed during a turn (Wave 3.7 PR 3).
type TurnReceiptFile struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Status    string `json:"status"` // "M" | "A" | "D" | "R" | "?"
}

// TurnReceiptChecks captures verifiable check/test command evidence from the turn.
// Counts are populated ONLY when parsed from clear structured test output.
type TurnReceiptChecks struct {
	Status      string `json:"status"` // "passed" | "failed" | "none"
	Summary     string `json:"summary"`
	PassedCount *int   `json:"passed_count,omitempty"`
	FailedCount *int   `json:"failed_count,omitempty"`
	ToolCallID  string `json:"tool_call_id,omitempty"`
}

// TurnReceipt is the concise, verifiable 1-glance summary persisted for a
// completed coding turn and streamed on its terminal done event.
type TurnReceipt struct {
	Files          []TurnReceiptFile `json:"files"`
	TotalFiles     int               `json:"total_files"`
	TotalAdditions int               `json:"total_additions"`
	TotalDeletions int               `json:"total_deletions"`
	ElapsedMS      int64             `json:"elapsed_ms"`
	Model          string            `json:"model,omitempty"`
	EndpointLabel  string            `json:"endpoint_label,omitempty"`
	WorktreeHead   string            `json:"worktree_head,omitempty"`
	Attribution    string            `json:"attribution"` // "turn_delta" | "worktree_changes"
	Incomplete     bool              `json:"incomplete,omitempty"`
	Checks         TurnReceiptChecks `json:"checks"`
}

// Turn is one operator prompt plus the loop until the agent yields (Task
// 9.2 schema; Task 9.3 runs it). The thread's selectors are snapshotted onto
// the turn at start — a later PATCH to the thread does not mutate a running
// turn. State is running | finished | error | stopped.
type Turn struct {
	ID         string  `json:"id"`
	ThreadID   string  `json:"thread_id"`
	SessionID  *string `json:"session_id"`
	EndpointID string  `json:"endpoint_id"` // NOT NULL; "" while no endpoint is selected
	Model      string  `json:"model"`
	Effort     *string `json:"effort"`
	AccessMode string  `json:"access_mode"`
	State      string  `json:"state"`
	StartedAt  string  `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	// What ran the turn (D40): the harness id and version, and the
	// harness's own stop reason when it reported one. Nil on pre-5 turns.
	HarnessID      *string `json:"harness_id"`
	HarnessVersion *string `json:"harness_version"`
	StopReason     *string `json:"stop_reason"`
	// HarnessRoute is how this turn's side effects reached the client:
	// "asked" (the harness asked, Workbench answered, the harness performed
	// it) or "routed" (Workbench performed it through TurnIO.Decide and its
	// own client call). Nil when the turn recorded no gate evidence — a
	// pre-6 turn, a turn that made no effect, or a harness that cannot tell.
	// Internal evidence for the harness guarantee (H4), not on the wire.
	HarnessRoute *string `json:"-"`
}

// Message is one user/assistant transcript row (Task 9.2 schema; Task 9.3
// persists it). Tool activity is NOT a message row — it stays on the WS
// stream and the events log. AttachmentsJSON is [{"id","name","mime","path"}]
// or null (Task 9.5 populates it).
type Message struct {
	ID              string  `json:"id"`
	ThreadID        string  `json:"thread_id"`
	TurnID          string  `json:"turn_id"`
	Role            string  `json:"role"` // user | assistant
	Text            string  `json:"text"`
	AttachmentsJSON *string `json:"attachments_json"`
	CreatedAt       string  `json:"created_at"`
}

// --- inference_endpoints ------------------------------------------------------

const endpointCols = `id, name, base_url, auth_ref, created_at, archived_at`

func scanEndpoint(sc interface{ Scan(...any) error }) (InferenceEndpoint, error) {
	var ep InferenceEndpoint
	var archived sql.NullString
	if err := sc.Scan(&ep.ID, &ep.Name, &ep.BaseURL, &ep.AuthRef, &ep.CreatedAt, &archived); err != nil {
		return InferenceEndpoint{}, err
	}
	if archived.Valid {
		s := archived.String
		ep.ArchivedAt = &s
	}
	return ep, nil
}

// CreateEndpoint mints an endpoint id (e_<seq>_<hex8>) and records the row.
// AuthRef is stored verbatim — the caller is responsible for it being a
// keychain account or "none", never a secret.
func (d *DB) CreateEndpoint(ep InferenceEndpoint) (InferenceEndpoint, error) {
	id, err := d.nextID("e")
	if err != nil {
		return InferenceEndpoint{}, err
	}
	ep.ID = id
	ep.CreatedAt = now()
	_, err = d.db.Exec(`INSERT INTO inference_endpoints(id,name,base_url,auth_ref,created_at,archived_at) VALUES(?,?,?,?,?,?)`,
		ep.ID, ep.Name, ep.BaseURL, ep.AuthRef, ep.CreatedAt, nullStr(ep.ArchivedAt))
	if err != nil {
		return InferenceEndpoint{}, Fault{Op: "create endpoint", Err: err}
	}
	return ep, nil
}

func (d *DB) ListEndpoints() []InferenceEndpoint {
	rows, err := d.db.Query(`SELECT ` + endpointCols + ` FROM inference_endpoints ORDER BY created_at, id`)
	if err != nil {
		panic(Fault{Op: "list endpoints", Err: err})
	}
	defer rows.Close()
	out := []InferenceEndpoint{}
	for rows.Next() {
		ep, err := scanEndpoint(rows)
		if err != nil {
			panic(Fault{Op: "list endpoints", Err: err})
		}
		out = append(out, ep)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list endpoints", Err: err})
	}
	return out
}

func (d *DB) GetEndpoint(id string) (InferenceEndpoint, bool) {
	row := d.db.QueryRow(`SELECT `+endpointCols+` FROM inference_endpoints WHERE id=?`, id)
	ep, err := scanEndpoint(row)
	if err == sql.ErrNoRows {
		return InferenceEndpoint{}, false
	}
	if err != nil {
		panic(Fault{Op: "get endpoint " + id, Err: err})
	}
	return ep, true
}

func (d *DB) UpdateEndpoint(ep InferenceEndpoint) error {
	res, err := d.db.Exec(`UPDATE inference_endpoints SET name=?, base_url=?, auth_ref=?, archived_at=? WHERE id=?`,
		ep.Name, ep.BaseURL, ep.AuthRef, nullStr(ep.ArchivedAt), ep.ID)
	if err != nil {
		return Fault{Op: "update endpoint " + ep.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("endpoint " + ep.ID)
	}
	return nil
}

func (d *DB) ArchiveEndpoint(id string) error {
	ep, ok := d.GetEndpoint(id)
	if !ok {
		return NotFound("endpoint " + id)
	}
	if ep.ArchivedAt != nil {
		return Conflict("endpoint " + id + " is already archived")
	}
	if _, err := d.db.Exec(`UPDATE inference_endpoints SET archived_at=? WHERE id=?`, now(), id); err != nil {
		return Fault{Op: "archive endpoint " + id, Err: err}
	}
	return nil
}

// --- turns ---------------------------------------------------------------------

const turnCols = `id, thread_id, session_id, endpoint_id, model, effort, access_mode, state, started_at, finished_at, harness_id, harness_version, stop_reason, harness_route`

func scanTurn(sc interface{ Scan(...any) error }) (Turn, error) {
	var t Turn
	var sessionID, effort, started, finished, harnessID, harnessVersion, stopReason, harnessRoute sql.NullString
	if err := sc.Scan(&t.ID, &t.ThreadID, &sessionID, &t.EndpointID, &t.Model, &effort, &t.AccessMode, &t.State, &started, &finished, &harnessID, &harnessVersion, &stopReason, &harnessRoute); err != nil {
		return Turn{}, err
	}
	t.HarnessID = nullToPtr(harnessID)
	t.HarnessVersion = nullToPtr(harnessVersion)
	t.StopReason = nullToPtr(stopReason)
	t.HarnessRoute = nullToPtr(harnessRoute)
	if sessionID.Valid {
		s := sessionID.String
		t.SessionID = &s
	}
	if effort.Valid {
		s := effort.String
		t.Effort = &s
	}
	if started.Valid {
		t.StartedAt = started.String
	}
	if finished.Valid {
		s := finished.String
		t.FinishedAt = &s
	}
	return t, nil
}

// CreateTurn mints a turn id (u_<seq>_<hex8>) and records the row in its
// initial running state. The caller snapshots the thread's selectors onto the
// turn before calling; started_at is set here.
func (d *DB) CreateTurn(t Turn) (Turn, error) {
	id, err := d.nextID("u")
	if err != nil {
		return Turn{}, err
	}
	t.ID = id
	t.StartedAt = now()
	_, err = d.db.Exec(`INSERT INTO turns(id,thread_id,session_id,endpoint_id,model,effort,access_mode,state,started_at,finished_at,harness_id,harness_version,stop_reason,harness_route) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.ThreadID, nullStr(t.SessionID), t.EndpointID, t.Model, nullStr(t.Effort), t.AccessMode, t.State, t.StartedAt, nullStr(t.FinishedAt), nullStr(t.HarnessID), nullStr(t.HarnessVersion), nullStr(t.StopReason), nullStr(t.HarnessRoute))
	if err != nil {
		return Turn{}, Fault{Op: "create turn", Err: err}
	}
	return t, nil
}

func (d *DB) UpdateTurn(t Turn) error {
	res, err := d.db.Exec(`UPDATE turns SET session_id=?, endpoint_id=?, model=?, effort=?, access_mode=?, state=?, started_at=?, finished_at=?, harness_id=?, harness_version=?, stop_reason=?, harness_route=? WHERE id=?`,
		nullStr(t.SessionID), t.EndpointID, t.Model, nullStr(t.Effort), t.AccessMode, t.State, t.StartedAt, nullStr(t.FinishedAt), nullStr(t.HarnessID), nullStr(t.HarnessVersion), nullStr(t.StopReason), nullStr(t.HarnessRoute), t.ID)
	if err != nil {
		return Fault{Op: "update turn " + t.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("turn " + t.ID)
	}
	return nil
}

func (d *DB) GetTurn(id string) (Turn, bool) {
	row := d.db.QueryRow(`SELECT `+turnCols+` FROM turns WHERE id=?`, id)
	t, err := scanTurn(row)
	if err == sql.ErrNoRows {
		return Turn{}, false
	}
	if err != nil {
		panic(Fault{Op: "get turn " + id, Err: err})
	}
	return t, true
}

// ListTurns returns the thread's turns, creation-ordered.
func (d *DB) ListTurns(threadID string) []Turn {
	rows, err := d.db.Query(`SELECT `+turnCols+` FROM turns WHERE thread_id=? ORDER BY started_at ASC, rowid ASC`, threadID)
	if err != nil {
		panic(Fault{Op: "list turns " + threadID, Err: err})
	}
	defer rows.Close()
	out := []Turn{}
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			panic(Fault{Op: "list turns " + threadID, Err: err})
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list turns " + threadID, Err: err})
	}
	return out
}

// ListRecentFinishedTurnsByHarness returns a harness's newest finished turns,
// newest first, at most limit of them (H4 measures a guarantee over exactly
// such a window). A turn with no harness_id — every pre-5 turn, and the native
// loop's — matches no plugin harness, and the native guarantee is not measured
// from rows at all (it holds by construction).
func (d *DB) ListRecentFinishedTurnsByHarness(harnessID string, limit int) []Turn {
	rows, err := d.db.Query(`SELECT `+turnCols+` FROM turns WHERE harness_id=? AND state='finished' ORDER BY started_at DESC, rowid DESC LIMIT ?`, harnessID, limit)
	if err != nil {
		panic(Fault{Op: "list finished turns for harness " + harnessID, Err: err})
	}
	defer rows.Close()
	out := []Turn{}
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			panic(Fault{Op: "list finished turns for harness " + harnessID, Err: err})
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list finished turns for harness " + harnessID, Err: err})
	}
	return out
}

// --- messages --------------------------------------------------------------------

const messageCols = `id, thread_id, turn_id, role, text, attachments_json, created_at`

func scanMessage(sc interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var attachments sql.NullString
	if err := sc.Scan(&m.ID, &m.ThreadID, &m.TurnID, &m.Role, &m.Text, &attachments, &m.CreatedAt); err != nil {
		return Message{}, err
	}
	if attachments.Valid {
		s := attachments.String
		m.AttachmentsJSON = &s
	}
	return m, nil
}

// CreateMessage mints a message id (m_<seq>_<hex8>) and records the row.
func (d *DB) CreateMessage(m Message) (Message, error) {
	id, err := d.nextID("m")
	if err != nil {
		return Message{}, err
	}
	m.ID = id
	m.CreatedAt = now()
	_, err = d.db.Exec(`INSERT INTO messages(id,thread_id,turn_id,role,text,attachments_json,created_at) VALUES(?,?,?,?,?,?,?)`,
		m.ID, m.ThreadID, m.TurnID, m.Role, m.Text, nullStr(m.AttachmentsJSON), m.CreatedAt)
	if err != nil {
		return Message{}, Fault{Op: "create message", Err: err}
	}
	return m, nil
}

// ListMessages returns the thread's transcript, creation-ordered (the reload
// order: user/assistant pairs in the order the turns ran).
func (d *DB) ListMessages(threadID string) []Message {
	rows, err := d.db.Query(`SELECT `+messageCols+` FROM messages WHERE thread_id=? ORDER BY created_at ASC, rowid ASC`, threadID)
	if err != nil {
		panic(Fault{Op: "list messages " + threadID, Err: err})
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			panic(Fault{Op: "list messages " + threadID, Err: err})
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list messages " + threadID, Err: err})
	}
	return out
}

// ListMessagesByTurn returns one turn's messages, creation-ordered.
func (d *DB) ListMessagesByTurn(turnID string) []Message {
	rows, err := d.db.Query(`SELECT `+messageCols+` FROM messages WHERE turn_id=? ORDER BY created_at ASC, rowid ASC`, turnID)
	if err != nil {
		panic(Fault{Op: "list messages for turn " + turnID, Err: err})
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			panic(Fault{Op: "list messages for turn " + turnID, Err: err})
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list messages for turn " + turnID, Err: err})
	}
	return out
}

// SetTurnSession links a turn to the session row that executes it (Task 9.3:
// the reload's tool-line scope is the turn's session; the link is set at
// launch, so a turn shows its session while it runs).
func (d *DB) SetTurnSession(turnID, sessionID string) error {
	res, err := d.db.Exec(`UPDATE turns SET session_id=? WHERE id=?`, sessionID, turnID)
	if err != nil {
		return Fault{Op: "set turn session " + turnID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("turn " + turnID)
	}
	return nil
}

// DeleteTurn removes a turn row (Task 9.3 rollback: a launch that fails
// after the turn and user message are recorded leaves no transcript
// residue).
func (d *DB) DeleteTurn(id string) error {
	res, err := d.db.Exec(`DELETE FROM turns WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete turn " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("turn " + id)
	}
	return nil
}

// DeleteMessage removes a message row (the same rollback as DeleteTurn).
func (d *DB) DeleteMessage(id string) error {
	res, err := d.db.Exec(`DELETE FROM messages WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete message " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("message " + id)
	}
	return nil
}

func nullToPtr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	s := n.String
	return &s
}
