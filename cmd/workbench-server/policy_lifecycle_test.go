package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
)

// --- hold lifecycle over the real HTTP + WS surface (contract §4, §10) --------
//
// A scripted stub model issues a held-tier effect (git push); the stream must
// show held_step → held_resolved → (tool_start → tool_end for approve/modify,
// nothing for reject), with the session blocked between held_step and the
// decision. The decision record is the audit trail (contract §3).

func heldStub(t *testing.T, tool, argsJSON, final string) *stubModel {
	t.Helper()
	return newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "call_h1", Type: "function",
			Function: agent.ToolCallFunction{Name: tool, Arguments: argsJSON},
		}}},
		scriptedReply{content: final},
	)
}

// readUntil reads frames in order until kind arrives, returning every frame
// seen (the ordering assertions need the full sequence).
func readUntil(t *testing.T, conn *websocket.Conn, kind string, timeout time.Duration) []wsFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var frames []wsFrame
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for frame %q; got %v", kind, kinds(frames))
		}
		f := readWSFrame(t, conn, remaining)
		frames = append(frames, f)
		if f.Kind == kind {
			return frames
		}
	}
}

func kinds(frames []wsFrame) []string {
	out := make([]string, len(frames))
	for i, f := range frames {
		out[i] = f.Kind
	}
	return out
}

// probeNoFrameWithin checks on a disposable probe connection that no frame
// arrives within d (the block is observable: the session is paused inside
// Decide). The probe must have drained the stream up to the held_step
// already. A read timeout corrupts the connection it happened on
// (gorilla/websocket contract), so the probe is the connection that dies —
// the main connection is never read past its deadline.
func probeNoFrameWithin(t *testing.T, probe *websocket.Conn, d time.Duration) {
	t.Helper()
	defer probe.Close()
	_ = probe.SetReadDeadline(time.Now().Add(d))
	var f wsFrame
	if err := probe.ReadJSON(&f); err == nil {
		t.Fatalf("expected no frame while the hold is pending, got %s", f.Kind)
	}
}

