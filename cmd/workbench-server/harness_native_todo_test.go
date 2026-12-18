package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// --- The todo tool in the native harness (workbench wiring) -----------------
//
// The externalized plan (M6) rides in the native registry: the tool is
// advertised to the model, executes per-session (the engine injects
// _session_id), streams a `plan` frame the UI renders, and classifies free in
// every access mode (no approval friction).

func todoReply(items string) scriptedReply {
	args, err := json.Marshal(map[string]string{"items": items})
	if err != nil {
		panic(err)
	}
	return scriptedReply{toolCalls: []agent.ToolCall{{
		ID: "c_todo", Type: "function",
		Function: agent.ToolCallFunction{Name: "todo", Arguments: string(args)},
	}}}
}

// The native harness advertises `todo` in the request's tool list and the
// session executes it end-to-end: the turn streams a `plan` frame carrying
// the checklist, and the durable event log carries the same plan.
func TestNativeHarnessTodoToolRegisteredAndStreamsPlan(t *testing.T) {
	repo := newCommittedRepo(t)
	const items = "[ ] read the files\n[ ] open the PR"
	stub := newStubModel(t, 0,
		todoReply(items),
		scriptedReply{content: "Plan written; nothing else to do."},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	if f := readWSFrame(t, conn, 10*time.Second); f.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", f.Kind)
	}

	// Unmanaged: the write-free path, no held steps.
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "Write your plan as a checklist, then stop.", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("start session: status = %d, body = %v", code, ses)
	}
	sid := str(ses, "id")

	// The first inference request must advertise the todo tool.
	var todoToolEnd, planFrame bool
	for {
		f := readWSFrame(t, conn, 30*time.Second)
		if f.Kind != "snapshot" && f.SessionID != nil && *f.SessionID != sid {
			t.Fatalf("%s frame for wrong session: %+v", f.Kind, f)
		}
		switch f.Kind {
		case "tool_end":
			var p payloadToolEnd
			mustJSON(t, f.Payload, &p)
			if p.Tool == "todo" && p.OK {
				todoToolEnd = true
			}
		case "plan":
			var pl payloadPlan
			mustJSON(t, f.Payload, &pl)
			planFrame = true
			if len(pl.Entries) != 2 ||
				pl.Entries[0].Content != "read the files" || pl.Entries[0].Status != "pending" ||
				pl.Entries[1].Content != "open the PR" || pl.Entries[1].Status != "pending" {
				t.Fatalf("plan frame = %+v, want the two-item checklist", pl.Entries)
			}
		case "session_stopped":
			goto done
		}
	}
done:
	if !todoToolEnd {
		t.Error("todo tool call never completed successfully")
	}
	if !planFrame {
		t.Fatal("no plan frame on the stream; want one")
	}

	// The turn settles cleanly with the plan persisted in the durable log.
	waitTurnSettled(t, h, tid)
	if payload, ok := durableEventPayload(h.srv, "plan"); !ok {
		t.Error("no durable plan event for the turn")
	} else if entries, _ := payload["entries"].([]any); len(entries) != 2 {
		t.Errorf("durable plan payload = %v, want two entries", payload)
	}
}

// Two concurrent sessions on two threads (one shared stub, so both sessions'
// requests interleave against the same scripted server) do not collide through
// the shared per-session plan store: a plan frame carries only one checklist
// and never mixes content across sessions.
func TestNativeHarnessTodoSessionsDoNotCollide(t *testing.T) {
	repo := newCommittedRepo(t)
	const itemsA = "[ ] plan-a alpha\n[ ] plan-a beta"
	const itemsB = "[ ] plan-b gamma"
	stub := newStubModel(t, 0,
		todoReply(itemsA),
		todoReply(itemsB),
		scriptedReply{content: "Done."},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	thA := h.createThread(pid, nil)
	thB := h.createThread(pid, nil)
	tidA, tidB := str(thA, "id"), str(thB, "id")

	codeA, sesA := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tidA+"/sessions",
		map[string]any{"task": "Write your plan.", "mode": "unmanaged"})
	if codeA != http.StatusAccepted {
		t.Fatalf("start session A: status = %d, body = %v", codeA, sesA)
	}
	codeB, sesB := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tidB+"/sessions",
		map[string]any{"task": "Also write your plan.", "mode": "unmanaged"})
	if codeB != http.StatusAccepted {
		t.Fatalf("start session B: status = %d, body = %v", codeB, sesB)
	}
	waitTurnSettled(t, h, tidA)
	waitTurnSettled(t, h, tidB)

	// Every durable plan frame is exactly one checklist — never a mix of the
	// two sessions' items (the store is keyed by _session_id).
	plans := 0
	for _, e := range h.srv.store.ListEvents() {
		if e.Kind != "plan" {
			continue
		}
		plans++
		var payload struct {
			Entries []agent.PlanEntry `json:"entries"`
		}
		_ = json.Unmarshal(e.Payload, &payload)
		var got []string
		for _, en := range payload.Entries {
			got = append(got, en.Content)
		}
		switch strings.Join(got, "|") {
		case "plan-a alpha|plan-a beta", "plan-b gamma":
		default:
			t.Errorf("plan frame = %v — cross-session contamination", got)
		}
	}
	if plans == 0 {
		t.Error("no durable plan frames at all; want at least one")
	}
}

// todo is free in every access mode: no approval friction for the model
// pinning its own plan (the plan lives in per-session RAM only).
func TestTodoToolFreeInEveryMode(t *testing.T) {
	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		tier, rule, reason := classify(mode, "todo", map[string]any{"items": "[ ] step"}, "/work/wb")
		if tier != tierFree || rule != "plan.todo" || reason != "" {
			t.Errorf("%s(todo) = (%s,%s,%q), want (free, plan.todo, \"\")", mode, tier, rule, reason)
		}
	}
	// Through the tiered policy seam too (classifyEffect delegates to the
	// same classification for non-intero, non-MCP tools).
	p := newTieredPolicy(nil, "t1", "s1", modeManaged, "/ws", nil, nil, nil)
	e := agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "todo", Args: map[string]any{"items": "[ ] step"}}
	if tier, rule, _ := p.classifyEffect(e); tier != tierFree || rule != "plan.todo" {
		t.Errorf("policy seam classifyEffect(todo) = (%s,%s), want (free, plan.todo)", tier, rule)
	}
}

// The tool defs stay deterministic: toolDefsFor sorts by name, so adding
// `todo` preserves byte-identical prefix caching (KV-cache prefix
// determinism, PR #162).
func TestToolDefsDeterministicWithTodo(t *testing.T) {
	build := func() []agent.ToolDef {
		reg := toolpkg.NewRegistry()
		reg.Register(&agent.TodoTool{})
		reg.Register(toolpkg.NewHTTPTool())
		return toolDefsFor(reg)
	}
	d1, d2 := build(), build()
	if len(d1) != len(d2) || len(d1) == 0 {
		t.Fatalf("registry sizes differ: %d vs %d", len(d1), len(d2))
	}
	var todoFound bool
	for i := 1; i < len(d1); i++ {
		if d1[i].Function.Name < d1[i-1].Function.Name {
			t.Fatalf("defs not sorted: %s before %s", d1[i-1].Function.Name, d1[i].Function.Name)
		}
		if d1[i].Function.Name == "todo" {
			todoFound = true
		}
	}
	if !todoFound {
		t.Error("todo def missing from toolDefsFor output")
	}
	if d1[0].Function.Name != d2[0].Function.Name {
		t.Errorf("non-deterministic first def: %s vs %s", d1[0].Function.Name, d2[0].Function.Name)
	}
}
