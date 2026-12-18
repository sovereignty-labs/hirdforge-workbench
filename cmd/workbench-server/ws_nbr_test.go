package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// NBR N2 — WebSocket permessage-deflate + server-side delta coalescing tests.

// publishWSFrame publishes one envelope to a thread's bus (seq assigned by
// the bus, ring updated, live subscribers fanned out).
func publishWSFrame(t *testing.T, s *Server, threadID, kind string, payload any) {
	t.Helper()
	env, err := mustEnvelope(threadID, nil, kind, payload)
	if err != nil {
		t.Fatalf("mustEnvelope(%s): %v", kind, err)
	}
	s.events.publish(threadID, env)
}

func publishDelta(t *testing.T, s *Server, threadID, text string) {
	t.Helper()
	publishWSFrame(t, s, threadID, "text_delta", payloadTextDelta{Delta: text})
}

// --- permessage-deflate negotiation ------------------------------------------

// TestWSPermessageDeflateNegotiation pins the RFC 7692 handshake: a client
// offering permessage-deflate gets it back on the upgrade response headers,
// and an uncompressed client keeps the plain path (no extension header).
func TestWSPermessageDeflateNegotiation(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// A client offering permessage-deflate must get it negotiated back.
	upgrade := func(extensions string) *http.Response {
		t.Helper()
		keyBytes := make([]byte, 16)
		if _, err := rand.Read(keyBytes); err != nil {
			t.Fatalf("rand: %v", err)
		}
		req, err := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/threads/"+tid+"/events", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(keyBytes))
		if extensions != "" {
			req.Header.Set("Sec-WebSocket-Extensions", extensions)
		}
		resp, err := h.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("upgrade request: %v", err)
		}
		resp.Body.Close()
		return resp
	}

	resp := upgrade("permessage-deflate; client_max_window_bits")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("deflate client upgrade status = %d, want 101", resp.StatusCode)
	}
	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); !strings.Contains(ext, "permessage-deflate") {
		t.Errorf("server did not negotiate permessage-deflate: %q", ext)
	}

	// An uncompressed client (desktop-local style) upgrades cleanly with no
	// extension negotiated.
	resp = upgrade("")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("plain client upgrade status = %d, want 101", resp.StatusCode)
	}
	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); strings.Contains(ext, "permessage-deflate") {
		t.Errorf("plain client got compression anyway: %q", ext)
	}
}

// TestWSDeflateDeliversIdenticalPayload proves the compressed path is
// payload-transparent: a compression-capable client receives byte-identical
// snapshots and deltas over the negotiated deflate connection.
func TestWSDeflateDeliversIdenticalPayload(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	dialer := &websocket.Dialer{EnableCompression: true}
	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + tid + "/events"
	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("deflate dial: %v (resp %+v)", err, resp)
	}
	defer conn.Close()

	f := readWSFrame(t, conn, 5*time.Second)
	if f.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", f.Kind)
	}
	if f.ThreadID != tid {
		t.Errorf("snapshot thread_id = %q, want %q", f.ThreadID, tid)
	}

	// Compressible repeated text: deflate's worst case is a no-op, best case
	// 65–85% — either way the client must see identical bytes.
	const text = "the quick brown fox jumps over the lazy dog. "
	want := strings.Repeat(text, 40)
	publishDelta(t, h.srv, tid, want)

	var got strings.Builder
	deadline := time.Now().Add(5 * time.Second)
	for got.Len() < len(want) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out after %d/%d delta bytes", got.Len(), len(want))
		}
		f := readWSFrame(t, conn, remaining)
		if f.Kind != "text_delta" {
			t.Fatalf("frame = %q, want text_delta", f.Kind)
		}
		var pl payloadTextDelta
		if err := json.Unmarshal(f.Payload, &pl); err != nil {
			t.Fatalf("delta payload: %v", err)
		}
		got.WriteString(pl.Delta)
	}
	if got.String() != want {
		t.Fatalf("deflate payload not byte-identical:\n got %d bytes\nwant %d bytes", got.Len(), len(want))
	}
}

