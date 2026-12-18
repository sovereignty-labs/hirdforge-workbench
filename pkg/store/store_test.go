package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// newTestDB opens a store on a fresh temp-dir state.sqlite.
func newTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestStoreRoundTrip pins the Task 4.1 acceptance line: every Store method
// round-trips — persist, close, reopen on the same state.sqlite, identical
// reads (order, ids, archive state).
func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.sqlite")

	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	p1, err := db.CreateProject(Project{Path: "/a", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create p1: %v", err)
	}
	p2, err := db.CreateProject(Project{Path: "/b", IsGitRepo: false, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create p2: %v", err)
	}
	th1, err := db.CreateThread(Thread{ProjectID: p1.ID, Title: "first", Branch: "wb/x", BaseBranch: "main", WorktreePath: "/wt/1"})
	if err != nil {
		t.Fatalf("create th1: %v", err)
	}
	ov := "qwen"
	th2, err := db.CreateThread(Thread{ProjectID: p1.ID, Title: "second", ModelOverride: &ov})
	if err != nil {
		t.Fatalf("create th2: %v", err)
	}
	if err := db.SetThreadSession(th1.ID, SessionSummary{ID: "s_x", Status: "running", StartedAt: "2026-01-01T00:00:00Z", Model: "qwen"}); err != nil {
		t.Fatalf("set session: %v", err)
	}
	s1, err := db.CreateSession(Session{ThreadID: th1.ID, Status: "running", Task: "do it", Model: "qwen", Mode: "standard"})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s2, err := db.CreateSession(Session{ThreadID: th1.ID, Status: "running", Task: "do more", Model: "qwen", Mode: "managed"})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}
	final := "the answer"
	s1.Status = "finished"
	s1.FinalContent = &final
	if err := db.UpdateSession(s1); err != nil {
		t.Fatalf("update s1: %v", err)
	}
	if err := db.ArchiveProject(p2.ID); err != nil {
		t.Fatalf("archive p2: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen on the same file: identical reads.
	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	projs := db2.ListProjects()
	if len(projs) != 2 {
		t.Fatalf("projects = %d, want 2", len(projs))
	}
	if projs[0].ID != p1.ID || projs[1].ID != p2.ID {
		t.Errorf("project order = %s, %s; want %s, %s (creation order)", projs[0].ID, projs[1].ID, p1.ID, p2.ID)
	}
	if projs[0].Path != "/a" || !projs[0].IsGitRepo || projs[0].DefaultModel != "qwen" || projs[0].CreatedAt == "" {
		t.Errorf("p1 round-trip = %+v", projs[0])
	}
	if projs[1].ArchivedAt == nil {
		t.Error("p2 must be archived after reopen")
	}
	if projs[0].ArchivedAt != nil {
		t.Error("p1 must not be archived")
	}

	ths := db2.ListThreads(p1.ID)
	if len(ths) != 2 || ths[0].ID != th1.ID || ths[1].ID != th2.ID {
		t.Fatalf("threads = %+v, want th1 then th2", ths)
	}
	if ths[0].Session == nil || ths[0].Session.ID != "s_x" || ths[0].Session.Model != "qwen" {
		t.Errorf("th1 live session = %+v, want the stored summary", ths[0].Session)
	}
	if ths[1].ModelOverride == nil || *ths[1].ModelOverride != "qwen" {
		t.Errorf("th2 model_override = %+v, want qwen", ths[1].ModelOverride)
	}
	if ths[0].Branch != "wb/x" || ths[0].BaseBranch != "main" || ths[0].WorktreePath != "/wt/1" {
		t.Errorf("th1 fields = %+v", ths[0])
	}

	ses := db2.ListSessions(th1.ID)
	if len(ses) != 2 || ses[0].ID != s1.ID || ses[1].ID != s2.ID {
		t.Fatalf("sessions = %+v, want s1 then s2", ses)
	}
	if ses[0].Status != "finished" || ses[0].FinalContent == nil || *ses[0].FinalContent != "the answer" {
		t.Errorf("s1 round-trip = %+v", ses[0])
	}
	if ses[1].Mode != "managed" {
		t.Errorf("s2 mode = %q, want managed", ses[1].Mode)
	}

	// Get* parity.
	if p, ok := db2.GetProject(p1.ID); !ok || p.ID != p1.ID {
		t.Error("GetProject must find p1")
	}
	if _, ok := db2.GetProject("p_99_none"); ok {
		t.Error("GetProject must miss an unknown id")
	}
	if th, ok := db2.GetThread(th2.ID); !ok || th.ID != th2.ID {
		t.Error("GetThread must find th2")
	}
	if s, ok := db2.GetSession(s2.ID); !ok || s.Mode != "managed" {
		t.Error("GetSession must find s2")
	}
}

// TestStoreIDsAreRunUniqueAcrossRestart pins the D39 property on the durable
// store: two consecutive servers over the same state.sqlite never mint the
// same id (the worktree/branch layout derives from the ids), and each kind's
// seq continues past the stored max.
func TestStoreIDsAreRunUniqueAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")

	first := map[string]string{}
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p, err := db.CreateProject(Project{Path: "/x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	th, err := db.CreateThread(Thread{ProjectID: p.ID})
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}
	if _, err := db.CreateSession(Session{ThreadID: th.ID}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	first["p"], first["t"], first["s"] = p.ID, th.ID, ""
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	p2, err := db2.CreateProject(Project{Path: "/y"})
	if err != nil {
		t.Fatalf("create after restart: %v", err)
	}
	th2, err := db2.CreateThread(Thread{ProjectID: p2.ID})
	if err != nil {
		t.Fatalf("create thread after restart: %v", err)
	}
	s2, err := db2.CreateSession(Session{ThreadID: th2.ID})
	if err != nil {
		t.Fatalf("create session after restart: %v", err)
	}

	seen := map[string]bool{}
	for _, id := range []string{p.ID, th.ID, p2.ID, th2.ID, s2.ID} {
		if seen[id] {
			t.Fatalf("id %q minted by two runs", id)
		}
		seen[id] = true
		if !isHex8Suffix(id) {
			t.Errorf("id %q lacks the 8-hex run-unique suffix", id)
		}
	}
	// Seq continues past the stored max: the second run's ids carry seq 2.
	if got := idSeq(p2.ID, "p"); got != 2 {
		t.Errorf("second-run project seq = %d, want 2 (continued past stored max)", got)
	}
	if got := idSeq(th2.ID, "t"); got != 2 {
		t.Errorf("second-run thread seq = %d, want 2", got)
	}
	if got := idSeq(s2.ID, "s"); got != 2 {
		t.Errorf("second-run session seq = %d, want 2", got)
	}
}

func isHex8Suffix(id string) bool {
	i := strings.LastIndex(id, "_")
	if i < 0 {
		return false
	}
	suffix := id[i+1:]
	if len(suffix) != 8 {
		return false
	}
	for _, r := range suffix {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// TestStoreDuplicateLivePathIsConflict: two live projects may not share a
// path; archiving frees it (memStore-frozen).
func TestStoreDuplicateLivePathIsConflict(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.CreateProject(Project{Path: "/dup"}); err != nil {
		t.Fatalf("first: %v", err)
	}
	_, err := db.CreateProject(Project{Path: "/dup"})
	if err == nil {
		t.Fatal("duplicate live path must be a conflict")
	}
	var c Conflict
	if !asConflict(err, &c) {
		t.Fatalf("duplicate live path error = %v, want Conflict", err)
	}
	// Archive the live one, re-open the path.
	projs := db.ListProjects()
	if err := db.ArchiveProject(projs[0].ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := db.CreateProject(Project{Path: "/dup"}); err != nil {
		t.Fatalf("re-opening an archived path must succeed: %v", err)
	}
}

func asConflict(err error, c *Conflict) bool {
	if ce, ok := err.(Conflict); ok {
		*c = ce
		return true
	}
	return false
}

// TestStoreArchiveNeverDeletes: archive sets archived_at; the row survives and
// re-archiving is a conflict (memStore-frozen).
func TestStoreArchiveNeverDeletes(t *testing.T) {
	db := newTestDB(t)
	p, err := db.CreateProject(Project{Path: "/keep"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := db.ArchiveProject(p.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	stored, ok := db.GetProject(p.ID)
	if !ok {
		t.Fatal("archived project must still be readable (never deleted)")
	}
	if stored.ArchivedAt == nil {
		t.Fatal("archived_at must be set")
	}
	if err := db.ArchiveProject(p.ID); err == nil {
		t.Fatal("re-archiving must be a conflict")
	}
	if err := db.ArchiveProject("p_99_none"); err == nil {
		t.Fatal("archiving an unknown project must be an error")
	}
}

// TestStoreListOrdering: lists are creation-ordered (memStore-frozen).
func TestStoreListOrdering(t *testing.T) {
	db := newTestDB(t)
	want := []string{}
	for _, path := range []string{"/x", "/y", "/z"} {
		p, err := db.CreateProject(Project{Path: path})
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		want = append(want, p.ID)
	}
	got := db.ListProjects()
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i] {
			t.Errorf("list[%d] = %s, want %s", i, got[i].ID, want[i])
		}
	}
	// Empty lists are non-nil (the API renders [] not null).
	if got := db.ListThreads("p_none"); got == nil {
		t.Error("ListThreads on an empty project must be non-nil")
	}
	if got := db.ListSessions("t_none"); got == nil {
		t.Error("ListSessions on an empty thread must be non-nil")
	}
}

// TestStoreProjectSortKey (Phase 9, Task 9.6): the rail's drag-reorder key.
// ListProjects orders by sort_key, then created_at, id; UpdateProjectSortKey
// renumbers one row. Pre-9.6 projects (all key 0) read in creation order.
func TestStoreProjectSortKey(t *testing.T) {
	db := newTestDB(t)
	p1, _ := db.CreateProject(Project{Path: "/x"})
	p2, _ := db.CreateProject(Project{Path: "/y"})
	p3, _ := db.CreateProject(Project{Path: "/z"})

	// Default: creation order (all sort_key 0).
	got := db.ListProjects()
	if got[0].ID != p1.ID || got[1].ID != p2.ID || got[2].ID != p3.ID {
		t.Fatalf("default order = %v, want creation order", ids3(got))
	}

	// Renumber to [p3, p1, p2]: the list follows the keys.
	if err := db.UpdateProjectSortKey(p3.ID, 0); err != nil {
		t.Fatalf("set p3: %v", err)
	}
	if err := db.UpdateProjectSortKey(p1.ID, 1); err != nil {
		t.Fatalf("set p1: %v", err)
	}
	if err := db.UpdateProjectSortKey(p2.ID, 2); err != nil {
		t.Fatalf("set p2: %v", err)
	}
	got = db.ListProjects()
	if got[0].ID != p3.ID || got[1].ID != p1.ID || got[2].ID != p2.ID {
		t.Fatalf("reordered = %v, want [p3 p1 p2]", ids3(got))
	}
	if got[0].SortKey != 0 || got[1].SortKey != 1 || got[2].SortKey != 2 {
		t.Fatalf("sort_keys = %d,%d,%d, want 0,1,2", got[0].SortKey, got[1].SortKey, got[2].SortKey)
	}

	// Unknown id is a NotFound, not a silent no-op.
	if err := db.UpdateProjectSortKey("p_999", 0); err == nil {
		t.Fatal("UpdateProjectSortKey on an unknown id must fail")
	}
}

func ids3(ps []Project) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

// TestStoreSetThreadSessionClearsOnZero: a zero summary clears the live
// session (memStore-frozen).
func TestStoreSetThreadSessionClearsOnZero(t *testing.T) {
	db := newTestDB(t)
	p, _ := db.CreateProject(Project{Path: "/s"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID})
	if err := db.SetThreadSession(th.ID, SessionSummary{ID: "s_1", Status: "running", Model: "qwen"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	stored, _ := db.GetThread(th.ID)
	if stored.Session == nil || stored.Session.ID != "s_1" {
		t.Fatalf("session = %+v, want the stored summary", stored.Session)
	}
	if err := db.SetThreadSession(th.ID, SessionSummary{}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	stored, _ = db.GetThread(th.ID)
	if stored.Session != nil {
		t.Errorf("session = %+v, want nil after a zero summary", stored.Session)
	}
	if err := db.SetThreadSession("t_none", SessionSummary{ID: "s_1"}); err == nil {
		t.Fatal("setting a session on an unknown thread must be an error")
	}
}

// TestStoreThreadUpdatedAtStamped (Wave 3.7 QA Track Q3 fix 4): the
// 24h Active-projects grouping keys off a thread's last-activity timestamp.
// SetThreadSession (start AND clear) must stamp threads.updated_at, and
// GetThread must surface it — an old-but-active thread then never ages out.
func TestStoreThreadUpdatedAtStamped(t *testing.T) {
	db := newTestDB(t)
	p, _ := db.CreateProject(Project{Path: "/u"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID})
	fresh, _ := db.GetThread(th.ID)
	if fresh.UpdatedAt != "" {
		t.Errorf("updated_at = %q before any session, want empty", fresh.UpdatedAt)
	}
	if err := db.SetThreadSession(th.ID, SessionSummary{ID: "s_u", Status: "running", Model: "qwen"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	stored, _ := db.GetThread(th.ID)
	if stored.UpdatedAt == "" {
		t.Fatal("updated_at must be stamped when a live session is set")
	}
	if ts, err := time.Parse(time.RFC3339, stored.UpdatedAt); err != nil {
		t.Errorf("updated_at %q is not RFC3339: %v", stored.UpdatedAt, err)
	} else if time.Since(ts) > time.Minute {
		t.Errorf("updated_at %q looks stale", stored.UpdatedAt)
	}
	if err := db.SetThreadSession(th.ID, SessionSummary{}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	stored, _ = db.GetThread(th.ID)
	if stored.UpdatedAt == "" || stored.Session != nil {
		t.Errorf("after clear: session=%+v updated_at=%q, want nil session and a fresh stamp", stored.Session, stored.UpdatedAt)
	}
}

// TestStoreThreadLifecycle: update, delete, and the not-found outcomes
// (memStore-frozen).
func TestStoreThreadLifecycle(t *testing.T) {
	db := newTestDB(t)
	p, _ := db.CreateProject(Project{Path: "/l"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID, Title: "a"})
	th.Title = "b"
	th.Branch = "wb/p/t"
	if err := db.UpdateThread(th); err != nil {
		t.Fatalf("update: %v", err)
	}
	stored, _ := db.GetThread(th.ID)
	if stored.Title != "b" || stored.Branch != "wb/p/t" {
		t.Errorf("updated thread = %+v", stored)
	}
	if err := db.UpdateThread(Thread{ID: "t_none", Title: "x"}); err == nil {
		t.Fatal("updating an unknown thread must be an error")
	}
	if err := db.DeleteThread(th.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := db.GetThread(th.ID); ok {
		t.Fatal("deleted thread must be gone")
	}
	if err := db.DeleteThread(th.ID); err == nil {
		t.Fatal("deleting a missing thread must be an error")
	}
}

// TestStoreSessionLifecycle: update and the not-found outcome (memStore-
// frozen).
func TestStoreSessionLifecycle(t *testing.T) {
	db := newTestDB(t)
	p, _ := db.CreateProject(Project{Path: "/sl"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID})
	s, _ := db.CreateSession(Session{ThreadID: th.ID, Status: "running", Task: "t", Model: "qwen", Mode: "standard"})
	s.Status = "error"
	msg := "it broke"
	s.Error = &msg
	if err := db.UpdateSession(s); err != nil {
		t.Fatalf("update: %v", err)
	}
	stored, _ := db.GetSession(s.ID)
	if stored.Status != "error" || stored.Error == nil || *stored.Error != "it broke" {
		t.Errorf("updated session = %+v", stored)
	}
	if err := db.UpdateSession(Session{ID: "s_none", Status: "x"}); err == nil {
		t.Fatal("updating an unknown session must be an error")
	}
}

// TestStoreFaultIsLoudNeverSilent pins the D29 Option-C posture on the
// durable store: once the database is gone, a faulting write returns a Fault
// (never a silent success) and a faulting read panics a Fault (never a silent
// empty result).
func TestStoreFaultIsLoudNeverSilent(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.CreateProject(Project{Path: "/f"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A faulting write returns a Fault.
	_, err := db.CreateProject(Project{Path: "/g"})
	if err == nil {
		t.Fatal("a write on a closed DB must fail")
	}
	var f Fault
	if !asFault(err, &f) {
		t.Fatalf("write fault = %v (%T), want store.Fault", err, err)
	}

	// A faulting read panics a Fault — never a silent empty list.
	panicked := func(fn func()) (p any) {
		defer func() { p = recover() }()
		fn()
		return nil
	}
	if p := panicked(func() { _ = db.ListProjects() }); p == nil {
		t.Fatal("ListProjects on a closed DB must panic a Fault, not return silently")
	} else if !asFaultValue(p, &f) {
		t.Fatalf("ListProjects panic = %v (%T), want store.Fault", p, p)
	}
	if p := panicked(func() { _, _ = db.GetProject("p_1_x") }); p == nil {
		t.Fatal("GetProject on a closed DB must panic a Fault, not return silently")
	} else if !asFaultValue(p, &f) {
		t.Fatalf("GetProject panic = %v (%T), want store.Fault", p, p)
	}
}

func asFault(err error, f *Fault) bool {
	if fe, ok := err.(Fault); ok {
		*f = fe
		return true
	}
	return false
}

func asFaultValue(p any, f *Fault) bool {
	if fe, ok := p.(Fault); ok {
		*f = fe
		return true
	}
	return false
}

// TestStoreWritesOnlyUnderDataDir (absence-of-side-effect): a store on a
// fresh dir writes only its state.sqlite (plus WAL sidecars) — nothing else.
func TestStoreWritesOnlyUnderDataDir(t *testing.T) {
	dir := t.TempDir()
	db, err := New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p, _ := db.CreateProject(Project{Path: "/side"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID})
	_, _ = db.CreateSession(Session{ThreadID: th.ID})
	_ = db.ArchiveProject(p.ID)
	_ = db.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if name == "state.sqlite" || strings.HasPrefix(name, "state.sqlite-") {
			continue
		}
		t.Errorf("store wrote %q outside state.sqlite", name)
	}
}

// TestStoreNoKeyMaterial (standing test, schema doc): no column in any table
// carries secret-looking material. The v2 server has no provider state; a
// key in the DB would be a contract violation. Task 9.2 extends the scan
// over the v3 tables: inference_endpoints.auth_ref is a keychain account
// (or the "none" sentinel), never the key itself.
func TestStoreNoKeyMaterial(t *testing.T) {
	db := newTestDB(t)
	p, _ := db.CreateProject(Project{Path: "/keys", DefaultModel: "qwen"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID, Title: "thread"})
	_, _ = db.CreateSession(Session{ThreadID: th.ID, Task: "do the thing", Model: "qwen", Mode: "standard"})

	// Representative v3 rows (raw: the accessors land in Task 9.3). The
	// endpoint carries a keychain account and the "none" sentinel — the
	// shapes auth_ref may hold, never a secret.
	for _, stmt := range []string{
		`INSERT INTO inference_endpoints(id,name,base_url,auth_ref,created_at) VALUES('e_1_abcd1234','litellm','http://litellm:4000/v1','litellm-account','2026-01-01T00:00:00Z')`,
		`INSERT INTO inference_endpoints(id,name,base_url,auth_ref,created_at) VALUES('e_2_abcd1234','local','http://local:8080/v1','none','2026-01-01T00:00:00Z')`,
		`INSERT INTO turns(id,thread_id,endpoint_id,model,effort,access_mode,state,started_at) VALUES('u_1_abcd1234','` + th.ID + `','e_1_abcd1234','qwen','high','standard','running','2026-01-01T00:00:00Z')`,
		`INSERT INTO messages(id,thread_id,turn_id,role,text,created_at) VALUES('m_1_abcd1234','` + th.ID + `','u_1_abcd1234','user','do the thing','2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatalf("v3 setup %q: %v", stmt, err)
		}
	}

	secretFrags := []string{"token", "api_key", "apikey", "secret", "password", "bearer", "credential"}
	dump := func(table, query string) {
		t.Helper()
		rows, err := db.db.Query(query)
		if err != nil {
			t.Fatalf("%s query: %v", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatalf("%s scan: %v", table, err)
			}
			low := strings.ToLower(v)
			for _, frag := range secretFrags {
				if strings.Contains(low, frag) {
					t.Errorf("table %s carries secret-looking material %q in %q", table, frag, v)
				}
			}
		}
	}
	dump("projects", `SELECT COALESCE(path,'') || COALESCE(repo_url,'') || default_model || created_at || COALESCE(archived_at,'') FROM projects`)
	dump("threads", `SELECT COALESCE(title,'') || COALESCE(branch,'') || COALESCE(base_branch,'') || COALESCE(worktree_path,'') || COALESCE(model_override,'') || COALESCE(live_session,'') || COALESCE(archived_at,'') || COALESCE(endpoint_id,'') || COALESCE(effort,'') || access_mode FROM threads`)
	dump("sessions", `SELECT COALESCE(task,'') || COALESCE(model,'') || COALESCE(mode,'') || COALESCE(started_at,'') || COALESCE(finished_at,'') || COALESCE(final_content,'') || COALESCE(error,'') FROM sessions`)
	dump("inference_endpoints", `SELECT COALESCE(name,'') || COALESCE(base_url,'') || auth_ref || created_at || COALESCE(archived_at,'') FROM inference_endpoints`)
	dump("turns", `SELECT COALESCE(session_id,'') || endpoint_id || model || COALESCE(effort,'') || access_mode || state || COALESCE(started_at,'') || COALESCE(finished_at,'') FROM turns`)
	dump("messages", `SELECT role || text || COALESCE(attachments_json,'') || created_at FROM messages`)
}

// TestStoreRefusesNewerSchema pins the forward-only rule: a DB with a
// user_version newer than the binary refuses to open (loud, distinct error).
// schemaVersion+1 is the next version past this binary; 99 is the
// far-future case.
func TestStoreRefusesNewerSchema(t *testing.T) {
	for _, v := range []int{schemaVersion + 1, 99} {
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.sqlite")
			db, err := New(path)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_ = db.Close()

			raw, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatalf("open raw: %v", err)
			}
			if _, err := raw.Exec(`PRAGMA user_version = ` + strconv.Itoa(v)); err != nil {
				t.Fatalf("bump version: %v", err)
			}
			_ = raw.Close()

			if _, err := New(path); err == nil {
				t.Fatal("a newer schema version must refuse to open")
			} else if !strings.Contains(err.Error(), "newer than this binary") {
				t.Errorf("refusal = %v, want the distinct newer-version error", err)
			}
		})
	}
}

// TestStoreProjectRepoURLRoundTrip: the SCM column exists and round-trips
// (NULL for local projects; a value when set — Task 4.4 populates it).
func TestStoreProjectRepoURLRoundTrip(t *testing.T) {
	db := newTestDB(t)
	local, err := db.CreateProject(Project{Path: "/local"})
	if err != nil {
		t.Fatalf("create local: %v", err)
	}
	if local.RepoURL != nil {
		t.Errorf("local project repo_url = %v, want nil", *local.RepoURL)
	}
	url := "https://forge.example.org/kit/thing.git"
	scm, err := db.CreateProject(Project{RepoURL: &url})
	if err != nil {
		t.Fatalf("create scm: %v", err)
	}
	stored, _ := db.GetProject(scm.ID)
	if stored.RepoURL == nil || *stored.RepoURL != url {
		t.Errorf("repo_url round-trip = %v, want %s", stored.RepoURL, url)
	}
	// Task 4.4 exposes repo_url read-only on the wire (null for local
	// projects): the operator-supplied URL the read surface echoes.
	raw, err := json.Marshal(local)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"repo_url":null`) {
		t.Errorf("local project JSON must carry \"repo_url\":null, got: %s", raw)
	}
	sraw, err := json.Marshal(stored)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(sraw), `"repo_url":"`+url+`"`) {
		t.Errorf("scm project JSON must carry its repo_url, got: %s", sraw)
	}
}

// TestStoreV1ToV2Migration pins the Phase 5 link-column migration: a v1
// database (threads without parent_thread_id, sessions without child)
// opens under the v2 binary, migrates forward-only, and reads old rows
// with nil link / false child. New writes carry the link.
func TestStoreV1ToV2Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// Hand-build the v1 layout (schemaVersion 1, no link columns).
	for _, stmt := range []string{
		`CREATE TABLE projects (id TEXT PRIMARY KEY, path TEXT NOT NULL, repo_url TEXT, is_git_repo INTEGER NOT NULL, default_model TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT)`,
		`CREATE TABLE threads (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT NOT NULL, branch TEXT NOT NULL, base_branch TEXT NOT NULL, worktree_path TEXT NOT NULL, model_override TEXT, live_session TEXT, created_at TEXT NOT NULL, archived_at TEXT)`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, status TEXT NOT NULL, task TEXT NOT NULL, model TEXT NOT NULL, mode TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT, final_content TEXT, error TEXT)`,
		`CREATE TABLE approval_records (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT NOT NULL, mode TEXT NOT NULL, created_at TEXT NOT NULL, tool TEXT NOT NULL, args_json TEXT NOT NULL, tier TEXT NOT NULL, rule TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL, decided_at TEXT, verdict TEXT, decided_reason TEXT, modified_args_json TEXT, outcome_json TEXT)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT, thread_id TEXT, session_id TEXT, ts TEXT NOT NULL, kind TEXT NOT NULL, payload_json TEXT)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,created_at) VALUES('t_1_abcd1234','p_1_abcd1234','old','wb/x','main','/wt','2026-01-01T00:00:00Z')`,
		`INSERT INTO sessions(id,thread_id,status,task,model,mode,started_at) VALUES('s_1_abcd1234','t_1_abcd1234','finished','do','m','standard','2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("v1 setup %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("open v1 db under v2 binary: %v", err)
	}
	defer db.Close()
	th, ok := db.GetThread("t_1_abcd1234")
	if !ok {
		t.Fatal("v1 thread missing after migrate")
	}
	if th.ParentThreadID != nil {
		t.Errorf("v1 thread parent = %v, want nil (backfill writes itself)", *th.ParentThreadID)
	}
	ses, ok := db.GetSession("s_1_abcd1234")
	if !ok {
		t.Fatal("v1 session missing after migrate")
	}
	if ses.Child {
		t.Error("v1 session child = true, want false")
	}
	// New writes carry the link.
	parent := "t_1_abcd1234"
	child, err := db.CreateThread(Thread{ProjectID: "p_1_abcd1234", Title: "c", ParentThreadID: &parent})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	kids := db.ListChildThreads("t_1_abcd1234")
	if len(kids) != 1 || kids[0].ID != child.ID {
		t.Errorf("ListChildThreads = %v, want [%s]", kids, child.ID)
	}
	if n := len(db.ListChildThreads("t_9_missing")); n != 0 {
		t.Errorf("ListChildThreads(missing) = %d, want 0", n)
	}
}

// TestStoreV2ToV3Migration pins the Phase 9 selector migration: a v2
// database (threads without endpoint_id/effort/access_mode, projects without
// sort_key, no turns/messages/inference_endpoints) opens under the current
// binary, migrates forward-only to user_version 4 (the v3 step plus the
// Task 9.9 mcp_servers step), and reads old rows with the spec's defaults
// (access_mode 'standard', nil endpoint_id, empty effort; model_override
// unchanged). New writes carry the selectors.
func TestStoreV2ToV3Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// Hand-build the v2 layout (schemaVersion 2: the v1 tables plus the
	// Phase 5 link columns, nothing from v3).
	for _, stmt := range []string{
		`CREATE TABLE projects (id TEXT PRIMARY KEY, path TEXT NOT NULL, repo_url TEXT, is_git_repo INTEGER NOT NULL, default_model TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT)`,
		`CREATE TABLE threads (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT NOT NULL, branch TEXT NOT NULL, base_branch TEXT NOT NULL, worktree_path TEXT NOT NULL, model_override TEXT, live_session TEXT, created_at TEXT NOT NULL, archived_at TEXT, parent_thread_id TEXT)`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, status TEXT NOT NULL, task TEXT NOT NULL, model TEXT NOT NULL, mode TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT, final_content TEXT, error TEXT, child INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE approval_records (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT NOT NULL, mode TEXT NOT NULL, created_at TEXT NOT NULL, step_json TEXT NOT NULL, tier TEXT NOT NULL, rule TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL, decided_at TEXT, decision TEXT, decided_reason TEXT, modified_args TEXT, evidence_json TEXT)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT, thread_id TEXT, session_id TEXT, ts TEXT NOT NULL, kind TEXT NOT NULL, payload_json TEXT)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,model_override,created_at) VALUES('t_1_abcd1234','p_1_abcd1234','old','wb/x','main','/wt','qwen-max','2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 2`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("v2 setup %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("open v2 db under v4 binary: %v", err)
	}
	defer db.Close()

	// The migration stamped the current user_version (v3, v4 and v5 steps).
	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}

	// The old thread reads with the spec's defaults; model_override is
	// untouched.
	th, ok := db.GetThread("t_1_abcd1234")
	if !ok {
		t.Fatal("v2 thread missing after migrate")
	}
	if th.AccessMode != "standard" {
		t.Errorf("v2 thread access_mode = %q, want standard (column default)", th.AccessMode)
	}
	if th.EndpointID != nil {
		t.Errorf("v2 thread endpoint_id = %v, want nil", *th.EndpointID)
	}
	if th.Effort != nil {
		t.Errorf("v2 thread effort = %v, want nil", *th.Effort)
	}
	if th.ModelOverride == nil || *th.ModelOverride != "qwen-max" {
		t.Errorf("v2 thread model_override = %v, want qwen-max (unchanged)", th.ModelOverride)
	}

	// The v3 tables exist and accept the spec's column sets.
	for _, stmt := range []string{
		`INSERT INTO inference_endpoints(id,name,base_url,auth_ref,created_at) VALUES('e_1_abcd1234','litellm','http://litellm:4000/v1','none','2026-01-01T00:00:00Z')`,
		`INSERT INTO turns(id,thread_id,endpoint_id,model,access_mode,state,started_at) VALUES('u_1_abcd1234','t_1_abcd1234','e_1_abcd1234','qwen-max','standard','running','2026-01-01T00:00:00Z')`,
		`INSERT INTO messages(id,thread_id,turn_id,role,text,created_at) VALUES('m_1_abcd1234','t_1_abcd1234','u_1_abcd1234','user','do the thing','2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatalf("v3 table setup %q: %v", stmt, err)
		}
	}
	for table, want := range map[string]int{"inference_endpoints": 1, "turns": 1, "messages": 1} {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != want {
			t.Errorf("%s rows = %d, want %d", table, n, want)
		}
	}

	// New writes carry the selectors, and an unset access_mode reads back
	// as the default.
	ep, eff := "e_1_abcd1234", "high"
	th2, err := db.CreateThread(Thread{ProjectID: "p_1_abcd1234", Title: "new", EndpointID: &ep, Effort: &eff, AccessMode: "managed"})
	if err != nil {
		t.Fatalf("create with selectors: %v", err)
	}
	stored, _ := db.GetThread(th2.ID)
	if stored.EndpointID == nil || *stored.EndpointID != ep || stored.Effort == nil || *stored.Effort != eff || stored.AccessMode != "managed" {
		t.Errorf("selectors round-trip = %+v, want endpoint %s / effort %s / managed", stored, ep, eff)
	}
	th3, err := db.CreateThread(Thread{ProjectID: "p_1_abcd1234", Title: "plain"})
	if err != nil {
		t.Fatalf("create plain: %v", err)
	}
	stored3, _ := db.GetThread(th3.ID)
	if stored3.AccessMode != "standard" || stored3.EndpointID != nil || stored3.Effort != nil {
		t.Errorf("plain thread = %+v, want standard / nil / nil", stored3)
	}

	// UpdateThread round-trips the selectors (the 9.3 PATCH path).
	stored.EndpointID = nil
	stored.Effort = nil
	stored.AccessMode = "unmanaged"
	if err := db.UpdateThread(stored); err != nil {
		t.Fatalf("update selectors: %v", err)
	}
	again, _ := db.GetThread(th2.ID)
	if again.EndpointID != nil || again.Effort != nil || again.AccessMode != "unmanaged" {
		t.Errorf("updated selectors = %+v, want nil / nil / unmanaged", again)
	}
}

// TestStoreV3ToV4Migration pins the Phase 9 MCP-server migration: a v3
// database (the Task 9.2 layout, no mcp_servers) opens under the v4 binary,
// migrates forward-only to user_version 4, and the new table accepts the
// spec's column set. Old rows read unchanged.
func TestStoreV3ToV4Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// Hand-build the v3 layout (the v2 tables plus the Task 9.2 additions,
	// nothing from v4).
	for _, stmt := range []string{
		`CREATE TABLE projects (id TEXT PRIMARY KEY, path TEXT NOT NULL, repo_url TEXT, is_git_repo INTEGER NOT NULL, default_model TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT, sort_key INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE threads (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT NOT NULL, branch TEXT NOT NULL, base_branch TEXT NOT NULL, worktree_path TEXT NOT NULL, model_override TEXT, live_session TEXT, created_at TEXT NOT NULL, archived_at TEXT, parent_thread_id TEXT, endpoint_id TEXT, effort TEXT, access_mode TEXT NOT NULL DEFAULT 'standard')`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, status TEXT NOT NULL, task TEXT NOT NULL, model TEXT NOT NULL, mode TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT, final_content TEXT, error TEXT, child INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE approval_records (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT NOT NULL, mode TEXT NOT NULL, created_at TEXT NOT NULL, step_json TEXT NOT NULL, tier TEXT NOT NULL, rule TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL, decided_at TEXT, decision TEXT, decided_reason TEXT, modified_args TEXT, evidence_json TEXT)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT, thread_id TEXT, session_id TEXT, ts TEXT NOT NULL, kind TEXT NOT NULL, payload_json TEXT)`,
		`CREATE TABLE inference_endpoints (id TEXT PRIMARY KEY, name TEXT NOT NULL, base_url TEXT NOT NULL, auth_ref TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT)`,
		`CREATE TABLE turns (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT, endpoint_id TEXT NOT NULL, model TEXT NOT NULL, effort TEXT, access_mode TEXT NOT NULL, state TEXT NOT NULL, started_at TEXT, finished_at TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, role TEXT NOT NULL, text TEXT NOT NULL, attachments_json TEXT, created_at TEXT NOT NULL)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,created_at) VALUES('t_1_abcd1234','p_1_abcd1234','old','wb/x','main','/wt','2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 3`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("v3 setup %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("open v3 db under v4 binary: %v", err)
	}
	defer db.Close()

	// The migration stamped the current user_version (v4, then v5).
	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}

	// The old thread reads unchanged.
	th, ok := db.GetThread("t_1_abcd1234")
	if !ok {
		t.Fatal("v3 thread missing after migrate")
	}
	if th.AccessMode != "standard" {
		t.Errorf("v3 thread access_mode = %q, want standard (column default)", th.AccessMode)
	}

	// The new table exists and accepts the spec's column set.
	url := "http://mcp.local:9000/mcp"
	srv, err := db.CreateMcpServer(McpServer{Name: "local", Transport: "http", URL: &url})
	if err != nil {
		t.Fatalf("create mcp server in migrated db: %v", err)
	}
	if got, ok := db.GetMcpServer(srv.ID); !ok || got.Name != "local" || got.Transport != "http" || got.URL == nil || *got.URL != url {
		t.Errorf("migrated mcp_servers round-trip = %+v, want local/http/%s", got, url)
	}
}

// TestStoreMcpServerRoundTrip pins the mcp_servers accessors: create mints
// mc_<seq>_<hex8>, the transport/url/command pairing round-trips, the
// allow_unmanaged flag round-trips, update writes the full row, archive is
// a soft delete (list excludes it, double-archive is a Conflict).
func TestStoreMcpServerRoundTrip(t *testing.T) {
	db := newTestDB(t)

	url := "http://mcp.local:9000/mcp"
	created, err := db.CreateMcpServer(McpServer{Name: "remote", Transport: "http", URL: &url, AllowUnmanaged: true})
	if err != nil {
		t.Fatalf("create http: %v", err)
	}
	if !strings.HasPrefix(created.ID, "mc_") {
		t.Errorf("id = %s, want mc_ prefix", created.ID)
	}
	if created.CreatedAt == "" {
		t.Error("created_at not set")
	}

	cmd := "npx -y some-mcp-server"
	stdio, err := db.CreateMcpServer(McpServer{Name: "local", Transport: "stdio", Command: &cmd})
	if err != nil {
		t.Fatalf("create stdio: %v", err)
	}

	got, ok := db.GetMcpServer(created.ID)
	if !ok {
		t.Fatal("get http server: not found")
	}
	if got.Name != "remote" || got.Transport != "http" || got.URL == nil || *got.URL != url || !got.AllowUnmanaged {
		t.Errorf("http round-trip = %+v, want remote/http/%s/allow", got, url)
	}
	got2, ok := db.GetMcpServer(stdio.ID)
	if !ok {
		t.Fatal("get stdio server: not found")
	}
	if got2.Transport != "stdio" || got2.Command == nil || *got2.Command != cmd || got2.URL != nil || got2.AllowUnmanaged {
		t.Errorf("stdio round-trip = %+v, want stdio/%s/no-url/no-allow", got2, cmd)
	}

	// List returns both, stored order.
	live := db.ListMcpServers()
	if len(live) != 2 || live[0].ID != created.ID || live[1].ID != stdio.ID {
		t.Errorf("list = %v, want [http stdio]", live)
	}

	// Update writes the full row (the API merges the PATCH before calling).
	got2.Name = "renamed"
	got2.AllowUnmanaged = true
	if err := db.UpdateMcpServer(got2); err != nil {
		t.Fatalf("update: %v", err)
	}
	again, _ := db.GetMcpServer(stdio.ID)
	if again.Name != "renamed" || !again.AllowUnmanaged {
		t.Errorf("updated = %+v, want renamed/allow", again)
	}

	// Archive is a soft delete: list excludes it, double-archive conflicts.
	if err := db.ArchiveMcpServer(created.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if n := len(db.ListMcpServers()); n != 1 || db.ListMcpServers()[0].ID != stdio.ID {
		t.Errorf("list after archive = %v, want [stdio]", db.ListMcpServers())
	}
	if err := db.ArchiveMcpServer(created.ID); err == nil {
		t.Error("double-archive must conflict")
	}
	if err := db.ArchiveMcpServer("mc_9_missing"); err == nil {
		t.Error("archiving a missing server must fail")
	}
}

// TestStoreChildFlagRoundTrip pins the session child flag: a child session
// persists Child=true across a restart; a top-level session reads false.
func TestStoreChildFlagRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := db.CreateProject(Project{Path: "/a", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	th, err := db.CreateThread(Thread{ProjectID: p.ID, Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	top, err := db.CreateSession(Session{ThreadID: th.ID, Status: "running", Task: "top", Model: "m", Mode: "standard"})
	if err != nil {
		t.Fatal(err)
	}
	kid, err := db.CreateSession(Session{ThreadID: th.ID, Status: "running", Task: "kid", Model: "m", Mode: "standard", Child: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	db2, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got, _ := db2.GetSession(top.ID); got.Child {
		t.Error("top-level session Child = true after restart, want false")
	}
	if got, _ := db2.GetSession(kid.ID); !got.Child {
		t.Error("child session Child = false after restart, want true")
	}
	upd, _ := db2.GetSession(kid.ID)
	upd.Status = "finished"
	if err := db2.UpdateSession(upd); err != nil {
		t.Fatal(err)
	}
	if got, _ := db2.GetSession(kid.ID); !got.Child {
		t.Error("UpdateSession dropped the child flag")
	}
	if n := len(db2.ListSessionsByStatus("running")); n != 1 {
		t.Errorf("ListSessionsByStatus(running) = %d, want 1", n)
	}
}

// TestStoreV4ToV5Migration (D40, H2): a v4 database opens under this binary,
// gains the harness columns (and, through v5 → v6, the turn effect route), and
// every existing thread reads as the native harness with no resume reference;
// an existing turn reads with no harness fields. A new turn round-trips them.
func TestStoreV4ToV5Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE projects (id TEXT PRIMARY KEY, path TEXT NOT NULL, repo_url TEXT, is_git_repo INTEGER NOT NULL, default_model TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT, sort_key INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE threads (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, title TEXT NOT NULL, branch TEXT NOT NULL, base_branch TEXT NOT NULL, worktree_path TEXT NOT NULL, model_override TEXT, live_session TEXT, created_at TEXT NOT NULL, archived_at TEXT, parent_thread_id TEXT, endpoint_id TEXT, effort TEXT, access_mode TEXT NOT NULL DEFAULT 'standard')`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, status TEXT NOT NULL, task TEXT NOT NULL, model TEXT NOT NULL, mode TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT, final_content TEXT, error TEXT, child INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE approval_records (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT NOT NULL, mode TEXT NOT NULL, created_at TEXT NOT NULL, step_json TEXT NOT NULL, tier TEXT NOT NULL, rule TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL, decided_at TEXT, decision TEXT, decided_reason TEXT, modified_args TEXT, evidence_json TEXT)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT, thread_id TEXT, session_id TEXT, ts TEXT NOT NULL, kind TEXT NOT NULL, payload_json TEXT)`,
		`CREATE TABLE inference_endpoints (id TEXT PRIMARY KEY, name TEXT NOT NULL, base_url TEXT NOT NULL, auth_ref TEXT NOT NULL, created_at TEXT NOT NULL, archived_at TEXT)`,
		`CREATE TABLE turns (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT, endpoint_id TEXT NOT NULL, model TEXT NOT NULL, effort TEXT, access_mode TEXT NOT NULL, state TEXT NOT NULL, started_at TEXT, finished_at TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, role TEXT NOT NULL, text TEXT NOT NULL, attachments_json TEXT, created_at TEXT NOT NULL)`,
		`CREATE TABLE mcp_servers (id TEXT PRIMARY KEY, name TEXT NOT NULL, transport TEXT NOT NULL, url TEXT, command TEXT, allow_unmanaged INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, archived_at TEXT)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,created_at) VALUES('t_1_abcd1234','p_1_abcd1234','old','wb/x','main','/wt','2026-01-01T00:00:00Z')`,
		`INSERT INTO turns(id,thread_id,endpoint_id,model,access_mode,state,started_at) VALUES('u_1_abcd1234','t_1_abcd1234','','qwen','standard','finished','2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 4`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("v4 setup %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("open v4 db under this binary: %v", err)
	}
	defer db.Close()
	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	th, ok := db.GetThread("t_1_abcd1234")
	if !ok || th.HarnessID != "native" || th.HarnessSessionRef != nil {
		t.Fatalf("migrated thread = %+v, want harness native with no ref", th)
	}
	old, ok := db.GetTurn("u_1_abcd1234")
	if !ok || old.HarnessID != nil || old.HarnessVersion != nil || old.StopReason != nil || old.HarnessRoute != nil {
		t.Fatalf("migrated turn = %+v, want nil harness fields", old)
	}

	ref, hid, ver, stop := "ses_abc", "opencode", "1.18.19", "end_turn"
	route := "asked"
	th.HarnessID, th.HarnessSessionRef = hid, &ref
	if err := db.UpdateThread(th); err != nil {
		t.Fatal(err)
	}
	th2, _ := db.GetThread(th.ID)
	if th2.HarnessID != hid || th2.HarnessSessionRef == nil || *th2.HarnessSessionRef != ref {
		t.Fatalf("thread round trip = %+v", th2)
	}
	nt, err := db.CreateTurn(Turn{ThreadID: th.ID, Model: "worker", AccessMode: "unmanaged", State: "running", HarnessID: &hid, HarnessVersion: &ver})
	if err != nil {
		t.Fatal(err)
	}
	nt.State, nt.StopReason, nt.HarnessRoute = "finished", &stop, &route
	if err := db.UpdateTurn(nt); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetTurn(nt.ID)
	if got.HarnessID == nil || *got.HarnessID != hid || got.HarnessVersion == nil || *got.HarnessVersion != ver || got.StopReason == nil || *got.StopReason != stop {
		t.Fatalf("turn round trip = %+v", got)
	}
	if got.HarnessRoute == nil || *got.HarnessRoute != route {
		t.Fatalf("turn harness_route = %v, want %q", got.HarnessRoute, route)
	}
}

// TestStoreV5ToV6Migration (D40, H4): a v5 database opens under this binary and
// gains turns.harness_route with nothing else changed — a pre-6 turn reads with
// no route, which the harness guarantee treats as "no evidence", never as a
// clean turn. A new turn round-trips the route, and the guarantee's read side
// (the recent finished turns of one harness, and whether a session recorded an
// unrouted effect) sees exactly the rows it should.
func TestStoreV5ToV6Migration(t *testing.T) {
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
		`CREATE TABLE turns (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT, endpoint_id TEXT NOT NULL, model TEXT NOT NULL, effort TEXT, access_mode TEXT NOT NULL, state TEXT NOT NULL, started_at TEXT, finished_at TEXT, harness_id TEXT, harness_version TEXT, stop_reason TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, role TEXT NOT NULL, text TEXT NOT NULL, attachments_json TEXT, created_at TEXT NOT NULL)`,
		`CREATE TABLE mcp_servers (id TEXT PRIMARY KEY, name TEXT NOT NULL, transport TEXT NOT NULL, url TEXT, command TEXT, allow_unmanaged INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, archived_at TEXT)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,created_at,harness_id) VALUES('t_1_abcd1234','p_1_abcd1234','old','wb/x','main','/wt','2026-01-01T00:00:00Z','fake')`,
		`INSERT INTO turns(id,thread_id,session_id,endpoint_id,model,access_mode,state,started_at,harness_id) VALUES('u_1_abcd1234','t_1_abcd1234','s_1_abcd1234','','qwen','unmanaged','finished','2026-01-01T00:00:00Z','fake')`,
		`PRAGMA user_version = 5`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("v5 setup %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("open v5 db under this binary: %v", err)
	}
	defer db.Close()
	str := func(s string) *string { return &s }
	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	old, ok := db.GetTurn("u_1_abcd1234")
	if !ok || old.HarnessRoute != nil {
		t.Fatalf("pre-6 turn = %+v, want no harness_route", old)
	}
	// The unrouted evidence a pre-6 turn already left behind still reads.
	if db.HasEventKind("s_1_abcd1234", "harness.unrouted_effect") {
		t.Error("HasEventKind found an unrouted effect that is not in the log")
	}
	if _, err := db.AppendEvent(Event{SessionID: str("s_1_abcd1234"), Kind: "harness.unrouted_effect", Payload: []byte(`{"call_id":"acp:e1","kind":"edit"}`)}); err != nil {
		t.Fatal(err)
	}
	if !db.HasEventKind("s_1_abcd1234", "harness.unrouted_effect") {
		t.Error("HasEventKind = false after appending a harness.unrouted_effect event")
	}
	if db.HasEventKind("s_1_abcd1234", "decision.recorded") {
		t.Error("HasEventKind matched a kind the session never recorded")
	}

	routed := "routed"
	nt, err := db.CreateTurn(Turn{ThreadID: "t_1_abcd1234", SessionID: str("s_2_abcd1234"), Model: "worker", AccessMode: "unmanaged", State: "running", HarnessID: str("fake"), HarnessRoute: &routed})
	if err != nil {
		t.Fatal(err)
	}
	nt.State = "finished"
	if err := db.UpdateTurn(nt); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetTurn(nt.ID)
	if got.HarnessRoute == nil || *got.HarnessRoute != routed {
		t.Fatalf("v6 turn harness_route = %v, want %q", got.HarnessRoute, routed)
	}

	// The window: newest finished first, only this harness, only finished.
	db.UpdateTurn(Turn{ID: nt.ID, ThreadID: "t_1_abcd1234", SessionID: str("s_2_abcd1234"), Model: "worker", AccessMode: "unmanaged", State: "finished", StartedAt: "2026-01-02T00:00:00Z", HarnessID: str("fake"), HarnessRoute: &routed})
	other, err := db.CreateTurn(Turn{ThreadID: "t_1_abcd1234", Model: "worker", AccessMode: "unmanaged", State: "finished", StartedAt: "2026-01-03T00:00:00Z", HarnessID: str("opencode")})
	if err != nil {
		t.Fatal(err)
	}
	window := db.ListRecentFinishedTurnsByHarness("fake", 20)
	if len(window) != 2 {
		t.Fatalf("window = %d turns (%+v), want 2 for harness fake", len(window), window)
	}
	if window[0].ID != nt.ID || window[1].ID != "u_1_abcd1234" {
		t.Errorf("window order = %s, %s, want newest first", window[0].ID, window[1].ID)
	}
	if window[1].HarnessRoute != nil {
		t.Errorf("pre-6 turn in window has route %q, want nil", *window[1].HarnessRoute)
	}
	if n := len(db.ListRecentFinishedTurnsByHarness("fake", 1)); n != 1 {
		t.Errorf("window with limit 1 = %d turns, want 1", n)
	}
	if _, err := db.CreateTurn(Turn{ThreadID: "t_1_abcd1234", Model: "worker", AccessMode: "unmanaged", State: "error", StartedAt: "2026-01-04T00:00:00Z", HarnessID: str("fake")}); err != nil {
		t.Fatal(err)
	}
	if n := len(db.ListRecentFinishedTurnsByHarness("fake", 20)); n != 2 {
		t.Errorf("window after an errored turn = %d turns, want 2: the window is finished turns only", n)
	}
	if w := db.ListRecentFinishedTurnsByHarness("opencode", 20); len(w) != 1 || w[0].ID != other.ID {
		t.Errorf("window for harness opencode = %+v, want only the opencode turn", w)
	}
	if n := len(db.ListRecentFinishedTurnsByHarness("native", 20)); n != 0 {
		t.Errorf("window for harness native = %d turns, want 0: the native guarantee is not measured from rows", n)
	}
}

func TestStoreUpdateProjectAndV22Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	var ver int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", ver, err, schemaVersion)
	}

	p, err := db.CreateProject(Project{Path: "/repos/infra", IsGitRepo: true, DefaultModel: "alpha"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if p.Name != "" {
		t.Fatalf("initial Name = %q, want empty", p.Name)
	}

	repoURL := "https://git.example.com/platform/infra"
	updated, err := db.UpdateProject(p.ID, "Platform Infra", &repoURL, "beta")
	if err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}
	if updated.Name != "Platform Infra" || updated.RepoURL == nil || *updated.RepoURL != repoURL || updated.DefaultModel != "beta" {
		t.Fatalf("updated = %+v", updated)
	}

	got, ok := db.GetProject(p.ID)
	if !ok || got.Name != "Platform Infra" || got.RepoURL == nil || *got.RepoURL != repoURL || got.DefaultModel != "beta" {
		t.Fatalf("GetProject after update = %+v, ok=%v", got, ok)
	}

	// Clearing repo_url to empty stores NULL.
	empty := "  "
	cleared, err := db.UpdateProject(p.ID, "", &empty, "alpha")
	if err != nil {
		t.Fatalf("UpdateProject clear: %v", err)
	}
	if cleared.Name != "" || cleared.RepoURL != nil || cleared.DefaultModel != "alpha" {
		t.Fatalf("cleared = %+v", cleared)
	}

	// Missing project returns NotFound.
	if _, err := db.UpdateProject("p_999_missing", "x", nil, "alpha"); err == nil {
		t.Fatal("expected NotFound for missing project")
	} else if _, ok := err.(NotFound); !ok {
		t.Fatalf("expected NotFound error, got %T: %v", err, err)
	}

	// Verify v21 -> v22 migration on an existing database without projects.name.
	v21Path := filepath.Join(t.TempDir(), "v21.sqlite")
	v21DB, err := New(v21Path)
	if err != nil {
		t.Fatalf("New v21 seed: %v", err)
	}
	seedProj, err := v21DB.CreateProject(Project{Path: "/repos/legacy", IsGitRepo: true, DefaultModel: "alpha"})
	if err != nil {
		t.Fatalf("CreateProject seed: %v", err)
	}
	_ = v21DB.Close()

	raw, err := sql.Open("sqlite", "file:"+v21Path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// Simulate pre-v22 by dropping name column and resetting user_version=21.
	for _, stmt := range []string{
		`ALTER TABLE projects DROP COLUMN name`,
		`PRAGMA user_version = 21`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("simulate v21 %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	migrated, err := New(v21Path)
	if err != nil {
		t.Fatalf("reopen v21 under v22: %v", err)
	}
	defer migrated.Close()

	if err := migrated.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("migrated user_version = %d (%v), want %d", ver, err, schemaVersion)
	}
	gotLegacy, ok := migrated.GetProject(seedProj.ID)
	if !ok || gotLegacy.Path != "/repos/legacy" || gotLegacy.Name != "" {
		t.Fatalf("migrated project = %+v, ok=%v", gotLegacy, ok)
	}
	if _, err := migrated.UpdateProject(seedProj.ID, "Legacy Renamed", nil, "beta"); err != nil {
		t.Fatalf("UpdateProject after migration: %v", err)
	}
}

// A thread's transcript reads each turn's events by session. That lookup
// must use an index: without one it scans the whole event log per turn.
func TestEventsBySessionUsesAnIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	d, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`SELECT id FROM events WHERE session_id=? ORDER BY id`,
		`SELECT 1 FROM events WHERE session_id=? AND kind=? LIMIT 1`,
	} {
		args := []any{"s_1"}
		if strings.Count(q, "?") == 2 {
			args = append(args, "tool_start")
		}
		rows, err := d.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		rows.Close()
		if !strings.Contains(plan.String(), "idx_events_session") || strings.Contains(plan.String(), "SCAN events") {
			t.Errorf("query %q does not use idx_events_session:\n%s", q, plan.String())
		}
	}
}

// The index is created on open without a schema version bump, so a database
// from before it gains it and an older binary can still open the result.
func TestAccessIndexesAddedToExistingDatabaseWithoutVersionBump(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	d, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(`DROP INDEX idx_events_session`); err != nil {
		t.Fatal(err)
	}
	d.Close()

	d, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n, v int
	if err := d.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_events_session'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("idx_events_session not recreated on open")
	}
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != schemaVersion {
		t.Errorf("user_version = %d, want %d (the index must not bump it)", v, schemaVersion)
	}
}

// TestThreadKindScheduledRoundTrip pins Backend PR A: the "scheduled" thread
// kind persists and round-trips through SQLite (CreateThread -> GetThread ->
// ListThreads -> ListThreadsByKind -> UpdateThread), while existing kinds and
// normalization are unchanged.
func TestThreadKindScheduledRoundTrip(t *testing.T) {
	db := newTestDB(t)
	pj, err := db.CreateProject(Project{Path: "/sched", IsGitRepo: true})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	st, err := db.CreateThread(Thread{ProjectID: pj.ID, Title: "nightly", Kind: ThreadKindScheduled})
	if err != nil {
		t.Fatalf("CreateThread scheduled: %v", err)
	}
	if st.Kind != ThreadKindScheduled {
		t.Fatalf("created kind = %q, want %q", st.Kind, ThreadKindScheduled)
	}
	got, ok := db.GetThread(st.ID)
	if !ok || got.Kind != ThreadKindScheduled {
		t.Fatalf("GetThread kind = %q ok=%v, want scheduled", got.Kind, ok)
	}

	var found bool
	for _, th := range db.ListThreads(pj.ID) {
		if th.ID == st.ID {
			found = true
			if th.Kind != ThreadKindScheduled {
				t.Fatalf("ListThreads kind = %q", th.Kind)
			}
		}
	}
	if !found {
		t.Fatal("scheduled thread missing from ListThreads")
	}
	if byKind := db.ListThreadsByKind(ThreadKindScheduled); len(byKind) != 1 || byKind[0].ID != st.ID {
		t.Fatalf("ListThreadsByKind(scheduled) = %+v", byKind)
	}

	// Retyping through UpdateThread persists and round-trips as well.
	got.Kind = ThreadKindProject
	if err := db.UpdateThread(got); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
	if re, _ := db.GetThread(st.ID); re.Kind != ThreadKindProject {
		t.Fatalf("after retype kind = %q", re.Kind)
	}

	// An unknown kind never leaks: it normalizes to project, and the known
	// kinds keep their exact behavior.
	bad, err := db.CreateThread(Thread{ProjectID: pj.ID, Title: "bogus", Kind: "tomte-ish"})
	if err != nil {
		t.Fatalf("CreateThread bogus kind: %v", err)
	}
	if bad.Kind != ThreadKindProject {
		t.Fatalf("bogus kind = %q, want project fallback", bad.Kind)
	}
	if NormalizeThreadKind("tomte") != ThreadKindTomte || NormalizeThreadKind("") != ThreadKindProject ||
		NormalizeThreadKind(ThreadKindScheduled) != ThreadKindScheduled || NormalizeThreadKind("nope") != ThreadKindProject {
		t.Fatal("NormalizeThreadKind regressed")
	}
	if !ValidThreadKind(ThreadKindScheduled) || ValidThreadKind("") || ValidThreadKind("chat-ish") {
		t.Fatal("ValidThreadKind regressed")
	}
}

func TestRowIDTieBreakAcrossTurnsMessagesSessions(t *testing.T) {
	db := newTestDB(t)
	p, err := db.CreateProject(Project{Path: "/tmp/p", DefaultModel: "m"})
	if err != nil {
		t.Fatal(err)
	}
	th, err := db.CreateThread(Thread{ProjectID: p.ID, Title: "th", Branch: "b", BaseBranch: "main", WorktreePath: "/tmp/w"})
	if err != nil {
		t.Fatal(err)
	}

	const sameTS = "2026-12-14T03:00:00Z"
	var sesIDs, turnIDs, msgIDs []string
	for i := 0; i < 11; i++ {
		s, err := db.CreateSession(Session{ThreadID: th.ID, Status: "finished", Task: "t", Model: "m", Mode: "standard"})
		if err != nil {
			t.Fatal(err)
		}
		sesIDs = append(sesIDs, s.ID)

		u, err := db.CreateTurn(Turn{ThreadID: th.ID, Model: "m", AccessMode: "standard", State: "finished"})
		if err != nil {
			t.Fatal(err)
		}
		turnIDs = append(turnIDs, u.ID)
	}
	for i := 0; i < 11; i++ {
		m, err := db.CreateMessage(Message{ThreadID: th.ID, TurnID: turnIDs[10], Role: "assistant", Text: "msg"})
		if err != nil {
			t.Fatal(err)
		}
		msgIDs = append(msgIDs, m.ID)
	}

	// Force identical timestamps so tie-breaks depend purely on rowid (not s_10 < s_9).
	for _, stmt := range []string{
		`UPDATE sessions SET started_at = ? WHERE thread_id = ?`,
		`UPDATE turns SET started_at = ? WHERE thread_id = ?`,
		`UPDATE messages SET created_at = ? WHERE thread_id = ?`,
	} {
		if _, err := db.db.Exec(stmt, sameTS, th.ID); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	sessions := db.ListSessions(th.ID)
	if len(sessions) != 11 {
		t.Fatalf("ListSessions len = %d, want 11", len(sessions))
	}
	for i, s := range sessions {
		if s.ID != sesIDs[i] {
			t.Fatalf("ListSessions[%d] = %s, want %s", i, s.ID, sesIDs[i])
		}
	}
	latest, ok := db.LatestSession(th.ID)
	if !ok || latest.ID != sesIDs[10] {
		t.Fatalf("LatestSession = (%v, %v), want %s", latest.ID, ok, sesIDs[10])
	}

	turns := db.ListTurns(th.ID)
	if len(turns) != 11 {
		t.Fatalf("ListTurns len = %d, want 11", len(turns))
	}
	for i, u := range turns {
		if u.ID != turnIDs[i] {
			t.Fatalf("ListTurns[%d] = %s, want %s", i, u.ID, turnIDs[i])
		}
	}

	msgs := db.ListMessages(th.ID)
	msgsByTurn := db.ListMessagesByTurn(turnIDs[10])
	if len(msgs) != 11 || len(msgsByTurn) != 11 {
		t.Fatalf("messages lens = %d, %d, want 11, 11", len(msgs), len(msgsByTurn))
	}
	for i := 0; i < 11; i++ {
		if msgs[i].ID != msgIDs[i] {
			t.Fatalf("ListMessages[%d] = %s, want %s", i, msgs[i].ID, msgIDs[i])
		}
		if msgsByTurn[i].ID != msgIDs[i] {
			t.Fatalf("ListMessagesByTurn[%d] = %s, want %s", i, msgsByTurn[i].ID, msgIDs[i])
		}
	}
}
