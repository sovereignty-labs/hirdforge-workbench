package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// Event is one row of the durable event log (schema: events). The log is the
// server-side lifecycle record (project.*, thread.*, worktree.*, session.*,
// decision.recorded, policy.*, …) — the per-thread WS frames are not in it
// (O16 owns reconnect replay). The nullable scope columns let a
// project-level event (no thread/session) and a session-level event both fit
// one table.
type Event struct {
	ID        int64           `json:"id"`
	ProjectID *string         `json:"project_id"`
	ThreadID  *string         `json:"thread_id"`
	SessionID *string         `json:"session_id"`
	TS        string          `json:"ts"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

// AppendEvent appends one row to the durable event log. The id is
// AUTOINCREMENT: monotonic, and it continues past the persisted max across a
// restart (the sequence never restarts from 1 — the v1 Task 2.2 pattern). A
// ts left empty is stamped now.
func (d *DB) AppendEvent(e Event) (Event, error) {
	if e.TS == "" {
		e.TS = now()
	}
	var payload any
	if len(e.Payload) > 0 {
		payload = string(e.Payload)
	}
	res, err := d.db.Exec(`INSERT INTO events(project_id, thread_id, session_id, ts, kind, payload_json) VALUES(?,?,?,?,?,?)`,
		nullStr(e.ProjectID), nullStr(e.ThreadID), nullStr(e.SessionID), e.TS, e.Kind, payload)
	if err != nil {
		return Event{}, Fault{Op: "append event " + e.Kind, Err: err}
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Event{}, Fault{Op: "append event " + e.Kind, Err: err}
	}
	e.ID = id
	return e, nil
}

// ListEvents returns the durable event log in id order (the ordering key).
func (d *DB) ListEvents() []Event {
	rows, err := d.db.Query(`SELECT id, project_id, thread_id, session_id, ts, kind, payload_json FROM events ORDER BY id`)
	if err != nil {
		panic(Fault{Op: "list events", Err: err})
	}
	defer rows.Close()
	return scanEvents(rows, "list events")
}

// PruneEventsBefore deletes every event stamped strictly before cutoff (RFC
// 3339 UTC, the same format events.ts uses) and returns the number of rows
// removed. This is the retention seam for the event log: callers own the
// retention policy and prune on their own cadence.
func (d *DB) PruneEventsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx, `DELETE FROM events WHERE ts < ?`, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, Fault{Op: "prune events before " + cutoff.UTC().Format(time.RFC3339), Err: err}
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, Fault{Op: "prune events before " + cutoff.UTC().Format(time.RFC3339), Err: err}
	}
	return n, nil
}

// ListEventsBySession returns one session's durable events in id order
// (Task 9.3: a reload rebuilds the turn's tool lines from the durable log,
// bounded to the turn's session — the turn's events, not the whole server
// log).
func (d *DB) ListEventsBySession(sessionID string) []Event {
	rows, err := d.db.Query(`SELECT id, project_id, thread_id, session_id, ts, kind, payload_json FROM events WHERE session_id=? ORDER BY id`, sessionID)
	if err != nil {
		panic(Fault{Op: "list events for session " + sessionID, Err: err})
	}
	defer rows.Close()
	return scanEvents(rows, "list events for session "+sessionID)
}

// HasEventKind reports whether a session recorded at least one durable event
// of a kind (H4 reads it per recent turn to ask "did this turn have an unrouted
// effect?"). Bounded: it stops at the first match instead of scanning the
// session's whole event list.
func (d *DB) HasEventKind(sessionID, kind string) bool {
	var one int
	err := d.db.QueryRow(`SELECT 1 FROM events WHERE session_id=? AND kind=? LIMIT 1`, sessionID, kind).Scan(&one)
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		panic(Fault{Op: "check event kind " + kind + " for session " + sessionID, Err: err})
	}
	return true
}

func scanEvents(rows *sql.Rows, op string) []Event {
	out := []Event{}
	for rows.Next() {
		var e Event
		var projectID, threadID, sessionID, payload sql.NullString
		if err := rows.Scan(&e.ID, &projectID, &threadID, &sessionID, &e.TS, &e.Kind, &payload); err != nil {
			panic(Fault{Op: op, Err: err})
		}
		if projectID.Valid {
			v := projectID.String
			e.ProjectID = &v
		}
		if threadID.Valid {
			v := threadID.String
			e.ThreadID = &v
		}
		if sessionID.Valid {
			v := sessionID.String
			e.SessionID = &v
		}
		if payload.Valid {
			e.Payload = json.RawMessage(payload.String)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: op, Err: err})
	}
	return out
}

// ListEventsBySessions returns events grouped by session_id for the given
// sessions, ordered by id ASC within each session. If kinds is non-empty,
// only those event kinds are returned. sessionIDs are chunked at 400 to stay
// safely below SQLite's bind parameter limit.
func (d *DB) ListEventsBySessions(sessionIDs []string, kinds []string) map[string][]Event {
	out := map[string][]Event{}
	seen := make(map[string]struct{}, len(sessionIDs))
	unique := make([]string, 0, len(sessionIDs))
	for _, s := range sessionIDs {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		unique = append(unique, s)
	}
	if len(unique) == 0 {
		return out
	}
	const batchSize = 400
	for i := 0; i < len(unique); i += batchSize {
		end := i + batchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[i:end]
		args := make([]any, 0, len(chunk)+len(kinds))
		for _, s := range chunk {
			args = append(args, s)
		}
		sessionPlaceholders := strings.Repeat("?,", len(chunk))
		sessionPlaceholders = sessionPlaceholders[:len(sessionPlaceholders)-1]
		query := `SELECT id, project_id, thread_id, session_id, ts, kind, payload_json FROM events WHERE session_id IN (` + sessionPlaceholders + `)`
		if len(kinds) > 0 {
			kindPlaceholders := strings.Repeat("?,", len(kinds))
			kindPlaceholders = kindPlaceholders[:len(kindPlaceholders)-1]
			query += ` AND kind IN (` + kindPlaceholders + `)`
			for _, k := range kinds {
				args = append(args, k)
			}
		}
		query += ` ORDER BY id`
		rows, err := d.db.Query(query, args...)
		if err != nil {
			panic(Fault{Op: "list events by sessions", Err: err})
		}
		batch := scanEvents(rows, "list events by sessions")
		rows.Close()
		for _, e := range batch {
			if e.SessionID != nil {
				sid := *e.SessionID
				out[sid] = append(out[sid], e)
			}
		}
	}
	return out
}