func TestHeldStepVerdictsOverWS(t *testing.T) {
	const pushArgs = `{"command":"git push origin main"}`
	cases := []struct {
		name           string
		verdict        string
		reason         string
		modified       map[string]any
		wantRecord     string
		wantToolStart  bool
		wantToolOK     bool
		wantEvidenceCM string
	}{
		{
			name: "approve", verdict: decisionApprove, wantRecord: statusApproved,
			wantToolStart: true, wantToolOK: false, // git push runs; the fixture has no origin
		},
		{
			name: "reject", verdict: decisionReject, reason: "no pushes in tests", wantRecord: statusRejected,
		},
		{
			name: "modify", verdict: decisionModify,
			modified: map[string]any{"command": "git status"}, wantRecord: statusModified,
			wantToolStart: true, wantToolOK: true, wantEvidenceCM: "git status", // the edited command runs, not the original
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newCommittedRepo(t)
			stub := heldStub(t, "exec", pushArgs, "done")
			h := newTestServerWith(t, func(cfg *Config) {
				cfg.InferenceURL = stub.base()
				cfg.InferenceAPIKey = "test-key"
			})
			proj := h.openProject(repo, nil)
			th := h.createThread(str(proj, "id"), nil)
			tid := str(th, "id")

			conn := h.dialWS("/api/v1/threads/" + tid + "/events")
			defer conn.Close()
			readWSFrame(t, conn, 10*time.Second)                    // snapshot
			probe := h.dialWS("/api/v1/threads/" + tid + "/events") // mirrors the stream; the block probe
			readWSFrame(t, probe, 10*time.Second)                   // its snapshot

			code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
				map[string]any{"task": "push it", "mode": "standard"})
			if code != http.StatusAccepted {
				t.Fatalf("start: status = %d, body = %v", code, ses)
			}
			if str(ses, "mode") != "standard" {
				t.Errorf("session row mode = %q, want standard", str(ses, "mode"))
			}

			frames := readUntil(t, conn, "held_step", 30*time.Second)
			hs := frames[len(frames)-1]
			var hp payloadHeldStep
			mustJSON(t, hs.Payload, &hp)
			if hp.Tool != "exec" || hp.Verdict != "hold" || hp.DecisionID == "" ||
				hp.Rule != ruleExecPush || hp.Tier != tierHeld || hp.Reason != reasonExecPush {
				t.Fatalf("held_step = %+v, want the exec.push hold with a decision id", hp)
			}

			// The block is observable on the wire: the probe (drained to the
			// same held_step) sees no further frame until the decision.
			readUntil(t, probe, "held_step", 30*time.Second)
			probeNoFrameWithin(t, probe, 300*time.Millisecond)

			// The pending record is queryable on the thread's queue.
			queue := h.srv.decisions.list(tid)
			if len(queue) != 1 || queue[0].Status != statusPending ||
				queue[0].ID != hp.DecisionID || queue[0].Mode != modeStandard ||
				queue[0].Args["command"] != "git push origin main" {
				t.Fatalf("pending queue = %+v, want one pending exec.push record", queue)
			}

			_, err := h.srv.decisions.decide(tid, hp.DecisionID, c.verdict, c.reason, c.modified)
			if err != nil {
				t.Fatalf("decide: %v", err)
			}

			frames = append(frames, readUntil(t, conn, "held_resolved", 30*time.Second)...)
			hres := frames[len(frames)-1]
			var hr payloadHeldResolved
			mustJSON(t, hres.Payload, &hr)
			if hr.DecisionID != hp.DecisionID || hr.Verdict != c.verdict || hr.DecidedAt == "" {
				t.Fatalf("held_resolved = %+v, want %s for %s", hr, c.verdict, hp.DecisionID)
			}
			if c.verdict == decisionModify {
				if hr.ModifiedArgs["command"] != "git status" {
					t.Errorf("held_resolved modified_args = %v", hr.ModifiedArgs)
				}
			}

			var te *wsFrame
			if c.wantToolStart {
				// Approved/modified: tool_start carries the decision linkage,
				// then tool_end with the evidence.
				frames = append(frames, readUntil(t, conn, "tool_end", 30*time.Second)...)
				for i := range frames {
					if frames[i].Kind == "tool_start" {
						ts := &frames[i]
						var p payloadToolStart
						mustJSON(t, ts.Payload, &p)
						if p.DecisionID != hp.DecisionID {
							t.Errorf("tool_start decision_id = %q, want %s (evidence linkage)", p.DecisionID, hp.DecisionID)
						}
					}
					if frames[i].Kind == "tool_end" {
						te = &frames[i]
					}
				}
				if te == nil {
					t.Fatal("no tool_end after the approved decision")
				}
			} else {
				// Rejected: nothing runs — the next frame is done, never
				// tool_start (contract §4).
				frames = append(frames, readUntil(t, conn, "done", 30*time.Second)...)
			}
			if !c.wantToolStart {
				if k := kinds(frames); containsAny(k, "tool_start") {
					t.Fatalf("rejected hold must not start a tool; frames = %v", k)
				}
			}

			frames = append(frames, readUntil(t, conn, "session_stopped", 30*time.Second)...)
			assertFrameOrder(t, []string{"held_step", "held_resolved", "done", "session_stopped"}, frames)
			if c.wantToolStart {
				assertFrameOrder(t, []string{"held_resolved", "tool_start", "tool_end"}, frames)
			}

			// The record is the audit trail: terminal, with the outcome.
			rec, ok := h.srv.decisions.get(tid, hp.DecisionID)
			if !ok || rec.Status != c.wantRecord || rec.Verdict == nil || *rec.Verdict != c.verdict {
				t.Fatalf("record = %+v, want %s", rec, c.wantRecord)
			}
			if rec.DecidedAt == nil {
				t.Error("decided_at must be set")
			}
			switch c.verdict {
			case decisionApprove, decisionModify:
				if rec.Outcome == nil || !rec.Outcome.Ran || rec.Outcome.ToolOK != c.wantToolOK || rec.Outcome.Summary == "" {
					t.Errorf("outcome = %+v, want ran with tool_ok=%v", rec.Outcome, c.wantToolOK)
				}
				if te != nil {
					var tep payloadToolEnd
					mustJSON(t, te.Payload, &tep)
					if c.wantEvidenceCM != "" && tep.Evidence.Command != c.wantEvidenceCM {
						t.Errorf("tool_end evidence.command = %q, want the edited command %q", tep.Evidence.Command, c.wantEvidenceCM)
					}
					if tep.OK != c.wantToolOK {
						t.Errorf("tool_end.ok = %v, want %v", tep.OK, c.wantToolOK)
					}
				}
			case decisionReject:
				if rec.Outcome == nil || rec.Outcome.Ran || rec.Outcome.ToolError != "policy denied: no pushes in tests" {
					t.Errorf("outcome = %+v, want ran=false with the operator's reason", rec.Outcome)
				}
				if rec.DecidedReason == nil || *rec.DecidedReason != "no pushes in tests" {
					t.Errorf("decided_reason = %v, want the operator's reason", rec.DecidedReason)
				}
			}
		})
	}
}

