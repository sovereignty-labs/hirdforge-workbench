package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// The todo-tool guardrail proofs (workbench wiring PR):
//
//   - Guardrail 1: a session that NEVER calls todo gets zero todo noise — no
//     re-anchor reminder, no plan event, and a completion gate that engages
//     only when the request itself demands a deliverable.
//   - Guardrail 2: a session that writes a plan and leaves an item open is
//     nudged a bounded number of times (maxCompletionNudges) and then
//     terminated cleanly as FAILED — never an infinite loop.
//   - Two concurrent sessions do not collide through the shared sessionTodos
//     store: each session only ever sees its own checklist.

// TestTodoToolSessionIsolation runs the real processor for two sessions in
// parallel against the same stub script; both write a plan through the shared
// store. Every plan frame each run observes must carry only that session's
// items (the loop injects _session_id — nothing here passes it explicitly).
func TestTodoToolSessionIsolation(t *testing.T) {
	// Backtick strings so the JSON args carry the literal two-char \n escape
	// (a raw newline inside a JSON string is invalid and the tool call fails).
	const itemsA = `[ ] plan-a one\n[ ] plan-a two`
	const itemsB = `[ ] plan-b one\n[ ] plan-b two`

	run := func(sessionID, items string) (string, error, []SSEChunk) {
		// A fresh stub per session so both runs replay the same script
		// independently and concurrently.
		srv := newStubInferenceServer(t,
			stubToolCall("todo", `{"items":"`+items+`"}`),
			stubContent("NOOP: nothing else to do."),
		)
		deps := harnessDeps(srv)
		deps.MaxToolRounds = 4
		deps.Reg.Register(&TodoTool{})
		deps.Reg.Register(&fakeNoopTool{})
		deps.Workspace = t.TempDir()

		var mu sync.Mutex
		var frames []SSEChunk
		proc := NewConversationProcessor(deps)
		out, err := proc(context.Background(), sessionID, "task-"+sessionID,
			"Write your plan, then report a terminal outcome.",
			func(chunk interface{}) bool {
				if c, ok := chunk.(SSEChunk); ok && c.Type == "plan" {
					mu.Lock()
					frames = append(frames, c)
					mu.Unlock()
				}
				return true
			}, nil)
		return out, err, frames
	}

	var wg sync.WaitGroup
	var outA string
	var errA error
	var framesA []SSEChunk
	var outB string
	var errB error
	var framesB []SSEChunk
	wg.Add(2)
	go func() {
		defer wg.Done()
		outA, errA, framesA = run("sess-todo-iso-a", itemsA)
	}()
	go func() {
		defer wg.Done()
		outB, errB, framesB = run("sess-todo-iso-b", itemsB)
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("unexpected errors: A=%v B=%v", errA, errB)
	}
	if outA == "" || outB == "" {
		t.Fatalf("expected final content for both sessions: A=%q B=%q", outA, outB)
	}
	// Each session must have emitted at least one plan frame...
	if len(framesA) == 0 || len(framesB) == 0 {
		t.Fatalf("expected plan frames for both sessions: A=%d B=%d", len(framesA), len(framesB))
	}
	// ...and each frame must carry exactly its own session's items.
	assertPlanFrames(t, "A", framesA, "plan-a one", "plan-a two")
	assertPlanFrames(t, "B", framesB, "plan-b one", "plan-b two")

	// The store is cleared at session end (processor.go session cleanup), so the
	// frame contents above are the isolation proof: only per-session items ever
	// reached either run.
}

func assertPlanFrames(t *testing.T, which string, frames []SSEChunk, wantContents ...string) {
	t.Helper()
	want := strings.Join(wantContents, "|")
	for _, f := range frames {
		entries, ok := f.Result.([]PlanEntry)
		if !ok {
			t.Fatalf("session %s: plan frame Result is %T, want []PlanEntry", which, f.Result)
		}
		var got []string
		for _, en := range entries {
			got = append(got, en.Content)
		}
		if strings.Join(got, "|") != want {
			t.Errorf("session %s: plan frame = %v, want %v", which, got, wantContents)
		}
	}
}

