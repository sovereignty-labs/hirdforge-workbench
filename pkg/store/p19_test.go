package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestQueuedMessagesLifecycleAndOrdering(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	proj, _ := db.CreateProject(Project{Path: "/tmp/p19-q", DefaultModel: "m"})
	th, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Queue Thread", Branch: "b", BaseBranch: "main", WorktreePath: "/tmp/wt"})

	q1, err := db.EnqueueMessage(th.ID, "first follow-up", QueueModeQueue)
	if err != nil {
		t.Fatalf("EnqueueMessage 1: %v", err)
	}
	q2, err := db.EnqueueMessage(th.ID, "second follow-up", QueueModeQueue)
	if err != nil {
		t.Fatalf("EnqueueMessage 2: %v", err)
	}
	q3, err := db.EnqueueMessage(th.ID, "urgent steer", QueueModeSteer)
	if err != nil {
		t.Fatalf("EnqueueMessage 3: %v", err)
	}

	if n := db.CountPendingQueuedMessages(th.ID); n != 3 {
		t.Fatalf("CountPendingQueuedMessages = %d, want 3", n)
	}

	// Edit q2
	q2Edited, err := db.EditQueuedMessage(th.ID, q2.ID, "second follow-up edited")
	if err != nil || q2Edited.Text != "second follow-up edited" {
		t.Fatalf("EditQueuedMessage = (%+v, %v)", q2Edited, err)
	}

	// Reorder: put q2 first, then q1 (q3 stays after them).
	reordered, err := db.ReorderQueuedMessages(th.ID, []string{q2.ID, q1.ID})
	if err != nil || len(reordered) != 3 {
		t.Fatalf("ReorderQueuedMessages = (%+v, %v)", reordered, err)
	}
	if reordered[0].ID != q2.ID || reordered[1].ID != q1.ID || reordered[2].ID != q3.ID {
		t.Fatalf("unexpected order: %+v", reordered)
	}

	// Promote q2 to steer -> DrainSteerQueuedMessages drains q2 + q3, leaving q1 pending!
	if _, err := db.PromoteQueuedMessageToSteer(th.ID, q2.ID); err != nil {
		t.Fatalf("PromoteQueuedMessageToSteer: %v", err)
	}
	steers, err := db.DrainSteerQueuedMessages(th.ID)
	if err != nil || len(steers) != 2 || steers[0].ID != q2.ID || steers[1].ID != q3.ID {
		t.Fatalf("DrainSteerQueuedMessages = (%+v, %v), want [q2, q3]", steers, err)
	}
	// Editing a delivered item fails with Conflict.
	if _, err := db.EditQueuedMessage(th.ID, q2.ID, "too late"); err == nil {
		t.Fatal("expected conflict editing delivered queued message")
	}

	// PopNextQueuedMessage claims q1.
	next, ok, err := db.PopNextQueuedMessage(th.ID)
	if err != nil || !ok || next.ID != q1.ID {
		t.Fatalf("PopNextQueuedMessage = (%+v, %v, %v), want q1", next, ok, err)
	}
	if n := db.CountPendingQueuedMessages(th.ID); n != 0 {
		t.Fatalf("remaining pending = %d, want 0", n)
	}

	// Cancel pending item & CancelAllPendingQueuedMessages.
	q4, _ := db.EnqueueMessage(th.ID, "cancel me", QueueModeQueue)
	q5, _ := db.EnqueueMessage(th.ID, "cancel all", QueueModeQueue)
	if _, err := db.CancelQueuedMessage(th.ID, q4.ID); err != nil {
		t.Fatalf("CancelQueuedMessage: %v", err)
	}
	if n, err := db.CancelAllPendingQueuedMessages(th.ID); err != nil || n != 1 {
		t.Fatalf("CancelAllPendingQueuedMessages = (%d, %v), want 1 (q5=%s)", n, err, q5.ID)
	}
}

