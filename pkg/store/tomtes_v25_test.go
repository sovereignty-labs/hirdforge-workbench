package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestSchemaV25Fresh pins that a fresh DB lands on v25 with the voice column
// present (via TomtesSchemaDDL) and defaults to ”.
func TestSchemaV25Fresh(t *testing.T) {
	db := newTestDB(t)
	if schemaVersion != 30 {
		t.Fatalf("schemaVersion = %d, want 30", schemaVersion)
	}
	if v := userVersion(t, db.db); v != 30 {
		t.Fatalf("user_version = %d, want 30", v)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('tomtes') WHERE name='voice'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("tomtes.voice column missing (n=%d err=%v)", n, err)
	}
}

// TestMigrateV24ToV25Voice adds the voice column onto a genuine v24 layout,
// keeps pre-existing rows (voice defaults to ”), and round-trips a Tomte's
// voice through create/update/read.
func TestMigrateV24ToV25Voice(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v24.sqlite")
	db, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := db.CreateTomte(Tomte{Name: "Legacy Voice", Role: "announcer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Rewrite the fresh DB into a genuine v24 layout (no voice column).
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`ALTER TABLE tomtes DROP COLUMN voice`); err != nil {
		t.Fatalf("drop voice column: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 24`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v24->v25: %v", err)
	}
	defer migrated.Close()
	if v := userVersion(t, migrated.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	old, ok := migrated.GetTomte(legacy.ID)
	if !ok {
		t.Fatal("legacy tomte lost in migration")
	}
	if old.Voice != "" {
		t.Fatalf("migrated voice = %q, want '' (column default)", old.Voice)
	}
	// Reopening the already-v25 DB must not re-run the ALTER (the fresh-DB
	// init path tolerates the duplicate; the migrated path skips the step).
	migrated2, err := New(dbPath)
	if err != nil {
		t.Fatalf("reopen v25 db: %v", err)
	}
	migrated2.Close()

	// Create with a voice, update it, read it back.
	created, err := migrated.CreateTomte(Tomte{Name: "Speaker", Role: "voice", Voice: "tara"})
	if err != nil {
		t.Fatalf("create tomte with voice: %v", err)
	}
	if created.Voice != "tara" {
		t.Fatalf("created voice = %q, want tara", created.Voice)
	}
	got, ok := migrated.GetTomte(created.ID)
	if !ok || got.Voice != "tara" {
		t.Fatalf("get = %+v ok=%v, want voice tara", got, ok)
	}
	got.Voice = "dan"
	updated, err := migrated.UpdateTomte(got)
	if err != nil {
		t.Fatalf("update tomte voice: %v", err)
	}
	if updated.Voice != "dan" {
		t.Fatalf("updated voice = %q, want dan", updated.Voice)
	}
	if all := migrated.ListTomtes(); len(all) != 2 {
		t.Fatalf("ListTomtes = %d rows, want 2", len(all))
	}
	// Empty voice stays empty (the default), never a scan error.
	blank, err := migrated.CreateTomte(Tomte{Name: "Blank", Role: "silent"})
	if err != nil {
		t.Fatalf("create tomte without voice: %v", err)
	}
	if blank.Voice != "" {
		t.Fatalf("blank voice = %q, want ''", blank.Voice)
	}
	if _, ok := migrated.GetTomteByThreadID(""); ok {
		t.Fatal("empty thread id must not match a tomte")
	}
	_ = strings.TrimSpace("") // keep strings imported for future assertions
}
