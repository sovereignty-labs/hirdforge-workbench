// Event automations persistence (schema v16, wired by store.go):
//   - automation_rules: operator-declared trigger -> action rules
//   - automation_runs:  one row per evaluated (rule, event) outcome
//
// The store knows nothing about the engine (pkg/automations); rule filters and
// action configs travel as opaque JSON so the two packages stay decoupled.
package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// AutomationsSchemaDDL is the v16 DDL for the automations tables. store.go
// appends it to its migration list; EnsureAutomationsSchema applies it
// idempotently for standalone use.
var AutomationsSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS automation_rules (
		id                 TEXT PRIMARY KEY,
		project_id         TEXT NOT NULL DEFAULT '',
		name               TEXT NOT NULL,
		enabled            INTEGER NOT NULL DEFAULT 1,
		trigger_event      TEXT NOT NULL,
		filter_json        TEXT NOT NULL DEFAULT '{}',
		action_kind        TEXT NOT NULL,
		action_config_json TEXT NOT NULL DEFAULT '{}',
		cooldown_seconds   INTEGER NOT NULL DEFAULT 30,
		max_fires_per_hour INTEGER NOT NULL DEFAULT 10,
		created_at         TEXT NOT NULL,
		updated_at         TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS automation_runs (
		id          TEXT PRIMARY KEY,
		rule_id     TEXT NOT NULL,
		thread_id   TEXT NOT NULL DEFAULT '',
		event_kind  TEXT NOT NULL,
		outcome     TEXT NOT NULL,
		error       TEXT NOT NULL DEFAULT '',
		duration_ms INTEGER NOT NULL DEFAULT 0,
		created_at  TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_automation_rules_project_trigger
		ON automation_rules(project_id, trigger_event)`,
	`CREATE INDEX IF NOT EXISTS idx_automation_runs_rule_created
		ON automation_runs(rule_id, created_at DESC)`,
}

// AutomationRule is the persisted form of an automation rule. Filter and
// ActionConfig are opaque JSON objects (validated by pkg/automations).
type AutomationRule struct {
	ID              string          `json:"id"`
	ProjectID       string          `json:"project_id,omitempty"` // "" = all projects
	Name            string          `json:"name"`
	Enabled         bool            `json:"enabled"`
	TriggerEvent    string          `json:"trigger_event"`
	Filter          json.RawMessage `json:"filter"`
	ActionKind      string          `json:"action_kind"`
	ActionConfig    json.RawMessage `json:"action_config"`
	CooldownSeconds int             `json:"cooldown_seconds"`
	MaxFiresPerHour int             `json:"max_fires_per_hour"`
	CreatedAt       string          `json:"created_at,omitempty"`
	UpdatedAt       string          `json:"updated_at,omitempty"`
}

// AutomationRun is one recorded rule evaluation outcome.
type AutomationRun struct {
	ID         string `json:"id"`
	RuleID     string `json:"rule_id"`
	ThreadID   string `json:"thread_id"`
	EventKind  string `json:"event_kind"`
	Outcome    string `json:"outcome"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	CreatedAt  string `json:"created_at"`
}

// EnsureAutomationsSchema creates the automations tables and indexes if they
// do not exist. Idempotent.
func (d *DB) EnsureAutomationsSchema() error {
	for _, stmt := range AutomationsSchemaDDL {
		if _, err := d.db.Exec(stmt); err != nil {
			return Fault{Op: "ensure automations schema", Err: err}
		}
	}
	return nil
}

func jsonObjectOrDefault(raw json.RawMessage) (string, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "{}", nil
	}
	if !json.Valid([]byte(s)) {
		return "", Conflict("automation rule JSON field is not valid JSON")
	}
	return s, nil
}

func validateAutomationRule(r *AutomationRule) (filter, action string, err error) {
	if strings.TrimSpace(r.Name) == "" {
		return "", "", Conflict("automation rule name is required")
	}
	if strings.TrimSpace(r.TriggerEvent) == "" || strings.TrimSpace(r.ActionKind) == "" {
		return "", "", Conflict("automation rule trigger_event and action_kind are required")
	}
	if r.CooldownSeconds <= 0 {
		r.CooldownSeconds = 30
	}
	if r.MaxFiresPerHour <= 0 {
		r.MaxFiresPerHour = 10
	}
	if filter, err = jsonObjectOrDefault(r.Filter); err != nil {
		return "", "", err
	}
	if action, err = jsonObjectOrDefault(r.ActionConfig); err != nil {
		return "", "", err
	}
	return filter, action, nil
}