func TestSearchThreadsAndForkConversationCopy(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	proj, _ := db.CreateProject(Project{Path: "/tmp/p19-s", DefaultModel: "m"})
	th1, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Auth Keychain Refactor", Branch: "feat/keychain", BaseBranch: "main", WorktreePath: "/tmp/wt1"})
	u1, _ := db.CreateTurn(Turn{ThreadID: th1.ID, Model: "m", AccessMode: "standard", State: "finished"})
	m1, _ := db.CreateMessage(Message{ThreadID: th1.ID, TurnID: u1.ID, Role: "user", Text: "Please check sealed_keychain.go"})
	m2, _ := db.CreateMessage(Message{ThreadID: th1.ID, TurnID: u1.ID, Role: "assistant", Text: "Checked sealed_keychain.go and Landlock rules."})
	u2, _ := db.CreateTurn(Turn{ThreadID: th1.ID, Model: "m", AccessMode: "standard", State: "finished"})
	_, _ = db.CreateMessage(Message{ThreadID: th1.ID, TurnID: u2.ID, Role: "user", Text: "Second turn message after cutoff"})

	// Search by message substring.
	hits := db.SearchThreads(ThreadSearchOptions{Query: "Landlock rules", ProjectID: proj.ID})
	if len(hits) != 1 || hits[0].ThreadID != th1.ID || hits[0].MessageID == nil || *hits[0].MessageID != m2.ID {
		t.Fatalf("SearchThreads(Landlock rules) = %+v", hits)
	}
	// Search by title.
	thits := db.SearchThreads(ThreadSearchOptions{Query: "Keychain Refactor"})
	if len(thits) != 1 || thits[0].MatchKind != "title" {
		t.Fatalf("SearchThreads(Keychain Refactor) = %+v", thits)
	}

	// Fork copy up to m2 (should copy m1 & m2, NOT turn 2's message!).
	forkFrom := th1.ID
	forkAt := m2.ID
	th2, err := db.CreateThread(Thread{
		ProjectID:          proj.ID,
		Title:              "Fork: Auth Keychain Refactor",
		Branch:             "wb/fork",
		BaseBranch:         th1.Branch,
		WorktreePath:       "/tmp/wt2",
		ForkedFromThreadID: &forkFrom,
		ForkedAtMessageID:  &forkAt,
	})
	if err != nil {
		t.Fatalf("CreateThread fork: %v", err)
	}
	copied, cutoff, err := db.CopyThreadConversation(th1.ID, th2.ID, m2.ID)
	if err != nil || copied != 2 || cutoff != m2.ID {
		t.Fatalf("CopyThreadConversation = (%d, %q, %v), want (2, %q, nil)", copied, cutoff, err, m2.ID)
	}
	forkMsgs := db.ListMessages(th2.ID)
	if len(forkMsgs) != 2 || forkMsgs[0].Text != m1.Text || forkMsgs[1].Text != m2.Text {
		t.Fatalf("forked messages = %+v", forkMsgs)
	}
	gotTh2, ok := db.GetThread(th2.ID)
	if !ok || gotTh2.ForkedFromThreadID == nil || *gotTh2.ForkedFromThreadID != th1.ID {
		t.Fatalf("fork lineage lost: %+v", gotTh2)
	}
}

func TestV13ToV14SchemaMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v13.sqlite")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(schemaDDL); err != nil {
		t.Fatalf("schemaDDL: %v", err)
	}
	for _, m := range [][]string{v4Migration, v5Migration, v6Migration, v7Migration, v8Migration, v9Migration, v10Migration, v11Migration, v12Migration, v13Migration} {
		for _, stmt := range m {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("init stmt: %v", err)
			}
		}
	}
	if _, err := raw.Exec(`PRAGMA user_version = 13`); err != nil {
		t.Fatalf("set user_version=13: %v", err)
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("Open v13->v14: %v", err)
	}
	defer db.Close()

	var ver int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", ver, err, schemaVersion)
	}
	proj, _ := db.CreateProject(Project{Path: "/tmp/mig14", DefaultModel: "m"})
	th, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Migrated", Branch: "b", BaseBranch: "main", WorktreePath: "/tmp/wt"})
	if _, err := db.EnqueueMessage(th.ID, "durable after migration", QueueModeQueue); err != nil {
		t.Fatalf("EnqueueMessage after v14 migration: %v", err)
	}
}

func TestDrainSteerQueuedMessagesRespectsConcurrentCancelCAS(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	proj, err := db.CreateProject(Project{Path: "/tmp/p19-cas", DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "CAS Race"})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Run 20 rounds racing CancelQueuedMessage against DrainSteerQueuedMessages:
	// every item must end in EITHER delivered (returned by drain) OR cancelled
	// (NOT returned by drain) — never both!
	for round := 0; round < 20; round++ {
		qm, err := db.EnqueueMessage(th.ID, "steer item", QueueModeSteer)
		if err != nil {
			t.Fatalf("round %d EnqueueMessage: %v", round, err)
		}
		doneCancel := make(chan error, 1)
		go func() {
			_, cerr := db.CancelQueuedMessage(th.ID, qm.ID)
			doneCancel <- cerr
		}()
		drained, derr := db.DrainSteerQueuedMessages(th.ID)
		if derr != nil {
			t.Fatalf("round %d DrainSteerQueuedMessages: %v", round, derr)
		}
		cerr := <-doneCancel

		stored, ok := db.GetQueuedMessage(qm.ID)
		if !ok {
			t.Fatalf("round %d GetQueuedMessage missing", round)
		}
		wasDrained := false
		for _, d := range drained {
			if d.ID == qm.ID {
				wasDrained = true
			}
		}
		if wasDrained && stored.Status != QueueStatusDelivered {
			t.Fatalf("round %d: drain returned %s but DB status=%s (CAS violated!)", round, qm.ID, stored.Status)
		}
		if !wasDrained && cerr == nil && stored.Status != QueueStatusCancelled {
			t.Fatalf("round %d: cancel succeeded but DB status=%s", round, stored.Status)
		}
		if wasDrained && cerr == nil {
			t.Fatalf("round %d: BOTH drain and cancel succeeded on %s!", round, qm.ID)
		}
	}
}

