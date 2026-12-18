package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func newAutomationsDB(t *testing.T) *DB {
	t.Helper()
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.EnsureAutomationsSchema(); err != nil {
		t.Fatalf("EnsureAutomationsSchema: %v", err)
	}
	// Idempotent.
	if err := db.EnsureAutomationsSchema(); err != nil {
		t.Fatalf("EnsureAutomationsSchema (2nd): %v", err)
	}
	return db
}

func TestAutomationRuleCRUD(t *testing.T) {
	db := newAutomationsDB(t)

	created, err := db.CreateAutomationRule(AutomationRule{
		ProjectID:    "p1",
		Name:         "retry on fail",
		Enabled:      true,
		TriggerEvent: "pr.check_failed",
		Filter:       json.RawMessage(`{"branch_glob":"wb/*"}`),
		ActionKind:   "enqueue_message",
		ActionConfig: json.RawMessage(`{"prompt":"fix it","target_thread":"same"}`),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == "" || created.CreatedAt == "" || created.CooldownSeconds != 30 || created.MaxFiresPerHour != 10 {
		t.Fatalf("created = %+v", created)
	}

	got, err := db.GetAutomationRule(created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Enabled || got.Name != "retry on fail" || string(got.Filter) != `{"branch_glob":"wb/*"}` ||
		string(got.ActionConfig) != `{"prompt":"fix it","target_thread":"same"}` {
		t.Fatalf("got = %+v", got)
	}

	got.Enabled = false
	got.Name = "renamed"
	got.CooldownSeconds = 99
	upd, err := db.UpdateAutomationRule(got)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if upd.Enabled || upd.Name != "renamed" || upd.CooldownSeconds != 99 || upd.CreatedAt != created.CreatedAt {
		t.Fatalf("updated = %+v", upd)
	}

	if _, err := db.UpdateAutomationRule(AutomationRule{ID: "nope", Name: "x", TriggerEvent: "turn.ended", ActionKind: "enqueue_message"}); !errors.As(err, new(NotFound)) {
		t.Fatalf("Update missing err = %v, want NotFound", err)
	}

	if err := db.DeleteAutomationRule(created.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := db.GetAutomationRule(created.ID); !errors.As(err, new(NotFound)) {
		t.Fatalf("Get after delete err = %v, want NotFound", err)
	}
	if err := db.DeleteAutomationRule(created.ID); !errors.As(err, new(NotFound)) {
		t.Fatalf("Delete twice err = %v, want NotFound", err)
	}
}

func TestAutomationRuleValidationAndEmptyJSONDefaults(t *testing.T) {
	db := newAutomationsDB(t)
	if _, err := db.CreateAutomationRule(AutomationRule{TriggerEvent: "turn.ended", ActionKind: "enqueue_message"}); !errors.As(err, new(Conflict)) {
		t.Fatalf("nameless err = %v, want Conflict", err)
	}
	if _, err := db.CreateAutomationRule(AutomationRule{Name: "bad", TriggerEvent: "turn.ended", ActionKind: "enqueue_message", Filter: json.RawMessage(`{oops`)}); !errors.As(err, new(Conflict)) {
		t.Fatalf("bad json err = %v, want Conflict", err)
	}
	r, err := db.CreateAutomationRule(AutomationRule{Name: "d", TriggerEvent: "turn.ended", ActionKind: "enqueue_message"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if string(r.Filter) != "{}" || string(r.ActionConfig) != "{}" {
		t.Fatalf("defaults = %s / %s", r.Filter, r.ActionConfig)
	}
	// Absence-of-side-effect: the rejected creates wrote nothing.
	all, err := db.ListAutomationRules("")
	if err != nil || len(all) != 1 {
		t.Fatalf("list = %v, %v; want exactly the one valid rule", all, err)
	}
}

func TestAutomationRuleListProjectScoping(t *testing.T) {
	db := newAutomationsDB(t)
	mk := func(project, name string) {
		t.Helper()
		if _, err := db.CreateAutomationRule(AutomationRule{ProjectID: project, Name: name, Enabled: true, TriggerEvent: "turn.ended", ActionKind: "enqueue_message"}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	mk("", "global")
	mk("p1", "one")
	mk("p2", "two")

	all, err := db.ListAutomationRules("")
	if err != nil || len(all) != 3 {
		t.Fatalf("all = %d, %v", len(all), err)
	}
	p1, err := db.ListAutomationRules("p1")
	if err != nil || len(p1) != 2 {
		t.Fatalf("p1 = %+v, %v", p1, err)
	}
	names := map[string]bool{}
	for _, r := range p1 {
		names[r.Name] = true
	}
	if !names["global"] || !names["one"] || names["two"] {
		t.Fatalf("p1 names = %v", names)
	}
}

func TestAutomationRunsRecordListAndCascade(t *testing.T) {
	db := newAutomationsDB(t)
	rule, err := db.CreateAutomationRule(AutomationRule{Name: "r", Enabled: true, TriggerEvent: "turn.ended", ActionKind: "enqueue_message"})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []string{"executed", "skipped_cooldown", "failed"} {
		if err := db.RecordAutomationRun(AutomationRun{RuleID: rule.ID, ThreadID: "t1", EventKind: "turn.ended", Outcome: o, DurationMS: 3}); err != nil {
			t.Fatalf("record %s: %v", o, err)
		}
	}
	if err := db.RecordAutomationRun(AutomationRun{RuleID: "", Outcome: "executed"}); !errors.As(err, new(Conflict)) {
		t.Fatalf("empty rule err = %v, want Conflict", err)
	}

	runs, err := db.ListAutomationRuns(rule.ID, 0)
	if err != nil || len(runs) != 3 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if runs[0].Outcome != "failed" || runs[2].Outcome != "executed" {
		t.Fatalf("order = %s,%s,%s; want newest first", runs[0].Outcome, runs[1].Outcome, runs[2].Outcome)
	}
	limited, _ := db.ListAutomationRuns(rule.ID, 2)
	if len(limited) != 2 {
		t.Fatalf("limit=2 returned %d", len(limited))
	}

	if err := db.DeleteAutomationRule(rule.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := db.ListAutomationRuns(rule.ID, 10); len(left) != 0 {
		t.Fatalf("runs survived rule delete: %+v", left)
	}
}
