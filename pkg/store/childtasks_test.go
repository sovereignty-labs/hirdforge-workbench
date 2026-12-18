package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// isConflict / isNotFound read the store's two verdict types (the same read
// asConflict in store_test.go does).
func isConflict(err error) bool { var c Conflict; return errors.As(err, &c) }
func isNotFound(err error) bool { var n NotFound; return errors.As(err, &n) }

// newChildTask plants one record through the real create path.
func newChildTask(t *testing.T, d *DB, parent string) ChildTask {
	t.Helper()
	c, err := d.CreateChildTask(ChildTask{
		ParentThreadID:  parent,
		ParentSessionID: "s_1_parent",
		ProjectID:       "p_1_proj",
		ChildThreadID:   "t_1_child",
		Prompt:          "do the thing",
		WorktreePath:    "/wt/child",
		Branch:          "wb/p_1_proj/t_1_child",
	})
	if err != nil {
		t.Fatalf("CreateChildTask: %v", err)
	}
	return c
}

// TestChildTaskCreateRoundTrip pins §1/§3: the record is created `queued`,
// mints a ct_<seq>_<hex8> id, and round-trips through close+reopen — the
// handle a parent is promised has to outlive the process that wrote it.
func TestChildTaskCreateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.sqlite"
	d, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c := newChildTask(t, d, "t_1_parent")
	if c.State != ChildTaskQueued {
		t.Errorf("state = %q, want %q", c.State, ChildTaskQueued)
	}
	if !strings.HasPrefix(c.ID, "ct_") {
		t.Errorf("id = %q, want the ct_<seq>_<hex8> shape", c.ID)
	}
	if c.CreatedAt == "" || c.UpdatedAt == "" {
		t.Errorf("timestamps = %q/%q, want both stamped", c.CreatedAt, c.UpdatedAt)
	}
	if got, ok := d.GetChildTask(c.ID); !ok || got.ID != c.ID || got.Prompt != c.Prompt {
		t.Errorf("GetChildTask = %+v ok=%v, want the stored record", got, ok)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	d2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer d2.Close()
	got, ok := d2.GetChildTask(c.ID)
	if !ok {
		t.Fatalf("record vanished after reopen — the durable handle is not durable")
	}
	if got.State != ChildTaskQueued || got.WorktreePath != "/wt/child" || got.Branch != "wb/p_1_proj/t_1_child" {
		t.Errorf("reopened record = %+v, want the stored record unchanged", got)
	}
	// The id sequence continues past the reopen (D39's collision guard).
	next, err := d2.CreateChildTask(ChildTask{ParentThreadID: "t_1_parent", ChildThreadID: "t_2_child",
		ProjectID: "p_1_proj", ParentSessionID: "s_1_parent", Prompt: "p", WorktreePath: "/w", Branch: "b"})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if next.ID == c.ID || !strings.HasPrefix(next.ID, "ct_2_") {
		t.Errorf("second id = %q, want a fresh ct_2_… (seq continues past reopen)", next.ID)
	}
}

// TestChildTaskTransitionCAS pins §2's machine and its race rule: a
// transition only lands from the state it expects, illegal edges (e.g.
// queued→done, running→queued, unknown targets) are refused, a lost race is a
// Conflict (never a second terminal state), an unknown id is a NotFound, and a
// terminal state is terminal — no writer gets to move a child out of it.
func TestChildTaskTransitionCAS(t *testing.T) {
	d := newTestDB(t)
	c := newChildTask(t, d, "t_1_parent")

	res, err := d.TransitionChildTask(c.ID, "", ChildTaskRunning, ChildTaskTransition{})
	if !isConflict(err) || res.ID != "" {
		t.Errorf("empty from-state: err=%v rec=%+v, want a Conflict", err, res)
	}
	// Illegal §2 edges from queued: cannot skip running straight to done,
	// self-transition, or jump to an unknown state.
	for _, badTo := range []string{ChildTaskDone, ChildTaskQueued, "bogus", ""} {
		if _, err := d.TransitionChildTask(c.ID, ChildTaskQueued, badTo, ChildTaskTransition{}); !isConflict(err) {
			t.Errorf("illegal queued->%q: err=%v, want Conflict", badTo, err)
		}
	}

	ses := "s_7_child"
	model := "flash1"
	endpoint := "default"
	run, err := d.TransitionChildTask(c.ID, ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{
		ChildSessionID: &ses, Model: &model, Endpoint: &endpoint,
	})
	if err != nil {
		t.Fatalf("queued→running: %v", err)
	}
	if run.State != ChildTaskRunning || run.ChildSessionID != ses || run.Model != model || run.Endpoint != endpoint {
		t.Fatalf("running record = %+v, want the start evidence recorded", run)
	}

	// Illegal §2 edges from running: cannot rewind to queued or self-transition.
	for _, badTo := range []string{ChildTaskQueued, ChildTaskRunning, "bogus"} {
		if _, err := d.TransitionChildTask(c.ID, ChildTaskRunning, badTo, ChildTaskTransition{}); !isConflict(err) {
			t.Errorf("illegal running->%q: err=%v, want Conflict", badTo, err)
		}
	}

	// A second writer racing the same transition loses cleanly.
	if _, err := d.TransitionChildTask(c.ID, ChildTaskQueued, ChildTaskCancelled, ChildTaskTransition{}); !isConflict(err) {
		t.Errorf("racing queued→cancelled: err=%v, want Conflict (the first writer stands)", err)
	}
	if got, _ := d.GetChildTask(c.ID); got.State != ChildTaskRunning {
		t.Errorf("state after the lost race = %q, want running (the winner's state)", got.State)
	}

	done, err := d.TransitionChildTask(c.ID, ChildTaskRunning, ChildTaskDone, ChildTaskTransition{Result: strPtr("all done")})
	if err != nil {
		t.Fatalf("running→done: %v", err)
	}
	if done.Result != "all done" {
		t.Errorf("done record = %+v, want the result", done)
	}

	// Terminal is terminal: every exit out of `done` is refused, including a
	// cancel that thinks the child is still running.
	for _, from := range []string{ChildTaskDone, ChildTaskCancelled, ChildTaskFailed} {
		if _, err := d.TransitionChildTask(c.ID, from, ChildTaskCancelled, ChildTaskTransition{}); !isConflict(err) {
			t.Errorf("transition from terminal %q: err=%v, want Conflict", from, err)
		}
	}
	if _, err := d.TransitionChildTask(c.ID, ChildTaskRunning, ChildTaskDone, ChildTaskTransition{}); !isConflict(err) {
		t.Errorf("running→done on a done record: err=%v, want Conflict (the record moved under us)", err)
	}
	if _, err := d.TransitionChildTask("ct_9_nope", ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{}); !isNotFound(err) {
		t.Errorf("unknown id: err=%v, want NotFound", err)
	}
}