// P1-6: claim one specific pending message atomically.
func TestQueueClaimQueuedMessageByID(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	proj, _ := db.CreateProject(Project{Path: "/tmp/p19-claim", DefaultModel: "m"})
	th, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Claim", Branch: "b", BaseBranch: "main", WorktreePath: "/tmp/wt"})
	first, _ := db.EnqueueMessage(th.ID, "first", QueueModeQueue)
	second, _ := db.EnqueueMessage(th.ID, "second", QueueModeQueue)
	third, _ := db.EnqueueMessage(th.ID, "third", QueueModeQueue)

	// Claims the named item, NOT the head of the queue.
	got, ok, err := db.ClaimQueuedMessageByID(second.ID)
	if err != nil || !ok || got.ID != second.ID || got.Status != QueueStatusDelivered || got.Text != "second" {
		t.Fatalf("claim second = %+v ok=%v err=%v", got, ok, err)
	}
	if cur, _ := db.GetQueuedMessage(first.ID); cur.Status != QueueStatusPending {
		t.Fatalf("head item status = %q, claim must not touch it", cur.Status)
	}
	// A second claim of the same id loses (exactly-once).
	if _, ok, err := db.ClaimQueuedMessageByID(second.ID); ok || err != nil {
		t.Fatalf("double claim = ok=%v err=%v, want ok=false", ok, err)
	}
	// A cancelled item cannot be claimed.
	if _, err := db.CancelQueuedMessage(th.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ClaimQueuedMessageByID(first.ID); ok || err != nil {
		t.Fatalf("claim cancelled = ok=%v err=%v, want ok=false", ok, err)
	}
	// An unknown id is a clean miss, not an error.
	if _, ok, err := db.ClaimQueuedMessageByID("qm_nope"); ok || err != nil {
		t.Fatalf("claim unknown = ok=%v err=%v", ok, err)
	}
	// An edit that landed after a peek is visible in the claimed row.
	if _, err := db.EditQueuedMessage(th.ID, third.ID, "third edited"); err != nil {
		t.Fatal(err)
	}
	got, ok, err = db.ClaimQueuedMessageByID(third.ID)
	if err != nil || !ok || got.Text != "third edited" {
		t.Fatalf("claim edited = %+v ok=%v err=%v", got, ok, err)
	}
}

// TestRestoreQueuedMessagePending pins the graceful-shutdown restore: a popped
// (delivered) item goes back to pending with its text and position intact (so
// it is the next pop again), while pending / cancelled / unknown rows are an
// untouched no-op.
func TestRestoreQueuedMessagePending(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	proj, _ := db.CreateProject(Project{Path: "/tmp/p19-restore", DefaultModel: "m"})
	th, _ := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Restore", Branch: "b", BaseBranch: "main", WorktreePath: "/tmp/wt"})
	first, _ := db.EnqueueMessage(th.ID, "first", QueueModeQueue)
	second, _ := db.EnqueueMessage(th.ID, "second", QueueModeQueue)

	popped, ok, err := db.PopNextQueuedMessage(th.ID)
	if err != nil || !ok || popped.ID != first.ID {
		t.Fatalf("pop = %+v ok=%v err=%v", popped, ok, err)
	}
	if cur, _ := db.GetQueuedMessage(first.ID); cur.Status != QueueStatusDelivered {
		t.Fatalf("after pop status = %q", cur.Status)
	}

	restored, ok, err := db.RestoreQueuedMessagePending(first.ID)
	if err != nil || !ok {
		t.Fatalf("restore = %+v ok=%v err=%v", restored, ok, err)
	}
	if restored.Status != QueueStatusPending || restored.Text != "first" {
		t.Fatalf("restored = %+v, want pending/first", restored)
	}
	if cur, _ := db.GetQueuedMessage(first.ID); cur.Status != QueueStatusPending {
		t.Fatalf("stored status = %q, want pending", cur.Status)
	}
	// It is the head of the queue again (position preserved).
	again, ok, err := db.PopNextQueuedMessage(th.ID)
	if err != nil || !ok || again.ID != first.ID {
		t.Fatalf("re-pop = %+v ok=%v err=%v, want the restored item first", again, ok, err)
	}
	if _, ok, _ := db.RestoreQueuedMessagePending(first.ID); !ok {
		t.Fatal("second restore of a re-delivered item should succeed")
	}

	// Already pending: no-op, not an error.
	if _, ok, err := db.RestoreQueuedMessagePending(second.ID); ok || err != nil {
		t.Fatalf("restore pending = ok=%v err=%v, want ok=false", ok, err)
	}
	// Cancelled: untouched.
	if _, err := db.CancelQueuedMessage(th.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.RestoreQueuedMessagePending(second.ID); ok || err != nil {
		t.Fatalf("restore cancelled = ok=%v err=%v, want ok=false", ok, err)
	}
	if cur, _ := db.GetQueuedMessage(second.ID); cur.Status != QueueStatusCancelled {
		t.Fatalf("cancelled row status = %q, must stay cancelled", cur.Status)
	}
	// Unknown id: clean miss.
	if _, ok, err := db.RestoreQueuedMessagePending("qm_nope"); ok || err != nil {
		t.Fatalf("restore unknown = ok=%v err=%v", ok, err)
	}
}
