package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSearchThreadsEscapeLikeWildcards pins the Audit #6 fix: the title/branch
// LIKE clauses carry ESCAPE '\' just like the message LIKE clause, so searching
// for %, _, or \ in thread titles matches literally (identical to messages)
// instead of falling back to wildcard interpretation.
func TestSearchThreadsEscapeLikeWildcards(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, _ := db.CreateProject(Project{Path: "/tmp/p-escape", DefaultModel: "m"})

	mk := func(title string) Thread {
		th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: title, Branch: "feat/x", BaseBranch: "main", WorktreePath: "/tmp/wt-" + title})
		if err != nil {
			t.Fatalf("CreateThread(%q): %v", title, err)
		}
		return th
	}
	percent := mk("100% coverage")
	percentDecoy := mk("100x coverage")
	underscore := mk("snake_case name")
	underscoreDecoy := mk("snakeXcase name")
	backslash := mk(`ws\path`)
	backslashDecoy := mk(`wsxpath`)

	// "%" must match literally, not as "everything".
	hits := db.SearchThreads(ThreadSearchOptions{Query: "100%", ProjectID: proj.ID, Limit: 50})
	if !hasThreadHit(hits, percent.ID) || hasThreadHit(hits, percentDecoy.ID) {
		t.Fatalf("search 100%% hits = %+v, want exactly %q", hits, percent.ID)
	}
	// "_" must match literally, not as "any single character".
	hits = db.SearchThreads(ThreadSearchOptions{Query: "snake_case", ProjectID: proj.ID, Limit: 50})
	if !hasThreadHit(hits, underscore.ID) || hasThreadHit(hits, underscoreDecoy.ID) {
		t.Fatalf("search snake_case hits = %+v, want exactly %q", hits, underscore.ID)
	}
	// "\" must match literally through the ESCAPE clause (escapeLike doubles it).
	hits = db.SearchThreads(ThreadSearchOptions{Query: `ws\path`, ProjectID: proj.ID, Limit: 50})
	if !hasThreadHit(hits, backslash.ID) || hasThreadHit(hits, backslashDecoy.ID) {
		t.Fatalf("search ws\\path hits = %+v, want exactly %q", hits, backslash.ID)
	}
}

func hasThreadHit(hits []ThreadSearchHit, threadID string) bool {
	for _, h := range hits {
		if h.ThreadID == threadID {
			return true
		}
	}
	return false
}

// TestPruneEventsBefore pins the Audit #6 retention seam: events strictly older
// than the cutoff are removed and the pruned row count is returned.
func TestPruneEventsBefore(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	old := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	fresh := time.Now().UTC().Format(time.RFC3339)
	for i := 0; i < 3; i++ {
		if _, err := db.AppendEvent(Event{TS: old, Kind: "project.created"}); err != nil {
			t.Fatalf("append old event: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := db.AppendEvent(Event{TS: fresh, Kind: "thread.created"}); err != nil {
			t.Fatalf("append fresh event: %v", err)
		}
	}

	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	n, err := db.PruneEventsBefore(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("PruneEventsBefore: %v", err)
	}
	if n != 3 {
		t.Fatalf("pruned = %d, want 3", n)
	}
	events := db.ListEvents()
	if len(events) != 2 {
		t.Fatalf("events after prune = %d, want 2", len(events))
	}
	for _, e := range events {
		if strings.Compare(e.TS, cutoff.UTC().Format(time.RFC3339)) < 0 {
			t.Fatalf("surviving event %d is older than cutoff: %s", e.ID, e.TS)
		}
	}

	// A cutoff in the far future empties the log; an empty prune is a no-op.
	n, err = db.PruneEventsBefore(context.Background(), time.Now().UTC().Add(time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("PruneEventsBefore(future) = (%d, %v), want (2, nil)", n, err)
	}
	if len(db.ListEvents()) != 0 {
		t.Fatal("event log not empty after full prune")
	}
	n, err = db.PruneEventsBefore(context.Background(), time.Now().UTC())
	if err != nil || n != 0 {
		t.Fatalf("PruneEventsBefore(empty) = (%d, %v), want (0, nil)", n, err)
	}
}

// TestListProjectsExcludesChatScratch guards the parameterized ListProjects
// query (Audit #6): the hidden chat scratch project stays excluded and real
// projects still list.
func TestListProjectsExcludesChatScratch(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, err := db.CreateProject(Project{Path: "/tmp/p-list", DefaultModel: "m"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	for _, p := range db.ListProjects() {
		if p.ID == ChatScratchProjectID {
			t.Fatalf("ListProjects leaked the chat scratch project %q", ChatScratchProjectID)
		}
	}
	found := false
	for _, p := range db.ListProjects() {
		if p.ID == proj.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("ListProjects missing the created project")
	}
}