// TestChildTaskCapCount pins §7.1's read: only non-terminal records hold a
// slot, and the count is per parent thread (another thread's children are not
// this thread's cap).
func TestChildTaskCapCount(t *testing.T) {
	d := newTestDB(t)
	for i := 0; i < 3; i++ {
		newChildTask(t, d, "t_1_parent")
	}
	other := newChildTask(t, d, "t_2_parent")
	if n := d.CountActiveChildTasks("t_1_parent"); n != 3 {
		t.Errorf("active count = %d, want 3", n)
	}
	if n := d.CountActiveChildTasks("t_2_parent"); n != 1 {
		t.Errorf("other thread's count = %d, want 1 (the cap is per parent)", n)
	}
	// A terminal record releases its slot.
	if _, err := d.TransitionChildTask(other.ID, ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := d.TransitionChildTask(other.ID, ChildTaskRunning, ChildTaskDone, ChildTaskTransition{}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if n := d.CountActiveChildTasks("t_2_parent"); n != 0 {
		t.Errorf("count after settling = %d, want 0 (terminal releases the slot)", n)
	}
	if got := d.ListChildTasks("t_1_parent"); len(got) != 3 || got[0].Prompt == "" {
		t.Errorf("ListChildTasks = %d records, want the parent's 3 in order", len(got))
	}
	if got := d.ListChildTasksByState(ChildTaskDone); len(got) != 1 {
		t.Errorf("ListChildTasksByState(done) = %d, want 1 (the recovery read)", len(got))
	}
}

// TestChildTaskPruneTTL pins §7.3: a terminal record past the TTL is deleted,
// an active record past the TTL survives — deleting a running child's record
// would strand the child with no handle.
func TestChildTaskPruneTTL(t *testing.T) {
	d := newTestDB(t)
	old := time.Now().UTC().Add(-8 * 24 * time.Hour).Format(time.RFC3339)

	done := newChildTask(t, d, "t_1_parent")
	if _, err := d.TransitionChildTask(done.ID, ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{}); err != nil {
		t.Fatalf("start done: %v", err)
	}
	if _, err := d.TransitionChildTask(done.ID, ChildTaskRunning, ChildTaskDone, ChildTaskTransition{Result: strPtr("x")}); err != nil {
		t.Fatalf("settle done: %v", err)
	}
	running := newChildTask(t, d, "t_1_parent")
	if _, err := d.TransitionChildTask(running.ID, ChildTaskQueued, ChildTaskRunning, ChildTaskTransition{}); err != nil {
		t.Fatalf("settle running: %v", err)
	}
	for _, id := range []string{done.ID, running.ID} {
		if _, err := d.db.Exec(`UPDATE child_tasks SET updated_at=? WHERE id=?`, old, id); err != nil {
			t.Fatalf("backdate %s: %v", id, err)
		}
	}
	// A fresh terminal record (inside the TTL) must survive too.
	fresh := newChildTask(t, d, "t_1_parent")
	if _, err := d.TransitionChildTask(fresh.ID, ChildTaskQueued, ChildTaskFailed, ChildTaskTransition{}); err != nil {
		t.Fatalf("settle failed: %v", err)
	}

	n, err := d.PruneChildTasks(7 * 24 * time.Hour)
	if err != nil {
		t.Fatalf("PruneChildTasks: %v", err)
	}
	if n != 1 {
		t.Errorf("pruned %d, want 1 (only the expired terminal record)", n)
	}
	if _, ok := d.GetChildTask(done.ID); ok {
		t.Error("expired terminal record survived the sweep")
	}
	if _, ok := d.GetChildTask(running.ID); !ok {
		t.Error("active record was pruned — a running child lost its handle")
	}
	if _, ok := d.GetChildTask(fresh.ID); !ok {
		t.Error("terminal record inside the TTL was pruned")
	}
}

// TestChildTasksMigrationV7 pins the store's own upgrade line, the way every
// earlier step is pinned: a database built at v6 (the v5 layout plus
// turns.harness_route, one old turn and one old thread in it) opens under this
// binary as v7 with child_tasks present and the old rows unchanged; a fresh
// database gets the same table from the fresh path. The ladder and the fresh
// path must not drift.
func TestChildTasksMigrationV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE projects (id TEXT PRIMARY KEY, path TEXT NOT NULL, repo_url TEXT, is_git_repo INTEGER NOT NULL, default_model TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT, sort_key INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE threads (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT NOT NULL, branch TEXT NOT NULL, base_branch TEXT NOT NULL, worktree_path TEXT NOT NULL, model_override TEXT, live_session TEXT, created_at TEXT NOT NULL, archived_at TEXT, parent_thread_id TEXT, endpoint_id TEXT, effort TEXT, access_mode TEXT NOT NULL DEFAULT 'standard', harness_id TEXT NOT NULL DEFAULT 'native', harness_session_ref TEXT)`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, status TEXT NOT NULL, task TEXT NOT NULL, model TEXT NOT NULL, mode TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT, final_content TEXT, error TEXT, child INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE approval_records (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT NOT NULL, mode TEXT NOT NULL, created_at TEXT NOT NULL, step_json TEXT NOT NULL, tier TEXT NOT NULL, rule TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL, decided_at TEXT, decision TEXT, decided_reason TEXT, modified_args TEXT, evidence_json TEXT)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT, thread_id TEXT, session_id TEXT, ts TEXT NOT NULL, kind TEXT NOT NULL, payload_json TEXT)`,
		`CREATE TABLE inference_endpoints (id TEXT PRIMARY KEY, name TEXT NOT NULL, base_url TEXT NOT NULL, auth_ref TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT)`,
		`CREATE TABLE turns (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT, endpoint_id TEXT NOT NULL, model TEXT NOT NULL, effort TEXT, access_mode TEXT NOT NULL, state TEXT NOT NULL, started_at TEXT, finished_at TEXT, harness_id TEXT, harness_version TEXT, stop_reason TEXT, harness_route TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, role TEXT NOT NULL, text TEXT NOT NULL, attachments_json TEXT, created_at TEXT NOT NULL)`,
		`CREATE TABLE mcp_servers (id TEXT PRIMARY KEY, name TEXT NOT NULL, transport TEXT NOT NULL, url TEXT, command TEXT, allow_unmanaged INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, archived_at TEXT)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,created_at) VALUES('t_1_abcd1234','p_1_abcd1234','old','wb/x','main','/wt','2026-01-01T00:00:00Z')`,
		`INSERT INTO turns(id,thread_id,session_id,endpoint_id,model,access_mode,state,started_at) VALUES('u_1_abcd1234','t_1_abcd1234','s_1_abcd1234','','qwen','unmanaged','finished','2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 6`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("v6 setup %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("open a v6 database under this binary: %v", err)
	}
	defer db.Close()

	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	// Nothing that existed before reads differently.
	if th, ok := db.GetThread("t_1_abcd1234"); !ok || th.Title != "old" {
		t.Fatalf("pre-7 thread = %+v, want it unchanged", th)
	}
	if turn, ok := db.GetTurn("u_1_abcd1234"); !ok || turn.HarnessRoute != nil {
		t.Fatalf("pre-6 turn = %+v, want no harness_route", turn)
	}
	// The new table is there and usable.
	c, err := db.CreateChildTask(ChildTask{ParentThreadID: "t_1_abcd1234", ParentSessionID: "s_1_abcd1234",
		ProjectID: "p_1_abcd1234", ChildThreadID: "t_2_child", Prompt: "p", WorktreePath: "/w", Branch: "b"})
	if err != nil {
		t.Fatalf("create a child task after migrating from v6: %v", err)
	}
	if got, ok := db.GetChildTask(c.ID); !ok || got.ParentThreadID != "t_1_abcd1234" {
		t.Fatalf("migrated record = %+v ok=%v, want it readable", got, ok)
	}

	// The fresh path builds the same table (the ladder and the fresh path must
	// not drift).
	fresh, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New (fresh): %v", err)
	}
	defer fresh.Close()
	if _, err := fresh.CreateChildTask(ChildTask{ParentThreadID: "t_1_p", ParentSessionID: "s_1",
		ProjectID: "p_1", ChildThreadID: "t_1_c", Prompt: "p", WorktreePath: "/w", Branch: "b"}); err != nil {
		t.Fatalf("create a child task in a fresh database: %v", err)
	}
}
