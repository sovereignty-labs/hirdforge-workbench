package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Task 6.3 — O16 reconnect replay tests (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).

// publishTestFrame publishes one thread-scoped test frame to the bus (the
// ring is bus-level; the mechanism under test needs no session).
func publishTestFrame(t *testing.T, s *Server, threadID string, n int) {
	t.Helper()
	env, err := mustEnvelope(threadID, nil, "test_frame", map[string]any{"n": n})
	if err != nil {
		t.Fatalf("mustEnvelope: %v", err)
	}
	s.events.publish(threadID, env)
}

func readNFrames(t *testing.T, conn *websocket.Conn, n int, timeout time.Duration) []wsFrame {
	t.Helper()
	out := make([]wsFrame, 0, n)
	deadline := time.Now().Add(timeout)
	for len(out) < n {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out after %d/%d frames", len(out), n)
		}
		out = append(out, readWSFrame(t, conn, remaining))
	}
	return out
}

// TestReplayContinuityAfterSocketDrop is the spec's kill-the-socket-mid-
// stream test: frames missed while the socket is down are replayed on a
// redial with last_seq — no duplication, no loss, gapless seq, and the
// live stream resumes after the replay.
func TestReplayContinuityAfterSocketDrop(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// First connect: snapshot (seq 0), then frames 1..10.
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	snap := readWSFrame(t, conn, 2*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", snap.Kind)
	}
	if snap.Seq != 0 {
		t.Fatalf("fresh snapshot seq = %d, want 0", snap.Seq)
	}
	for n := 1; n <= 10; n++ {
		publishTestFrame(t, h.srv, tid, n)
	}
	got := readNFrames(t, conn, 10, 2*time.Second)
	for i, f := range got {
		if f.Seq != int64(i+1) {
			t.Fatalf("frame %d seq = %d, want %d (gapless)", i, f.Seq, i+1)
		}
	}

	// Kill the socket mid-stream; frames 11..20 are missed.
	conn.Close()
	for n := 11; n <= 20; n++ {
		publishTestFrame(t, h.srv, tid, n)
	}

	// Redial with last_seq: the snapshot (no truncation — the ring holds
	// the gap) then the replay 11..20, then the live stream resumes.
	conn = h.dialWS("/api/v1/threads/" + tid + "/events?last_seq=10")
	defer conn.Close()
	snap = readWSFrame(t, conn, 2*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("redial first frame = %q, want snapshot", snap.Kind)
	}
	var ps payloadSnapshot
	mustJSON(t, snap.Payload, &ps)
	if ps.ReplayTruncated {
		t.Fatal("the ring holds the gap; the snapshot must not carry replay_truncated")
	}
	replay := readNFrames(t, conn, 10, 2*time.Second)
	for i, f := range replay {
		if f.Seq != int64(i+11) {
			t.Fatalf("replay frame %d seq = %d, want %d (no loss, no duplication)", i, f.Seq, i+11)
		}
	}

	// Live resume after the replay.
	publishTestFrame(t, h.srv, tid, 21)
	f := readWSFrame(t, conn, 2*time.Second)
	if f.Seq != 21 {
		t.Fatalf("live frame after replay seq = %d, want 21", f.Seq)
	}
}

// TestReplayTruncatedWhenRingRolledPast: a gap the ring has rolled past
// yields replay_truncated on the snapshot and only the ring's surviving
// frames replayed — the degrade stays surfaced, now bounded and explicit.
func TestReplayTruncatedWhenRingRolledPast(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// 600 frames: the 512-cap ring holds 89..600.
	for n := 1; n <= 600; n++ {
		publishTestFrame(t, h.srv, tid, n)
	}

	conn := h.dialWS("/api/v1/threads/" + tid + "/events?last_seq=1")
	defer conn.Close()
	snap := readWSFrame(t, conn, 2*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", snap.Kind)
	}
	var ps payloadSnapshot
	mustJSON(t, snap.Payload, &ps)
	if !ps.ReplayTruncated {
		t.Fatal("the ring rolled past the gap; the snapshot must carry replay_truncated")
	}

	// The replay is exactly the ring's survivors: 89..600 (512 frames).
	replay := readNFrames(t, conn, replayRingCap, 5*time.Second)
	if replay[0].Seq != 89 {
		t.Fatalf("first replayed seq = %d, want 89 (the ring's oldest)", replay[0].Seq)
	}
	if replay[len(replay)-1].Seq != 600 {
		t.Fatalf("last replayed seq = %d, want 600", replay[len(replay)-1].Seq)
	}
}

