package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Wave 2A server wiring tests: native ACP session/fork in forkThread
// (Deliverable 2) and the autoReview metadata passthrough (Deliverable 3).

// --- fake SessionForker harness ------------------------------------------------

// fakeForkHarness is a plugin harness that also implements the optional
// harness.SessionForker capability: it records the ForkSpecs it was given and
// answers with the scripted ref or error.
type fakeForkHarness struct {
	id    string
	mu    sync.Mutex
	forks []harness.ForkSpec
	ref   string // minted child session id
	ferr  error
}

func (f *fakeForkHarness) ID() string { return f.id }

func (f *fakeForkHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: f.id, Driver: "test"}, nil
}

func (f *fakeForkHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	return harness.TurnResult{Final: "fake reply"}, nil
}

func (f *fakeForkHarness) ForkSession(ctx context.Context, spec harness.ForkSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forks = append(f.forks, spec)
	return f.ref, f.ferr
}

func (f *fakeForkHarness) forkCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.forks)
}

func (f *fakeForkHarness) lastFork() harness.ForkSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.forks) == 0 {
		return harness.ForkSpec{}
	}
	return f.forks[len(f.forks)-1]
}

// --- fake ACP-like harness: ToolStart/ToolEnd/Effect with AutoReview ------------

// fakeACPHarness drives one turn through the typed TurnIO with autoReview
// metadata on the tool frames and on the policy effect — the shape the real
// acpharness driver produces for Antigravity-style agents.
type fakeACPHarness struct {
	id         string
	mu         sync.Mutex
	ref        string
	autoReview map[string]any
}

func (f *fakeACPHarness) ID() string { return f.id }

func (f *fakeACPHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: f.id, Driver: "acp"}, nil
}

func (f *fakeACPHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	f.mu.Lock()
	ar := f.autoReview
	f.mu.Unlock()

	// A held effect with autoReview metadata (held in standard mode: write).
	dec, err := io.Decide(ctx, agentpolicy.Effect{
		Kind:       agentpolicy.EffectTool,
		Tool:       "write",
		Args:       map[string]any{"path": "notes.txt", "content": "held with metadata"},
		AutoReview: ar,
	})
	if err != nil {
		return harness.TurnResult{}, err
	}
	if dec.Verdict != agentpolicy.VerdictAllow {
		return harness.TurnResult{Final: "denied by policy"}, nil
	}

	// The tool frames carry the same autoReview metadata.
	io.ToolStart(harness.ToolStart{CallID: "acp:ar1", Tool: "write", ArgsExcerpt: `{"path":"notes.txt"}`, AutoReview: ar})
	io.ToolEnd(harness.ToolEnd{CallID: "acp:ar1", Tool: "write", OK: true, ResultExcerpt: "wrote notes.txt", DurationMS: 2, Summary: "wrote notes.txt", Path: "notes.txt", AutoReview: ar})
	return harness.TurnResult{Final: "wrote notes.txt"}, nil
}

// newForkSourceThread creates a thread on the given harness with a durable
// transcript (user + assistant) and an optional resume ref — the shape a
// fork needs.
func newForkSourceThread(t *testing.T, h *testServer, proj map[string]any, harnessID, ref string) string {
	t.Helper()
	body := map[string]any{"title": "fork source"}
	if harnessID != "" && harnessID != harness.NativeID {
		body["harness_id"] = harnessID
		body["access_mode"] = "unmanaged"
	}
	th := h.createThread(str(proj, "id"), body)
	tid := str(th, "id")
	u, err := h.srv.store.CreateTurn(storepkg.Turn{
		ThreadID:   tid,
		Model:      "qwen",
		AccessMode: "standard",
		State:      "finished",
	})
	if err != nil {
		t.Fatalf("create turn: %v", err)
	}
	if _, err := h.srv.store.CreateMessage(storepkg.Message{ThreadID: tid, TurnID: u.ID, Role: "user", Text: "first question"}); err != nil {
		t.Fatalf("create user message: %v", err)
	}
	if _, err := h.srv.store.CreateMessage(storepkg.Message{ThreadID: tid, TurnID: u.ID, Role: "assistant", Text: "first answer"}); err != nil {
		t.Fatalf("create assistant message: %v", err)
	}
	if ref != "" {
		stored, ok := h.srv.store.GetThread(tid)
		if !ok {
			t.Fatalf("get thread %s", tid)
		}
		stored.HarnessSessionRef = &ref
		if err := h.srv.store.UpdateThread(stored); err != nil {
			t.Fatalf("set harness session ref: %v", err)
		}
	}
	return tid
}