// TestTodoToolNeverUsedIsSilent proves Guardrail 1: a session that never
// writes a plan sees no todo_reanchor, no plan event, and — for a plain
// (non-deliverable) request — no completion gate at all. The store stays
// empty so todo_remain reports nothing.
func TestTodoToolNeverUsedIsSilent(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("noop", `{"n":"1"}`),
		stubContent("The answer is 42."),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 4
	deps.Reg.Register(&fakeNoopTool{})
	deps.Reg.Register(&TodoTool{})
	deps.Workspace = t.TempDir()

	const sid = "sess-todo-silent"
	var planFrames int
	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), sid, "task-todo-silent",
		"Answer the question.",
		func(chunk interface{}) bool {
			if c, ok := chunk.(SSEChunk); ok && c.Type == "plan" {
				planFrames++
			}
			return true
		}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "42") {
		t.Errorf("final content = %q, want the plain answer", out)
	}
	if planFrames != 0 {
		t.Errorf("a session that never planned must not emit a plan frame; saw %d", planFrames)
	}
	for _, rec := range logs.entries() {
		if rec["msg"] == "todo_reanchor" {
			t.Errorf("no todo_reanchor expected without a plan; got %+v", rec)
		}
	}
	// "none" completion mode never engages the gate at all.
	if logs.hasLogMsg("completion_gate_check") {
		t.Error("completion gate must not engage for a plain Q&A session")
	}
	if len(sessionTodos.get(sid)) != 0 {
		t.Errorf("store must stay empty for a session that never planned: %v", sessionTodos.get(sid))
	}
}

// TestTodoToolBoundedCompletionGate proves Guardrail 2: a session that writes
// a plan, then stops on a non-terminal answer while an item is still open, is
// nudged at most maxCompletionNudges times and then terminated cleanly —
// never looping forever.
func TestTodoToolBoundedCompletionGate(t *testing.T) {
	logs := captureLogs(t)
	// The stub repeats its last scripted response once the queue is exhausted,
	// so after the first non-terminal content every later round replays the
	// same content with no tool calls: exactly the "worker forgets to mark the
	// last item done and keeps stopping" shape.
	srv := newStubInferenceServer(t,
		stubToolCall("todo", `{"items":"[ ] step one\n[ ] open the PR"}`),
		stubContent("Done with step one. I'll continue later."),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 3 * maxCompletionNudges // generous: the bound must trip first
	deps.Reg.Register(&TodoTool{})
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	const sid = "sess-todo-gate"
	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), sid, "task-todo-gate",
		"Refactor the package and open a PR. Report the PR URL.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "FAILED") {
		t.Errorf("expected the bounded gate to terminate as FAILED, got %q", out)
	}

	nudges := 0
	failed := false
	for _, rec := range logs.entries() {
		switch rec["msg"] {
		case "completion_nudge_sent":
			nudges++
		case "completion_gate_failed":
			failed = true
			if rec["nudges"] != float64(maxCompletionNudges) {
				t.Errorf("gate-failed record nudge count = %v, want %d", rec["nudges"], maxCompletionNudges)
			}
			remain, _ := rec["todo_remain"].([]interface{})
			if len(remain) != 2 {
				t.Errorf("gate-failed must enumerate the open items; todo_remain=%v", rec["todo_remain"])
			}
		}
	}
	if nudges > maxCompletionNudges {
		t.Errorf("nudged %d times, bound is %d — the gate may loop unboundedly", nudges, maxCompletionNudges)
	}
	if nudges != maxCompletionNudges || !failed {
		t.Errorf("nudges=%d failed=%v, want exactly %d nudges then a clean FAILED termination",
			nudges, failed, maxCompletionNudges)
	}
	// The store is cleaned up at session end.
	if len(sessionTodos.get(sid)) != 0 {
		t.Errorf("session cleanup must clear the plan store; got %v", sessionTodos.get(sid))
	}
}

// TestTodoToolPlanFrameContent pins the plan-event payload shape the UI
// reads: content + status per item, in order.
func TestTodoToolPlanFrameContent(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("todo", `{"items":"[x] read files\n[~] run tests"}`),
		stubContent("NOOP: nothing to do."),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 4
	deps.Reg.Register(&TodoTool{})
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()

	var frames []PlanEntry
	const sid = "sess-todo-frames"
	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), sid, "task-todo-frames",
		"Write your plan, then report.",
		func(chunk interface{}) bool {
			if c, ok := chunk.(SSEChunk); ok && c.Type == "plan" {
				frames = append(frames, c.Result.([]PlanEntry)...)
			}
			return true
		}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("expected 2 plan entries in the frame, got %d", len(frames))
	}
	if frames[0].Content != "read files" || frames[0].Status != "completed" {
		t.Errorf("entry 0 = %+v, want {read files completed}", frames[0])
	}
	if frames[1].Content != "run tests" || frames[1].Status != "in_progress" {
		t.Errorf("entry 1 = %+v, want {run tests in_progress}", frames[1])
	}
	sessionTodos.clear(sid)
}
