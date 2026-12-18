package main

import (
	"strconv"
	"strings"
	"testing"
)

// TestMemStoreCreateGeneratesOpaqueIDs pins the contract's id shape
// (D39): server-generated <kind>_<n>_<8 hex>, never client-visible before
// creation, unique within a run.
func TestMemStoreCreateGeneratesOpaqueIDs(t *testing.T) {
	s := NewMemStore().(*memStore)
	a, err := s.CreateProject(Project{Path: "/a"})
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	b, err := s.CreateProject(Project{Path: "/b"})
	if err != nil {
		t.Fatalf("create b: %v", err)
	}
	for _, c := range []struct {
		id, prefix string
		seq        int
	}{
		{a.ID, "p_", 1},
		{b.ID, "p_", 2},
	} {
		wantPrefix := c.prefix + strconv.Itoa(c.seq) + "_"
		if !strings.HasPrefix(c.id, wantPrefix) {
			t.Errorf("id = %q, want prefix %q", c.id, wantPrefix)
		}
		if !isRunUniqueID(c.id) {
			t.Errorf("id = %q, want <kind>_<n>_<8 hex>", c.id)
		}
	}
	if a.CreatedAt == "" || b.CreatedAt == "" {
		t.Error("created_at must be set at creation")
	}
}

// TestMemStoreIDsAreRunUnique pins the D39 amendment's reason: two server
// runs (two stores) over the same repo must not mint the same id, or the
// worktree layout wb/<pID>/<tID> collides with the previous run's orphan
// worktrees.
func TestMemStoreIDsAreRunUnique(t *testing.T) {
	const n = 64
	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		for run := 0; run < 2; run++ {
			s := NewMemStore().(*memStore)
			p, err := s.CreateProject(Project{Path: "/x" + strings.Repeat("y", run)})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			th, err := s.CreateThread(Thread{ProjectID: p.ID})
			if err != nil {
				t.Fatalf("create thread: %v", err)
			}
			if _, err := s.CreateSession(Session{ThreadID: th.ID}); err != nil {
				t.Fatalf("create session: %v", err)
			}
			for _, id := range []string{p.ID, th.ID} {
				if seen[id] {
					t.Fatalf("id %q minted by two runs", id)
				}
				seen[id] = true
			}
		}
	}
}

// isRunUniqueID checks the D39 shape: <kind>_<n>_<8 hex>.
func isRunUniqueID(id string) bool {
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

// TestMemStoreDuplicateLivePathIsConflict: two live projects may not share a
// path (the worktree root is derived from it).
func TestMemStoreDuplicateLivePathIsConflict(t *testing.T) {
	s := NewMemStore().(*memStore)
	if _, err := s.CreateProject(Project{Path: "/dup"}); err != nil {
		t.Fatalf("first: %v", err)
	}
	_, err := s.CreateProject(Project{Path: "/dup"})
	if err == nil {
		t.Fatal("duplicate live path must be an error")
	}
}

// TestMemStoreArchiveFreesPath: archiving releases the live-path claim (and
// re-archiving is a conflict, not a silent no-op).
func TestMemStoreArchiveFreesPath(t *testing.T) {
	s := NewMemStore().(*memStore)
	p, err := s.CreateProject(Project{Path: "/free"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.ArchiveProject(p.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if err := s.ArchiveProject(p.ID); err == nil {
		t.Fatal("re-archiving must be a conflict")
	}
	if _, err := s.CreateProject(Project{Path: "/free"}); err != nil {
		t.Fatalf("re-opening an archived path must succeed: %v", err)
	}
}

// TestMemStoreListOrdering: list is creation order, stable for the UI rail.
func TestMemStoreListOrdering(t *testing.T) {
	s := NewMemStore().(*memStore)
	want := []string{}
	for _, path := range []string{"/x", "/y", "/z"} {
		p, err := s.CreateProject(Project{Path: path})
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		want = append(want, p.ID)
	}
	got := s.ListProjects()
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i] {
			t.Errorf("list[%d] = %s, want %s", i, got[i].ID, want[i])
		}
	}
}