// forkPost POSTs /api/v1/threads/{id}/fork and fails the test unless 201.
func forkPost(t *testing.T, h *testServer, srcID string, body map[string]any) map[string]any {
	t.Helper()
	code, resp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+srcID+"/fork", body)
	if code != http.StatusCreated {
		t.Fatalf("fork %s: status = %d, body = %v", srcID, code, resp)
	}
	return resp
}

// --- Test 1: native session fork at head ---------------------------------------

func TestForkThreadNativeSessionForkAtHead(t *testing.T) {
	h := newTestServerWith(t, nil)
	fake := &fakeForkHarness{id: harness.NativeID, ref: "ses_child_1"}
	h.srv.harnesses[harness.NativeID] = fake
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	srcID := newForkSourceThread(t, h, proj, "", "ses_src_1")

	// Case A: no cutoff (whole transcript copied).
	forkResp := forkPost(t, h, srcID, nil)
	if forkResp["native_session_fork"] != true {
		t.Fatalf("native_session_fork = %v, want true (empty up_to)", forkResp["native_session_fork"])
	}
	childID := str(obj(forkResp, "thread"), "id")
	child, ok := h.srv.store.GetThread(childID)
	if !ok {
		t.Fatalf("child thread %s not found", childID)
	}
	if child.HarnessSessionRef == nil || *child.HarnessSessionRef != "ses_child_1" {
		t.Fatalf("child HarnessSessionRef = %v, want ses_child_1", child.HarnessSessionRef)
	}
	if copied := int(forkResp["copied_messages"].(float64)); copied != 2 {
		t.Fatalf("copied_messages = %v, want 2 (DB copy always happens)", copied)
	}
	if msgs := h.srv.store.ListMessages(childID); len(msgs) != 2 {
		t.Fatalf("child messages = %d, want 2 (copied for UI display)", len(msgs))
	}

	// Case B: explicit up_to == latest message id (also at head).
	srcMsgs := h.srv.store.ListMessages(srcID)
	latest := srcMsgs[len(srcMsgs)-1].ID
	forkResp2 := forkPost(t, h, srcID, map[string]any{"up_to_message_id": latest})
	if forkResp2["native_session_fork"] != true {
		t.Fatalf("native_session_fork = %v, want true (up_to == latest)", forkResp2["native_session_fork"])
	}
	child2ID := str(obj(forkResp2, "thread"), "id")
	child2, _ := h.srv.store.GetThread(child2ID)
	if child2.HarnessSessionRef == nil || *child2.HarnessSessionRef != "ses_child_1" {
		t.Fatalf("child2 HarnessSessionRef = %v, want ses_child_1", child2.HarnessSessionRef)
	}
	if msgs := h.srv.store.ListMessages(child2ID); len(msgs) != 2 {
		t.Fatalf("child2 messages = %d, want 2", len(msgs))
	}

	// Both forks went through ForkSession with the source resume ref and the
	// child's own worktree path.
	if n := fake.forkCount(); n != 2 {
		t.Fatalf("ForkSession called %d times, want 2", n)
	}
	spec := fake.lastFork()
	if spec.SourceResumeRef != "ses_src_1" {
		t.Fatalf("ForkSpec.SourceResumeRef = %q, want ses_src_1", spec.SourceResumeRef)
	}
	if spec.ThreadID != child2ID {
		t.Fatalf("ForkSpec.ThreadID = %q, want %q", spec.ThreadID, child2ID)
	}
	if spec.Workdir == "" || !strings.HasPrefix(spec.Workdir, h.dataDir) {
		t.Fatalf("ForkSpec.Workdir = %q, want the child worktree under the data dir", spec.Workdir)
	}
	if spec.ArtifactsDir != h.srv.artifactsDir(child2ID) {
		t.Fatalf("ForkSpec.ArtifactsDir = %q, want %q", spec.ArtifactsDir, h.srv.artifactsDir(child2ID))
	}
}

// --- Test 2: earlier cutoff falls back ------------------------------------------