// --- server-side delta coalescing ---------------------------------------------

// TestWSDeltaCoalescingAndOrdering is the NBR N2 acceptance test: 50 rapid
// text_delta frames, then tool_start, then 50 more, then done. The pump must
// emit dramatically fewer frames (window/size coalescing), the reassembled
// text on both sides of tool_start must be byte-identical to the source, and
// the ordering text_delta(s) -> tool_start -> text_delta(s) -> done must hold
// strictly. Race-clean under -race.
func TestWSDeltaCoalescingAndOrdering(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	snap := readWSFrame(t, conn, 5*time.Second)
	if snap.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", snap.Kind)
	}

	// Source streams: two runs of 50 deltas split by a tool frame.
	first := make([]string, 50)
	second := make([]string, 50)
	for i := range first {
		first[i] = fmt.Sprintf("alpha-%02d ", i)
		second[i] = fmt.Sprintf("omega-%02d ", i)
	}
	wantBefore := strings.Join(first, "")
	wantAfter := strings.Join(second, "")

	for _, d := range first {
		publishDelta(t, h.srv, tid, d)
	}
	publishWSFrame(t, h.srv, tid, "tool_start", payloadToolStart{CallID: "c1", Tool: "read", ArgsExcerpt: `{"path":"x"}`, StartedAt: "t"})
	for _, d := range second {
		publishDelta(t, h.srv, tid, d)
	}
	publishWSFrame(t, h.srv, tid, "done", payloadDone{OK: true, Content: wantBefore + wantAfter, Evidence: doneEvidence{}})

	// Read until done; everything observed must satisfy the invariants.
	var (
		seenBefore strings.Builder
		seenAfter  strings.Builder
		kinds      []string
		lastSeq    int64
	)
	deadline := time.Now().Add(10 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out after %d frames (kinds %v)", len(kinds), kinds)
		}
		f := readWSFrame(t, conn, remaining)
		if f.Seq <= lastSeq {
			t.Fatalf("non-monotonic seq: %d after %d (kind %s)", f.Seq, lastSeq, f.Kind)
		}
		lastSeq = f.Seq
		kinds = append(kinds, f.Kind)
		switch f.Kind {
		case "text_delta":
			var pl payloadTextDelta
			if err := json.Unmarshal(f.Payload, &pl); err != nil {
				t.Fatalf("delta payload: %v", err)
			}
			if seenAfter.Len() > 0 || hasKind(kinds, "tool_start") {
				seenAfter.WriteString(pl.Delta)
			} else {
				seenBefore.WriteString(pl.Delta)
			}
		case "tool_start":
			if seenBefore.String() != wantBefore {
				t.Fatalf("text before tool_start not byte-identical:\n got %q\nwant %q", seenBefore.String(), wantBefore)
			}
		case "done":
			if seenAfter.String() != wantAfter {
				t.Fatalf("text after tool_start not byte-identical:\n got %q\nwant %q", seenAfter.String(), wantAfter)
			}
			goto done
		default:
			t.Fatalf("unexpected frame kind %q in stream", f.Kind)
		}
	}
done:
	// (a) Frame count: 102 deltas + tool_start + done collapse to a handful.
	if len(kinds) > 10 {
		t.Fatalf("coalescing emitted %d frames, want <= 10 (snapshot excluded)", len(kinds))
	}
	// (c) Strict ordering: deltas -> tool_start -> deltas -> done.
	toolIdx := -1
	for i, k := range kinds {
		if k == "tool_start" {
			toolIdx = i
			break
		}
	}
	if toolIdx < 0 {
		t.Fatalf("no tool_start frame in %v", kinds)
	}
	for i := 0; i < toolIdx; i++ {
		if kinds[i] != "text_delta" {
			t.Fatalf("frame before tool_start is %q, want text_delta", kinds[i])
		}
	}
	if kinds[len(kinds)-1] != "done" {
		t.Fatalf("last frame = %q, want done", kinds[len(kinds)-1])
	}
}

