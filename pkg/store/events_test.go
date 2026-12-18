package store

import (
	"path/filepath"
	"testing"
)

// TestEventAppendOrderAndContinuation pins the Task 4.2 acceptance line: the
// event log is ordered, and the id sequence continues past the persisted max
// across a restart (the sequence never restarts from 1 — the v1 Task 2.2
// pattern).
func TestEventAppendOrderAndContinuation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := db.AppendEvent(Event{Kind: "project.created"}); err != nil {
			t.Fatalf("append run N: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	for i := 0; i < 2; i++ {
		if _, err := db2.AppendEvent(Event{Kind: "thread.created"}); err != nil {
			t.Fatalf("append run N+1: %v", err)
		}
	}

	events := db2.ListEvents()
	if len(events) != 5 {
		t.Fatalf("events = %d, want 5 (3 from run N, 2 from run N+1)", len(events))
	}
	for i := 1; i < len(events); i++ {
		if events[i].ID <= events[i-1].ID {
			t.Fatalf("event ids not strictly increasing at %d: %d <= %d", i, events[i].ID, events[i-1].ID)
		}
	}
	// The continuation: run N+1's first id is past run N's max.
	if events[3].ID <= events[2].ID {
		t.Fatalf("run N+1 id %d did not continue past run N max %d", events[3].ID, events[2].ID)
	}
	if events[0].Kind != "project.created" || events[3].Kind != "thread.created" {
		t.Errorf("order = %v…%v, want project.created then thread.created", events[0].Kind, events[3].Kind)
	}
}

// TestEventRoundTrip: the scope columns and payload round-trip; a
// project-level event (no thread/session) stores NULLs.
func TestEventRoundTrip(t *testing.T) {
	db := newTestDB(t)
	proj, th, ses := "p_1", "t_1", "s_1"
	e, err := db.AppendEvent(Event{
		ProjectID: &proj, ThreadID: &th, SessionID: &ses,
		Kind: "session.started", Payload: []byte(`{"model":"qwen"}`),
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if e.ID == 0 {
		t.Fatal("appended event must carry its id")
	}
	if e.TS == "" {
		t.Error("an empty ts must be stamped")
	}
	if _, err := db.AppendEvent(Event{ProjectID: &proj, Kind: "project.created"}); err != nil {
		t.Fatalf("append project-level: %v", err)
	}

	got := db.ListEvents()
	if len(got) != 2 {
		t.Fatalf("events = %d, want 2", len(got))
	}
	if got[0].ProjectID == nil || *got[0].ProjectID != proj {
		t.Errorf("project_id = %v, want %s", got[0].ProjectID, proj)
	}
	if got[0].ThreadID == nil || *got[0].ThreadID != th {
		t.Errorf("thread_id = %v, want %s", got[0].ThreadID, th)
	}
	if got[0].SessionID == nil || *got[0].SessionID != ses {
		t.Errorf("session_id = %v, want %s", got[0].SessionID, ses)
	}
	if got[0].Kind != "session.started" {
		t.Errorf("kind = %q, want session.started", got[0].Kind)
	}
	if string(got[0].Payload) != `{"model":"qwen"}` {
		t.Errorf("payload = %s, want the original", got[0].Payload)
	}
	// The project-level event: thread/session NULL, no payload.
	if got[1].ThreadID != nil || got[1].SessionID != nil {
		t.Errorf("project-level event scope = %v/%v, want NULLs", got[1].ThreadID, got[1].SessionID)
	}
	if got[1].Payload != nil {
		t.Errorf("project-level event payload = %s, want NULL", got[1].Payload)
	}
}
