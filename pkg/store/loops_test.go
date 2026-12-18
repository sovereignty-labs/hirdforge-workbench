package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func newLoopsDB(t *testing.T) *DB {
	t.Helper()
	db := newTestDB(t)
	if err := db.EnsureLoopsSchema(); err != nil {
		t.Fatalf("EnsureLoopsSchema: %v", err)
	}
	return db
}

func TestLoopStoreEnsureSchemaIdempotent(t *testing.T) {
	db := newLoopsDB(t)
	if err := db.EnsureLoopsSchema(); err != nil {
		t.Fatalf("second EnsureLoopsSchema: %v", err)
	}
	var n int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN
		 ('loop_runs','loop_iterations','idx_loop_runs_thread','idx_loop_iterations_loop')`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("schema objects = %d err=%v, want 4", n, err)
	}
}

func TestLoopStoreRunRoundTrip(t *testing.T) {
	db := newLoopsDB(t)
	started := "2026-11-22T10:00:00Z"
	r, err := db.CreateLoopRun(LoopRun{
		ThreadID: "t1", Kind: "verify-until-green", Goal: "green build",
		VerifyCommand: "go test ./...", MaxIterations: 3, StartedAt: &started,
	})
	if err != nil {
		t.Fatalf("CreateLoopRun: %v", err)
	}
	if r.ID == "" || r.Status != "pending" || r.CreatedAt == "" || r.MaxWallClockSec != 900 {
		t.Fatalf("defaults not applied: %+v", r)
	}

	got, err := db.GetLoopRun(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Goal != "green build" || got.VerifyCommand != "go test ./..." || got.MaxIterations != 3 ||
		got.StartedAt == nil || *got.StartedAt != started || got.FinishedAt != nil {
		t.Fatalf("round trip = %+v", got)
	}

	fin := "2026-11-22T10:05:00Z"
	if err := db.UpdateLoopRun(r.ID, "completed", 2, "verification passed", &fin); err != nil {
		t.Fatal(err)
	}
	got, _ = db.GetLoopRun(r.ID)
	if got.Status != "completed" || got.CurrentIteration != 2 || got.Reason != "verification passed" ||
		got.FinishedAt == nil || *got.FinishedAt != fin {
		t.Fatalf("after update = %+v", got)
	}
	// nil finishedAt keeps the stored value.
	if err := db.UpdateLoopRun(r.ID, "completed", 2, "again", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ = db.GetLoopRun(r.ID); got.FinishedAt == nil || *got.FinishedAt != fin || got.Reason != "again" {
		t.Fatalf("finished_at clobbered: %+v", got)
	}
}

func TestLoopStoreErrors(t *testing.T) {
	db := newLoopsDB(t)
	var nf NotFound
	if _, err := db.GetLoopRun("nope"); !errors.As(err, &nf) {
		t.Fatalf("Get err = %v, want NotFound", err)
	}
	if err := db.UpdateLoopRun("nope", "failed", 0, "", nil); !errors.As(err, &nf) {
		t.Fatalf("Update err = %v, want NotFound", err)
	}
	if err := db.AppendLoopIteration(LoopIteration{LoopID: "nope", Iteration: 1, Phase: "verify"}); !errors.As(err, &nf) {
		t.Fatalf("Append orphan err = %v, want NotFound", err)
	}
	var cf Conflict
	if _, err := db.CreateLoopRun(LoopRun{Kind: "queue-drain"}); !errors.As(err, &cf) {
		t.Fatalf("missing thread err = %v, want Conflict", err)
	}
	r, _ := db.CreateLoopRun(LoopRun{ID: "loop_fixed", ThreadID: "t", Kind: "queue-drain", MaxIterations: 1})
	if _, err := db.CreateLoopRun(LoopRun{ID: r.ID, ThreadID: "t", Kind: "queue-drain", MaxIterations: 1}); !errors.As(err, &cf) {
		t.Fatalf("duplicate id err = %v, want Conflict", err)
	}
}

func TestLoopStoreListRunsNewestFirstAndLimit(t *testing.T) {
	db := newLoopsDB(t)
	var ids []string
	for i := 0; i < 4; i++ {
		r, err := db.CreateLoopRun(LoopRun{
			ThreadID: "t1", Kind: "queue-drain", MaxIterations: 1,
			CreatedAt: "2026-11-22T10:00:00Z", // same second: rowid tie-break must order
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	if _, err := db.CreateLoopRun(LoopRun{ThreadID: "t2", Kind: "queue-drain", MaxIterations: 1}); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListLoopRuns("t1", 0)
	if err != nil || len(list) != 4 {
		t.Fatalf("list = %d err=%v", len(list), err)
	}
	for i, r := range list {
		if r.ID != ids[len(ids)-1-i] {
			t.Fatalf("order[%d] = %s, want %s", i, r.ID, ids[len(ids)-1-i])
		}
	}
	if limited, _ := db.ListLoopRuns("t1", 2); len(limited) != 2 {
		t.Fatalf("limit not applied: %d", len(limited))
	}
	if none, err := db.ListLoopRuns("nobody", 10); err != nil || none == nil || len(none) != 0 {
		t.Fatalf("empty list = %v err=%v (want empty non-nil)", none, err)
	}
}

func TestLoopStoreIterationsOrderedAndBoolRoundTrip(t *testing.T) {
	db := newLoopsDB(t)
	r, _ := db.CreateLoopRun(LoopRun{ThreadID: "t", Kind: "verify-until-green", VerifyCommand: "x", MaxIterations: 3})
	for _, it := range []LoopIteration{
		{LoopID: r.ID, Iteration: 2, Phase: "verify", Passed: true, Summary: "ok"},
		{LoopID: r.ID, Iteration: 1, Phase: "repair", Error: "boom"},
		{LoopID: r.ID, Iteration: 1, Phase: "verify", Summary: "failed (exit 1)"},
	} {
		if err := db.AppendLoopIteration(it); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.ListLoopIterations(r.ID)
	if err != nil || len(got) != 3 {
		t.Fatalf("iterations = %+v err=%v", got, err)
	}
	// iteration asc, then insertion order: (1,repair) was inserted before (1,verify).
	if got[0].Iteration != 1 || got[0].Phase != "repair" || got[0].Error != "boom" ||
		got[1].Phase != "verify" || got[2].Iteration != 2 || !got[2].Passed || got[0].Passed {
		t.Fatalf("ordering/bool round trip wrong: %+v", got)
	}
	if got[0].StartedAt == "" || got[0].FinishedAt == "" || got[0].ID == 0 {
		t.Fatalf("defaults missing: %+v", got[0])
	}
	if none, err := db.ListLoopIterations("nope"); err != nil || none == nil || len(none) != 0 {
		t.Fatalf("empty = %v err=%v", none, err)
	}
}

// Absence-of-side-effect: deleting one thread's loops must not touch another's.
func TestLoopStoreDeleteThreadLoopsIsScoped(t *testing.T) {
	db := newLoopsDB(t)
	a, _ := db.CreateLoopRun(LoopRun{ThreadID: "ta", Kind: "queue-drain", MaxIterations: 1})
	b, _ := db.CreateLoopRun(LoopRun{ThreadID: "tb", Kind: "queue-drain", MaxIterations: 1})
	for _, id := range []string{a.ID, b.ID} {
		if err := db.AppendLoopIteration(LoopIteration{LoopID: id, Iteration: 1, Phase: "queue"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.DeleteThreadLoops("ta"); err != nil {
		t.Fatal(err)
	}
	var nf NotFound
	if _, err := db.GetLoopRun(a.ID); !errors.As(err, &nf) {
		t.Fatalf("ta run survived: %v", err)
	}
	if its, _ := db.ListLoopIterations(a.ID); len(its) != 0 {
		t.Fatalf("ta iterations survived: %+v", its)
	}
	if _, err := db.GetLoopRun(b.ID); err != nil {
		t.Fatalf("tb run was deleted: %v", err)
	}
	if its, _ := db.ListLoopIterations(b.ID); len(its) != 1 {
		t.Fatalf("tb iterations disturbed: %+v", its)
	}
	if err := db.DeleteThreadLoops("nobody"); err != nil {
		t.Fatalf("deleting nothing must succeed: %v", err)
	}
}

func TestLoopStorePersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureLoopsSchema(); err != nil {
		t.Fatal(err)
	}
	r, _ := db.CreateLoopRun(LoopRun{ThreadID: "t", Kind: "queue-drain", MaxIterations: 2, Reason: "r"})
	_ = db.AppendLoopIteration(LoopIteration{LoopID: r.ID, Iteration: 1, Phase: "queue", Passed: true})
	_ = db.Close()

	db2, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if err := db2.EnsureLoopsSchema(); err != nil { // must not wipe data
		t.Fatal(err)
	}
	if got, err := db2.GetLoopRun(r.ID); err != nil || got.Reason != "r" {
		t.Fatalf("reopen run = %+v err=%v", got, err)
	}
	if its, _ := db2.ListLoopIterations(r.ID); len(its) != 1 {
		t.Fatalf("reopen iterations = %+v", its)
	}
}

// P1-3: the startup recovery sweep fails every non-terminal loop run, returns
// the affected rows, and leaves terminal runs alone.
func TestLoopStoreInterruptStaleLoopRuns(t *testing.T) {
	db := newLoopsDB(t)
	mk := func(status string) LoopRun {
		t.Helper()
		r, err := db.CreateLoopRun(LoopRun{ThreadID: "t1", Kind: "queue-drain", Status: status, MaxIterations: 3})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	running, pending := mk("running"), mk("pending")
	completed, failed, cancelled := mk("completed"), mk("failed"), mk("cancelled")

	got, err := db.InterruptStaleLoopRuns("loop interrupted by server restart")
	if err != nil {
		t.Fatalf("InterruptStaleLoopRuns: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("returned %d rows, want 2: %+v", len(got), got)
	}
	ids := map[string]bool{}
	for _, r := range got {
		ids[r.ID] = true
		if r.Status != "failed" || r.Reason != "loop interrupted by server restart" || r.FinishedAt == nil {
			t.Errorf("returned row not updated: %+v", r)
		}
	}
	if !ids[running.ID] || !ids[pending.ID] {
		t.Fatalf("returned ids = %v, want running+pending", ids)
	}
	for _, r := range []LoopRun{running, pending} {
		cur, err := db.GetLoopRun(r.ID)
		if err != nil || cur.Status != "failed" || cur.Reason != "loop interrupted by server restart" || cur.FinishedAt == nil {
			t.Fatalf("persisted %s = %+v, %v", r.ID, cur, err)
		}
	}
	for _, r := range []LoopRun{completed, failed, cancelled} {
		cur, _ := db.GetLoopRun(r.ID)
		if cur.Status != r.Status || cur.Reason != "" || cur.FinishedAt != nil {
			t.Errorf("terminal run %s was modified: %+v", r.ID, cur)
		}
	}
	// Idempotent: nothing left to sweep.
	again, err := db.InterruptStaleLoopRuns("x")
	if err != nil || len(again) != 0 {
		t.Fatalf("second sweep = %+v, %v; want empty", again, err)
	}
}

func TestLoopStoreReviewerRoundTrip(t *testing.T) {
	db := newLoopsDB(t)
	r, err := db.CreateLoopRun(LoopRun{
		ThreadID: "t1", Kind: "implement-review-fix", MaxIterations: 2,
		ReviewHarness: "codex", ReviewModel: "gpt-x",
	})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := db.CreateLoopRun(LoopRun{ThreadID: "t1", Kind: "implement-review-fix", MaxIterations: 2})
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.GetLoopRun(r.ID)
	if err != nil || got.ReviewHarness != "codex" || got.ReviewModel != "gpt-x" {
		t.Fatalf("GetLoopRun = %+v err=%v", got, err)
	}
	list, err := db.ListLoopRuns("t1", 0)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListLoopRuns = %+v err=%v", list, err)
	}
	for _, l := range list {
		switch l.ID {
		case r.ID:
			if l.ReviewHarness != "codex" || l.ReviewModel != "gpt-x" {
				t.Fatalf("listed reviewer = %+v", l)
			}
		case plain.ID:
			if l.ReviewHarness != "" || l.ReviewModel != "" {
				t.Fatalf("plain run grew a reviewer: %+v", l)
			}
		}
	}
	// An update must not disturb the reviewer.
	if err := db.UpdateLoopRun(r.ID, "completed", 1, "ok", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ = db.GetLoopRun(r.ID); got.ReviewHarness != "codex" || got.ReviewModel != "gpt-x" {
		t.Fatalf("reviewer lost on update: %+v", got)
	}
	// The stale-run sweep reads the new columns too.
	stale, err := db.CreateLoopRun(LoopRun{ThreadID: "t2", Kind: "implement-review-fix", Status: "running", MaxIterations: 1, ReviewModel: "m"})
	if err != nil {
		t.Fatal(err)
	}
	swept, err := db.InterruptStaleLoopRuns("restart")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, w := range swept { // the pending "plain" run is swept as well
		if w.ID == stale.ID {
			found = w.ReviewModel == "m"
		}
	}
	if !found {
		t.Fatalf("swept = %+v, want %s carrying its reviewer", swept, stale.ID)
	}
}

// TestMigrateV16ToV17PreservesLoopRuns: a genuine v16 DB (loop_runs without
// the reviewer columns, holding a row) opens, keeps the row with empty
// reviewer fields, and accepts new runs that carry them.
func TestMigrateV16ToV17PreservesLoopRuns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v16.sqlite")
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
	for _, q := range []string{
		`DROP TABLE loop_runs`,
		`CREATE TABLE loop_runs (
			id                 TEXT PRIMARY KEY,
			thread_id          TEXT NOT NULL,
			kind               TEXT NOT NULL,
			status             TEXT NOT NULL,
			goal               TEXT NOT NULL DEFAULT '',
			verify_command     TEXT NOT NULL DEFAULT '',
			max_iterations     INTEGER NOT NULL,
			current_iteration  INTEGER NOT NULL DEFAULT 0,
			max_wall_clock_sec INTEGER NOT NULL DEFAULT 900,
			reason             TEXT NOT NULL DEFAULT '',
			created_at         TEXT NOT NULL,
			started_at         TEXT,
			finished_at        TEXT
		)`,
		`INSERT INTO loop_runs (id, thread_id, kind, status, goal, max_iterations, created_at)
		 VALUES ('loop_old', 't1', 'implement-review-fix', 'completed', 'legacy goal', 2, '2026-11-01T00:00:00Z')`,
		`PRAGMA user_version = 16`,
	} {
		if _, err := raw.Exec(q); err != nil {
			_ = raw.Close()
			t.Fatalf("downgrade exec %q: %v", q, err)
		}
	}
	_ = raw.Close()

	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v16->v17: %v", err)
	}
	defer migrated.Close()
	var ver int
	if err := migrated.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", ver, err, schemaVersion)
	}
	old, err := migrated.GetLoopRun("loop_old")
	if err != nil || old.Goal != "legacy goal" || old.Status != "completed" || old.ReviewHarness != "" || old.ReviewModel != "" {
		t.Fatalf("migrated row = %+v err=%v", old, err)
	}
	fresh, err := migrated.CreateLoopRun(LoopRun{ThreadID: "t1", Kind: "implement-review-fix", MaxIterations: 2, ReviewHarness: "h", ReviewModel: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := migrated.GetLoopRun(fresh.ID); got.ReviewHarness != "h" || got.ReviewModel != "m" {
		t.Fatalf("post-migration reviewer = %+v", got)
	}
}
