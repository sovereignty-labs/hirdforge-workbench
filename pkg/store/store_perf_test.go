package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- PRAGMA and Index Tests ---

func TestPRAGMAsApplied(t *testing.T) {
	db := newTestDB(t)

	tests := []struct {
		pragma string
		check  func(int) bool
	}{
		{"synchronous", func(v int) bool { return v == 1 }}, // NORMAL = 1
		{"cache_size", func(v int) bool { return v == -64000 }},
		{"temp_store", func(v int) bool { return v == 2 }}, // MEMORY = 2
		{"journal_size_limit", func(v int) bool { return v == 67109120 }},
	}

	for _, tc := range tests {
		var val int
		err := db.db.QueryRow("PRAGMA " + tc.pragma).Scan(&val)
		if err != nil {
			t.Errorf("PRAGMA %s: %v", tc.pragma, err)
			continue
		}
		if !tc.check(val) {
			t.Errorf("PRAGMA %s = %d, unexpected value", tc.pragma, val)
		}
	}
}

func TestAccessIndexesExist(t *testing.T) {
	db := newTestDB(t)

	expected := []string{
		"idx_events_session",
		"idx_events_thread",
		"idx_threads_project_worktree",
		"idx_approval_records_thread_status",
		"idx_thread_prs_thread_watch",
	}

	rows, err := db.db.Query(`SELECT name FROM sqlite_master WHERE type='index' AND name IN (`+strings.TrimSuffix(strings.Repeat("?,", len(expected)), ",")+`)`, func() []any {
		args := make([]any, len(expected))
		for i, name := range expected {
			args[i] = name
		}
		return args
	}()...)
	if err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	defer rows.Close()

	found := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index: %v", err)
		}
		found[name] = true
	}
	for _, idx := range expected {
		if !found[idx] {
			t.Errorf("access index %s not found", idx)
		}
	}
}

// --- Batch vs Scalar Parity Tests ---

func TestListEventsBySessions_Parity(t *testing.T) {
	db := newTestDB(t)

	// Create test sessions with events
	sessionIDs := []string{"sess_1", "sess_2", "sess_3", "sess_4", "sess_5"}
	for _, sid := range sessionIDs {
		for i := 0; i < 5; i++ {
			_, err := db.AppendEvent(Event{
				SessionID: &sid,
				TS:        time.Now().UTC().Format(time.RFC3339),
				Kind:      fmt.Sprintf("event.type.%d", i%3),
			})
			if err != nil {
				t.Fatalf("append event: %v", err)
			}
		}
	}

	// Test with no kinds filter
	batchResult := db.ListEventsBySessions(sessionIDs, nil)
	for _, sid := range sessionIDs {
		scalarResult := db.ListEventsBySession(sid)
		if len(batchResult[sid]) != len(scalarResult) {
			t.Errorf("session %s: batch len=%d, scalar len=%d", sid, len(batchResult[sid]), len(scalarResult))
			continue
		}
		for i := range scalarResult {
			if batchResult[sid][i].ID != scalarResult[i].ID {
				t.Errorf("session %s event %d: batch ID=%d, scalar ID=%d", sid, i, batchResult[sid][i].ID, scalarResult[i].ID)
			}
		}
	}

	// Test with kind filter
	kinds := []string{"event.type.0", "event.type.1"}
	batchFiltered := db.ListEventsBySessions(sessionIDs, kinds)
	for _, sid := range sessionIDs {
		var scalarFiltered []Event
		for _, e := range db.ListEventsBySession(sid) {
			for _, k := range kinds {
				if e.Kind == k {
					scalarFiltered = append(scalarFiltered, e)
					break
				}
			}
		}
		if len(batchFiltered[sid]) != len(scalarFiltered) {
			t.Errorf("filtered session %s: batch len=%d, scalar len=%d", sid, len(batchFiltered[sid]), len(scalarFiltered))
		}
	}

	// Test empty input
	emptyResult := db.ListEventsBySessions([]string{}, nil)
	if len(emptyResult) != 0 {
		t.Errorf("empty sessionIDs should return empty map, got %d entries", len(emptyResult))
	}
}

