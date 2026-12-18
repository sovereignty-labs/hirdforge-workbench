package store

import (
	"database/sql"
	"encoding/json"
	"strings"
)

// RailWidgetsSchemaDDL is the v29 rail_widgets table (appended to
// v29Migration). Strictly additive: CREATE TABLE IF NOT EXISTS only.
var RailWidgetsSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS rail_widgets (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  author TEXT NOT NULL DEFAULT '',
  version TEXT NOT NULL DEFAULT '1.0.0',
  icon TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'custom',
  enabled INTEGER NOT NULL DEFAULT 1,
  position INTEGER NOT NULL DEFAULT 0,
  height_px INTEGER NOT NULL DEFAULT 180,
  subscriptions_json TEXT NOT NULL DEFAULT '[]',
  html TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_rail_widgets_order ON rail_widgets(position, created_at)`,
}

// RailWidget is one persisted right-rail widget: user- or agent-created
// sandboxed HTML rendered in the right sidebar and fed live topic updates via
// postMessage according to Subscriptions.
type RailWidget struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Author        string   `json:"author"`
	Version       string   `json:"version"`
	Icon          string   `json:"icon"`
	Kind          string   `json:"kind"`
	Enabled       bool     `json:"enabled"`
	Position      int      `json:"position"`
	HeightPx      int      `json:"height_px"`
	Subscriptions []string `json:"subscriptions"`
	HTML          string   `json:"html"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

const railWidgetCols = `id, name, description, author, version, icon, kind, enabled, position, height_px, subscriptions_json, html, created_at, updated_at`

func scanRailWidget(sc interface{ Scan(...any) error }) (RailWidget, error) {
	var w RailWidget
	var enabled int
	var subsJSON string
	if err := sc.Scan(
		&w.ID, &w.Name, &w.Description, &w.Author, &w.Version, &w.Icon, &w.Kind,
		&enabled, &w.Position, &w.HeightPx, &subsJSON, &w.HTML, &w.CreatedAt, &w.UpdatedAt,
	); err != nil {
		return RailWidget{}, err
	}
	w.Enabled = enabled != 0
	w.Subscriptions = []string{}
	if err := json.Unmarshal([]byte(subsJSON), &w.Subscriptions); err != nil {
		return RailWidget{}, err
	}
	if w.Subscriptions == nil {
		w.Subscriptions = []string{}
	}
	return w, nil
}

func normalizeRailWidget(w *RailWidget) (string, error) {
	w.Name = strings.TrimSpace(w.Name)
	w.Description = strings.TrimSpace(w.Description)
	w.Author = strings.TrimSpace(w.Author)
	w.Version = strings.TrimSpace(w.Version)
	if w.Version == "" {
		w.Version = "1.0.0"
	}
	w.Icon = strings.TrimSpace(w.Icon)
	w.Kind = strings.TrimSpace(w.Kind)
	if w.Kind == "" {
		w.Kind = "custom"
	}
	if w.HeightPx <= 0 {
		w.HeightPx = 180
	}
	seen := map[string]bool{}
	subs := make([]string, 0, len(w.Subscriptions))
	for _, s := range w.Subscriptions {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		subs = append(subs, s)
	}
	w.Subscriptions = subs
	raw, err := json.Marshal(w.Subscriptions)
	return string(raw), err
}

// CreateRailWidget persists a new rail widget, minting its id when empty.
func (d *DB) CreateRailWidget(w RailWidget) (RailWidget, error) {
	if w.ID == "" {
		id, err := d.nextID("rw")
		if err != nil {
			return RailWidget{}, err
		}
		w.ID = id
	}
	subsJSON, err := normalizeRailWidget(&w)
	if err != nil {
		return RailWidget{}, Fault{Op: "create rail widget", Err: err}
	}
	w.CreatedAt = now()
	w.UpdatedAt = w.CreatedAt
	_, err = d.db.Exec(
		`INSERT INTO rail_widgets(`+railWidgetCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		w.ID, w.Name, w.Description, w.Author, w.Version, w.Icon, w.Kind,
		boolInt(w.Enabled), w.Position, w.HeightPx, subsJSON, w.HTML, w.CreatedAt, w.UpdatedAt,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return RailWidget{}, Conflict("rail widget " + w.ID + " already exists")
		}
		return RailWidget{}, Fault{Op: "create rail widget", Err: err}
	}
	return w, nil
}

// GetRailWidget returns one rail widget by id.
func (d *DB) GetRailWidget(id string) (RailWidget, bool) {
	w, err := scanRailWidget(d.db.QueryRow(`SELECT `+railWidgetCols+` FROM rail_widgets WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return RailWidget{}, false
	}
	if err != nil {
		panic(Fault{Op: "get rail widget " + id, Err: err})
	}
	return w, true
}

// ListRailWidgets returns every rail widget ordered by position ASC, created_at ASC, id ASC.
func (d *DB) ListRailWidgets() []RailWidget {
	rows, err := d.db.Query(`SELECT ` + railWidgetCols + ` FROM rail_widgets ORDER BY position ASC, created_at ASC, id ASC`)
	if err != nil {
		panic(Fault{Op: "list rail widgets", Err: err})
	}
	defer rows.Close()
	out := []RailWidget{}
	for rows.Next() {
		w, err := scanRailWidget(rows)
		if err != nil {
			panic(Fault{Op: "list rail widgets", Err: err})
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list rail widgets", Err: err})
	}
	return out
}

// UpdateRailWidget rewrites the mutable fields and stamps updated_at. A
// missing widget is NotFound.
func (d *DB) UpdateRailWidget(w RailWidget) (RailWidget, error) {
	subsJSON, err := normalizeRailWidget(&w)
	if err != nil {
		return RailWidget{}, Fault{Op: "update rail widget " + w.ID, Err: err}
	}
	w.UpdatedAt = now()
	res, err := d.db.Exec(
		`UPDATE rail_widgets SET name=?, description=?, author=?, version=?, icon=?, kind=?, enabled=?, position=?, height_px=?, subscriptions_json=?, html=?, updated_at=? WHERE id=?`,
		w.Name, w.Description, w.Author, w.Version, w.Icon, w.Kind,
		boolInt(w.Enabled), w.Position, w.HeightPx, subsJSON, w.HTML, w.UpdatedAt, w.ID,
	)
	if err != nil {
		return RailWidget{}, Fault{Op: "update rail widget " + w.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return RailWidget{}, NotFound("rail widget " + w.ID)
	}
	got, ok := d.GetRailWidget(w.ID)
	if !ok {
		return RailWidget{}, NotFound("rail widget " + w.ID)
	}
	return got, nil
}

// DeleteRailWidget removes a rail widget row. A missing widget is NotFound.
func (d *DB) DeleteRailWidget(id string) error {
	res, err := d.db.Exec(`DELETE FROM rail_widgets WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete rail widget " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("rail widget " + id)
	}
	return nil
}