func TestForkThreadFallbackOnEarlierCutoff(t *testing.T) {
	h := newTestServerWith(t, nil)
	fake := &fakeForkHarness{id: harness.NativeID, ref: "ses_child_2"}
	h.srv.harnesses[harness.NativeID] = fake
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	srcID := newForkSourceThread(t, h, proj, "", "ses_src_2")
	earlier := h.srv.store.ListMessages(srcID)[0].ID // "first question"

	forkResp := forkPost(t, h, srcID, map[string]any{"up_to_message_id": earlier})
	if _, ok := forkResp["native_session_fork"]; ok {
		t.Fatalf("native_session_fork present = %v, want omitted on fallback", forkResp["native_session_fork"])
	}
	childID := str(obj(forkResp, "thread"), "id")
	child, _ := h.srv.store.GetThread(childID)
	if child.HarnessSessionRef != nil {
		t.Fatalf("child HarnessSessionRef = %v, want nil on earlier cutoff", *child.HarnessSessionRef)
	}
	if copied := int(forkResp["copied_messages"].(float64)); copied != 1 {
		t.Fatalf("copied_messages = %v, want 1 (up to cutoff)", copied)
	}
	msgs := h.srv.store.ListMessages(childID)
	if len(msgs) != 1 || msgs[0].Text != "first question" {
		t.Fatalf("child messages = %+v, want only the message up to cutoff", msgs)
	}
	if n := fake.forkCount(); n != 0 {
		t.Fatalf("ForkSession called %d times, want 0 (earlier cutoff)", n)
	}
}

// --- Test 3: harness change falls back ------------------------------------------

func TestForkThreadFallbackOnHarnessChange(t *testing.T) {
	h := newTestServerWith(t, nil)
	fake := &fakeForkHarness{id: "fakefork", ref: "ses_child_3"}
	h.srv.harnesses["fakefork"] = fake
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	srcID := newForkSourceThread(t, h, proj, "", "ses_src_3")

	// Fork switching the harness: the source ref belongs to a different
	// harness, so no native fork is attempted.
	forkResp := forkPost(t, h, srcID, map[string]any{"harness_id": "fakefork", "access_mode": "unmanaged"})
	if _, ok := forkResp["native_session_fork"]; ok {
		t.Fatalf("native_session_fork present = %v, want omitted on harness change", forkResp["native_session_fork"])
	}
	childID := str(obj(forkResp, "thread"), "id")
	child, _ := h.srv.store.GetThread(childID)
	if child.HarnessSessionRef != nil {
		t.Fatalf("child HarnessSessionRef = %v, want nil on harness change", *child.HarnessSessionRef)
	}
	if n := fake.forkCount(); n != 0 {
		t.Fatalf("ForkSession called %d times, want 0 (harness change)", n)
	}
	if msgs := h.srv.store.ListMessages(childID); len(msgs) != 2 {
		t.Fatalf("child messages = %d, want 2 (DB copy still happens)", len(msgs))
	}
}

// --- Test 4: empty/nil resume ref falls back ------------------------------------

func TestForkThreadFallbackOnEmptyResumeRef(t *testing.T) {
	h := newTestServerWith(t, nil)
	fake := &fakeForkHarness{id: harness.NativeID, ref: "ses_child_4"}
	h.srv.harnesses[harness.NativeID] = fake
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	// Source with NO HarnessSessionRef at all (nil).
	srcID := newForkSourceThread(t, h, proj, "", "")

	forkResp := forkPost(t, h, srcID, nil)
	if _, ok := forkResp["native_session_fork"]; ok {
		t.Fatalf("native_session_fork present = %v, want omitted with nil resume ref", forkResp["native_session_fork"])
	}
	childID := str(obj(forkResp, "thread"), "id")
	child, _ := h.srv.store.GetThread(childID)
	if child.HarnessSessionRef != nil {
		t.Fatalf("child HarnessSessionRef = %v, want nil", *child.HarnessSessionRef)
	}
	if n := fake.forkCount(); n != 0 {
		t.Fatalf("ForkSession called %d times, want 0 (nil resume ref)", n)
	}

	// Source with a blank resume ref: also no fork.
	src2 := newForkSourceThread(t, h, proj, "", "   ")
	forkResp2 := forkPost(t, h, src2, nil)
	if _, ok := forkResp2["native_session_fork"]; ok {
		t.Fatalf("native_session_fork present = %v, want omitted with blank resume ref", forkResp2["native_session_fork"])
	}
	child2ID := str(obj(forkResp2, "thread"), "id")
	child2, _ := h.srv.store.GetThread(child2ID)
	if child2.HarnessSessionRef != nil {
		t.Fatalf("child2 HarnessSessionRef = %v, want nil", *child2.HarnessSessionRef)
	}
	if n := fake.forkCount(); n != 0 {
		t.Fatalf("ForkSession called %d times, want 0 (blank resume ref)", n)
	}
}

