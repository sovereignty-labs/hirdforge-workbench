package store

import (
	"path/filepath"
	"testing"
)

func TestStoreCompanionsRoundTripAndPurge(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	oba, err := db.CreateProject(Project{Path: "/repos/oba", IsGitRepo: true})
	if err != nil {
		t.Fatalf("CreateProject oba: %v", err)
	}
	deploy, err := db.CreateProject(Project{Path: "/repos/infra-deploy", IsGitRepo: true})
	if err != nil {
		t.Fatalf("CreateProject deploy: %v", err)
	}

	// Self-link refused.
	if _, err := db.SetProjectCompanion(ProjectCompanion{
		ProjectID:          oba.ID,
		CompanionProjectID: oba.ID,
		Access:             CompanionAccessRW,
	}); err == nil {
		t.Fatal("expected self-link error")
	}

	// Link deploy -> oba (ro), then update to rw.
	c1, err := db.SetProjectCompanion(ProjectCompanion{
		ProjectID:          oba.ID,
		CompanionProjectID: deploy.ID,
		Access:             CompanionAccessRO,
	})
	if err != nil {
		t.Fatalf("SetProjectCompanion: %v", err)
	}
	if c1.Access != CompanionAccessRO {
		t.Fatalf("access = %q, want ro", c1.Access)
	}
	c2, err := db.SetProjectCompanion(ProjectCompanion{
		ProjectID:          oba.ID,
		CompanionProjectID: deploy.ID,
		Access:             CompanionAccessRW,
	})
	if err != nil {
		t.Fatalf("SetProjectCompanion update: %v", err)
	}
	if c2.Access != CompanionAccessRW || c2.CreatedAt != c1.CreatedAt {
		t.Fatalf("updated companion = %+v, want access=rw created_at=%s", c2, c1.CreatedAt)
	}

	list := db.ListProjectCompanions(oba.ID)
	if len(list) != 1 || list[0].CompanionProjectID != deploy.ID || list[0].Access != CompanionAccessRW {
		t.Fatalf("ListProjectCompanions = %+v", list)
	}

	// Thread companions + HasLiveCompanionWorktree + PurgeThread.
	th, err := db.CreateThread(Thread{ProjectID: oba.ID, Title: "add sso", WorktreePath: "/wt/oba/t1"})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	tc, err := db.UpsertThreadCompanion(ThreadCompanion{
		ThreadID:           th.ID,
		CompanionProjectID: deploy.ID,
		Name:               "infra-deploy",
		Access:             CompanionAccessRW,
		Branch:             "wb/" + deploy.ID + "/" + th.ID,
		BaseBranch:         "main",
		WorktreePath:       "/wt/" + deploy.ID + "/" + th.ID,
	})
	if err != nil {
		t.Fatalf("UpsertThreadCompanion: %v", err)
	}
	if tc.Name != "infra-deploy" || tc.Access != CompanionAccessRW {
		t.Fatalf("UpsertThreadCompanion = %+v", tc)
	}
	if !db.HasLiveCompanionWorktree(deploy.ID, th.ID) {
		t.Fatal("HasLiveCompanionWorktree = false, want true")
	}
	if err := db.PurgeThread(th.ID); err != nil {
		t.Fatalf("PurgeThread: %v", err)
	}
	if got := db.ListThreadCompanions(th.ID); len(got) != 0 {
		t.Fatalf("ListThreadCompanions after purge = %+v, want empty", got)
	}
	if db.HasLiveCompanionWorktree(deploy.ID, th.ID) {
		t.Fatal("HasLiveCompanionWorktree after purge = true, want false")
	}

	// Remove project companion.
	if err := db.RemoveProjectCompanion(oba.ID, deploy.ID); err != nil {
		t.Fatalf("RemoveProjectCompanion: %v", err)
	}
	if got := db.ListProjectCompanions(oba.ID); len(got) != 0 {
		t.Fatalf("ListProjectCompanions after remove = %+v, want empty", got)
	}
}
