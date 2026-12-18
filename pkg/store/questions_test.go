package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestUserQuestionsCRUDAndCAS(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	reqID := "req-abc"
	exp := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)

	q1, err := db.CreateUserQuestion(UserQuestion{
		ThreadID:        "t_1_aaaa1111",
		SessionID:       "s_1_aaaa1111",
		ClientRequestID: &reqID,
		QuestionsJSON:   `[{"id":"q1","question":"Pick one"}]`,
		ExpiresAt:       exp,
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion: %v", err)
	}
	if q1.Status != QuestionStatusPending {
		t.Fatalf("status = %q, want pending", q1.Status)
	}

	// Duplicate client_request_id on same thread returns Conflict.
	_, err = db.CreateUserQuestion(UserQuestion{
		ThreadID:        "t_1_aaaa1111",
		SessionID:       "s_1_aaaa1111",
		ClientRequestID: &reqID,
		QuestionsJSON:   `[{"id":"q1","question":"Pick one"}]`,
		ExpiresAt:       exp,
	})
	var cerr Conflict
	if !errors.As(err, &cerr) {
		t.Fatalf("duplicate client_request_id err = %v, want Conflict", err)
	}

	got, ok := db.GetUserQuestionByClientID("t_1_aaaa1111", reqID)
	if !ok || got.ID != q1.ID {
		t.Fatalf("GetUserQuestionByClientID = (%v, %v), want %s", got.ID, ok, q1.ID)
	}

	if n := db.CountPendingUserQuestions("t_1_aaaa1111"); n != 1 {
		t.Fatalf("CountPendingUserQuestions = %d, want 1", n)
	}

	// Second question (no client_request_id) is allowed alongside first.
	q2, err := db.CreateUserQuestion(UserQuestion{
		ThreadID:      "t_1_aaaa1111",
		SessionID:     "s_1_aaaa1111",
		QuestionsJSON: `[{"id":"q2","question":"Pick two"}]`,
		ExpiresAt:     exp,
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion q2: %v", err)
	}
	if n := db.CountPendingUserQuestions("t_1_aaaa1111"); n != 2 {
		t.Fatalf("CountPendingUserQuestions = %d, want 2", n)
	}

	// Answer q1 via CAS.
	answered, err := db.AnswerUserQuestion(q1.ID, `{"q1":"A"}`, "operator", "")
	if err != nil {
		t.Fatalf("AnswerUserQuestion: %v", err)
	}
	if answered.Status != QuestionStatusAnswered || answered.AnswersJSON == nil || *answered.AnswersJSON != `{"q1":"A"}` {
		t.Fatalf("unexpected answered row: %+v", answered)
	}
	if answered.AnsweredBy == nil || *answered.AnsweredBy != "operator" {
		t.Fatalf("answered_by = %v, want operator", answered.AnsweredBy)
	}

	// Second answer races cleanly with Conflict.
	_, err = db.AnswerUserQuestion(q1.ID, `{"q1":"B"}`, "operator", "")
	if !errors.As(err, &cerr) {
		t.Fatalf("second answer err = %v, want Conflict", err)
	}

	// ListUserQuestions puts pending (q2) before resolved (q1).
	list := db.ListUserQuestions("t_1_aaaa1111", 50)
	if len(list) != 2 || list[0].ID != q2.ID || list[1].ID != q1.ID {
		t.Fatalf("ListUserQuestions order = %+v, want [q2, q1]", list)
	}

	// Cancel q2 via CAS.
	cancelled, err := db.ResolveUserQuestionTerminal(q2.ID, QuestionStatusCancelled, "operator skipped", "")
	if err != nil {
		t.Fatalf("ResolveUserQuestionTerminal: %v", err)
	}
	if cancelled.Status != QuestionStatusCancelled || cancelled.CancelReason == nil || *cancelled.CancelReason != "operator skipped" {
		t.Fatalf("unexpected cancelled row: %+v", cancelled)
	}
	if n := db.CountPendingUserQuestions("t_1_aaaa1111"); n != 0 {
		t.Fatalf("CountPendingUserQuestions = %d, want 0", n)
	}
}

func TestThreadSendsAndPurgeThread(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	proj, err := db.CreateProject(Project{Path: "/tmp/p", DefaultModel: "m"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	tA, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "A", Branch: "main", BaseBranch: "main", WorktreePath: "/tmp/p", AccessMode: "standard", HarnessID: "native"})
	if err != nil {
		t.Fatalf("CreateThread A: %v", err)
	}
	tB, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "B", Branch: "main", BaseBranch: "main", WorktreePath: "/tmp/p", AccessMode: "standard", HarnessID: "native"})
	if err != nil {
		t.Fatalf("CreateThread B: %v", err)
	}

	cid := "send-1"
	turnID := "u_1_deadbeef"
	s1, err := db.CreateThreadSend(ThreadSendRecord{
		SenderThreadID:  tA.ID,
		TargetThreadID:  tB.ID,
		ClientRequestID: &cid,
		Mode:            "auto",
		Delivery:        "started",
		TurnID:          &turnID,
		MessageExcerpt:  "hello B",
	})
	if err != nil {
		t.Fatalf("CreateThreadSend: %v", err)
	}

	// Duplicate client_request_id returns Conflict.
	_, err = db.CreateThreadSend(ThreadSendRecord{
		SenderThreadID:  tA.ID,
		TargetThreadID:  tB.ID,
		ClientRequestID: &cid,
		Mode:            "auto",
		Delivery:        "started",
	})
	var cerr Conflict
	if !errors.As(err, &cerr) {
		t.Fatalf("duplicate send err = %v, want Conflict", err)
	}

	got, ok := db.GetThreadSendByClientID(tA.ID, tB.ID, cid)
	if !ok || got.ID != s1.ID {
		t.Fatalf("GetThreadSendByClientID = (%v, %v), want %s", got.ID, ok, s1.ID)
	}

	// Create a question on tB as well.
	_, err = db.CreateUserQuestion(UserQuestion{
		ThreadID:      tB.ID,
		QuestionsJSON: `[{"id":"q1","question":"ok?"}]`,
		ExpiresAt:     time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion: %v", err)
	}

	if sends := db.ListThreadSends(tB.ID, 50); len(sends) != 1 {
		t.Fatalf("ListThreadSends = %d, want 1", len(sends))
	}

	// PurgeThread(tB) removes both user_questions and thread_sends for tB.
	if err := db.PurgeThread(tB.ID); err != nil {
		t.Fatalf("PurgeThread: %v", err)
	}
	if qs := db.ListUserQuestions(tB.ID, 50); len(qs) != 0 {
		t.Fatalf("user_questions after purge = %d, want 0", len(qs))
	}
	if sends := db.ListThreadSends(tB.ID, 50); len(sends) != 0 {
		t.Fatalf("thread_sends after purge = %d, want 0", len(sends))
	}
}

