package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// waitForEvent polls the durable event log until an event of kind appears.
// The session.ended event lands after the terminal state is written, so
// waitTerminal alone does not guarantee it is in the log yet.
func waitForEvent(t *testing.T, h *testServer, kind string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, e := range h.srv.store.ListEvents() {
			if e.Kind == kind {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("event %q never appeared in the log", kind)
}

// TestDecisionAndEventsSurviveRestart pins the Task 4.2 acceptance line at
// the server level: a decision recorded in run N is readable in run N+1 with
// the same verdict/args/outcome; a second decide on the terminal record is a
// 409 across a restart; the event log is complete and ordered across the
// restart, and its id sequence continues past the persisted max.
func TestDecisionAndEventsSurviveRestart(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := heldStub(t, "exec", `{"command":"git push origin main"}`, "done")
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// Run N: start a session, drive it to a held decision, approve, terminal.
	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "push it", "mode": "standard"})
	sid := str(ses, "id")
	pend := waitPendingDecision(t, h, tid)
	did := str(pend, "id")
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "approve"})
	if code != http.StatusOK || str(body, "status") != statusApproved {
		t.Fatalf("approve: status = %d, body = %v", code, body)
	}
	waitTerminal(t, h, sid)
	waitForEvent(t, h, "session.ended") // lands after the terminal state

	// Run N's event log: the lifecycle events are present and in order.
	events := h.srv.store.ListEvents()
	kinds := make([]string, len(events))
	for i, e := range events {
		kinds[i] = e.Kind
	}
	for _, want := range []string{"project.created", "thread.created", "session.started", "decision.recorded", "session.ended"} {
		if !containsAny(kinds, want) {
			t.Fatalf("event log missing %q; kinds = %v", want, kinds)
		}
	}
	// Ordered: the lifecycle events appear in the order they happened.
	order := []string{"project.created", "thread.created", "session.started", "decision.recorded", "session.ended"}
	last := -1
	for _, k := range order {
		idx := -1
		for i, c := range kinds {
			if c == k {
				idx = i
				break
			}
		}
		if idx < last {
			t.Fatalf("event log out of order: %q at %d after %d (kinds = %v)", k, idx, last, kinds)
		}
		last = idx
	}
	// Ids strictly increasing.
	for i := 1; i < len(events); i++ {
		if events[i].ID <= events[i-1].ID {
			t.Fatalf("event ids not strictly increasing at %d", i)
		}
	}
	maxID := events[len(events)-1].ID

	// Restart on the same data dir.
	dataDir := h.dataDir
	if err := h.srv.Close(); err != nil {
		t.Fatalf("close run N: %v", err)
	}
	h.ts.Close()
	h2 := newTestServerWithDir(t, dataDir)

	// The decision survives: readable with the same verdict/args/outcome.
	code, body = h2.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("GET held after restart: status = %d", code)
	}
	recs := heldRecords(t, body)
	if len(recs) != 1 || str(recs[0], "id") != did || str(recs[0], "status") != statusApproved {
		t.Fatalf("queue after restart = %v, want the approved record", recs)
	}
	if str(recs[0], "verdict") != decisionApprove {
		t.Errorf("verdict after restart = %v, want approve", recs[0]["verdict"])
	}
	if obj(recs[0], "args")["command"] != "git push origin main" {
		t.Errorf("args after restart = %v, want the original", obj(recs[0], "args"))
	}
	if outcome := obj(recs[0], "outcome"); outcome == nil || outcome["ran"] != true {
		t.Errorf("outcome after restart = %v, want ran=true", outcome)
	}

	// A second decide on the terminal record is a 409 across a restart.
	code, body = h2.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "reject", "reason": "too late"})
	if code != http.StatusConflict || str(body, "code") != "conflict" {
		t.Fatalf("double decide across restart: status = %d, body = %v, want 409", code, body)
	}

	// The event log continues: a new event's id is past the persisted max.
	repo2 := newCommittedRepo(t)
	h2.openProject(repo2, nil)
	events2 := h2.srv.store.ListEvents()
	if len(events2) <= len(events) {
		t.Fatalf("event log did not grow after restart (%d -> %d)", len(events), len(events2))
	}
	if events2[len(events2)-1].ID <= maxID {
		t.Fatalf("new event id %d did not continue past run N max %d", events2[len(events2)-1].ID, maxID)
	}
}

// --- Wave 1B: replayRing retention + eventBus idle sweep ----------------------