// CreateAutomationRule inserts a rule, minting its id and timestamps.
func (d *DB) CreateAutomationRule(r AutomationRule) (AutomationRule, error) {
	filter, action, err := validateAutomationRule(&r)
	if err != nil {
		return AutomationRule{}, err
	}
	if r.ID == "" {
		id, err := d.nextID("autorule")
		if err != nil {
			return AutomationRule{}, err
		}
		r.ID = id
	}
	ts := now()
	r.CreatedAt, r.UpdatedAt = ts, ts
	_, err = d.db.Exec(
		`INSERT INTO automation_rules (
			id, project_id, name, enabled, trigger_event, filter_json, action_kind,
			action_config_json, cooldown_seconds, max_fires_per_hour, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ProjectID, r.Name, boolInt(r.Enabled), r.TriggerEvent, filter, r.ActionKind,
		action, r.CooldownSeconds, r.MaxFiresPerHour, r.CreatedAt, r.UpdatedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return AutomationRule{}, Conflict("automation rule " + r.ID + " already exists")
		}
		return AutomationRule{}, Fault{Op: "create automation rule", Err: err}
	}
	r.Filter, r.ActionConfig = json.RawMessage(filter), json.RawMessage(action)
	return r, nil
}

const automationRuleCols = `id, project_id, name, enabled, trigger_event, filter_json, action_kind,
	action_config_json, cooldown_seconds, max_fires_per_hour, created_at, updated_at`

func scanAutomationRule(s rowScanner) (AutomationRule, error) {
	var r AutomationRule
	var enabled int
	var filter, action string
	if err := s.Scan(&r.ID, &r.ProjectID, &r.Name, &enabled, &r.TriggerEvent, &filter, &r.ActionKind,
		&action, &r.CooldownSeconds, &r.MaxFiresPerHour, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return AutomationRule{}, err
	}
	r.Enabled = enabled != 0
	r.Filter, r.ActionConfig = json.RawMessage(filter), json.RawMessage(action)
	return r, nil
}

// GetAutomationRule returns one rule, or NotFound.
func (d *DB) GetAutomationRule(id string) (AutomationRule, error) {
	r, err := scanAutomationRule(d.db.QueryRow(
		`SELECT `+automationRuleCols+` FROM automation_rules WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return AutomationRule{}, NotFound("automation rule " + id)
	}
	if err != nil {
		return AutomationRule{}, Fault{Op: "get automation rule", Err: err}
	}
	return r, nil
}

// ListAutomationRules returns all rules when projectID is "", otherwise the
// global rules (project_id = ”) plus those scoped to projectID.
func (d *DB) ListAutomationRules(projectID string) ([]AutomationRule, error) {
	q := `SELECT ` + automationRuleCols + ` FROM automation_rules`
	args := []any{}
	if projectID != "" {
		q += ` WHERE project_id = '' OR project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY created_at ASC, id ASC`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, Fault{Op: "list automation rules", Err: err}
	}
	defer rows.Close()
	out := []AutomationRule{}
	for rows.Next() {
		r, err := scanAutomationRule(rows)
		if err != nil {
			return nil, Fault{Op: "scan automation rule", Err: err}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, Fault{Op: "list automation rules", Err: err}
	}
	return out, nil
}

// UpdateAutomationRule replaces a rule's mutable fields; created_at is kept.
func (d *DB) UpdateAutomationRule(r AutomationRule) (AutomationRule, error) {
	filter, action, err := validateAutomationRule(&r)
	if err != nil {
		return AutomationRule{}, err
	}
	r.UpdatedAt = now()
	res, err := d.db.Exec(
		`UPDATE automation_rules SET project_id = ?, name = ?, enabled = ?, trigger_event = ?,
			filter_json = ?, action_kind = ?, action_config_json = ?, cooldown_seconds = ?,
			max_fires_per_hour = ?, updated_at = ?
		 WHERE id = ?`,
		r.ProjectID, r.Name, boolInt(r.Enabled), r.TriggerEvent, filter, r.ActionKind, action,
		r.CooldownSeconds, r.MaxFiresPerHour, r.UpdatedAt, r.ID,
	)
	if err != nil {
		return AutomationRule{}, Fault{Op: "update automation rule", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AutomationRule{}, NotFound("automation rule " + r.ID)
	}
	return d.GetAutomationRule(r.ID)
}

// DeleteAutomationRule removes a rule and its run history.
func (d *DB) DeleteAutomationRule(id string) error {
	res, err := d.db.Exec(`DELETE FROM automation_rules WHERE id = ?`, id)
	if err != nil {
		return Fault{Op: "delete automation rule", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("automation rule " + id)
	}
	if _, err := d.db.Exec(`DELETE FROM automation_runs WHERE rule_id = ?`, id); err != nil {
		return Fault{Op: "delete automation runs", Err: err}
	}
	return nil
}

// RecordAutomationRun appends a run row; id and created_at are minted if empty.
func (d *DB) RecordAutomationRun(run AutomationRun) error {
	if strings.TrimSpace(run.RuleID) == "" || strings.TrimSpace(run.Outcome) == "" {
		return Conflict("automation run rule_id and outcome are required")
	}
	if run.ID == "" {
		id, err := d.nextID("autorun")
		if err != nil {
			return err
		}
		run.ID = id
	}
	if run.CreatedAt == "" {
		run.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if _, err := d.db.Exec(
		`INSERT INTO automation_runs (id, rule_id, thread_id, event_kind, outcome, error, duration_ms, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, run.RuleID, run.ThreadID, run.EventKind, run.Outcome, run.Error, run.DurationMS, run.CreatedAt,
	); err != nil {
		return Fault{Op: "record automation run", Err: err}
	}
	return nil
}

// ListAutomationRuns returns a rule's runs newest-first. limit <= 0 means 50.
func (d *DB) ListAutomationRuns(ruleID string, limit int) ([]AutomationRun, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.db.Query(
		`SELECT id, rule_id, thread_id, event_kind, outcome, error, duration_ms, created_at
		 FROM automation_runs WHERE rule_id = ?
		 ORDER BY created_at DESC, rowid DESC LIMIT ?`, ruleID, limit)
	if err != nil {
		return nil, Fault{Op: "list automation runs", Err: err}
	}
	defer rows.Close()
	out := []AutomationRun{}
	for rows.Next() {
		var r AutomationRun
		if err := rows.Scan(&r.ID, &r.RuleID, &r.ThreadID, &r.EventKind, &r.Outcome, &r.Error, &r.DurationMS, &r.CreatedAt); err != nil {
			return nil, Fault{Op: "scan automation run", Err: err}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, Fault{Op: "list automation runs", Err: err}
	}
	return out, nil
}