// --- Test 5: unsupported + RPC error still fork cleanly --------------------------

func TestForkThreadFallbackOnUnsupportedAndRPCError(t *testing.T) {
	cases := []struct {
		name       string
		ferr       error
		wantUnsup  bool
		wantReason string
	}{
		{name: "unsupported", ferr: harness.ErrForkUnsupported, wantUnsup: true, wantReason: "harness does not support session/fork"},
		{name: "rpc error", ferr: errors.New("acp: session/fork rpc boom"), wantUnsup: false, wantReason: "acp: session/fork rpc boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestServerWith(t, nil)
			fake := &fakeForkHarness{id: harness.NativeID, ferr: tc.ferr}
			h.srv.harnesses[harness.NativeID] = fake
			repo := newCommittedRepo(t)
			proj := h.openProject(repo, nil)
			srcID := newForkSourceThread(t, h, proj, "", "ses_src_5")

			forkResp := forkPost(t, h, srcID, nil) // still 201
			if _, ok := forkResp["native_session_fork"]; ok {
				t.Fatalf("native_session_fork present = %v, want omitted on fallback", forkResp["native_session_fork"])
			}
			childID := str(obj(forkResp, "thread"), "id")
			child, _ := h.srv.store.GetThread(childID)
			if child.HarnessSessionRef != nil {
				t.Fatalf("child HarnessSessionRef = %v, want nil after fallback", *child.HarnessSessionRef)
			}
			if msgs := h.srv.store.ListMessages(childID); len(msgs) != 2 {
				t.Fatalf("child messages = %d, want 2 (DB copy survives the fallback)", len(msgs))
			}
			if n := fake.forkCount(); n != 1 {
				t.Fatalf("ForkSession called %d times, want 1", n)
			}

			// The loud fallback event is durable, with the right shape.
			found := false
			for _, e := range h.srv.store.ListEvents() {
				if e.Kind != "harness.fork_fallback" || e.ThreadID == nil || *e.ThreadID != childID {
					continue
				}
				var p map[string]any
				if err := json.Unmarshal(e.Payload, &p); err != nil {
					t.Fatalf("fork_fallback payload: %v", err)
				}
				if str(p, "harness") != harness.NativeID {
					t.Fatalf("fork_fallback harness = %q, want %q", str(p, "harness"), harness.NativeID)
				}
				if str(p, "source_thread_id") != srcID {
					t.Fatalf("fork_fallback source_thread_id = %q, want %q", str(p, "source_thread_id"), srcID)
				}
				if str(p, "source_ref") != "ses_src_5" {
					t.Fatalf("fork_fallback source_ref = %q, want ses_src_5", str(p, "source_ref"))
				}
				if p["unsupported"] != tc.wantUnsup {
					t.Fatalf("fork_fallback unsupported = %v, want %v", p["unsupported"], tc.wantUnsup)
				}
				if str(p, "reason") != tc.wantReason {
					t.Fatalf("fork_fallback reason = %q, want %q", str(p, "reason"), tc.wantReason)
				}
				found = true
				break
			}
			if !found {
				t.Fatalf("no harness.fork_fallback event for child %s", childID)
			}
		})
	}
}

// --- Test 6: autoReview server passthrough ---------------------------------------

