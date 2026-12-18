package store

import (
	"database/sql"
	"encoding/json"
	"strings"
)

// TomtesSchemaDDL is the v23 tomtes table (appended to v23Migration), with
// the v25 voice column (v25Migration ALTERs it onto a migrated table).
var TomtesSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS tomtes (
  id               TEXT PRIMARY KEY,
  name             TEXT NOT NULL,
  role             TEXT NOT NULL,
  soul_md          TEXT NOT NULL DEFAULT '',
  project_ids_json TEXT NOT NULL DEFAULT '[]',
  harness          TEXT NOT NULL DEFAULT 'native',
  endpoint_id      TEXT,
  model            TEXT NOT NULL DEFAULT '',
  voice            TEXT NOT NULL DEFAULT '',
  autonomy_level   TEXT NOT NULL DEFAULT 'ask_first',
  schedule_id      TEXT,
  loop_preset      TEXT NOT NULL DEFAULT '',
  thread_id        TEXT NOT NULL DEFAULT '',
  paused           INTEGER NOT NULL DEFAULT 0,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_tomtes_thread ON tomtes(thread_id)`,
}

// Tomte autonomy levels.
const (
	TomteAutonomyAskFirst = "ask_first"
	TomteAutonomyChores   = "chores"
	TomteAutonomyTrusted  = "trusted"
)

// Tomte is a standing, named agent with a role and a soul document, bound to
// zero or more projects and (once started) a conversation thread.
type Tomte struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Role          string   `json:"role"`
	SoulMD        string   `json:"soul_md"`
	ProjectIDs    []string `json:"project_ids"`
	Harness       string   `json:"harness"`
	EndpointID    *string  `json:"endpoint_id"`
	Model         string   `json:"model"`
	Voice         string   `json:"voice"`
	AutonomyLevel string   `json:"autonomy_level"`
	ScheduleID    *string  `json:"schedule_id"`
	LoopPreset    string   `json:"loop_preset"`
	ThreadID      string   `json:"thread_id"`
	Paused        bool     `json:"paused"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

const tomteCols = `id, name, role, soul_md, project_ids_json, harness, endpoint_id, model, voice, autonomy_level, schedule_id, loop_preset, thread_id, paused, created_at, updated_at`

func scanTomte(sc interface{ Scan(...any) error }) (Tomte, error) {
	var t Tomte
	var projectsJSON string
	var endpoint, schedule sql.NullString
	var paused int
	if err := sc.Scan(&t.ID, &t.Name, &t.Role, &t.SoulMD, &projectsJSON, &t.Harness, &endpoint, &t.Model, &t.Voice, &t.AutonomyLevel, &schedule, &t.LoopPreset, &t.ThreadID, &paused, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return Tomte{}, err
	}
	t.ProjectIDs = []string{}
	if err := json.Unmarshal([]byte(projectsJSON), &t.ProjectIDs); err != nil {
		return Tomte{}, err
	}
	if t.ProjectIDs == nil {
		t.ProjectIDs = []string{}
	}
	if endpoint.Valid {
		s := endpoint.String
		t.EndpointID = &s
	}
	if schedule.Valid {
		s := schedule.String
		t.ScheduleID = &s
	}
	t.Paused = paused != 0
	return t, nil
}

func normalizeTomte(t *Tomte) (string, error) {
	t.Name = strings.TrimSpace(t.Name)
	t.Voice = strings.TrimSpace(t.Voice)
	if t.ProjectIDs == nil {
		t.ProjectIDs = []string{}
	}
	if t.Harness == "" {
		t.Harness = "native"
	}
	if t.AutonomyLevel == "" {
		t.AutonomyLevel = TomteAutonomyAskFirst
	}
	raw, err := json.Marshal(t.ProjectIDs)
	return string(raw), err
}

// CreateTomte persists a new tomte, minting its id when empty.
func (d *DB) CreateTomte(t Tomte) (Tomte, error) {
	if t.ID == "" {
		id, err := d.nextID("tomte")
		if err != nil {
			return Tomte{}, err
		}
		t.ID = id
	}
	projects, err := normalizeTomte(&t)
	if err != nil {
		return Tomte{}, Fault{Op: "create tomte", Err: err}
	}
	t.CreatedAt = now()
	t.UpdatedAt = t.CreatedAt
	_, err = d.db.Exec(`INSERT INTO tomtes(`+tomteCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Name, t.Role, t.SoulMD, projects, t.Harness, nullStr(t.EndpointID), t.Model, t.Voice, t.AutonomyLevel, nullStr(t.ScheduleID), t.LoopPreset, t.ThreadID, boolInt(t.Paused), t.CreatedAt, t.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return Tomte{}, Conflict("tomte " + t.ID + " already exists")
		}
		return Tomte{}, Fault{Op: "create tomte", Err: err}
	}
	return t, nil
}

