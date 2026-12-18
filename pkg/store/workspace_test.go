package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestWorkspaceColumnsAndSharedCount(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, err := db.CreateProject(Project{Path: "/tmp/repo", IsGitRepo: true, DefaultModel: "m"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Default strategy/ownership on CreateThread.
	t1, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Default", WorktreePath: "/tmp/wt1"})
	if err != nil {
		t.Fatalf("CreateThread t1: %v", err)
	}
	if t1.WorkspaceStrategy != WorkspaceStrategyWorktree || t1.WorkspaceOwnership != WorkspaceOwnershipOwned {
		t.Fatalf("defaults = (%q, %q), want (worktree, owned)", t1.WorkspaceStrategy, t1.WorkspaceOwnership)
	}

	// Two root-bound threads sharing /tmp/repo.
	r1, err := db.CreateThread(Thread{
		ProjectID:          proj.ID,
		Title:              "Root 1",
		WorktreePath:       "/tmp/repo",
		WorkspaceStrategy:  WorkspaceStrategyRoot,
		WorkspaceOwnership: WorkspaceOwnershipRoot,
	})
	if err != nil {
		t.Fatalf("CreateThread r1: %v", err)
	}
	r2, err := db.CreateThread(Thread{
		ProjectID:          proj.ID,
		Title:              "Root 2",
		WorktreePath:       "/tmp/repo",
		WorkspaceStrategy:  WorkspaceStrategyRoot,
		WorkspaceOwnership: WorkspaceOwnershipRoot,
	})
	if err != nil {
		t.Fatalf("CreateThread r2: %v", err)
	}

	if n := db.CountLiveThreadsByWorktree(proj.ID, "/tmp/repo"); n != 2 {
		t.Fatalf("CountLiveThreadsByWorktree = %d, want 2", n)
	}

	// Archiving r2 drops the live shared count back to 1.
	if err := db.ArchiveThread(r2.ID); err != nil {
		t.Fatalf("ArchiveThread: %v", err)
	}
	if n := db.CountLiveThreadsByWorktree(proj.ID, "/tmp/repo"); n != 1 {
		t.Fatalf("CountLiveThreadsByWorktree after archive = %d, want 1", n)
	}

	// Handoff update persists strategy & ownership atomically.
	r1.WorktreePath = "/tmp/wt-handoff"
	r1.WorkspaceStrategy = WorkspaceStrategyWorktree
	r1.WorkspaceOwnership = WorkspaceOwnershipOwned
	if err := db.UpdateThread(r1); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
	got, ok := db.GetThread(r1.ID)
	if !ok || got.WorkspaceStrategy != WorkspaceStrategyWorktree || got.WorkspaceOwnership != WorkspaceOwnershipOwned || got.WorktreePath != "/tmp/wt-handoff" {
		t.Fatalf("post-handoff thread = %+v", got)
	}
}

func TestV12ToV13Migration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "v12.sqlite")

	// Build a v12 database by creating a fresh DB, rebuilding threads without
	// the v13 columns, inserting a thread row, and setting user_version = 12.
	db, err := New(dbPath)
	if err != nil {
		t.Fatalf("seed New: %v", err)
	}
	proj, err := db.CreateProject(Project{Path: "/tmp/p12", IsGitRepo: true, DefaultModel: "m"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, q := range []string{
		`DROP TABLE threads`,
		`CREATE TABLE threads (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL,
			title TEXT NOT NULL,
			branch TEXT NOT NULL,
			base_branch TEXT NOT NULL,
			worktree_path TEXT NOT NULL,
			model_override TEXT,
			live_session TEXT,
			created_at TEXT NOT NULL,
			archived_at TEXT,
			parent_thread_id TEXT,
			endpoint_id TEXT,
			effort TEXT,
			access_mode TEXT NOT NULL DEFAULT 'standard',
			harness_id TEXT NOT NULL DEFAULT 'native',
			harness_session_ref TEXT
		)`,
		`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,created_at) VALUES('t_1_pre13','` + proj.ID + `','Legacy Thread','wb/p/t','main','/tmp/wt-old','2026-11-21T00:00:00Z')`,
		`PRAGMA user_version = 12`,
	} {
		if _, err := raw.Exec(q); err != nil {
			_ = raw.Close()
			t.Fatalf("setup v12 exec %q: %v", q, err)
		}
	}
	_ = raw.Close()

	// Reopening via store.New must run v12 -> v13 cleanly and backfill defaults.
	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v12->v13: %v", err)
	}
	defer migrated.Close()

	var ver int
	if err := migrated.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if ver != schemaVersion {
		t.Fatalf("user_version = %d, want %d", ver, schemaVersion)
	}

	got, ok := migrated.GetThread("t_1_pre13")
	if !ok {
		t.Fatal("legacy thread missing after v12->v13 migration")
	}
	if got.WorkspaceStrategy != WorkspaceStrategyWorktree || got.WorkspaceOwnership != WorkspaceOwnershipOwned {
		t.Fatalf("migrated defaults = (%q, %q), want (worktree, owned)", got.WorkspaceStrategy, got.WorkspaceOwnership)
	}
}