func TestListEventsBySessions_LargeChunked(t *testing.T) {
	db := newTestDB(t)

	// Create >400 sessions to test chunking
	sessionIDs := make([]string, 450)
	for i := 0; i < 450; i++ {
		sid := fmt.Sprintf("sess_%04d", i)
		sessionIDs[i] = sid
		_, err := db.AppendEvent(Event{
			SessionID: &sid,
			TS:        time.Now().UTC().Format(time.RFC3339),
			Kind:      "event.log",
		})
		if err != nil {
			t.Fatalf("append event: %v", err)
		}
	}

	result := db.ListEventsBySessions(sessionIDs, nil)
	if len(result) != 450 {
		t.Errorf("expected 450 sessions in result, got %d", len(result))
	}
	for _, sid := range sessionIDs {
		if len(result[sid]) != 1 {
			t.Errorf("session %s: expected 1 event, got %d", sid, len(result[sid]))
		}
	}
}

func TestThreadAttentionBatch_Parity(t *testing.T) {
	db := newTestDB(t)

	// Create project, threads, and PRs
	proj, err := db.CreateProject(Project{Path: "/test", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	threadIDs := make([]string, 10)
	for i := 0; i < 10; i++ {
		th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: fmt.Sprintf("Thread %d", i)})
		if err != nil {
			t.Fatalf("create thread: %v", err)
		}
		threadIDs[i] = th.ID
	}

	// Add watching PR to some threads
	for i := 0; i < 5; i++ {
		_, _, err := db.UpsertThreadPullRequest(ThreadPullRequest{
			ThreadID:   threadIDs[i],
			RepoURL:    "https://github.com/test/repo",
			Number:     i + 1,
			WebURL:     fmt.Sprintf("https://github.com/test/repo/pull/%d", i+1),
			WatchState: PRWatchWatching,
		})
		if err != nil {
			t.Fatalf("upsert PR: %v", err)
		}
	}

	// Thread 5 gets an escalated PR (should be inbox)
	_, _, err = db.UpsertThreadPullRequest(ThreadPullRequest{
		ThreadID:   threadIDs[5],
		RepoURL:    "https://github.com/test/repo",
		Number:     100,
		WebURL:     "https://github.com/test/repo/pull/100",
		WatchState: PRWatchWatching,
	})
	if err != nil {
		t.Fatalf("upsert PR: %v", err)
	}
	// Escalate it
	_, err = db.db.Exec(`UPDATE thread_pull_requests SET escalated=1 WHERE thread_id=?`, threadIDs[5])
	if err != nil {
		t.Fatalf("escalate: %v", err)
	}

	// Compare batch vs scalar
	batchResult := db.ThreadAttentionBatch(threadIDs)
	for _, tid := range threadIDs {
		scalarState, scalarCount := db.ThreadAttention(tid)
		batch := batchResult[tid]
		if batch.AttentionState != scalarState || batch.WatchedPRCount != scalarCount {
			t.Errorf("thread %s: batch=(%s,%d), scalar=(%s,%d)", tid, batch.AttentionState, batch.WatchedPRCount, scalarState, scalarCount)
		}
	}

	// Empty input
	empty := db.ThreadAttentionBatch([]string{})
	if len(empty) != 0 {
		t.Errorf("empty input should return empty map")
	}
}

