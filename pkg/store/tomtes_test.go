package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestSchemaV23Fresh(t *testing.T) {
	db := newTestDB(t)
	if schemaVersion != 30 {
		t.Fatalf("schemaVersion = %d, want 30", schemaVersion)
	}
	if v := userVersion(t, db.db); v != 30 {
		t.Fatalf("user_version = %d, want 30", v)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM tomtes`).Scan(&n); err != nil {
		t.Fatalf("tomtes table missing: %v", err)
	}
}

func TestMigrateV22ToV23PreservesThreads(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v22.sqlite")
	db, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	p, err := db.CreateProject(Project{Path: "/legacy"})
	if err != nil {
		t.Fatal(err)
	}
	th, err := db.CreateThread(Thread{ProjectID: p.ID, Title: "legacy thread"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Rewrite the fresh DB into a genuine v22 layout.
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP INDEX idx_threads_kind`,
		`DROP INDEX idx_threads_source`,
		`ALTER TABLE threads DROP COLUMN kind`,
		`ALTER TABLE threads DROP COLUMN source_thread_id`,
		`ALTER TABLE threads DROP COLUMN pinned`,
		`DROP TABLE tomtes`,
		`PRAGMA user_version = 22`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	raw.Close()

	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v22->v23: %v", err)
	}
	defer migrated.Close()
	if v := userVersion(t, migrated.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d (New migrates forward to the binary's version)", v, schemaVersion)
	}
	if _, ok := migrated.GetProject(p.ID); !ok {
		t.Fatal("project lost in migration")
	}
	got, ok := migrated.GetThread(th.ID)
	if !ok || got.Title != "legacy thread" {
		t.Fatalf("thread = %+v ok=%v", got, ok)
	}
	if got.Kind != ThreadKindProject || got.Pinned || got.SourceThreadID != nil {
		t.Fatalf("backfill wrong: kind=%q pinned=%v source=%v", got.Kind, got.Pinned, got.SourceThreadID)
	}
	if _, err := migrated.CreateTomte(Tomte{Name: "n", Role: "r"}); err != nil {
		t.Fatalf("tomtes table not created: %v", err)
	}
}

func TestSchemaV23RefusesNewer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = ` + strconv.Itoa(schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	_, err = New(path)
	if err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Fatalf("err = %v, want newer-than-binary refusal", err)
	}
}

func TestChatScratchProject(t *testing.T) {
	db := newTestDB(t)
	real, err := db.CreateProject(Project{Path: "/real"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.EnsureChatScratchProject("/scratch")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != ChatScratchProjectID || a.Name != "Chat" || a.Path != "/scratch" || a.IsGitRepo || a.DefaultModel != "" {
		t.Fatalf("scratch = %+v", a)
	}
	b, err := db.EnsureChatScratchProject("/other-path-ignored")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("not idempotent: %+v vs %+v", a, b)
	}
	if got, ok := db.GetProject(ChatScratchProjectID); !ok || got.Path != "/scratch" {
		t.Fatalf("GetProject = %+v ok=%v", got, ok)
	}
	list := db.ListProjects()
	if len(list) != 1 || list[0].ID != real.ID {
		t.Fatalf("ListProjects leaked scratch project: %+v", list)
	}
	// A conflicting live path is reported, not silently swallowed.
	db2 := newTestDB(t)
	if _, err := db2.CreateProject(Project{Path: "/taken"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db2.EnsureChatScratchProject("/taken"); !errors.As(err, new(Conflict)) {
		t.Fatalf("err = %v, want Conflict", err)
	}
}

func TestThreadKindSourcePinnedAndListByKind(t *testing.T) {
	db := newTestDB(t)
	proj, err := db.CreateProject(Project{Path: "/p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureChatScratchProject("/scratch"); err != nil {
		t.Fatal(err)
	}
	pt, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if pt.Kind != ThreadKindProject {
		t.Fatalf("default kind = %q", pt.Kind)
	}
	mk := func(title string) Thread {
		src := pt.ID
		th, err := db.CreateThread(Thread{ProjectID: ChatScratchProjectID, Title: title, Kind: ThreadKindChat, SourceThreadID: &src})
		if err != nil {
			t.Fatal(err)
		}
		return th
	}
	c1, c2, c3 := mk("c1"), mk("c2"), mk("c3")
	// created_at has one-second resolution; pin it explicitly for ordering.
	for id, ts := range map[string]string{c1.ID: "2026-12-01T00:00:01Z", c2.ID: "2026-12-01T00:00:02Z", c3.ID: "2026-12-01T00:00:03Z"} {
		if _, err := db.db.Exec(`UPDATE threads SET created_at=? WHERE id=?`, ts, id); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := db.GetThread(c1.ID)
	if got.Kind != ThreadKindChat || got.SourceThreadID == nil || *got.SourceThreadID != pt.ID {
		t.Fatalf("round-trip = %+v", got)
	}
	ids := func(ths []Thread) []string {
		out := []string{}
		for _, th := range ths {
			out = append(out, th.ID)
		}
		return out
	}
	if want := []string{c3.ID, c2.ID, c1.ID}; !reflect.DeepEqual(ids(db.ListThreadsByKind(ThreadKindChat)), want) {
		t.Fatalf("unpinned order = %v, want %v", ids(db.ListThreadsByKind(ThreadKindChat)), want)
	}
	if err := db.SetThreadPinned(c1.ID, true); err != nil {
		t.Fatal(err)
	}
	if want := []string{c1.ID, c3.ID, c2.ID}; !reflect.DeepEqual(ids(db.ListThreadsByKind(ThreadKindChat)), want) {
		t.Fatalf("pinned order = %v, want %v", ids(db.ListThreadsByKind(ThreadKindChat)), want)
	}
	if g, _ := db.GetThread(c1.ID); !g.Pinned {
		t.Fatal("Pinned not persisted")
	}
	if err := db.ArchiveThread(c3.ID); err != nil {
		t.Fatal(err)
	}
	if want := []string{c1.ID, c2.ID}; !reflect.DeepEqual(ids(db.ListThreadsByKind(ThreadKindChat)), want) {
		t.Fatalf("archived must be hidden: %v", ids(db.ListThreadsByKind(ThreadKindChat)))
	}
	if len(db.ListThreadsByKind(ThreadKindDesign)) != 0 {
		t.Fatal("design list should be empty")
	}
	if err := db.SetThreadPinned("t_nope", true); !errors.As(err, new(NotFound)) {
		t.Fatalf("err = %v, want NotFound", err)
	}
	// UpdateThread round-trips the new fields.
	g, _ := db.GetThread(c2.ID)
	g.Kind, g.Pinned, g.SourceThreadID = ThreadKindDesign, true, nil
	if err := db.UpdateThread(g); err != nil {
		t.Fatal(err)
	}
	g2, _ := db.GetThread(c2.ID)
	if g2.Kind != ThreadKindDesign || !g2.Pinned || g2.SourceThreadID != nil {
		t.Fatalf("update = %+v", g2)
	}
}

func TestTomteCRUD(t *testing.T) {
	db := newTestDB(t)
	a, err := db.CreateTomte(Tomte{Name: " Nisse ", Role: "janitor"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a.ID, "tomte_") || a.Name != "Nisse" || a.Harness != "native" || a.AutonomyLevel != TomteAutonomyAskFirst ||
		a.ProjectIDs == nil || len(a.ProjectIDs) != 0 || a.CreatedAt == "" || a.UpdatedAt != a.CreatedAt {
		t.Fatalf("created = %+v", a)
	}
	ep := "e_1_aaaa"
	b, err := db.CreateTomte(Tomte{Name: "Tomte B", Role: "r", ProjectIDs: []string{"p1", "p2"}, EndpointID: &ep, ThreadID: "t_9_x", AutonomyLevel: TomteAutonomyTrusted, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	for id, ts := range map[string]string{a.ID: "2026-12-01T00:00:01Z", b.ID: "2026-12-01T00:00:02Z"} {
		if _, err := db.db.Exec(`UPDATE tomtes SET created_at=? WHERE id=?`, ts, id); err != nil {
			t.Fatal(err)
		}
	}
	got, ok := db.GetTomte(b.ID)
	if !ok || !reflect.DeepEqual(got.ProjectIDs, []string{"p1", "p2"}) || got.EndpointID == nil || *got.EndpointID != ep || !got.Paused || got.AutonomyLevel != TomteAutonomyTrusted {
		t.Fatalf("get = %+v ok=%v", got, ok)
	}
	if bt, ok := db.GetTomteByThreadID("t_9_x"); !ok || bt.ID != b.ID {
		t.Fatalf("by thread = %+v ok=%v", bt, ok)
	}
	if _, ok := db.GetTomteByThreadID("t_none"); ok {
		t.Fatal("unexpected tomte for unknown thread")
	}
	if _, ok := db.GetTomteByThreadID(""); ok {
		t.Fatal("empty thread id must not match unbound tomtes")
	}
	if l := db.ListTomtes(); len(l) != 2 || l[0].ID != a.ID || l[1].ID != b.ID {
		t.Fatalf("list = %+v", l)
	}

	sched := "st_1_x"
	a.Role, a.SoulMD, a.ScheduleID, a.ProjectIDs, a.Paused, a.LoopPreset = "cleaner", "# soul", &sched, []string{"p3"}, true, "nightly"
	up, err := db.UpdateTomte(a)
	if err != nil {
		t.Fatal(err)
	}
	if up.Role != "cleaner" || up.SoulMD != "# soul" || up.ScheduleID == nil || *up.ScheduleID != sched ||
		!reflect.DeepEqual(up.ProjectIDs, []string{"p3"}) || !up.Paused || up.LoopPreset != "nightly" || up.UpdatedAt == "" {
		t.Fatalf("updated = %+v", up)
	}
	if up.CreatedAt != "2026-12-01T00:00:01Z" {
		t.Fatalf("created_at must be immutable, got %q", up.CreatedAt)
	}
	if _, err := db.UpdateTomte(Tomte{ID: "tomte_nope", Name: "x", Role: "y"}); !errors.As(err, new(NotFound)) {
		t.Fatalf("update missing: %v", err)
	}
	if err := db.DeleteTomte(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.GetTomte(a.ID); ok {
		t.Fatal("tomte survived delete")
	}
	if err := db.DeleteTomte(a.ID); !errors.As(err, new(NotFound)) {
		t.Fatalf("delete missing: %v", err)
	}
}

func TestTomteIDsContinueAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := db.CreateTomte(Tomte{Name: "a", Role: "r"})
	db.Close()
	db2, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	b, err := db2.CreateTomte(Tomte{Name: "b", Role: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if idSeq(b.ID, "tomte") <= idSeq(a.ID, "tomte") {
		t.Fatalf("seq did not continue: %s then %s", a.ID, b.ID)
	}
}

func TestListVisualArtifactsByProject(t *testing.T) {
	db := newTestDB(t)
	p1, _ := db.CreateProject(Project{Path: "/p1"})
	p2, _ := db.CreateProject(Project{Path: "/p2"})
	t1, _ := db.CreateThread(Thread{ProjectID: p1.ID, Title: "t1"})
	t1b, _ := db.CreateThread(Thread{ProjectID: p1.ID, Title: "t1b"})
	t1arch, _ := db.CreateThread(Thread{ProjectID: p1.ID, Title: "arch"})
	t2, _ := db.CreateThread(Thread{ProjectID: p2.ID, Title: "t2"})
	mk := func(th Thread, title, ts string) VisualArtifact {
		a, err := db.CreateVisualArtifact(VisualArtifact{ThreadID: th.ID, Title: title, FilePath: title + ".html", CreatedAt: ts})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	old := mk(t1, "old", "2026-12-01T00:00:01Z")
	newer := mk(t1b, "newer", "2026-12-01T00:00:03Z")
	mk(t1arch, "archived", "2026-12-01T00:00:04Z")
	mk(t2, "other", "2026-12-01T00:00:05Z")
	if err := db.ArchiveThread(t1arch.ID); err != nil {
		t.Fatal(err)
	}
	got := db.ListVisualArtifactsByProject(p1.ID)
	if len(got) != 2 || got[0].ID != newer.ID || got[1].ID != old.ID {
		t.Fatalf("got = %+v", got)
	}
	if got := db.ListVisualArtifactsByProject("p_none"); got == nil || len(got) != 0 {
		t.Fatalf("unknown project = %#v, want empty non-nil", got)
	}
}

func TestListVisualArtifactsByProjectSameSecondOrder(t *testing.T) {
	db := newTestDB(t)
	p, _ := db.CreateProject(Project{Path: "/p"})
	th, _ := db.CreateThread(Thread{ProjectID: p.ID, Title: "t"})
	var ids []string
	for i := 0; i < 10; i++ {
		a, err := db.CreateVisualArtifact(VisualArtifact{ThreadID: th.ID, Title: "a", FilePath: "a.html", CreatedAt: "2026-12-01T00:00:01Z"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	got := db.ListVisualArtifactsByProject(p.ID)
	if len(got) != 10 {
		t.Fatalf("got %d artifacts, want 10", len(got))
	}
	for i, a := range got {
		if want := ids[len(ids)-1-i]; a.ID != want {
			t.Fatalf("position %d = %s, want %s (creation order reversed; lexical id order would put va_9 first)", i, a.ID, want)
		}
	}
}

func TestListThreadsBySource(t *testing.T) {
	db := newTestDB(t)
	proj, _ := db.CreateProject(Project{Path: "/p"})
	if _, err := db.EnsureChatScratchProject("/scratch"); err != nil {
		t.Fatal(err)
	}
	a, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "a"})
	b, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "b"})
	mk := func(title string, src *Thread, ts string) Thread {
		var sp *string
		if src != nil {
			sp = &src.ID
		}
		th, err := db.CreateThread(Thread{ProjectID: ChatScratchProjectID, Title: title, Kind: ThreadKindChat, SourceThreadID: sp})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec(`UPDATE threads SET created_at=? WHERE id=?`, ts, th.ID); err != nil {
			t.Fatal(err)
		}
		return th
	}
	c1 := mk("c1", &a, "2026-12-01T00:00:01Z")
	c2 := mk("c2", &a, "2026-12-01T00:00:02Z")
	c3 := mk("c3", &a, "2026-12-01T00:00:03Z")
	mk("other", &b, "2026-12-01T00:00:04Z")
	mk("none", nil, "2026-12-01T00:00:05Z")
	if err := db.ArchiveThread(c3.ID); err != nil {
		t.Fatal(err)
	}
	got := db.ListThreadsBySource(a.ID)
	if len(got) != 2 || got[0].ID != c2.ID || got[1].ID != c1.ID {
		t.Fatalf("got %+v, want [c2 c1] (archived c3 and other sources excluded)", got)
	}
	if got := db.ListThreadsBySource("t_none"); got == nil || len(got) != 0 {
		t.Fatalf("unknown source = %#v, want empty non-nil", got)
	}
}