// GetTomte returns one tomte by id.
func (d *DB) GetTomte(id string) (Tomte, bool) {
	t, err := scanTomte(d.db.QueryRow(`SELECT `+tomteCols+` FROM tomtes WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return Tomte{}, false
	}
	if err != nil {
		panic(Fault{Op: "get tomte " + id, Err: err})
	}
	return t, true
}

// GetTomteByThreadID returns the tomte bound to a thread.
func (d *DB) GetTomteByThreadID(threadID string) (Tomte, bool) {
	if threadID == "" {
		return Tomte{}, false
	}
	t, err := scanTomte(d.db.QueryRow(`SELECT `+tomteCols+` FROM tomtes WHERE thread_id=? ORDER BY created_at, id LIMIT 1`, threadID))
	if err == sql.ErrNoRows {
		return Tomte{}, false
	}
	if err != nil {
		panic(Fault{Op: "get tomte by thread " + threadID, Err: err})
	}
	return t, true
}

// ListTomtes returns every tomte, oldest first.
func (d *DB) ListTomtes() []Tomte {
	rows, err := d.db.Query(`SELECT ` + tomteCols + ` FROM tomtes ORDER BY created_at ASC, id ASC`)
	if err != nil {
		panic(Fault{Op: "list tomtes", Err: err})
	}
	defer rows.Close()
	out := []Tomte{}
	for rows.Next() {
		t, err := scanTomte(rows)
		if err != nil {
			panic(Fault{Op: "list tomtes", Err: err})
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list tomtes", Err: err})
	}
	return out
}

// UpdateTomte rewrites the mutable fields and stamps updated_at. A missing
// tomte is NotFound.
func (d *DB) UpdateTomte(t Tomte) (Tomte, error) {
	projects, err := normalizeTomte(&t)
	if err != nil {
		return Tomte{}, Fault{Op: "update tomte " + t.ID, Err: err}
	}
	t.UpdatedAt = now()
	res, err := d.db.Exec(`UPDATE tomtes SET name=?, role=?, soul_md=?, project_ids_json=?, harness=?, endpoint_id=?, model=?, voice=?, autonomy_level=?, schedule_id=?, loop_preset=?, thread_id=?, paused=?, updated_at=? WHERE id=?`,
		t.Name, t.Role, t.SoulMD, projects, t.Harness, nullStr(t.EndpointID), t.Model, t.Voice, t.AutonomyLevel, nullStr(t.ScheduleID), t.LoopPreset, t.ThreadID, boolInt(t.Paused), t.UpdatedAt, t.ID)
	if err != nil {
		return Tomte{}, Fault{Op: "update tomte " + t.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Tomte{}, NotFound("tomte " + t.ID)
	}
	got, ok := d.GetTomte(t.ID)
	if !ok {
		return Tomte{}, NotFound("tomte " + t.ID)
	}
	return got, nil
}

// DeleteTomte removes a tomte row. A missing tomte is NotFound.
func (d *DB) DeleteTomte(id string) error {
	res, err := d.db.Exec(`DELETE FROM tomtes WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete tomte " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("tomte " + id)
	}
	return nil
}