// TestReplayRingPushBound pins the Wave 1B retention fix: the ring keeps the
// exact last replayRingCap frames in order, and its backing slice never grows
// past replayRingCap — so evicted envelopes (and their Payload slices) are
// dropped immediately instead of pinned in a growing backing array.
func TestReplayRingPushBound(t *testing.T) {
	var r replayRing
	// Fewer than cap: everything lands in order, oldest first.
	for i := 0; i < replayRingCap/2; i++ {
		r.push(eventEnvelope{Seq: int64(i), Kind: "x", Payload: json.RawMessage(`{"n":1}`)})
	}
	if len(r.frames) != replayRingCap/2 {
		t.Fatalf("len = %d, want %d", len(r.frames), replayRingCap/2)
	}
	// Push well past the cap.
	total := replayRingCap * 3
	for i := 0; i < total; i++ {
		r.push(eventEnvelope{Seq: int64(i), Kind: "x", Payload: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))})
	}
	// The fill appends until full, so the backing array may carry one
	// append's amortization growth past the cap; what matters is that it
	// stays bounded (a re-slicing implementation would double unboundedly).
	if cap(r.frames) > replayRingCap*2 {
		t.Errorf("backing capacity = %d, want bounded near %d", cap(r.frames), replayRingCap)
	}
	if len(r.frames) != replayRingCap {
		t.Fatalf("len = %d, want %d", len(r.frames), replayRingCap)
	}
	// The retained frames are exactly the last replayRingCap, in order.
	for i, f := range r.frames {
		wantSeq := int64(total - replayRingCap + i)
		if f.Seq != wantSeq {
			t.Fatalf("frame %d: seq = %d, want %d", i, f.Seq, wantSeq)
		}
	}
	// Oldest-retained check via after(): a client at seq total-cap-1 gets
	// exactly the retained window back (seqs total-cap .. total-1).
	got := r.after(int64(total - replayRingCap - 1))
	if len(got) != replayRingCap || got[0].Seq != int64(total-replayRingCap) {
		t.Fatalf("after() replay = %d frames, first seq %d", len(got), got[0].Seq)
	}
	if !r.rolledPast(int64(total - replayRingCap - 2)) {
		t.Error("rolledPast must report true once the requested frame is evicted")
	}
}

// TestEventBusSweepIdle pins the Wave 1B idle sweep: publish/connect feed
// lastActivity, sweepIdle reaps rings of threads that are unsubscribed, not
// active, and quiet past maxIdle — and spares threads with subscribers,
// active sessions, or recent activity. It also pins that dropThread clears
// the lastActivity entry.
func TestEventBusSweepIdle(t *testing.T) {
	b := newEventBus()
	t0 := time.Now()
	mk := func(kind string) eventEnvelope { return eventEnvelope{Kind: kind, Payload: json.RawMessage(`{}`)} }

	// idle1/idle2: published, then fully unsubscribed — long since quiet.
	for _, tid := range []string{"idle1", "idle2"} {
		b.publish(tid, mk("thread.created"))
	}
	b.dropThread("idle1") // dropped entirely: no ring, no lastActivity
	// Re-publish idle1 so it has a ring to sweep (dropThread already ran).
	b.publish("idle1", mk("thread.created"))

	// subbed: published and has a live subscriber.
	b.publish("subbed", mk("thread.created"))
	_, _, _, subID, _ := b.connect("subbed", 0)

	// active: published, unsubscribed, but flagged active by the caller.
	b.publish("active", mk("thread.created"))

	// fresh: published just now, then its lastActivity is pinned forward so
	// it is unambiguously inside the TTL window (publish stamps the wall
	// clock; the sweep below compares against a synthetic now).
	b.publish("fresh", mk("thread.created"))
	now := t0.Add(time.Hour)
	b.mu.Lock()
	b.lastActivity["fresh"] = now
	b.mu.Unlock()

	reaped := b.sweepIdle(now, 30*time.Minute, func(tid string) bool { return tid == "active" })
	if reaped != 2 {
		t.Fatalf("reaped = %d, want 2 (idle1, idle2)", reaped)
	}
	for _, tid := range []string{"idle1", "idle2"} {
		if _, ok := b.rings[tid]; ok {
			t.Errorf("%s: ring survived the sweep", tid)
		}
		if _, ok := b.seqs[tid]; ok {
			t.Errorf("%s: seq survived the sweep", tid)
		}
		if _, ok := b.lastActivity[tid]; ok {
			t.Errorf("%s: lastActivity survived the sweep", tid)
		}
	}
	for _, tid := range []string{"subbed", "active", "fresh"} {
		if _, ok := b.rings[tid]; !ok {
			t.Errorf("%s: ring was reaped but must survive", tid)
		}
	}

	// maxIdle=0 with nil isActive: every unsubscribed, quiet-since-publish
	// thread is reaped — active and fresh (fresh was pinned to the first
	// sweep's now, so it is an hour quiet by the second sweep's now) — while
	// subbed survives on its subscriber.
	if n := b.sweepIdle(now.Add(time.Hour), 0, nil); n != 2 {
		t.Errorf("sweepIdle(maxIdle=0, nil) reaped %d, want 2 (active, fresh)", n)
	}
	if _, ok := b.rings["subbed"]; !ok {
		t.Error("subbed ring reaped despite an active subscriber")
	}

	// dropThread leaves nothing behind, including lastActivity.
	b.dropThread("fresh")
	if _, ok := b.lastActivity["fresh"]; ok {
		t.Error("dropThread left a lastActivity entry")
	}
	if _, ok := b.rings["fresh"]; ok {
		t.Error("dropThread left a ring")
	}
	b.unsubscribe("subbed", subID)
	if _, ok := b.subs["subbed"]; ok {
		t.Error("unsubscribe left an empty subscriber map")
	}
}
