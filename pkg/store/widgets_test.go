package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRailWidgetsSchemaFreshAndMigrateV28ToV29(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if schemaVersion != 30 {
		t.Fatalf("schemaVersion = %d, want 30", schemaVersion)
	}
	if v := userVersion(t, db.db); v != 30 {
		t.Fatalf("user_version = %d, want 30", v)
	}
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM rail_widgets`).Scan(&count); err != nil {
		t.Fatalf("query rail_widgets: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Downgrade simulated v28 database (drop rail_widgets, set user_version=28), then reopen.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE rail_widgets`,
		`PRAGMA user_version = 28`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	migrated, err := New(path)
	if err != nil {
		t.Fatalf("migrate v28->v29: %v", err)
	}
	defer migrated.Close()
	if v := userVersion(t, migrated.db); v != schemaVersion {
		t.Fatalf("migrated user_version = %d, want %d", v, schemaVersion)
	}
	if _, err := migrated.CreateRailWidget(RailWidget{Name: "Post-Migration", Enabled: true}); err != nil {
		t.Fatalf("CreateRailWidget after migration: %v", err)
	}
}

func TestRailWidgetsCRUDAndOrdering(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}

	// Empty list returns non-nil empty slice.
	if got := db.ListRailWidgets(); got == nil || len(got) != 0 {
		t.Fatalf("empty ListRailWidgets = %#v, want []", got)
	}

	w1, err := db.CreateRailWidget(RailWidget{
		Name:          "  Fleet Pulse  ",
		Description:   "  Live tok/s  ",
		Author:        "operator",
		Icon:          "⚡",
		Enabled:       true,
		Position:      20,
		HeightPx:      0, // defaults to 180
		Subscriptions: []string{"Lanes", "prs", "lanes", "  "},
		HTML:          "<div>hello</div>",
	})
	if err != nil {
		t.Fatalf("CreateRailWidget w1: %v", err)
	}
	if !strings.HasPrefix(w1.ID, "rw_1_") {
		t.Fatalf("w1.ID = %q, want rw_1_*", w1.ID)
	}
	if w1.Name != "Fleet Pulse" || w1.Description != "Live tok/s" || w1.Version != "1.0.0" ||
		w1.Kind != "custom" || w1.HeightPx != 180 || !w1.Enabled {
		t.Fatalf("w1 normalized wrong: %+v", w1)
	}
	if !reflect.DeepEqual(w1.Subscriptions, []string{"lanes", "prs"}) {
		t.Fatalf("w1.Subscriptions = %v, want [lanes prs]", w1.Subscriptions)
	}

	// Duplicate ID returns Conflict.
	if _, err := db.CreateRailWidget(RailWidget{ID: w1.ID, Name: "Dup"}); !errors.As(err, new(Conflict)) {
		t.Fatalf("duplicate create err = %v, want Conflict", err)
	}

	// Second widget with earlier position orders first.
	w2, err := db.CreateRailWidget(RailWidget{
		Name:          "Active Threads",
		Version:       "2.1.0",
		Enabled:       false,
		Position:      5,
		HeightPx:      240,
		Subscriptions: []string{"active_threads"},
		HTML:          "<p>threads</p>",
	})
	if err != nil {
		t.Fatalf("CreateRailWidget w2: %v", err)
	}

	// Third widget with same position as w2 orders after w2 by created_at/id.
	w3, err := db.CreateRailWidget(RailWidget{
		Name:     "PR Watch",
		Enabled:  true,
		Position: 5,
		HeightPx: 140,
		HTML:     "<p>prs</p>",
	})
	if err != nil {
		t.Fatalf("CreateRailWidget w3: %v", err)
	}

	listed := db.ListRailWidgets()
	if len(listed) != 3 {
		t.Fatalf("list len = %d, want 3", len(listed))
	}
	if listed[0].ID != w2.ID || listed[1].ID != w3.ID || listed[2].ID != w1.ID {
		t.Fatalf("order wrong: got [%s, %s, %s], want [%s, %s, %s]",
			listed[0].ID, listed[1].ID, listed[2].ID, w2.ID, w3.ID, w1.ID)
	}

	// GetRailWidget hit + miss.
	got, ok := db.GetRailWidget(w2.ID)
	if !ok || got.Version != "2.1.0" || got.Enabled || got.HeightPx != 240 {
		t.Fatalf("GetRailWidget(w2) = %+v, %v", got, ok)
	}
	if _, ok := db.GetRailWidget("rw_missing"); ok {
		t.Fatal("expected miss for unknown id")
	}

	// UpdateRailWidget
	w2.Name = "Active Threads v2"
	w2.Enabled = true
	w2.Position = 30
	w2.Subscriptions = []string{"active_threads", "voice"}
	updated, err := db.UpdateRailWidget(w2)
	if err != nil {
		t.Fatalf("UpdateRailWidget: %v", err)
	}
	if updated.Name != "Active Threads v2" || !updated.Enabled || updated.Position != 30 ||
		!reflect.DeepEqual(updated.Subscriptions, []string{"active_threads", "voice"}) {
		t.Fatalf("updated = %+v", updated)
	}
	if _, err := db.UpdateRailWidget(RailWidget{ID: "rw_missing", Name: "X"}); !errors.As(err, new(NotFound)) {
		t.Fatalf("missing update err = %v, want NotFound", err)
	}

	// DeleteRailWidget
	if err := db.DeleteRailWidget(w3.ID); err != nil {
		t.Fatalf("DeleteRailWidget: %v", err)
	}
	if err := db.DeleteRailWidget(w3.ID); !errors.As(err, new(NotFound)) {
		t.Fatalf("second delete err = %v, want NotFound", err)
	}

	// Reopen continues sequence cleanly past max.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	w4, err := reopened.CreateRailWidget(RailWidget{Name: "After Restart", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w4.ID, "rw_3_") && !strings.HasPrefix(w4.ID, "rw_4_") {
		t.Fatalf("w4.ID after restart = %q, expected continued seq", w4.ID)
	}
	if len(reopened.ListRailWidgets()) != 3 {
		t.Fatalf("expected 3 widgets after restart, got %d", len(reopened.ListRailWidgets()))
	}
}