// TestReplayAfterRestartTruncated: the ring is memory-only — a server
// restart drops it, so a redial with last_seq gets the marker, not a
// silent hole (the snapshot re-establishes state; the transcript gap is
// surfaced).
func TestReplayAfterRestartTruncated(t *testing.T) {
	h1 := newTestServerWith(t, nil)
	proj := h1.openProject(newCommittedRepo(t), nil)
	th := h1.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	for n := 1; n <= 5; n++ {
		publishTestFrame(t, h1.srv, tid, n)
	}
	h1.srv.Close()
	h1.ts.Close()

	h2 := newTestServerWithDir(t, h1.dataDir)
	defer h2.srv.Close()

	conn := h2.dialWS("/api/v1/threads/" + tid + "/events?last_seq=5")
	defer conn.Close()
	snap := readWSFrame(t, conn, 2*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", snap.Kind)
	}
	var ps payloadSnapshot
	mustJSON(t, snap.Payload, &ps)
	if !ps.ReplayTruncated {
		t.Fatal("a restart drops the ring; the snapshot must carry replay_truncated")
	}
	// The new epoch starts at 1; the live stream works.
	publishTestFrame(t, h2.srv, tid, 1)
	f := readWSFrame(t, conn, 2*time.Second)
	if f.Seq != 1 {
		t.Fatalf("post-restart frame seq = %d, want 1 (new epoch)", f.Seq)
	}
}

// TestArchiveDropsRing: replay is for the live, not the archive —
// archiving a thread drops its ring and seq. A redial with a last_seq then
// reads like a restart (the server no longer holds the missed frames: the
// marker fires); a fresh connect claims no gap.
func TestArchiveDropsRing(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	for n := 1; n <= 5; n++ {
		publishTestFrame(t, h.srv, tid, n)
	}

	code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/archive", nil)
	if code != http.StatusOK {
		t.Fatalf("archive: status = %d, want 200", code)
	}

	conn := h.dialWS("/api/v1/threads/" + tid + "/events?last_seq=1")
	defer conn.Close()
	snap := readWSFrame(t, conn, 2*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", snap.Kind)
	}
	if snap.Seq != 0 {
		t.Fatalf("archived thread's seq = %d, want 0 (the ring was dropped)", snap.Seq)
	}
	var ps payloadSnapshot
	mustJSON(t, snap.Payload, &ps)
	if !ps.ReplayTruncated {
		t.Fatal("the archive dropped the ring; a last_seq redial must carry replay_truncated")
	}

	// A fresh connect (no last_seq) claims no gap.
	conn2 := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn2.Close()
	snap2 := readWSFrame(t, conn2, 2*time.Second)
	var ps2 payloadSnapshot
	mustJSON(t, snap2.Payload, &ps2)
	if ps2.ReplayTruncated {
		t.Fatal("a fresh connect to an archived thread must not claim a gap")
	}
}

// TestParseLastSeq: absent = 0, valid = parsed, malformed = loud 400 error
// (never a silent 0).
func TestParseLastSeq(t *testing.T) {
	cases := []struct {
		q       string
		want    int64
		wantErr bool
	}{
		{"", 0, false},
		{"?last_seq=0", 0, false},
		{"?last_seq=12", 12, false},
		{"?last_seq=abc", 0, true},
		{"?last_seq=-1", 0, true},
		{"?last_seq=1.5", 0, true},
	}
	for _, tc := range cases {
		r, _ := http.NewRequest(http.MethodGet, "/api/v1/threads/t_1/events"+tc.q, nil)
		got, err := parseLastSeq(r)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseLastSeq(%q) error = %v, wantErr %v", tc.q, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("parseLastSeq(%q) = %d, want %d", tc.q, got, tc.want)
		}
	}
}

// TestWSSnapshotCarriesCurrentSeq: the snapshot envelope carries the
// thread's current seq at connect (every envelope has a seq).
func TestWSSnapshotCarriesCurrentSeq(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	for n := 1; n <= 7; n++ {
		publishTestFrame(t, h.srv, tid, n)
	}
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	snap := readWSFrame(t, conn, 2*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", snap.Kind)
	}
	if snap.Seq != 7 {
		t.Fatalf("snapshot seq = %d, want 7 (the current seq at connect)", snap.Seq)
	}
}