func TestHeldStepExpiresOnStop(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := heldStub(t, "exec", `{"command":"git push origin main"}`, "never reached")
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second)

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "push it"})
	sid := str(ses, "id")

	frames := readUntil(t, conn, "held_step", 30*time.Second)
	var hp payloadHeldStep
	mustJSON(t, frames[len(frames)-1].Payload, &hp)

	// Stop while the hold is pending: the blocked Decide's ctx cancels and
	// the hold expires (contract §8).
	code, st := h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil)
	if code != http.StatusOK || str(st, "status") != "stopping" {
		t.Fatalf("stop: status = %d, body = %v", code, st)
	}

	frames = append(frames, readUntil(t, conn, "session_stopped", 30*time.Second)...)
	var hrSeen bool
	for i := range frames {
		if frames[i].Kind == "held_resolved" {
			var hr payloadHeldResolved
			mustJSON(t, frames[i].Payload, &hr)
			if hr.Verdict != "expired" || hr.DecisionID != hp.DecisionID {
				t.Errorf("held_resolved = %+v, want expired", hr)
			}
			hrSeen = true
		}
	}
	if !hrSeen {
		t.Fatalf("no held_resolved frame; frames = %v", kinds(frames))
	}
	assertFrameOrder(t, []string{"held_step", "held_resolved", "done", "session_stopped"}, frames)
	if k := kinds(frames); containsAny(k, "tool_start") {
		t.Fatalf("expired hold must not start a tool; frames = %v", k)
	}
	var stF wsFrame
	for i := range frames {
		if frames[i].Kind == "session_stopped" {
			stF = frames[i]
		}
	}
	var sp payloadSessionStopped
	mustJSON(t, stF.Payload, &sp)
	if sp.Reason != "stopped_by_operator" {
		t.Errorf("session_stopped reason = %q, want stopped_by_operator (stays exact)", sp.Reason)
	}

	rec, ok := h.srv.decisions.get(tid, hp.DecisionID)
	if !ok || rec.Status != statusExpired || rec.Verdict == nil || *rec.Verdict != decisionExpired {
		t.Fatalf("record = %+v, want expired", rec)
	}
	if rec.Outcome == nil || rec.Outcome.Ran || rec.Outcome.ToolError != "policy denied: no decision in time" {
		t.Errorf("outcome = %+v, want ran=false with the seam's deny text", rec.Outcome)
	}
}

// The denied tier is a refusal, not a hold: policy_denied on the wire, no
// held_step, no tool_start, and the session continues (contract §4, §9).
func TestDeniedTierOverWS(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := heldStub(t, "read", `{"path":"../outside.txt"}`, "done")
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second)

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "read it"})
	if str(ses, "mode") != "standard" {
		t.Fatalf("default mode = %q, want standard", str(ses, "mode"))
	}

	frames := readUntil(t, conn, "policy_denied", 30*time.Second)
	var pd payloadPolicyDenied
	mustJSON(t, frames[len(frames)-1].Payload, &pd)
	if pd.Tool != "read" || pd.Rule != ruleReadEscape || pd.Reason != reasonReadEscape {
		t.Fatalf("policy_denied = %+v, want the R2 denial", pd)
	}
	frames = append(frames, readUntil(t, conn, "session_stopped", 30*time.Second)...)
	assertFrameOrder(t, []string{"policy_denied", "done", "session_stopped"}, frames)
	if k := kinds(frames); containsAny(k, "held_step") || containsAny(k, "tool_start") {
		t.Fatalf("denied tier must not hold or start a tool; frames = %v", k)
	}
	if got := h.srv.decisions.list(tid); len(got) != 0 {
		t.Fatalf("denied effects queue no record; got %+v", got)
	}
	var stF wsFrame
	for i := range frames {
		if frames[i].Kind == "session_stopped" {
			stF = frames[i]
		}
	}
	var sp payloadSessionStopped
	mustJSON(t, stF.Payload, &sp)
	if sp.Reason != "finished" {
		t.Errorf("session_stopped reason = %q, want finished (the session continues past a denial)", sp.Reason)
	}
}

