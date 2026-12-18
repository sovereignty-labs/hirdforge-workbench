package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// --- Task 9.3 acceptance: the thread is the conversation ---------------------

// TestTurnsTwoPromptsModelChangeAndReload is the spec's acceptance flow:
// send prompt A, wait for done, PATCH model, send prompt B — the second
// turn's session.model is the new model; GET messages returns both
// user/assistant pairs after a server restart.
func TestTurnsTwoPromptsModelChangeAndReload(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0,
		scriptedReply{content: "reply A"},
		scriptedReply{content: "reply B"},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen", "other-model"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// Prompt A (turn 1): the default model.
	code, sesA := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "prompt A"})
	if code != http.StatusAccepted {
		t.Fatalf("post A: status = %d, body = %v", code, sesA)
	}
	if str(sesA, "model") != "qwen" {
		t.Fatalf("turn 1 model = %v, want qwen", sesA)
	}
	waitTerminal(t, h, str(sesA, "id"))

	// PATCH the model: applies to the NEXT prompt, not a running turn.
	code, patched := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "other-model"})
	if code != http.StatusOK || str(patched, "model_override") != "other-model" {
		t.Fatalf("patch: status = %d, body = %v", code, patched)
	}

	// Prompt B (turn 2): the new model.
	code, sesB := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "prompt B"})
	if code != http.StatusAccepted {
		t.Fatalf("post B: status = %d, body = %v", code, sesB)
	}
	if str(sesB, "model") != "other-model" {
		t.Fatalf("turn 2 model = %v, want other-model (the PATCHed selector)", sesB)
	}
	waitTerminal(t, h, str(sesB, "id"))

	// GET messages: both user/assistant pairs, in order, with turn metadata.
	assertTranscript(t, h, tid, []string{"prompt A", "reply A", "prompt B", "reply B"})

	// Restart: the transcript survives (durable, not the 512-frame ring).
	h2 := newTestServerWithDir(t, h.dataDir)
	assertTranscript(t, h2, tid, []string{"prompt A", "reply A", "prompt B", "reply B"})
}

// assertTranscript asserts GET messages returns the given role/text sequence
// (user/assistant pairs) with the two turns' metadata: turn 1 on the default
// model, turn 2 on the PATCHed one, both finished.
func assertTranscript(t *testing.T, h *testServer, tid string, want []string) {
	t.Helper()
	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: status = %d, body = %v", code, body)
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != len(want) {
		t.Fatalf("messages = %v, want %d rows", msgs, len(want))
	}
	roles := []string{"user", "assistant", "user", "assistant"}
	for i, m := range msgs {
		mm := m.(map[string]any)
		if str(mm, "role") != roles[i] || str(mm, "text") != want[i] {
			t.Errorf("message %d = {%s %q}, want {%s %q}", i, str(mm, "role"), str(mm, "text"), roles[i], want[i])
		}
		if str(mm, "turn_id") == "" {
			t.Errorf("message %d has no turn_id: %v", i, mm)
		}
	}
	turns, _ := body["turns"].([]any)
	if len(turns) != 2 {
		t.Fatalf("turns = %v, want 2", turns)
	}
	t1 := turns[0].(map[string]any)
	t2 := turns[1].(map[string]any)
	if str(t1, "model") != "qwen" || str(t2, "model") != "other-model" {
		t.Errorf("turn models = %v / %v, want qwen / other-model", str(t1, "model"), str(t2, "model"))
	}
	if str(t1, "state") != "finished" || str(t2, "state") != "finished" {
		t.Errorf("turn states = %v / %v, want finished", str(t1, "state"), str(t2, "state"))
	}
	if str(t1, "access_mode") != "standard" {
		t.Errorf("turn 1 access_mode = %v, want standard (the column default)", str(t1, "access_mode"))
	}
}