// TestWSDeltaCoalesceConcurrentLoad drives the pump from multiple publisher
// goroutines across multiple subscriber connections at once: every client
// must still observe byte-identical reassembled text per run and strict
// ordering around the barrier frame (the -race concurrency proof).
func TestWSDeltaCoalesceConcurrentLoad(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	const (
		clients    = 4
		publishers = 3
		perBatch   = 20
		batches    = 3
	)
	wantRun := func(run int) string {
		var b strings.Builder
		for p := 0; p < publishers; p++ {
			for i := 0; i < perBatch; i++ {
				fmt.Fprintf(&b, "r%d-p%d-i%02d|", run, p, i)
			}
		}
		return b.String()
	}

	conns := make([]*websocket.Conn, clients)
	for c := range conns {
		conn := h.dialWS("/api/v1/threads/" + tid + "/events")
		conns[c] = conn
		defer conn.Close()
		if f := readWSFrame(t, conn, 5*time.Second); f.Kind != "snapshot" {
			t.Fatalf("client %d first frame = %q, want snapshot", c, f.Kind)
		}
	}

	// Each run interleaves: deltas from all publishers, a barrier frame, more
	// deltas, done. Publishers race each other within a run; the barrier's
	// position relative to each publisher's deltas is whatever the bus
	// Publishers within a run race each other (concurrent load on the pump);
	// the run's barrier frame only goes out after every publisher finished
	// that run, so run boundaries are strict. Every client must see the same
	// per-run line multiset (cross-publisher interleaving is not ordered, so
	// compare multisets, not sequences).
	for run := 0; run < batches; run++ {
		var wg sync.WaitGroup
		for p := 0; p < publishers; p++ {
			wg.Add(1)
			go func(p int) {
				defer wg.Done()
				for i := 0; i < perBatch; i++ {
					publishDelta(t, h.srv, tid, fmt.Sprintf("r%d-p%d-i%02d|", run, p, i))
				}
			}(p)
		}
		wg.Wait()
		publishWSFrame(t, h.srv, tid, "tool_start", payloadToolStart{CallID: fmt.Sprintf("c%d", run), Tool: "read", StartedAt: "t"})
	}
	publishWSFrame(t, h.srv, tid, "done", payloadDone{OK: true, Evidence: doneEvidence{}})

	// Every client converges on the same per-run text (FIFO per publisher is
	// guaranteed; cross-publisher interleaving is not, so compare per-run
	// multisets of lines).
	for c, conn := range conns {
		var runs [][]string
		var seen []string
		sawDone := false
		deadline := time.Now().Add(15 * time.Second)
		for !sawDone {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				t.Fatalf("client %d timed out (runs %d, frames pending)", c, len(runs))
			}
			f := readWSFrame(t, conn, remaining)
			switch f.Kind {
			case "text_delta":
				var pl payloadTextDelta
				if err := json.Unmarshal(f.Payload, &pl); err != nil {
					t.Fatalf("client %d delta payload: %v", c, err)
				}
				seen = append(seen, strings.Split(pl.Delta, "|")...)
			case "tool_start":
				runs = append(runs, seen)
				seen = nil
			case "done":
				sawDone = true
			}
		}
		if len(runs) != batches {
			t.Fatalf("client %d saw %d runs, want %d", c, len(runs), batches)
		}
		for run := 0; run < batches; run++ {
			want := map[string]int{}
			for _, line := range strings.Split(strings.TrimSuffix(wantRun(run), "|"), "|") {
				if line != "" {
					want[line]++
				}
			}
			got := map[string]int{}
			for _, line := range runs[run] {
				if line != "" {
					got[line]++
				}
			}
			if !maps.Equal(want, got) {
				t.Fatalf("client %d run %d text mismatch:\n got %v\nwant %v", c, run, got, want)
			}
		}
	}
}

// --- helpers -------------------------------------------------------------------

func hasKind(kinds []string, want string) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}