// In the default standard mode a file edit is a held step (contract §6 W1);
// in unmanaged it runs unattended.
func TestWriteHeldInStandardFreeInUnmanaged(t *testing.T) {
	for _, c := range []struct {
		mode   string
		wanted string // the first interesting frame after session_started
	}{
		{modeStandard, "held_step"},
		{modeUnmanaged, "tool_start"},
	} {
		t.Run(c.mode, func(t *testing.T) {
			repo := newCommittedRepo(t)
			args, _ := json.Marshal(map[string]string{"path": "notes/a.txt", "content": "x\n"})
			stub := newStubModel(t, 0,
				scriptedReply{toolCalls: []agent.ToolCall{{
					ID: "call_w1", Type: "function",
					Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
				}}},
				scriptedReply{content: "done"},
			)
			h := newTestServerWith(t, func(cfg *Config) {
				cfg.InferenceURL = stub.base()
				cfg.InferenceAPIKey = "test-key"
			})
			proj := h.openProject(repo, nil)
			th := h.createThread(str(proj, "id"), nil)
			tid := str(th, "id")
			conn := h.dialWS("/api/v1/threads/" + tid + "/events")
			defer conn.Close()
			readWSFrame(t, conn, 10*time.Second)

			_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
				map[string]any{"task": "write a file", "mode": c.mode})
			sid := str(ses, "id")
			frames := readUntil(t, conn, c.wanted, 30*time.Second)
			if c.mode == modeStandard {
				var hp payloadHeldStep
				mustJSON(t, frames[len(frames)-1].Payload, &hp)
				if hp.Rule != ruleWriteInside || hp.Reason != "file edit: notes/a.txt" {
					t.Fatalf("held_step = %+v, want the W1 hold", hp)
				}
				// Settle: decide the hold so the session can finish.
				if _, err := h.srv.decisions.decide(tid, hp.DecisionID, decisionApprove, "", nil); err != nil {
					t.Fatalf("decide: %v", err)
				}
			}
			readUntil(t, conn, "session_stopped", 30*time.Second)
			if c.mode == modeUnmanaged {
				if got := h.srv.decisions.list(tid); len(got) != 0 {
					t.Fatalf("unmanaged write must not queue a decision; got %+v", got)
				}
			}
			_ = sid
		})
	}
}

func TestSessionModeValidation(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "done"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, nil)
	tid := str(th, "id")

	// Default: omitted mode is standard, recorded on the session row.
	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "x"})
	if str(ses, "mode") != "standard" {
		t.Fatalf("default mode = %q, want standard", str(ses, "mode"))
	}
	waitTerminal(t, h, str(ses, "id"))

	// Explicit mode is recorded.
	_, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "x", "mode": "managed"})
	if str(ses, "mode") != "managed" {
		t.Fatalf("managed mode = %q", str(ses, "mode"))
	}
	waitTerminal(t, h, str(ses, "id"))

	// Unknown mode is a loud 400 naming the modes.
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "x", "mode": "carefree"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "unmanaged, standard, managed") {
		t.Fatalf("unknown mode: status = %d, body = %v", code, body)
	}

	// No API path changes a session's mode mid-flight: the record is
	// immutable (contract §7 — there is deliberately no such endpoint).
	code, body = h.reqJSON(http.MethodPost, "/api/v1/sessions/"+str(ses, "id")+"/mode", map[string]any{"mode": "unmanaged"})
	if code != http.StatusNotFound {
		t.Fatalf("mid-flight mode change: status = %d, body = %v, want 404 (no such endpoint)", code, body)
	}
}

func assertFrameOrder(t *testing.T, seq []string, frames []wsFrame) {
	t.Helper()
	idx := map[string]int{}
	for i, f := range frames {
		if _, ok := idx[f.Kind]; !ok {
			idx[f.Kind] = i
		}
	}
	for i := 0; i+1 < len(seq); i++ {
		a, b := idx[seq[i]], idx[seq[i+1]]
		if a < 0 || b < 0 {
			t.Errorf("frame %s or %s missing; frames = %v", seq[i], seq[i+1], kinds(frames))
			return
		}
		if a >= b {
			t.Errorf("frame order: %s (idx %d) must precede %s (idx %d); frames = %v", seq[i], a, seq[i+1], b, kinds(frames))
		}
	}
}

func containsAny(kinds []string, want string) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}
