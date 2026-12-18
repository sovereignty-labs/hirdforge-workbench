package store

import (
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
)

// TomteSkillsSchemaDDL is the v24 tomte_skills table (appended to
// v24Migration). Strictly additive: CREATE TABLE IF NOT EXISTS only.
var TomteSkillsSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS tomte_skills (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL,
  description     TEXT NOT NULL DEFAULT '',
  body_md         TEXT NOT NULL DEFAULT '',
  tomte_ids_json  TEXT NOT NULL DEFAULT '[]',
  enabled         INTEGER NOT NULL DEFAULT 1,
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
)`,
}

// TomteSkill is one entry in the Tomte skills library: standing Markdown
// instructions injected into every applicable Tomte turn. TomteIDs is the
// scoping list — empty means shared across ALL Tomtes; non-empty means
// scoped to exactly those Tomte ids.
type TomteSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	BodyMD      string   `json:"body_md"`
	TomteIDs    []string `json:"tomte_ids"`
	Enabled     bool     `json:"enabled"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

const tomteSkillCols = `id, name, description, body_md, tomte_ids_json, enabled, created_at, updated_at`

func scanTomteSkill(sc interface{ Scan(...any) error }) (TomteSkill, error) {
	var s TomteSkill
	var idsJSON string
	var enabled int
	if err := sc.Scan(&s.ID, &s.Name, &s.Description, &s.BodyMD, &idsJSON, &enabled, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return TomteSkill{}, err
	}
	s.TomteIDs = []string{}
	if err := json.Unmarshal([]byte(idsJSON), &s.TomteIDs); err != nil {
		return TomteSkill{}, err
	}
	if s.TomteIDs == nil {
		s.TomteIDs = []string{}
	}
	s.Enabled = enabled != 0
	return s, nil
}

func normalizeTomteSkill(s *TomteSkill) (string, error) {
	s.Name = strings.TrimSpace(s.Name)
	s.Description = strings.TrimSpace(s.Description)
	if s.TomteIDs == nil {
		s.TomteIDs = []string{}
	}
	// Collapse duplicate scope ids so the stored JSON stays canonical.
	seen := map[string]bool{}
	out := make([]string, 0, len(s.TomteIDs))
	for _, id := range s.TomteIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	s.TomteIDs = out
	raw, err := json.Marshal(s.TomteIDs)
	return string(raw), err
}

// CreateTomteSkill persists a new skill, minting its id when empty.
func (d *DB) CreateTomteSkill(s TomteSkill) (TomteSkill, error) {
	if s.ID == "" {
		id, err := d.nextID("tskill")
		if err != nil {
			return TomteSkill{}, err
		}
		s.ID = id
	}
	ids, err := normalizeTomteSkill(&s)
	if err != nil {
		return TomteSkill{}, Fault{Op: "create tomte skill", Err: err}
	}
	s.CreatedAt = now()
	s.UpdatedAt = s.CreatedAt
	_, err = d.db.Exec(`INSERT INTO tomte_skills(`+tomteSkillCols+`) VALUES(?,?,?,?,?,?,?,?)`,
		s.ID, s.Name, s.Description, s.BodyMD, ids, boolInt(s.Enabled), s.CreatedAt, s.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return TomteSkill{}, Conflict("tomte skill " + s.ID + " already exists")
		}
		return TomteSkill{}, Fault{Op: "create tomte skill", Err: err}
	}
	return s, nil
}