// TestPostWhileTurnRunningQueues: a text POST while a turn is running is
// queued, not a 409. The line is injected before the next model call and
// recorded once, on the running turn. The legacy session-start path still
// 409s a second start.
func TestPostWhileTurnRunningQueues(t *testing.T) {
	repo := newCommittedRepo(t)
	const steer = "STEER-C-PLEASE"
	// A normal stop is one streamed tool-round call (no second regeneration),
	// so turn B's first call is request 2: blocking it holds turn B running.
	// The reply has no tool call, so the queued line is what keeps the turn
	// going into request 3.
	stub := newStubModel(t, 2,
		scriptedReply{content: "reply A"},
		scriptedReply{content: "partial"},
		scriptedReply{content: "after steer"},
	)
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// Turn A finishes.
	_, sesA := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "A"})
	waitTerminal(t, h, str(sesA, "id"))

	// Turn B starts and blocks on its inference call: it is running.
	_, sesB := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "B"})
	sidB := str(sesB, "id")
	t.Cleanup(func() {
		h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sidB+"/stop", nil)
		waitTerminal(t, h, sidB)
	})
	waitRunning(t, h, tid)
	// The first model call of turn B is blocked only after NextSteer has
	// already drained. Queueing before that would inject on the first call.
	waitStubBody(t, stub, 2)

	// The running turn is visible on the transcript.
	_, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	turns, _ := body["turns"].([]any)
	if len(turns) != 2 {
		t.Fatalf("turns = %v, want 2", turns)
	}
	turnB := turns[1].(map[string]any)
	if str(turnB, "state") != "running" {
		t.Fatalf("turn B state = %v, want running", turnB)
	}

	// A third POST while B is running is queued. It is not a new turn, and
	// it is not in the transcript until the running turn drains it.
	code, c := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": steer})
	if code != http.StatusAccepted {
		t.Fatalf("third post: status = %d, want 202, body = %v", code, c)
	}
	if c["queued"] != true {
		t.Fatalf("third post = %v, want queued true", c)
	}
	_, mid := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if texts := messageTexts(mid); containsText(texts, steer) {
		t.Fatalf("steer recorded before drain: %v", texts)
	}

	stub.unblock()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(stub.body(3), steer) {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(stub.body(3), steer) {
		t.Fatalf("third inference body = %q, want the queued steer", stub.body(3))
	}
	waitTerminal(t, h, sidB)
	_, done := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	got := messageTexts(done)
	want := []string{"A", "reply A", "B", steer, "after steer"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("messages = %v, want %v", got, want)
	}
	turns, _ = done["turns"].([]any)
	if len(turns) != 2 {
		t.Fatalf("turns after steer = %v, want 2 (the steer stayed on turn B)", turns)
	}
}

// TestStopDropsQueuedFollowUp: an operator stop does not inject or replay
// a follow-up that had not reached the model yet.
func TestStopDropsQueuedFollowUp(t *testing.T) {
	repo := newCommittedRepo(t)
	const steer = "STEER-DROP"
	stub := newStubModel(t, 2, scriptedReply{content: "reply A"}, scriptedReply{content: "partial"})
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	_, sesA := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "A"})
	waitTerminal(t, h, str(sesA, "id"))
	_, sesB := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "B"})
	sidB := str(sesB, "id")
	waitRunning(t, h, tid)
	waitStubBody(t, stub, 2)

	code, c := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": steer})
	if code != http.StatusAccepted || c["queued"] != true {
		t.Fatalf("queue: status = %d, body = %v", code, c)
	}
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sidB+"/stop", nil)
	if code != http.StatusOK {
		t.Fatalf("stop: status = %d", code)
	}
	waitTerminal(t, h, sidB)
	_, done := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if texts := messageTexts(done); containsText(texts, steer) {
		t.Fatalf("stopped turn kept the queued follow-up: %v", texts)
	}
	turns, _ := done["turns"].([]any)
	if len(turns) != 2 {
		t.Fatalf("turns = %v, want 2", turns)
	}
}

func waitStubBody(t *testing.T, stub *stubModel, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && stub.body(n) == "" {
		time.Sleep(10 * time.Millisecond)
	}
	if stub.body(n) == "" {
		t.Fatalf("inference call %d never arrived", n)
	}
}

func messageTexts(body map[string]any) []string {
	msgs, _ := body["messages"].([]any)
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, str(m.(map[string]any), "text"))
	}
	return out
}

func containsText(texts []string, want string) bool {
	for _, t := range texts {
		if t == want {
			return true
		}
	}
	return false
}