func TestCountPendingUserQuestionsBatch_Parity(t *testing.T) {
	db := newTestDB(t)

	proj, err := db.CreateProject(Project{Path: "/test", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	threadIDs := make([]string, 8)
	for i := 0; i < 8; i++ {
		th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: fmt.Sprintf("Thread %d", i)})
		if err != nil {
			t.Fatalf("create thread: %v", err)
		}
		threadIDs[i] = th.ID
	}

	// Create pending questions on some threads
	for i := 0; i < 5; i++ {
		for j := 0; j <= i; j++ {
			_, err := db.CreateUserQuestion(UserQuestion{
				ThreadID:      threadIDs[i],
				SessionID:     "sess",
				QuestionsJSON: `[{"id":"q1","question":"test?"}]`,
				ExpiresAt:     time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
			if err != nil {
				t.Fatalf("create question: %v", err)
			}
		}
	}

	batchResult := db.CountPendingUserQuestionsBatch(threadIDs)
	for _, tid := range threadIDs {
		scalarCount := db.CountPendingUserQuestions(tid)
		if batchResult[tid] != scalarCount {
			t.Errorf("thread %s: batch=%d, scalar=%d", tid, batchResult[tid], scalarCount)
		}
	}

	empty := db.CountPendingUserQuestionsBatch([]string{})
	if len(empty) != 0 {
		t.Errorf("empty input should return empty map")
	}
}

func TestCountLiveThreadsByWorktreeBatch_Parity(t *testing.T) {
	db := newTestDB(t)

	proj, err := db.CreateProject(Project{Path: "/test", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	paths := []string{"/wt/1", "/wt/2", "/wt/3", "/wt/4"}
	// Create threads: 2 on /wt/1, 1 on /wt/2, 0 on /wt/3, 3 on /wt/4
	for i := 0; i < 6; i++ {
		wp := paths[i%3]
		if i >= 3 {
			wp = paths[3]
		}
		_, err := db.CreateThread(Thread{
			ProjectID:    proj.ID,
			Title:        fmt.Sprintf("Thread %d", i),
			WorktreePath: wp,
		})
		if err != nil {
			t.Fatalf("create thread: %v", err)
		}
	}

	batchResult := db.CountLiveThreadsByWorktreeBatch(proj.ID, paths)
	for _, p := range paths {
		scalarCount := db.CountLiveThreadsByWorktree(proj.ID, p)
		if batchResult[p] != scalarCount {
			t.Errorf("path %s: batch=%d, scalar=%d", p, batchResult[p], scalarCount)
		}
	}

	// Test deduplication with empty paths
	dedupResult := db.CountLiveThreadsByWorktreeBatch(proj.ID, []string{"/wt/1", "", "/wt/1", "/wt/2"})
	if dedupResult["/wt/1"] != batchResult["/wt/1"] {
		t.Errorf("dedup mismatch: got %d, want %d", dedupResult["/wt/1"], batchResult["/wt/1"])
	}

	empty := db.CountLiveThreadsByWorktreeBatch(proj.ID, []string{})
	if len(empty) != 0 {
		t.Errorf("empty input should return empty map")
	}
}

func TestListThreadCompanionsBatch_Parity(t *testing.T) {
	db := newTestDB(t)

	proj, err := db.CreateProject(Project{Path: "/test", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	threadIDs := make([]string, 5)
	for i := 0; i < 5; i++ {
		th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: fmt.Sprintf("Thread %d", i)})
		if err != nil {
			t.Fatalf("create thread: %v", err)
		}
		threadIDs[i] = th.ID
	}

	// Add companions to some threads
	for i := 0; i < 3; i++ {
		_, err := db.UpsertThreadCompanion(ThreadCompanion{
			ThreadID:           threadIDs[i],
			CompanionProjectID: fmt.Sprintf("cp_%d", i),
			Name:               fmt.Sprintf("companion-%d", i),
			Access:             "rw",
			Branch:             "wb/cp/test",
			BaseBranch:         "main",
			WorktreePath:       fmt.Sprintf("/wt/companion/%d", i),
		})
		if err != nil {
			t.Fatalf("upsert companion: %v", err)
		}
	}

	batchResult := db.ListThreadCompanionsBatch(threadIDs)
	for _, tid := range threadIDs {
		scalarResult := db.ListThreadCompanions(tid)
		if len(batchResult[tid]) != len(scalarResult) {
			t.Errorf("thread %s: batch len=%d, scalar len=%d", tid, len(batchResult[tid]), len(scalarResult))
			continue
		}
		for i := range scalarResult {
			if batchResult[tid][i].CompanionProjectID != scalarResult[i].CompanionProjectID {
				t.Errorf("thread %s companion %d: batch=%s, scalar=%s", tid, i, batchResult[tid][i].CompanionProjectID, scalarResult[i].CompanionProjectID)
			}
		}
	}

	empty := db.ListThreadCompanionsBatch([]string{})
	if len(empty) != 0 {
		t.Errorf("empty input should return empty map")
	}
}

// --- Benchmarks ---

func BenchmarkListEventsBySessions_Loop(b *testing.B) {
	dir := b.TempDir()
	db, err := New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer db.Close()

	// Create 100 sessions with 20 events each
	sessionIDs := make([]string, 100)
	for i := 0; i < 100; i++ {
		sid := fmt.Sprintf("sess_%04d", i)
		sessionIDs[i] = sid
		for j := 0; j < 20; j++ {
			_, err := db.AppendEvent(Event{
				SessionID: &sid,
				TS:        time.Now().UTC().Format(time.RFC3339),
				Kind:      "benchmark.event",
			})
			if err != nil {
				b.Fatalf("append event: %v", err)
			}
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, sid := range sessionIDs {
			_ = db.ListEventsBySession(sid)
		}
	}
}

func BenchmarkListEventsBySessions_Batch(b *testing.B) {
	dir := b.TempDir()
	db, err := New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer db.Close()

	sessionIDs := make([]string, 100)
	for i := 0; i < 100; i++ {
		sid := fmt.Sprintf("sess_%04d", i)
		sessionIDs[i] = sid
		for j := 0; j < 20; j++ {
			_, err := db.AppendEvent(Event{
				SessionID: &sid,
				TS:        time.Now().UTC().Format(time.RFC3339),
				Kind:      "benchmark.event",
			})
			if err != nil {
				b.Fatalf("append event: %v", err)
			}
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = db.ListEventsBySessions(sessionIDs, nil)
	}
}

func BenchmarkThreadAttention_Loop(b *testing.B) {
	dir := b.TempDir()
	db, err := New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, err := db.CreateProject(Project{Path: "/test", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		b.Fatalf("create project: %v", err)
	}

	threadIDs := make([]string, 100)
	for i := 0; i < 100; i++ {
		th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: fmt.Sprintf("Thread %d", i)})
		if err != nil {
			b.Fatalf("create thread: %v", err)
		}
		threadIDs[i] = th.ID
		// Add a watching PR to half
		if i%2 == 0 {
			_, _, err := db.UpsertThreadPullRequest(ThreadPullRequest{
				ThreadID:   th.ID,
				RepoURL:    "https://github.com/test/repo",
				Number:     i + 1,
				WebURL:     fmt.Sprintf("https://github.com/test/repo/pull/%d", i+1),
				WatchState: PRWatchWatching,
			})
			if err != nil {
				b.Fatalf("upsert PR: %v", err)
			}
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, tid := range threadIDs {
			_, _ = db.ThreadAttention(tid)
		}
	}
}

func BenchmarkThreadAnnotate_Batch(b *testing.B) {
	dir := b.TempDir()
	db, err := New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, err := db.CreateProject(Project{Path: "/test", IsGitRepo: true, DefaultModel: "qwen"})
	if err != nil {
		b.Fatalf("create project: %v", err)
	}

	threadIDs := make([]string, 100)
	for i := 0; i < 100; i++ {
		th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: fmt.Sprintf("Thread %d", i)})
		if err != nil {
			b.Fatalf("create thread: %v", err)
		}
		threadIDs[i] = th.ID
		if i%2 == 0 {
			_, _, err := db.UpsertThreadPullRequest(ThreadPullRequest{
				ThreadID:   th.ID,
				RepoURL:    "https://github.com/test/repo",
				Number:     i + 1,
				WebURL:     fmt.Sprintf("https://github.com/test/repo/pull/%d", i+1),
				WatchState: PRWatchWatching,
			})
			if err != nil {
				b.Fatalf("upsert PR: %v", err)
			}
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = db.ThreadAttentionBatch(threadIDs)
	}
}

func TestListThreadCompanionsBatchMultiChunkNoDeadlock(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	// >400 IDs forces at least two SQLite query chunks on the single-connection DB.
	ids := make([]string, 450)
	for i := range ids {
		ids[i] = fmt.Sprintf("t_%d", i)
	}
	// Include duplicates to verify deduplication across chunks.
	ids = append(ids, "t_0", "t_449")
	got := db.ListThreadCompanionsBatch(ids)
	if len(got) != 0 {
		t.Fatalf("expected empty companions map, got %d entries", len(got))
	}
}

func TestListEventsBySessionsDeduplicates(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	sid := "s_dedup"
	if _, err := db.AppendEvent(Event{SessionID: &sid, Kind: "tool_start", Payload: []byte(`{"tool":"read"}`)}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	// Pass duplicate session IDs spanning >400 chunk boundary.
	ids := make([]string, 0, 405)
	ids = append(ids, sid)
	for i := 0; i < 402; i++ {
		ids = append(ids, fmt.Sprintf("s_other_%d", i))
	}
	ids = append(ids, sid)
	got := db.ListEventsBySessions(ids, nil)
	if len(got[sid]) != 1 {
		t.Fatalf("expected 1 deduplicated event for %s, got %d", sid, len(got[sid]))
	}
}