// GetTomteSkill returns one skill by id.
func (d *DB) GetTomteSkill(id string) (TomteSkill, bool) {
	s, err := scanTomteSkill(d.db.QueryRow(`SELECT `+tomteSkillCols+` FROM tomte_skills WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return TomteSkill{}, false
	}
	if err != nil {
		panic(Fault{Op: "get tomte skill " + id, Err: err})
	}
	return s, true
}

// ListTomteSkills returns every skill, oldest first.
func (d *DB) ListTomteSkills() []TomteSkill {
	rows, err := d.db.Query(`SELECT ` + tomteSkillCols + ` FROM tomte_skills ORDER BY created_at ASC, id ASC`)
	if err != nil {
		panic(Fault{Op: "list tomte skills", Err: err})
	}
	defer rows.Close()
	out := []TomteSkill{}
	for rows.Next() {
		s, err := scanTomteSkill(rows)
		if err != nil {
			panic(Fault{Op: "list tomte skills", Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list tomte skills", Err: err})
	}
	return out
}

// ListTomteSkillsForTomte returns the skills applicable to the given Tomte
// id, deterministically ordered (name ASC, id ASC): skills shared across all
// Tomtes (empty scope) plus skills scoped to this id.
func (d *DB) ListTomteSkillsForTomte(tomteID string) []TomteSkill {
	rows, err := d.db.Query(`SELECT `+tomteSkillCols+` FROM tomte_skills WHERE tomte_ids_json IN ('[]', ?) ORDER BY name ASC, id ASC`,
		`["`+strings.ReplaceAll(strings.ReplaceAll(tomteID, `\`, `\\`), `"`, `\"`)+`"]`)
	if err != nil {
		panic(Fault{Op: "list tomte skills for " + tomteID, Err: err})
	}
	defer rows.Close()
	out := []TomteSkill{}
	for rows.Next() {
		s, err := scanTomteSkill(rows)
		if err != nil {
			panic(Fault{Op: "list tomte skills for " + tomteID, Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list tomte skills for " + tomteID, Err: err})
	}
	return out
}

// ListEnabledTomteSkillsForTomte returns the enabled skills applicable to the
// given Tomte id, deterministically ordered (name ASC, id ASC).
func (d *DB) ListEnabledTomteSkillsForTomte(tomteID string) []TomteSkill {
	rows, err := d.db.Query(`SELECT `+tomteSkillCols+` FROM tomte_skills WHERE enabled=1 AND tomte_ids_json IN ('[]', ?) ORDER BY name ASC, id ASC`,
		`["`+strings.ReplaceAll(strings.ReplaceAll(tomteID, `\`, `\\`), `"`, `\"`)+`"]`)
	if err != nil {
		panic(Fault{Op: "list enabled tomte skills for " + tomteID, Err: err})
	}
	defer rows.Close()
	out := []TomteSkill{}
	for rows.Next() {
		s, err := scanTomteSkill(rows)
		if err != nil {
			panic(Fault{Op: "list enabled tomte skills for " + tomteID, Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list enabled tomte skills for " + tomteID, Err: err})
	}
	return out
}

// UpdateTomteSkill rewrites the mutable fields and stamps updated_at. A
// missing skill is NotFound.
func (d *DB) UpdateTomteSkill(s TomteSkill) (TomteSkill, error) {
	ids, err := normalizeTomteSkill(&s)
	if err != nil {
		return TomteSkill{}, Fault{Op: "update tomte skill " + s.ID, Err: err}
	}
	s.UpdatedAt = now()
	res, err := d.db.Exec(`UPDATE tomte_skills SET name=?, description=?, body_md=?, tomte_ids_json=?, enabled=?, updated_at=? WHERE id=?`,
		s.Name, s.Description, s.BodyMD, ids, boolInt(s.Enabled), s.UpdatedAt, s.ID)
	if err != nil {
		return TomteSkill{}, Fault{Op: "update tomte skill " + s.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return TomteSkill{}, NotFound("tomte skill " + s.ID)
	}
	got, ok := d.GetTomteSkill(s.ID)
	if !ok {
		return TomteSkill{}, NotFound("tomte skill " + s.ID)
	}
	return got, nil
}

// DeleteTomteSkill removes a skill row. A missing skill is NotFound.
func (d *DB) DeleteTomteSkill(id string) error {
	res, err := d.db.Exec(`DELETE FROM tomte_skills WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete tomte skill " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("tomte skill " + id)
	}
	return nil
}

// SkillMatchesTomte reports whether a skill applies to the given Tomte id:
// an empty scope matches every Tomte; a non-empty scope matches only the ids
// it names.
func SkillMatchesTomte(s TomteSkill, tomteID string) bool {
	if len(s.TomteIDs) == 0 {
		return true
	}
	for _, id := range s.TomteIDs {
		if id == tomteID {
			return true
		}
	}
	return false
}

// alias keeps the old unexported spelling for any in-package caller.
var _ = SkillMatchesTomte

// SortTomteSkills orders skills deterministically (name ASC, id ASC) for
// prompt injection and listing.
func SortTomteSkills(sk []TomteSkill) {
	sort.SliceStable(sk, func(a, b int) bool {
		if sk[a].Name != sk[b].Name {
			return sk[a].Name < sk[b].Name
		}
		return sk[a].ID < sk[b].ID
	})
}