// TestPatchThreadValidation: unknown endpoint/model/access_mode is 400
// naming the allowed list; a valid patch applies to the next prompt;
// archived is 409; unknown thread is 404.
func TestPatchThreadValidation(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen", "other-model"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "nope"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "other-model") {
		t.Fatalf("unknown model: status = %d, body = %v", code, body)
	}
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": "root"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "unmanaged, standard, managed") {
		t.Fatalf("unknown access_mode: status = %d, body = %v", code, body)
	}
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"endpoint_id": "e_1_dead"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "no endpoints are configured") {
		t.Fatalf("unknown endpoint: status = %d, body = %v", code, body)
	}

	// A valid patch applies (effort + access_mode) and the thread echoes it.
	code, patched := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"effort": "high", "access_mode": "unmanaged"})
	if code != http.StatusOK || str(patched, "effort") != "high" || str(patched, "access_mode") != "unmanaged" {
		t.Fatalf("valid patch: status = %d, body = %v", code, patched)
	}

	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/t_999", map[string]any{"model": "qwen"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown thread: status = %d, want 404", code)
	}

	h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/archive", nil)
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "qwen"})
	if code != http.StatusConflict {
		t.Fatalf("archived patch: status = %d, want 409, body = %v", code, body)
	}
}

// TestPostMessageValidation: empty text is 400; an unknown attachment id
// (Task 9.5) is a loud 400 naming it; archived / no-worktree is 409;
// unknown thread is 404.
func TestPostMessageValidation(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "  "})
	if code != http.StatusBadRequest || str(body, "code") != "invalid" {
		t.Fatalf("empty text: status = %d, body = %v", code, body)
	}
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages",
		map[string]any{"text": "x", "attachment_ids": []string{"a_1"}})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "a_1") {
		t.Fatalf("unknown attachment id: status = %d, body = %v", code, body)
	}
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/t_999/messages", map[string]any{"text": "x"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown thread: status = %d, want 404", code)
	}

	h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/archive", nil)
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "x"})
	if code != http.StatusConflict {
		t.Fatalf("archived: status = %d, want 409, body = %v", code, body)
	}

	// No worktree (non-git project): 409.
	proj2 := h.openProject(newPlainDir(t), map[string]any{"git_init_declined": true})
	th2 := h.createThread(str(proj2, "id"), nil)
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th2, "id")+"/messages", map[string]any{"text": "x"})
	if code != http.StatusConflict {
		t.Fatalf("no worktree: status = %d, want 409, body = %v", code, body)
	}
}

// TestTurnHistoryCarriesPriorTranscript: turn N's inference request carries
// turns 1..N-1 as the loop's history (the spec's core: the one-shot proc
// grows a history argument).
func TestTurnHistoryCarriesPriorTranscript(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0,
		scriptedReply{content: "reply A"},
		scriptedReply{content: "reply B"},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	_, sesA := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "prompt A"})
	waitTerminal(t, h, str(sesA, "id"))
	_, sesB := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "prompt B"})
	waitTerminal(t, h, str(sesB, "id"))

	// A normal stop is one streamed tool-round call, so turn 2 is request 2.
	// It carries turn 1's transcript and its own prompt.
	b2 := stub.body(2)
	if !strings.Contains(b2, "prompt A") || !strings.Contains(b2, "reply A") {
		t.Fatalf("turn 2 request missing the prior transcript: %s", b2)
	}
	if !strings.Contains(b2, "prompt B") {
		t.Fatalf("turn 2 request missing its own prompt: %s", b2)
	}
	// Turn 1's request has no history (a fresh thread).
	if strings.Contains(stub.body(1), "reply A") {
		t.Fatalf("turn 1 request must not carry history: %s", stub.body(1))
	}
}

// TestToolLinesRebuildFromDurableEvents: tool activity is not a message row
// — it is appended to the durable event log (scoped to the turn's session)
// and GET messages rebuilds the turn's tool lines from it.
func TestToolLinesRebuildFromDurableEvents(t *testing.T) {
	repo := newCommittedRepo(t)
	args, _ := json.Marshal(map[string]string{"path": "f.txt", "content": "x\n"})
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}},
		scriptedReply{content: "done"},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// unmanaged (the thread's selector): the write runs free (no hold), so
	// the turn carries a tool line.
	if code, _ := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": "unmanaged"}); code != http.StatusOK {
		t.Fatalf("patch access_mode: status = %d", code)
	}
	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "write f.txt"})
	sid := str(ses, "id")
	waitTerminal(t, h, sid)

	// The durable log carries the tool frames, scoped to the session.
	var sawStart, sawEnd bool
	for _, e := range h.srv.store.ListEventsBySession(sid) {
		switch e.Kind {
		case "tool_start":
			sawStart = true
		case "tool_end":
			sawEnd = true
		}
	}
	if !sawStart || !sawEnd {
		t.Fatalf("durable log missing tool frames: start=%v end=%v", sawStart, sawEnd)
	}

	// GET messages rebuilds the turn's tool lines from the log.
	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: status = %d", code)
	}
	turns, _ := body["turns"].([]any)
	if len(turns) != 1 {
		t.Fatalf("turns = %v, want 1", turns)
	}
	lines, _ := turns[0].(map[string]any)["tool_lines"].([]any)
	if len(lines) != 2 {
		t.Fatalf("tool_lines = %v, want tool_start + tool_end", lines)
	}
	if str(lines[0].(map[string]any), "kind") != "tool_start" || str(lines[1].(map[string]any), "kind") != "tool_end" {
		t.Fatalf("tool_lines order = %v", lines)
	}
}

