package store

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestSchemaV24Fresh(t *testing.T) {
	db := newTestDB(t)
	if schemaVersion != 30 {
		t.Fatalf("schemaVersion = %d, want 30", schemaVersion)
	}
	if v := userVersion(t, db.db); v != 30 {
		t.Fatalf("user_version = %d, want 30", v)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM tomte_skills`).Scan(&n); err != nil {
		t.Fatalf("tomte_skills table missing: %v", err)
	}
}

func TestSchemaV24RefusesNewer(t *testing.T) {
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

func TestMigrateV23ToV24CreatesTomteSkills(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v23.sqlite")
	db, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTomte(Tomte{Name: "Legacy Tom", Role: "gatekeeper"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Rewrite the fresh DB into a genuine v23 layout (no tomte_skills table).
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TABLE tomte_skills`,
		`PRAGMA user_version = 23`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	raw.Close()

	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v23->v24: %v", err)
	}
	defer migrated.Close()
	if v := userVersion(t, migrated.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d (New migrates forward to the binary's version)", v, schemaVersion)
	}
	if _, err := migrated.CreateTomteSkill(TomteSkill{Name: "n", Enabled: true}); err != nil {
		t.Fatalf("tomte_skills table not created: %v", err)
	}
}

func TestTomteSkillCRUD(t *testing.T) {
	db := newTestDB(t)
	created, err := db.CreateTomteSkill(TomteSkill{Name: "  PR Hygiene  ", Description: " checks ", BodyMD: "# body", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.ID, "tskill_") {
		t.Fatalf("id = %q, want tskill_ prefix", created.ID)
	}
	if created.Name != "PR Hygiene" || created.Description != "checks" {
		t.Fatalf("name/description not trimmed: %+v", created)
	}
	if !created.Enabled || !reflect.DeepEqual(created.TomteIDs, []string{}) {
		t.Fatalf("defaults wrong: %+v", created)
	}
	if created.CreatedAt == "" || created.UpdatedAt != created.CreatedAt {
		t.Fatalf("timestamps wrong: %+v", created)
	}

	got, ok := db.GetTomteSkill(created.ID)
	if !ok || got.Name != "PR Hygiene" || got.BodyMD != "# body" {
		t.Fatalf("get = %+v ok=%v", got, ok)
	}
	if _, ok := db.GetTomteSkill("tskill_nope"); ok {
		t.Fatal("missing skill returned ok")
	}

	updated, err := db.UpdateTomteSkill(TomteSkill{
		ID: created.ID, Name: "Renamed", Description: "", BodyMD: "v2",
		TomteIDs: []string{"tomte_a", "tomte_a", "tomte_b"}, Enabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Renamed" || updated.Enabled || !reflect.DeepEqual(updated.TomteIDs, []string{"tomte_a", "tomte_b"}) {
		t.Fatalf("update = %+v", updated)
	}
	if updated.UpdatedAt < updated.CreatedAt {
		t.Fatalf("updated_at went backwards: %+v", updated)
	}

	if err := db.DeleteTomteSkill(created.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.GetTomteSkill(created.ID); ok {
		t.Fatal("deleted skill still readable")
	}
	if err := db.DeleteTomteSkill(created.ID); err == nil {
		t.Fatal("delete of missing skill should be NotFound")
	} else if _, isNotFound := err.(NotFound); !isNotFound {
		t.Fatalf("delete err = %T, want NotFound", err)
	}
	if _, err := db.UpdateTomteSkill(TomteSkill{ID: "tskill_nope", Name: "x"}); err == nil {
		t.Fatal("update of missing skill should be NotFound")
	}
}

func TestTomteSkillScopeFiltering(t *testing.T) {
	db := newTestDB(t)
	shared, err := db.CreateTomteSkill(TomteSkill{Name: "Shared", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := db.CreateTomteSkill(TomteSkill{Name: "Scoped", TomteIDs: []string{"tomte_a"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateTomteSkill(TomteSkill{Name: "Other", TomteIDs: []string{"tomte_b"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := db.CreateTomteSkill(TomteSkill{Name: "Disabled", Enabled: false})
	if err != nil {
		t.Fatal(err)
	}

	all := db.ListTomteSkills()
	if len(all) != 4 {
		t.Fatalf("ListTomteSkills = %d, want 4", len(all))
	}

	// tomte_a sees shared + scoped + disabled (the unfiltered listing includes
	// disabled skills; the enabled-only view excludes them).
	got := db.ListTomteSkillsForTomte("tomte_a")
	if len(got) != 3 || got[0].ID != disabled.ID || got[1].ID != scoped.ID || got[2].ID != shared.ID {
		t.Fatalf("tomte_a skills = %+v", got)
	}
	got = db.ListTomteSkillsForTomte("tomte_b")
	// name ASC: Disabled < Other < Shared.
	if len(got) != 3 || got[0].ID != disabled.ID || got[1].ID != other.ID || got[2].ID != shared.ID {
		t.Fatalf("tomte_b skills = %+v", got)
	}
	got = db.ListTomteSkillsForTomte("tomte_c")
	if len(got) != 2 || got[0].ID != disabled.ID || got[1].ID != shared.ID {
		t.Fatalf("tomte_c skills = %+v, want disabled + shared", got)
	}

	// Enabled-only view excludes the disabled skill.
	got = db.ListEnabledTomteSkillsForTomte("tomte_a")
	if len(got) != 2 {
		t.Fatalf("enabled tomte_a skills = %+v", got)
	}
	got = db.ListEnabledTomteSkillsForTomte("tomte_unscoped")
	if len(got) != 1 || got[0].ID != shared.ID {
		t.Fatalf("enabled unscoped skills = %+v", got)
	}
	_ = disabled
}

func TestTomteSkillOrderingIsDeterministic(t *testing.T) {
	db := newTestDB(t)
	// Insert in an order that is not alphabetical so ordering must come from
	// the query (name ASC, id ASC), not insertion.
	if _, err := db.CreateTomteSkill(TomteSkill{Name: "Zeta", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	first, err := db.CreateTomteSkill(TomteSkill{Name: "Alpha", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.CreateTomteSkill(TomteSkill{Name: "Alpha", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID < first.ID {
		t.Fatalf("insertion order made ids go backwards (%s < %s); test premise broken", second.ID, first.ID)
	}
	got := db.ListEnabledTomteSkillsForTomte("any")
	if len(got) != 3 {
		t.Fatalf("got %d skills, want 3", len(got))
	}
	if got[0].Name != "Alpha" || got[0].ID != first.ID || got[1].ID != second.ID || got[2].Name != "Zeta" {
		t.Fatalf("ordering = %q/%q, %q/%q, %q — want name ASC, id ASC", got[0].Name, got[0].ID, got[1].Name, got[1].ID, got[2].Name)
	}
}

func TestSkillMatchesTomte(t *testing.T) {
	shared := TomteSkill{TomteIDs: []string{}}
	scoped := TomteSkill{TomteIDs: []string{"t1", "t2"}}
	if !SkillMatchesTomte(shared, "anything") {
		t.Fatal("empty scope must match every Tomte")
	}
	if !SkillMatchesTomte(scoped, "t1") || !SkillMatchesTomte(scoped, "t2") {
		t.Fatal("scoped skill must match its listed Tomtes")
	}
	if SkillMatchesTomte(scoped, "t3") {
		t.Fatal("scoped skill must not match an unlisted Tomte")
	}
}
