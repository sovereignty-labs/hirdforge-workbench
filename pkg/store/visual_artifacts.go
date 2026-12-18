package store

import (
	"database/sql"
	"errors"
)

// VisualArtifact is one published P15 visual artifact bound to a thread (and
// optionally a turn/session). HTML bytes live on disk at
// <dataDir>/artifacts/<thread_id>/<FilePath>; SQLite carries only metadata.
type VisualArtifact struct {
	ID         string  `json:"id"`
	ThreadID   string  `json:"thread_id"`
	TurnID     *string `json:"turn_id"`
	SessionID  *string `json:"session_id,omitempty"`
	Title      string  `json:"title"`
	Height     int     `json:"height"`
	ByteLength int     `json:"byte_length"`
	FilePath   string  `json:"-"` // relative filename inside <dataDir>/artifacts/<thread_id>/
	CreatedAt  string  `json:"created_at"`
}

const visualArtifactCols = `id, thread_id, turn_id, session_id, title, height, byte_length, file_path, created_at`

func scanVisualArtifact(s interface{ Scan(...any) error }) (VisualArtifact, error) {
	var a VisualArtifact
	var turnID, sessionID sql.NullString
	err := s.Scan(
		&a.ID, &a.ThreadID, &turnID, &sessionID,
		&a.Title, &a.Height, &a.ByteLength, &a.FilePath, &a.CreatedAt,
	)
	if err != nil {
		return VisualArtifact{}, err
	}
	if turnID.Valid && turnID.String != "" {
		v := turnID.String
		a.TurnID = &v
	}
	if sessionID.Valid && sessionID.String != "" {
		v := sessionID.String
		a.SessionID = &v
	}
	return a, nil
}

// NextVisualArtifactID mints a new run-unique visual artifact id (va_<seq>_<hex8>).
func (d *DB) NextVisualArtifactID() (string, error) {
	return d.nextID("va")
}

// CreateVisualArtifact persists a durable visual artifact row. If a.ID is
// empty a fresh id is minted; if a.CreatedAt is empty now() is stamped.
func (d *DB) CreateVisualArtifact(a VisualArtifact) (VisualArtifact, error) {
	if a.ID == "" {
		id, err := d.nextID("va")
		if err != nil {
			return VisualArtifact{}, err
		}
		a.ID = id
	}
	if a.CreatedAt == "" {
		a.CreatedAt = now()
	}
	_, err := d.db.Exec(
		`INSERT INTO visual_artifacts (`+visualArtifactCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		a.ID, a.ThreadID, nullStr(a.TurnID), nullStr(a.SessionID),
		a.Title, a.Height, a.ByteLength, a.FilePath, a.CreatedAt,
	)
	if err != nil {
		return VisualArtifact{}, Fault{Op: "create visual artifact " + a.ID, Err: err}
	}
	return a, nil
}

// GetVisualArtifact returns one artifact by id.
func (d *DB) GetVisualArtifact(id string) (VisualArtifact, bool) {
	row := d.db.QueryRow(`SELECT `+visualArtifactCols+` FROM visual_artifacts WHERE id=?`, id)
	a, err := scanVisualArtifact(row)
	if errors.Is(err, sql.ErrNoRows) {
		return VisualArtifact{}, false
	}
	if err != nil {
		panic(Fault{Op: "get visual artifact " + id, Err: err})
	}
	return a, true
}

// ListVisualArtifacts returns all artifacts for a thread ordered by
// created_at ASC, id ASC (spec §1.2).
func (d *DB) ListVisualArtifacts(threadID string) []VisualArtifact {
	rows, err := d.db.Query(
		`SELECT `+visualArtifactCols+` FROM visual_artifacts WHERE thread_id=? ORDER BY created_at ASC, id ASC`,
		threadID,
	)
	if err != nil {
		panic(Fault{Op: "list visual artifacts " + threadID, Err: err})
	}
	defer rows.Close()
	out := []VisualArtifact{}
	for rows.Next() {
		a, err := scanVisualArtifact(rows)
		if err != nil {
			panic(Fault{Op: "list visual artifacts " + threadID, Err: err})
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list visual artifacts " + threadID, Err: err})
	}
	return out
}

// CountVisualArtifactsForTurn returns the count of published artifacts bound to
// turnID (used to enforce D45 §7.3's 5-per-turn cap).
func (d *DB) CountVisualArtifactsForTurn(turnID string) int {
	if turnID == "" {
		return 0
	}
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM visual_artifacts WHERE turn_id=?`, turnID).Scan(&n); err != nil {
		panic(Fault{Op: "count visual artifacts for turn " + turnID, Err: err})
	}
	return n
}

// DeleteVisualArtifact deletes one visual artifact row by id.
func (d *DB) DeleteVisualArtifact(id string) error {
	res, err := d.db.Exec(`DELETE FROM visual_artifacts WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete visual artifact " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("visual artifact " + id)
	}
	return nil
}

// ListVisualArtifactsByProject returns the artifacts of every non-archived
// thread in a project, newest first.
func (d *DB) ListVisualArtifactsByProject(projectID string) []VisualArtifact {
	rows, err := d.db.Query(
		`SELECT va.id, va.thread_id, va.turn_id, va.session_id, va.title, va.height, va.byte_length, va.file_path, va.created_at
		 FROM visual_artifacts va JOIN threads t ON t.id = va.thread_id
		 WHERE t.project_id=? AND t.archived_at IS NULL
		 ORDER BY va.created_at DESC, va.rowid DESC LIMIT 200`,
		projectID,
	)
	if err != nil {
		panic(Fault{Op: "list visual artifacts by project " + projectID, Err: err})
	}
	defer rows.Close()
	out := []VisualArtifact{}
	for rows.Next() {
		a, err := scanVisualArtifact(rows)
		if err != nil {
			panic(Fault{Op: "list visual artifacts by project " + projectID, Err: err})
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list visual artifacts by project " + projectID, Err: err})
	}
	return out
}