// TestSessionStartIsTheMessagesAlias: the legacy session start is the
// message path with text=task (one behavior, not two) — it records the user
// message and the turn, and the reply lands as the assistant message.
func TestSessionStartIsTheMessagesAlias(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "the reply"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "do the thing"})
	if code != http.StatusAccepted {
		t.Fatalf("start: status = %d, body = %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: status = %d", code)
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want the user task + the assistant reply", msgs)
	}
	m0 := msgs[0].(map[string]any)
	m1 := msgs[1].(map[string]any)
	if str(m0, "role") != "user" || str(m0, "text") != "do the thing" {
		t.Errorf("message 0 = %v, want user 'do the thing'", m0)
	}
	if str(m1, "role") != "assistant" || str(m1, "text") != "the reply" {
		t.Errorf("message 1 = %v, want assistant 'the reply'", m1)
	}
	turns, _ := body["turns"].([]any)
	if len(turns) != 1 || str(turns[0].(map[string]any), "state") != "finished" {
		t.Fatalf("turns = %v, want one finished turn", turns)
	}
}

// TestRecoverySettlesInterruptedTurn: a turn left running by a crash settles
// to error with its session (loudly) — never left running. The user's
// message survives; no assistant message exists (the loop died mid-run).
func TestRecoverySettlesInterruptedTurn(t *testing.T) {
	dir := t.TempDir()
	db, err := storepkg.New(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	proj, _ := db.CreateProject(storepkg.Project{Path: "/x", IsGitRepo: true, DefaultModel: "qwen"})
	th, _ := db.CreateThread(storepkg.Thread{ProjectID: proj.ID, Title: "t", Branch: "wb/x", BaseBranch: "main", WorktreePath: "/wt"})
	ses, _ := db.CreateSession(storepkg.Session{ThreadID: th.ID, Status: "running", Task: "do it", Model: "qwen", Mode: "standard"})
	turn, _ := db.CreateTurn(storepkg.Turn{ThreadID: th.ID, SessionID: &ses.ID, Model: "qwen", AccessMode: "standard", State: "running"})
	if _, err := db.CreateMessage(storepkg.Message{ThreadID: th.ID, TurnID: turn.ID, Role: "user", Text: "do it"}); err != nil {
		t.Fatalf("create message: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	h := newTestServerWithDir(t, dir)

	got, ok := h.srv.store.GetTurn(turn.ID)
	if !ok {
		t.Fatal("the turn must survive the restart")
	}
	if got.State != "error" {
		t.Errorf("turn state = %s, want error (never left running)", got.State)
	}
	if got.FinishedAt == nil {
		t.Error("the settled turn must carry finished_at")
	}
	msgs := h.srv.store.ListMessages(th.ID)
	if len(msgs) != 1 || msgs[0].Text != "do it" {
		t.Errorf("messages = %v, want the user's prompt", msgs)
	}
	waitForEvent(t, h, "persist.recovery.turn_interrupted")
}

// TestPostMessageWaitsForSettlingTurn: when a previous turn has already called
// host.close() (so isActive()==false) but has not yet released runningByThread
// via finishSession(), a text-only POST /messages waits on host.settled and
// starts the next turn cleanly instead of returning a spurious 409.
func TestPostMessageWaitsForSettlingTurn(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "next turn ok"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// Simulate a dying turn sitting in the narrow window between host.close()
	// and finishSession()/markSettled().
	dying := &sessionHost{
		done:    true,
		settled: make(chan struct{}),
	}
	h.srv.addHost(tid, "s_dying_1", dying)

	go func() {
		time.Sleep(80 * time.Millisecond)
		h.srv.finishSession(tid, "s_dying_1")
		dying.markSettled()
	}()

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "follow up right at turn end"})
	if code != http.StatusAccepted {
		t.Fatalf("POST /messages during settle = %d %v, want 202", code, res)
	}
	waitTerminal(t, h, str(res, "id"))
}
