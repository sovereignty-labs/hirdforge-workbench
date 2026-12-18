package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

var v19Cols = []string{"applied_sha", "applied_at"}

// downgradeToV18 rewrites a fresh DB into a genuine v18 layout (no v19
// columns) holding one done child_tasks row.
func downgradeToV18(t *testing.T, dbPath string) {
	t.Helper()
	db, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, c := range v19Cols {
		if _, err := raw.Exec(`ALTER TABLE child_tasks DROP COLUMN ` + c); err != nil {
			t.Fatalf("drop %s: %v", c, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO child_tasks(id,parent_thread_id,parent_session_id,project_id,child_thread_id,prompt,state,worktree_path,branch,created_at,updated_at,commit_sha)
		 VALUES('ct_1_deadbeef','t1','s1','p1','t2','legacy prompt','done','/w','b','2026-11-01T00:00:00Z','2026-11-01T00:00:00Z','abc1234')`,
		`PRAGMA user_version = 18`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
}

func TestSchemaV19Fresh(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "fresh.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v := userVersion(t, db.db); v != schemaVersion || v < 19 {
		t.Fatalf("user_version = %d, want %d (>=19)", v, schemaVersion)
	}
	cols := childTaskColumns(t, db.db)
	for _, c := range v19Cols {
		if !cols[c] {
			t.Fatalf("fresh schema missing child_tasks.%s", c)
		}
	}
}

func TestMigrateV18ToV19PreservesChildTasks(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v18.sqlite")
	downgradeToV18(t, dbPath)

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if cols := childTaskColumns(t, raw); cols["applied_sha"] || cols["applied_at"] {
		t.Fatal("downgrade fixture still has v19 columns")
	}
	raw.Close()

	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v18->v19: %v", err)
	}
	defer migrated.Close()
	if v := userVersion(t, migrated.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	old, ok := migrated.GetChildTask("ct_1_deadbeef")
	if !ok || old.Prompt != "legacy prompt" || old.CommitSHA != "abc1234" {
		t.Fatalf("legacy row = %+v ok=%v", old, ok)
	}
	if old.AppliedSHA != "" || old.AppliedAt != "" {
		t.Fatalf("NULL v19 columns must scan as empty, got %+v", old)
	}
	list, errs := migrated.ListChildTasksByParentSafe("t1")
	if len(errs) != 0 || len(list) != 1 || list[0].AppliedSHA != "" {
		t.Fatalf("list = %+v errs=%v", list, errs)
	}
}

func TestMarkChildTaskAppliedPersistsAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "apply.sqlite")
	db, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := db.CreateChildTask(ChildTask{ParentThreadID: "t1", ParentSessionID: "s1", ProjectID: "p1",
		ChildThreadID: "t2", Prompt: "p", State: ChildTaskRunning, WorktreePath: "/w", Branch: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if ct.AppliedSHA != "" || ct.AppliedAt != "" {
		t.Fatalf("new task must start unapplied: %+v", ct)
	}
	sha := "0123456789abcdef0123456789abcdef01234567"
	got, err := db.MarkChildTaskApplied(ct.ID, sha)
	if err != nil {
		t.Fatalf("MarkChildTaskApplied: %v", err)
	}
	if got.ID != ct.ID || got.AppliedSHA != sha || got.AppliedAt == "" || got.UpdatedAt == "" {
		t.Fatalf("returned = %+v", got)
	}
	if got.State != ChildTaskRunning {
		t.Fatalf("MarkChildTaskApplied must not change state, got %q", got.State)
	}
	if _, err := db.MarkChildTaskApplied("ct_nope", sha); !errorsIsNotFound(err) {
		t.Fatalf("unknown id: err = %v, want NotFound", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	re, ok := db2.GetChildTask(ct.ID)
	if !ok || re.AppliedSHA != sha || re.AppliedAt != got.AppliedAt {
		t.Fatalf("after reopen = %+v ok=%v, want applied_sha=%s applied_at=%s", re, ok, sha, got.AppliedAt)
	}
	list, errs := db2.ListChildTasksByParentSafe("t1")
	if len(errs) != 0 || len(list) != 1 || list[0].AppliedSHA != sha {
		t.Fatalf("list = %+v errs=%v", list, errs)
	}
}

// A corrupt files_changed_json must not stop the applied columns scanning
// (partial-scan resilience) nor MarkChildTaskApplied from landing.
func TestMarkChildTaskAppliedWithCorruptFilesJSON(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "corrupt.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ct, err := db.CreateChildTask(ChildTask{ParentThreadID: "t1", ParentSessionID: "s1", ProjectID: "p1",
		ChildThreadID: "t2", Prompt: "p", State: ChildTaskDone, WorktreePath: "/w", Branch: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE child_tasks SET files_changed_json='{not json' WHERE id=?`, ct.ID); err != nil {
		t.Fatal(err)
	}
	got, err := db.MarkChildTaskApplied(ct.ID, "abcdef1")
	if err != nil {
		t.Fatalf("MarkChildTaskApplied on corrupt row: %v", err)
	}
	if got.AppliedSHA != "abcdef1" || got.AppliedAt == "" {
		t.Fatalf("returned = %+v", got)
	}
	safe, ok, serr := db.GetChildTaskSafe(ct.ID)
	if !ok || safe.AppliedSHA != "abcdef1" || serr == nil {
		t.Fatalf("safe = %+v ok=%v err=%v, want applied_sha scanned alongside the malformed error", safe, ok, serr)
	}
}

func errorsIsNotFound(err error) bool {
	_, ok := err.(NotFound)
	return ok
}
