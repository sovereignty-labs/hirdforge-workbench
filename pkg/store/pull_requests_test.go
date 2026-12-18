package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

func TestPullRequestsStoreLifecycleAndDedupe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer func() { _ = db.Close() }()

	proj, err := db.CreateProject(Project{Path: "/tmp/repo", IsGitRepo: true, DefaultModel: "m1"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "pr thread"})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// 1. Idempotent upsert on (thread_id, repo_url, number).
	pr1, already, err := db.UpsertThreadPullRequest(ThreadPullRequest{
		ThreadID: th.ID,
		RepoURL:  "https://git.example.com/acme/workbench",
		Number:   18,
		WebURL:   "https://git.example.com/acme/workbench/pulls/18",
		Title:    "P11",
		PRState:  "open",
		HeadSHA:  "aaa111",
		CIState:  "pending",
	})
	if err != nil || already {
		t.Fatalf("first upsert: pr=%+v already=%v err=%v", pr1, already, err)
	}
	pr1Again, already, err := db.UpsertThreadPullRequest(ThreadPullRequest{
		ThreadID: th.ID,
		RepoURL:  "https://git.example.com/acme/workbench",
		Number:   18,
		WebURL:   "https://git.example.com/acme/workbench/pulls/18",
		Title:    "P11 updated",
	})
	if err != nil || !already || pr1Again.ID != pr1.ID || pr1Again.Title != "P11 updated" {
		t.Fatalf("second upsert: pr=%+v already=%v err=%v", pr1Again, already, err)
	}

	if attn, n := db.ThreadAttention(th.ID); attn != AttentionInbox || n != 0 {
		t.Fatalf("attention before watch = (%q, %d), want (inbox, 0)", attn, n)
	}

	// 2. Start watching with baseline cursor.
	watched, err := db.StartWatchingPullRequest(
		pr1.ID, PRWatchUnwatched,
		PRSnapshotPatch{
			WebURL: pr1.WebURL, Title: "P11 updated", PRState: "open",
			Mergeable: boolPtr(true), HeadSHA: "aaa111", CIState: "pending",
			LastCommentID: 10, LastReviewID: 2, CommentCount: 3,
		},
		PRWatchWatching,
		"2026-11-21T04:00:00Z", "2026-11-21T04:00:30Z",
	)
	if err != nil {
		t.Fatalf("StartWatchingPullRequest: %v", err)
	}
	if watched.WatchState != PRWatchWatching || watched.LastCommentID != 10 || watched.LastReviewID != 2 {
		t.Fatalf("watched = %+v", watched)
	}
	if attn, n := db.ThreadAttention(th.ID); attn != AttentionWatching || n != 1 {
		t.Fatalf("attention while watching = (%q, %d), want (watching, 1)", attn, n)
	}

	// CAS conflict when expected state does not match.
	if _, err := db.StartWatchingPullRequest(pr1.ID, PRWatchUnwatched, PRSnapshotPatch{}, PRWatchWatching, "2026-11-21T04:00:01Z", "2026-11-21T04:00:31Z"); err == nil {
		t.Fatalf("expected CAS conflict starting watch from wrong expectedState")
	}

	// Due query respects next_poll_at.
	if due := db.ListDueWatchedPullRequests("2026-11-21T04:00:10Z", 10); len(due) != 0 {
		t.Fatalf("due before next_poll_at = %d, want 0", len(due))
	}
	if due := db.ListDueWatchedPullRequests("2026-11-21T04:00:30Z", 10); len(due) != 1 || due[0].ID != pr1.ID {
		t.Fatalf("due at next_poll_at = %+v, want [%s]", due, pr1.ID)
	}

	// 3. Atomic poll commit + idempotent wake dedupe.
	wakeIn := &PRWake{
		ThreadID:     th.ID,
		DedupeKey:    "sha:aaa111|ci:success|m:true|c:10|r:2|s:open:false",
		TriggersJSON: `["checks_finished"]`,
		Summary:      "CI checks succeeded",
	}
	polled, w1, created, committed, err := db.CommitPullPollSuccess(
		pr1.ID,
		PRSnapshotPatch{
			WebURL: pr1.WebURL, Title: "P11 updated", PRState: "open",
			Mergeable: boolPtr(true), HeadSHA: "aaa111", CIState: "success",
			LastCommentID: 10, LastReviewID: 2, CommentCount: 3,
		},
		PRWatchWatching,
		"2026-11-21T04:00:30Z", "2026-11-21T04:01:00Z",
		wakeIn,
	)
	if err != nil || !committed || !created || w1 == nil {
		t.Fatalf("CommitPullPollSuccess 1: pr=%+v w=%+v created=%v committed=%v err=%v", polled, w1, created, committed, err)
	}
	if polled.CIState != "success" || polled.LastWakeAt == nil {
		t.Fatalf("polled cursor not updated: %+v", polled)
	}

	// Re-committing same dedupe_key must NOT create a duplicate wake.
	_, wDup, createdDup, committedDup, err := db.CommitPullPollSuccess(
		pr1.ID,
		PRSnapshotPatch{
			WebURL: pr1.WebURL, Title: "P11 updated", PRState: "open",
			Mergeable: boolPtr(true), HeadSHA: "aaa111", CIState: "success",
			LastCommentID: 10, LastReviewID: 2, CommentCount: 3,
		},
		PRWatchWatching,
		"2026-11-21T04:01:00Z", "2026-11-21T04:01:30Z",
		wakeIn,
	)
	if err != nil || !committedDup || createdDup || wDup != nil {
		t.Fatalf("duplicate dedupe_key should not create second wake: w=%+v created=%v committed=%v err=%v", wDup, createdDup, committedDup, err)
	}

	// Pending wake visible for recovery until dispatched.
	if pending := db.ListPendingPRWakes(); len(pending) != 1 || pending[0].ID != w1.ID {
		t.Fatalf("ListPendingPRWakes = %+v, want [%s]", pending, w1.ID)
	}
	if err := db.MarkPRWakeDispatched(w1.ID, "u_1_abc", "2026-11-21T04:00:31Z"); err != nil {
		t.Fatalf("MarkPRWakeDispatched: %v", err)
	}
	if pending := db.ListPendingPRWakes(); len(pending) != 0 {
		t.Fatalf("ListPendingPRWakes after dispatch = %d, want 0", len(pending))
	}

	// 4. Error escalation threshold -> returns thread attention to inbox.
	for i := 1; i <= 5; i++ {
		prErr, ok, newlyEsc, err := db.RecordPullPollError(pr1.ID, "forge timeout", "2026-11-21T04:02:00Z", "2026-11-21T04:03:00Z", 5)
		if err != nil || !ok {
			t.Fatalf("RecordPullPollError(%d): ok=%v err=%v", i, ok, err)
		}
		if i < 5 && (prErr.Escalated || newlyEsc) {
			t.Fatalf("escalated early at error %d", i)
		}
		if i == 5 && (!prErr.Escalated || !newlyEsc) {
			t.Fatalf("expected escalation at error 5: escalated=%v newly=%v", prErr.Escalated, newlyEsc)
		}
	}
	if attn, n := db.ThreadAttention(th.ID); attn != AttentionInbox || n != 1 {
		t.Fatalf("attention while escalated = (%q, %d), want (inbox, 1)", attn, n)
	}

	// 5. Stop watching -> unwatched; late CommitPullPollSuccess CAS-aborts.
	stopped, err := db.StopWatchingPullRequest(pr1.ID, "2026-11-21T04:04:00Z")
	if err != nil || stopped.WatchState != PRWatchUnwatched {
		t.Fatalf("StopWatchingPullRequest: pr=%+v err=%v", stopped, err)
	}
	_, _, _, lateCommit, err := db.CommitPullPollSuccess(pr1.ID, PRSnapshotPatch{PRState: "closed"}, PRWatchSettled, "2026-11-21T04:04:01Z", "", &PRWake{
		ThreadID: th.ID, DedupeKey: "late", TriggersJSON: `["pr_closed"]`, Summary: "late",
	})
	if err != nil || lateCommit {
		t.Fatalf("late poll after unwatch must not commit: lateCommit=%v err=%v", lateCommit, err)
	}

	// 6. Close and reopen: state survives and seq counters advance.
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen New: %v", err)
	}
	defer func() { _ = db2.Close() }()
	got, ok := db2.GetThreadPullRequest(pr1.ID)
	if !ok || got.WatchState != PRWatchUnwatched || got.CIState != "success" {
		t.Fatalf("reopened PR = %+v (ok=%v)", got, ok)
	}
	if wakes := db2.ListThreadPRWakes(th.ID); len(wakes) != 1 || wakes[0].State != PRWakeDispatched {
		t.Fatalf("reopened wakes = %+v", wakes)
	}

	// 7. PurgeThread removes thread_pull_requests while keeping pr_wakes audit trail.
	if err := db2.PurgeThread(th.ID); err != nil {
		t.Fatalf("PurgeThread: %v", err)
	}
	if prs := db2.ListThreadPullRequests(th.ID); len(prs) != 0 {
		t.Fatalf("thread_pull_requests after PurgeThread = %d, want 0", len(prs))
	}
	if wakes := db2.ListThreadPRWakes(th.ID); len(wakes) != 1 {
		t.Fatalf("pr_wakes audit trail should survive PurgeThread: got %d", len(wakes))
	}
}

func TestV7ToV8Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v7.sqlite")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := raw.Exec(schemaDDL); err != nil {
		t.Fatalf("schemaDDL: %v", err)
	}
	for _, m := range [][]string{v4Migration, v5Migration, v6Migration, v7Migration} {
		for _, stmt := range m {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("v7 setup: %v", err)
			}
		}
	}
	if _, err := raw.Exec(`PRAGMA user_version = 7`); err != nil {
		t.Fatalf("set user_version=7: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := New(path)
	if err != nil {
		t.Fatalf("New() on v7 db: %v", err)
	}
	defer func() { _ = db.Close() }()

	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", v, err, schemaVersion)
	}
	// Verify new tables are usable immediately.
	if _, _, err := db.CountWatchingPullRequests("t_1_abc"); err != nil {
		t.Fatalf("CountWatchingPullRequests after v7->v8 migration: %v", err)
	}
}
