package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func userVersion(t *testing.T, raw interface {
	QueryRow(string, ...any) *sql.Row
}) int {
	t.Helper()
	var v int
	if err := raw.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func childTaskColumns(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(child_tasks)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	return cols
}

var v18Cols = []string{"squad_role", "harness_id", "commit_sha", "files_changed_json"}

// downgradeToV17 rewrites a fresh DB into a genuine v17 layout (no v18 columns)
// holding one legacy child_tasks row.
func downgradeToV17(t *testing.T, dbPath string) {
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
	for _, c := range append([]string{"applied_sha", "applied_at"}, v18Cols...) {
		if _, err := raw.Exec(`ALTER TABLE child_tasks DROP COLUMN ` + c); err != nil {
			t.Fatalf("drop %s: %v", c, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO child_tasks(id,parent_thread_id,parent_session_id,project_id,child_thread_id,prompt,state,worktree_path,branch,created_at,updated_at)
		 VALUES('ct_1_deadbeef','t1','s1','p1','t2','legacy prompt','done','/w','b','2026-11-01T00:00:00Z','2026-11-01T00:00:00Z')`,
		`PRAGMA user_version = 17`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
}

func TestSchemaV18FreshSingleTransaction(t *testing.T) {
	if schemaVersion < 19 {
		t.Fatalf("schemaVersion = %d, want >= 19", schemaVersion)
	}
	db, err := New(filepath.Join(t.TempDir(), "fresh.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v := userVersion(t, db.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	cols := childTaskColumns(t, db.db)
	for _, c := range v18Cols {
		if !cols[c] {
			t.Fatalf("fresh schema missing child_tasks.%s", c)
		}
	}
}

func TestMigrateV17ToV18PreservesChildTasks(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v17.sqlite")
	downgradeToV17(t, dbPath)

	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v17->v18: %v", err)
	}
	defer migrated.Close()
	if v := userVersion(t, migrated.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	old, ok := migrated.GetChildTask("ct_1_deadbeef")
	if !ok || old.Prompt != "legacy prompt" || old.State != ChildTaskDone {
		t.Fatalf("legacy row = %+v ok=%v", old, ok)
	}
	if old.SquadRole != "" || old.HarnessID != "" || old.CommitSHA != "" || old.FilesChanged != nil {
		t.Fatalf("NULL v18 columns must scan as zero values, got %+v", old)
	}
}

// TestMigrationRollsBackOnFailure: a failing migration step leaves the DB at its
// old user_version with none of the earlier statements of the same upgrade applied.
func TestMigrationRollsBackOnFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v17-fail.sqlite")
	downgradeToV17(t, dbPath)

	orig := v18Migration
	v18Migration = []string{
		`ALTER TABLE child_tasks ADD COLUMN squad_role TEXT`,
		`THIS IS NOT SQL`,
	}
	_, err := New(dbPath)
	v18Migration = orig
	if err == nil || !strings.Contains(err.Error(), "migrate schema") {
		t.Fatalf("want migrate error, got %v", err)
	}

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if v := userVersion(t, raw); v != 17 {
		t.Fatalf("user_version after failed migration = %d, want 17", v)
	}
	if childTaskColumns(t, raw)["squad_role"] {
		t.Fatal("squad_role column survived a rolled-back migration")
	}
	// The DB is still intact and a clean retry succeeds.
	db, err := New(dbPath)
	if err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	defer db.Close()
	if v := userVersion(t, db.db); v != schemaVersion {
		t.Fatalf("user_version after retry = %d, want %d", v, schemaVersion)
	}
}

func TestChildTaskV18RoundTrip(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "rt.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	created, err := db.CreateChildTask(ChildTask{
		ParentThreadID: "t1", ParentSessionID: "s1", ProjectID: "p1", ChildThreadID: "t2",
		Prompt: "do it", WorktreePath: "/w", Branch: "b",
		SquadRole: "systems-backend",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetChildTask(created.ID)
	if got.SquadRole != "systems-backend" || got.HarnessID != "" || got.CommitSHA != "" || got.FilesChanged != nil {
		t.Fatalf("after create: %+v", got)
	}

	harness, sha := "claude-code", "abc123"
	files := []string{"a.go", "b/c.go"}
	if _, err := db.TransitionChildTask(created.ID, ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{HarnessID: &harness}); err != nil {
		t.Fatal(err)
	}
	// nil pointers must not overwrite recorded values.
	done, err := db.TransitionChildTask(created.ID, ChildTaskRunning, ChildTaskDone, ChildTaskTransition{CommitSHA: &sha, FilesChanged: &files})
	if err != nil {
		t.Fatal(err)
	}
	if done.SquadRole != "systems-backend" || done.HarnessID != "claude-code" || done.CommitSHA != sha || !reflect.DeepEqual(done.FilesChanged, files) {
		t.Fatalf("after done: %+v", done)
	}
	if again, _ := db.GetChildTask(created.ID); !reflect.DeepEqual(again, done) {
		t.Fatalf("reread differs: %+v vs %+v", again, done)
	}
}

func TestChildTaskFilesChangedEmptyAndNil(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "files.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func() ChildTask {
		c, err := db.CreateChildTask(ChildTask{ParentThreadID: "t1", ParentSessionID: "s1", ProjectID: "p1", ChildThreadID: "t2", Prompt: "p", WorktreePath: "/w", Branch: "b"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := mk()
	empty := []string{}
	if _, err := db.TransitionChildTask(c.ID, ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{FilesChanged: &empty}); err != nil {
		t.Fatal(err)
	}
	var raw sql.NullString
	if err := db.db.QueryRow(`SELECT files_changed_json FROM child_tasks WHERE id=?`, c.ID).Scan(&raw); err != nil || raw.String != "[]" {
		t.Fatalf("files_changed_json = %+v (%v), want []", raw, err)
	}
	// nil leaves the stored `[]` alone.
	if _, err := db.TransitionChildTask(c.ID, ChildTaskRunning, ChildTaskDone, ChildTaskTransition{}); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT files_changed_json FROM child_tasks WHERE id=?`, c.ID).Scan(&raw); err != nil || raw.String != "[]" {
		t.Fatalf("files_changed_json after nil = %+v (%v), want []", raw, err)
	}
}

func TestChildTaskMalformedFilesChangedIsLoud(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "bad.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := db.CreateChildTask(ChildTask{ParentThreadID: "t1", ParentSessionID: "s1", ProjectID: "p1", ChildThreadID: "t2", Prompt: "p", WorktreePath: "/w", Branch: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE child_tasks SET files_changed_json='{not json' WHERE id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	row := db.db.QueryRow(`SELECT `+childTaskCols+` FROM child_tasks WHERE id=?`, c.ID)
	if _, err := scanChildTask(row); err == nil || !strings.Contains(err.Error(), "malformed files_changed_json") {
		t.Fatalf("want malformed files_changed_json error, got %v", err)
	}
}

// TestListChildTasksByStateSafeSkipsCorruptRowLoudly: one corrupt
// files_changed_json must not block recovery — the healthy row is returned,
// and the corrupt one is returned too (id/state intact, FilesChanged nil, so
// recovery can settle it and free the parent's cap slot) AND reported by task
// ID, never dropped silently. The strict ListChildTasksByState still faults
// (unchanged behavior).
func TestListChildTasksByStateSafeSkipsCorruptRowLoudly(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "safe.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func(thread string) ChildTask {
		c, err := db.CreateChildTask(ChildTask{ParentThreadID: "t1", ParentSessionID: "s1", ProjectID: "p1", ChildThreadID: thread, Prompt: "p", WorktreePath: "/w", Branch: "b"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	healthy, corrupt := mk("t2"), mk("t3")
	if _, err := db.db.Exec(`UPDATE child_tasks SET files_changed_json='{not json' WHERE id=?`, corrupt.ID); err != nil {
		t.Fatal(err)
	}
	got, errs := db.ListChildTasksByStateSafe(healthy.State)
	if len(got) != 2 || got[0].ID != healthy.ID || got[1].ID != corrupt.ID {
		t.Fatalf("rows = %+v, want %s then the partially-decoded %s", got, healthy.ID, corrupt.ID)
	}
	if got[1].State != corrupt.State || got[1].ParentThreadID != "t1" || got[1].FilesChanged != nil {
		t.Fatalf("corrupt row = %+v, want state/parent intact and FilesChanged nil", got[1])
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), corrupt.ID) || !strings.Contains(errs[0].Error(), "malformed files_changed_json") {
		t.Fatalf("errs = %v, want one error naming %s", errs, corrupt.ID)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("strict ListChildTasksByState must still fault on a corrupt row")
			}
		}()
		db.ListChildTasksByState(healthy.State)
	}()
}

// TestListChildTasksByParentSafeReturnsCorruptRowAndError: the read path used
// by GET /threads/{id}/tasks must not panic on a corrupt row.
func TestListChildTasksByParentSafeReturnsCorruptRowAndError(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "parent-safe.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func(parent, thread string) ChildTask {
		c, err := db.CreateChildTask(ChildTask{ParentThreadID: parent, ParentSessionID: "s1", ProjectID: "p1", ChildThreadID: thread, Prompt: "p", WorktreePath: "/w", Branch: "b"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, bad, other := mk("t1", "t2"), mk("t1", "t3"), mk("tX", "t4")
	if _, err := db.db.Exec(`UPDATE child_tasks SET files_changed_json='{not json' WHERE id=?`, bad.ID); err != nil {
		t.Fatal(err)
	}
	got, errs := db.ListChildTasksByParentSafe("t1")
	if len(got) != 2 || got[0].ID != a.ID || got[1].ID != bad.ID {
		t.Fatalf("rows = %+v, want %s and %s (not %s)", got, a.ID, bad.ID, other.ID)
	}
	if len(errs) != 1 || !errors.Is(errs[0], ErrMalformedFilesChanged) || !strings.Contains(errs[0].Error(), bad.ID) {
		t.Fatalf("errs = %v, want one malformed error naming %s", errs, bad.ID)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("strict ListChildTasks must still fault on a corrupt row")
			}
		}()
		db.ListChildTasks("t1")
	}()
	// GetChildTaskSafe returns the partial record; GetChildTask stays strict.
	c, ok, gerr := db.GetChildTaskSafe(bad.ID)
	if !ok || c.ID != bad.ID || !errors.Is(gerr, ErrMalformedFilesChanged) {
		t.Fatalf("GetChildTaskSafe = %+v ok=%v err=%v", c, ok, gerr)
	}
	// Settling with an explicit empty FilesChanged repairs the column.
	empty := []string{}
	if _, err := db.TransitionChildTask(bad.ID, ChildTaskQueued, ChildTaskFailed, ChildTaskTransition{FilesChanged: &empty}); err != nil {
		t.Fatalf("settle corrupt row: %v", err)
	}
	if got, _ := db.ListChildTasksByParentSafe("t1"); len(got) != 2 {
		t.Fatalf("after repair rows = %d", len(got))
	}
	if _, errs := db.ListChildTasksByParentSafe("t1"); len(errs) != 0 {
		t.Fatalf("errs after repair = %v, want none", errs)
	}
}
