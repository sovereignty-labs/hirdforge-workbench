package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestVisualArtifactsCRUDAndPurge(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.sqlite")
	db, err := New(dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, err := db.CreateProject(Project{Path: "/tmp/p15-proj", DefaultModel: "m"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "visuals"})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	turn1 := "u_1_aaaa1111"
	ses1 := "s_1_bbbb2222"
	a1, err := db.CreateVisualArtifact(VisualArtifact{
		ThreadID:   th.ID,
		TurnID:     &turn1,
		SessionID:  &ses1,
		Title:      "Latency Chart",
		Height:     360,
		ByteLength: 2048,
		FilePath:   "va_1.html",
	})
	if err != nil {
		t.Fatalf("CreateVisualArtifact a1: %v", err)
	}
	if !strings.HasPrefix(a1.ID, "va_1_") {
		t.Fatalf("expected va_1_* id, got %q", a1.ID)
	}

	// FilePath MUST NOT serialize on the wire (json:"-").
	rawJSON, err := json.Marshal(a1)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(rawJSON), "va_1.html") || strings.Contains(string(rawJSON), "file_path") {
		t.Fatalf("FilePath leaked in JSON: %s", string(rawJSON))
	}

	preID, err := db.NextVisualArtifactID()
	if err != nil {
		t.Fatalf("NextVisualArtifactID: %v", err)
	}
	a2, err := db.CreateVisualArtifact(VisualArtifact{
		ID:         preID,
		ThreadID:   th.ID,
		TurnID:     &turn1,
		Title:      "Throughput Table",
		Height:     420,
		ByteLength: 4096,
		FilePath:   preID + ".html",
	})
	if err != nil {
		t.Fatalf("CreateVisualArtifact a2: %v", err)
	}

	got, ok := db.GetVisualArtifact(a1.ID)
	if !ok || got.Title != "Latency Chart" || got.Height != 360 || got.FilePath != "va_1.html" {
		t.Fatalf("GetVisualArtifact = (%+v, %v)", got, ok)
	}
	if got.TurnID == nil || *got.TurnID != turn1 {
		t.Fatalf("TurnID = %v, want %s", got.TurnID, turn1)
	}

	list := db.ListVisualArtifacts(th.ID)
	if len(list) != 2 || list[0].ID != a1.ID || list[1].ID != a2.ID {
		t.Fatalf("ListVisualArtifacts = %+v", list)
	}
	if n := db.CountVisualArtifactsForTurn(turn1); n != 2 {
		t.Fatalf("CountVisualArtifactsForTurn = %d, want 2", n)
	}

	if err := db.DeleteVisualArtifact(a1.ID); err != nil {
		t.Fatalf("DeleteVisualArtifact: %v", err)
	}
	if _, ok := db.GetVisualArtifact(a1.ID); ok {
		t.Fatal("a1 should be deleted")
	}
	var nf NotFound
	if err := db.DeleteVisualArtifact(a1.ID); !errors.As(err, &nf) {
		t.Fatalf("second delete err = %v, want NotFound", err)
	}

	// Reopen continues va sequence past stored max.
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db2, err := New(dbPath)
	if err != nil {
		t.Fatalf("reopen New: %v", err)
	}
	defer db2.Close()

	a3, err := db2.CreateVisualArtifact(VisualArtifact{
		ThreadID:   th.ID,
		Title:      "Post-Restart Artifact",
		Height:     300,
		ByteLength: 512,
		FilePath:   "va_3.html",
	})
	if err != nil {
		t.Fatalf("CreateVisualArtifact after reopen: %v", err)
	}
	if !strings.HasPrefix(a3.ID, "va_3_") {
		t.Fatalf("expected va_3_* after reopen, got %q", a3.ID)
	}

	// PurgeThread removes visual_artifacts rows alongside the thread.
	if err := db2.PurgeThread(th.ID); err != nil {
		t.Fatalf("PurgeThread: %v", err)
	}
	if rem := db2.ListVisualArtifacts(th.ID); len(rem) != 0 {
		t.Fatalf("visual_artifacts after PurgeThread = %d, want 0", len(rem))
	}
}

func TestV10ToV11Migration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "v10.sqlite")

	// Build a genuine v10 database by opening a fresh DB, dropping
	// visual_artifacts, and setting PRAGMA user_version = 10.
	db, err := New(dbPath)
	if err != nil {
		t.Fatalf("seed New: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, q := range []string{
		`DROP TABLE IF EXISTS visual_artifacts`,
		`PRAGMA user_version = 10`,
	} {
		if _, err := raw.Exec(q); err != nil {
			_ = raw.Close()
			t.Fatalf("downgrade exec %q: %v", q, err)
		}
	}
	_ = raw.Close()

	// Reopening via store.New must run v10 -> v11 cleanly.
	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v10->v11: %v", err)
	}
	defer migrated.Close()

	var ver int
	if err := migrated.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if ver != schemaVersion {
		t.Fatalf("user_version = %d, want %d", ver, schemaVersion)
	}

	a, err := migrated.CreateVisualArtifact(VisualArtifact{
		ThreadID:   "t_1_deadbeef",
		Title:      "Migrated",
		Height:     200,
		ByteLength: 100,
		FilePath:   "migrated.html",
	})
	if err != nil {
		t.Fatalf("CreateVisualArtifact post-migration: %v", err)
	}
	if _, ok := migrated.GetVisualArtifact(a.ID); !ok {
		t.Fatal("artifact not found after v10->v11 migration")
	}
}