func TestV11ToV12Migration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "v11.sqlite")

	// Seed a DB, insert a project+thread so we verify zero data loss,
	// then drop v12 tables and downgrade user_version to 11.
	db, err := New(dbPath)
	if err != nil {
		t.Fatalf("seed New: %v", err)
	}
	proj, err := db.CreateProject(Project{Path: "/tmp/p11", DefaultModel: "m"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	th, err := db.CreateThread(Thread{ProjectID: proj.ID, Title: "Pre-v12", Branch: "main", BaseBranch: "main", WorktreePath: "/tmp/p11", AccessMode: "standard", HarnessID: "native"})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, q := range []string{
		`DROP TABLE IF EXISTS user_questions`,
		`DROP TABLE IF EXISTS thread_sends`,
		`PRAGMA user_version = 11`,
	} {
		if _, err := raw.Exec(q); err != nil {
			_ = raw.Close()
			t.Fatalf("downgrade exec %q: %v", q, err)
		}
	}
	_ = raw.Close()

	// Reopening via store.New must run v11 -> v12 cleanly with zero data loss.
	migrated, err := New(dbPath)
	if err != nil {
		t.Fatalf("migrate v11->v12: %v", err)
	}
	defer migrated.Close()

	var ver int
	if err := migrated.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if ver != schemaVersion {
		t.Fatalf("user_version = %d, want %d", ver, schemaVersion)
	}

	gotTh, ok := migrated.GetThread(th.ID)
	if !ok || gotTh.Title != "Pre-v12" {
		t.Fatalf("existing thread lost during migration: ok=%v th=%+v", ok, gotTh)
	}

	q, err := migrated.CreateUserQuestion(UserQuestion{
		ThreadID:      th.ID,
		QuestionsJSON: `[{"id":"q1","question":"Migrated?"}]`,
		ExpiresAt:     time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion post-migration: %v", err)
	}
	if _, ok := migrated.GetUserQuestion(q.ID); !ok {
		t.Fatal("question not found after v11->v12 migration")
	}
}