// TestAutoReviewServerPassthrough pins the Wave 2A autoReview contract:
// a held effect carrying AutoReview persists it on the decision record
// (GET /held), emits it on the held_step WS frame and the decision.held
// durable event, and the same metadata rides tool_start / tool_end frames
// (WS + durable). When the metadata is absent, auto_review is omitted
// cleanly everywhere.
func TestAutoReviewServerPassthrough(t *testing.T) {
	autoReview := map[string]any{"source": "acp-driver", "mode": "auto-review"}
	// The fake harness never dials inference, but turn start requires an
	// endpoint (and its API key) to be configured (never reached).
	h := newTestServerWith(t, func(c *Config) { c.InferenceURL = "http://127.0.0.1:1"; c.InferenceAPIKey = "test-key" })
	acp := &fakeACPHarness{id: "acpfake", autoReview: autoReview}
	h.srv.harnesses["acpfake"] = acp
	// A held write requires standard mode; a plugin harness only runs
	// standard with the sandbox active (D40.4), so pin it ready here.
	h.srv.sandboxReady = true
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	// The thread runs on the ACP-like harness (standard: write is held, and
	// the harness drives Decide explicitly for the hold).
	th := h.createThread(str(proj, "id"), map[string]any{"title": "autoReview", "harness_id": "acpfake"})
	tid := str(th, "id")
	if code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": "standard"}); code != http.StatusOK || str(body, "access_mode") != "standard" {
		t.Fatalf("patch access_mode standard: status = %d, body = %v", code, body)
	}

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "write notes"})
	if code != http.StatusAccepted {
		t.Fatalf("start turn: status = %d, body = %v", code, ses)
	}

	// The held step frames the autoReview metadata (present -> carried).
	held := waitForWSFrame(t, conn, "held_step", 20*time.Second)
	var heldPayload payloadHeldStep
	mustJSON(t, held.Payload, &heldPayload)
	if heldPayload.AutoReview == nil {
		t.Fatalf("held_step auto_review = nil, want present metadata")
	}
	if heldPayload.AutoReview["source"] != "acp-driver" {
		t.Fatalf("held_step auto_review = %+v, want source=acp-driver", heldPayload.AutoReview)
	}
	decisionID := heldPayload.DecisionID

	// The durable decision.held event carries auto_review too.
	foundHeld := false
	for _, e := range h.srv.store.ListEvents() {
		if e.Kind != "decision.held" {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decision.held payload: %v", err)
		}
		if str(p, "decision_id") != decisionID {
			continue
		}
		ar, ok := p["auto_review"].(map[string]any)
		if !ok || ar["source"] != "acp-driver" {
			t.Fatalf("decision.held auto_review = %v, want source=acp-driver", p["auto_review"])
		}
		foundHeld = true
		break
	}
	if !foundHeld {
		t.Fatalf("decision.held event for %s missing auto_review", decisionID)
	}

	// Decide the hold so the tool runs and its frames carry auto_review.
	code, decided := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+decisionID+"/decision",
		map[string]any{"verdict": "approve"})
	if code != http.StatusOK {
		t.Fatalf("decide: status = %d, body = %v", code, decided)
	}
	if ar, ok := decided["auto_review"].(map[string]any); !ok || ar["source"] != "acp-driver" {
		t.Fatalf("decided record auto_review = %v, want source=acp-driver", decided["auto_review"])
	}

	// The held queue (GET /held) persists auto_review on the record.
	code, queue := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("held queue: status = %d", code)
	}
	decisions, _ := queue["decisions"].([]any)
	if len(decisions) != 1 {
		t.Fatalf("held queue = %v, want 1 record", queue)
	}
	rec := decisions[0].(map[string]any)
	if rec["status"] != "approved" {
		t.Fatalf("record status = %v, want approved", rec["status"])
	}
	if ar, ok := rec["auto_review"].(map[string]any); !ok || ar["source"] != "acp-driver" {
		t.Fatalf("held record auto_review = %v, want source=acp-driver", rec["auto_review"])
	}

	// tool_start carries the autoReview metadata (present case).
	ts := waitForWSFrame(t, conn, "tool_start", 20*time.Second)
	var tsPayload payloadToolStart
	mustJSON(t, ts.Payload, &tsPayload)
	if tsPayload.AutoReview == nil {
		t.Fatalf("tool_start auto_review = nil, want present metadata")
	}
	if tsPayload.AutoReview["source"] != "acp-driver" {
		t.Fatalf("tool_start auto_review = %+v, want source=acp-driver", tsPayload.AutoReview)
	}

	// tool_end carries it too.
	te := waitForWSFrame(t, conn, "tool_end", 20*time.Second)
	var tePayload payloadToolEnd
	mustJSON(t, te.Payload, &tePayload)
	if tePayload.AutoReview == nil {
		t.Fatalf("tool_end auto_review = nil, want present metadata")
	}

	// The durable tool lines carry it as well.
	foundToolStart, foundToolEnd := false, false
	for _, e := range h.srv.store.ListEvents() {
		if e.Kind == "tool_start" {
			var p map[string]any
			if err := json.Unmarshal(e.Payload, &p); err == nil {
				if ar, ok := p["auto_review"].(map[string]any); ok && ar["source"] == "acp-driver" {
					foundToolStart = true
				}
			}
		}
		if e.Kind == "tool_end" {
			var p map[string]any
			if err := json.Unmarshal(e.Payload, &p); err == nil {
				if ar, ok := p["auto_review"].(map[string]any); ok && ar["source"] == "acp-driver" {
					foundToolEnd = true
				}
			}
		}
	}
	if !foundToolStart || !foundToolEnd {
		t.Fatalf("durable tool lines missing auto_review (start=%v end=%v)", foundToolStart, foundToolEnd)
	}

	waitTerminal(t, h, str(ses, "id"))

	// --- absent case: a thread whose harness carries NO autoReview ------------
	h2 := newTestServerWith(t, func(c *Config) { c.InferenceURL = "http://127.0.0.1:1"; c.InferenceAPIKey = "test-key" })
	h2.srv.sandboxReady = true
	acp2 := &fakeACPHarness{id: "acpfake2"}
	h2.srv.harnesses["acpfake2"] = acp2
	proj2 := h2.openProject(repo, nil)
	th2 := h2.createThread(str(proj2, "id"), map[string]any{"title": "no autoReview", "harness_id": "acpfake2"})
	tid2 := str(th2, "id")
	if code, body := h2.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid2, map[string]any{"access_mode": "standard"}); code != http.StatusOK || str(body, "access_mode") != "standard" {
		t.Fatalf("patch access_mode standard 2: status = %d, body = %v", code, body)
	}

	conn2 := h2.dialWS("/api/v1/threads/" + tid2 + "/events")
	defer conn2.Close()
	readWSFrame(t, conn2, 10*time.Second) // snapshot

	code, ses2 := h2.reqJSON(http.MethodPost, "/api/v1/threads/"+tid2+"/messages", map[string]any{"text": "write notes"})
	if code != http.StatusAccepted {
		t.Fatalf("start turn 2: status = %d, body = %v", code, ses2)
	}

	// The hold frames without auto_review (absent -> omitted cleanly).
	held2 := waitForWSFrame(t, conn2, "held_step", 20*time.Second)
	var heldPayload2 payloadHeldStep
	mustJSON(t, held2.Payload, &heldPayload2)
	if len(heldPayload2.AutoReview) > 0 {
		t.Fatalf("held_step 2 auto_review = %v, want omitted when nil", heldPayload2.AutoReview)
	}
	decisionID2 := heldPayload2.DecisionID

	// The durable decision.held event omits auto_review when absent.
	for _, e := range h2.srv.store.ListEvents() {
		if e.Kind != "decision.held" {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decision.held 2 payload: %v", err)
		}
		if str(p, "decision_id") != decisionID2 {
			continue
		}
		if _, ok := p["auto_review"]; ok {
			t.Fatalf("decision.held 2 carried auto_review when absent: %v", p["auto_review"])
		}
	}

	code, decided2 := h2.reqJSON(http.MethodPost, "/api/v1/threads/"+tid2+"/held/"+decisionID2+"/decision",
		map[string]any{"verdict": "approve"})
	if code != http.StatusOK {
		t.Fatalf("decide 2: status = %d, body = %v", code, decided2)
	}
	if _, ok := decided2["auto_review"]; ok {
		t.Fatalf("decided 2 record carried auto_review when absent: %v", decided2["auto_review"])
	}

	ts2 := waitForWSFrame(t, conn2, "tool_start", 20*time.Second)
	var ts2Payload payloadToolStart
	mustJSON(t, ts2.Payload, &ts2Payload)
	if len(ts2Payload.AutoReview) > 0 {
		t.Fatalf("tool_start 2 auto_review = %v, want omitted when nil", ts2Payload.AutoReview)
	}
	te2 := waitForWSFrame(t, conn2, "tool_end", 20*time.Second)
	var te2Payload payloadToolEnd
	mustJSON(t, te2.Payload, &te2Payload)
	if len(te2Payload.AutoReview) > 0 {
		t.Fatalf("tool_end 2 auto_review = %v, want omitted when nil", te2Payload.AutoReview)
	}
	waitTerminal(t, h2, str(ses2, "id"))
}
