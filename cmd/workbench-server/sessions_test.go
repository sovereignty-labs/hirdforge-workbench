package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
)

// --- scripted stub model (the Phase 1 proof, promoted to the v2 tests) ----

type scriptedReply struct {
	content   string
	toolCalls []agent.ToolCall
}

// stubModel serves /v1/chat/completions in the frozen wire shape the
// production decoder reads (choices[].Message, capital M) — the same shape
// the Phase 1 proof pins. blockOn (a 1-based request count) makes that
// request wait until unblock, so a test can hold a session mid-run. bodies
// records each request's raw body (1-based, like requests) so a test can
// assert what the loop actually sent (Task 9.3: the prior transcript on the
// wire).
type stubModel struct {
	mu       sync.Mutex
	replies  []scriptedReply
	idx      int
	requests int
	bodies   []string
	auths    []string
	blockOn  int
	release  chan struct{}
	closeMu  sync.Once
	server   *httptest.Server
}

func newStubModel(t *testing.T, blockOn int, replies ...scriptedReply) *stubModel {
	t.Helper()
	s := &stubModel{replies: replies, blockOn: blockOn, release: make(chan struct{})}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests++
		n := s.requests
		s.bodies = append(s.bodies, string(body))
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		rep := s.replies[s.idx]
		if s.idx < len(s.replies)-1 {
			s.idx++
		}
		block := s.blockOn > 0 && n == s.blockOn
		s.mu.Unlock()

		if block {
			select {
			case <-s.release:
			case <-r.Context().Done(): // operator stop: answer nothing
				return
			}
		}
		var meta struct {
			Stream bool              `json:"stream"`
			Tools  []json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(body, &meta)
		// A tool round streams and carries the registry. The tools-disabled
		// final turn does not, and stays JSON so an empty stream still falls
		// back to the tool loop's answer.
		if meta.Stream && len(meta.Tools) > 0 {
			writeScriptedSSE(w, rep)
			return
		}
		msg := agent.Message{Role: "assistant", Content: rep.content, ToolCalls: rep.toolCalls}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(stubChatResponse{
			Choices: []stubChoice{{Message: msg}},
		})
	}))
	t.Cleanup(s.server.Close)
	return s
}

type stubChoice struct {
	Message agent.Message `json:"Message"`
}

type stubChatResponse struct {
	Choices []stubChoice `json:"choices"`
}

func (s *stubModel) base() string { return s.server.URL }

// body returns the raw request body of the n-th (1-based) inference call,
// or "" when there has not been one yet.
func (s *stubModel) body(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 1 || n > len(s.bodies) {
		return ""
	}
	return s.bodies[n-1]
}

// auth returns the Authorization header of the n-th (1-based) inference
// call, or "" when there has not been one yet (Task 9.4: the key that
// actually reached the wire).
func (s *stubModel) auth(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 1 || n > len(s.auths) {
		return ""
	}
	return s.auths[n-1]
}

func TestWorkbenchSessionBudgetsFitLocalLanes(t *testing.T) {
	if sessionMaxContext < 160 {
		t.Errorf("sessionMaxContext = %d, want at least 160 messages for a coding turn", sessionMaxContext)
	}
	if sessionInferenceTimeout < 600 {
		t.Errorf("sessionInferenceTimeout = %d, want at least 600s for a local reasoning lane", sessionInferenceTimeout)
	}
	if sessionMaxToolRounds < 200 {
		t.Errorf("sessionMaxToolRounds = %d, want at least 200 tool rounds for a coding turn", sessionMaxToolRounds)
	}
	if sessionMaxToolRounds > sessionMaxToolRoundsBound {
		t.Errorf("sessionMaxToolRounds = %d, must not exceed the %d operator bound", sessionMaxToolRounds, sessionMaxToolRoundsBound)
	}
}

func (s *stubModel) unblock() {
	s.closeMu.Do(func() { close(s.release) })
}

// writeScriptedSSE is the streaming twin of the capital-M JSON body. The
// workbench tool loop asks for a stream; a JSON body would be ignored and
// the turn would see no tool call.
func writeScriptedSSE(w http.ResponseWriter, rep scriptedReply) {
	w.Header().Set("Content-Type", "text/event-stream")
	write := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	if rep.content != "" {
		write(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": rep.content}}},
		})
	}
	for i, tc := range rep.toolCalls {
		write(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": i,
					"id":    tc.ID,
					"type":  tc.Type,
					"function": map[string]any{
						"name":      tc.Function.Name,
						"arguments": tc.Function.Arguments,
					},
				}},
			}}},
		})
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
}

// --- the acceptance flow (spec §Task 2.3) ----------------------------------
//
// A scripted session writes a file into the thread worktree; the WS stream
// carries tool_start/tool_end/done; the record closes terminal; the thread's
// live summary clears. This is the promoted in-process session proof, now
// over the real HTTP + WS surface.
func TestSessionRunsInProcessAndStreamsOverWS(t *testing.T) {
	repo := newCommittedRepo(t)
	const (
		writePath    = "notes/hello.txt"
		writeContent = "hello from a hosted session\n"
		finalLine    = "Done: wrote notes/hello.txt"
	)
	args, err := json.Marshal(map[string]string{"path": writePath, "content": writeContent})
	if err != nil {
		t.Fatal(err)
	}

	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "call_w1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}},
		scriptedReply{content: finalLine},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "greeting"})
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	if f := readWSFrame(t, conn, 10*time.Second); f.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", f.Kind)
	} else if f.SessionID != nil {
		t.Errorf("snapshot frame must be thread-scoped (session_id null)")
	}

	// mode unmanaged: this test pins streaming and worktree effects, not
	// policy — in the default standard mode the write is a held step.
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "Create notes/hello.txt with a greeting.", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("start session: status = %d, body = %v", code, ses)
	}
	sid := str(ses, "id")
	if str(ses, "status") != "running" || str(ses, "model") != "qwen" || str(ses, "thread_id") != tid {
		t.Fatalf("202 body = %v, want running qwen on %s", ses, tid)
	}

	// Collect the stream to its end. Every frame must carry the thread id;
	// session kinds must carry the session id (contract envelope rule).
	seen := map[string]bool{}
	// The snapshot was consumed by the pre-check above and is always index 0.
	var order = []string{"snapshot"}
	var teF, dnF, stF wsFrame
	for {
		f := readWSFrame(t, conn, 30*time.Second)
		if f.ThreadID != tid {
			t.Fatalf("frame for wrong thread: %+v", f)
		}
		if f.Kind != "snapshot" {
			if f.SessionID == nil || *f.SessionID != sid {
				t.Fatalf("%s frame must carry session_id %s, got %+v", f.Kind, sid, f)
			}
		}
		seen[f.Kind] = true
		order = append(order, f.Kind)
		switch f.Kind {
		case "tool_end":
			teF = f
		case "done":
			dnF = f
		case "session_stopped":
			stF = f
		case "session_started":
			var p payloadSessionStarted
			mustJSON(t, f.Payload, &p)
			if p.SessionID != sid || p.Model != "qwen" {
				t.Errorf("session_started payload = %+v", p)
			}
		}
		if f.Kind == "session_stopped" {
			break
		}
	}
	for _, want := range []string{"session_started", "text_delta", "tool_start", "tool_end", "done", "session_stopped"} {
		if !seen[want] {
			t.Errorf("stream missing %s; seen %v", want, keys(seen))
		}
	}

	// Exact event order (T2.5 acceptance): snapshot first, lifecycle kinds in
	// the contract's sequence, and every text_delta strictly between
	// session_started and done — deltas after done or before started are a
	// contract violation.
	firstIdx := map[string]int{}
	for i, k := range order {
		if _, ok := firstIdx[k]; !ok {
			firstIdx[k] = i
		}
	}
	for _, pair := range [][2]string{
		{"snapshot", "session_started"},
		{"session_started", "tool_start"},
		{"tool_start", "tool_end"},
		{"tool_end", "done"},
		{"done", "session_stopped"},
	} {
		if a, b := firstIdx[pair[0]], firstIdx[pair[1]]; a >= b {
			t.Errorf("event order: %s (idx %d) must precede %s (idx %d); order = %v", pair[0], a, pair[1], b, order)
		}
	}
	for i, k := range order {
		if k == "text_delta" && (i <= firstIdx["session_started"] || i >= firstIdx["done"]) {
			t.Errorf("text_delta at index %d outside (session_started, done); order = %v", i, order)
		}
	}

	var te payloadToolEnd
	mustJSON(t, teF.Payload, &te)
	if te.CallID != "c1" || te.Tool != "write" || !te.OK {
		t.Errorf("tool_end = %+v, want c1 write ok", te)
	}
	if te.Evidence.Path != writePath || te.Evidence.Summary == "" {
		t.Errorf("tool_end evidence must be structured and present, got %+v", te.Evidence)
	}

	var dn payloadDone
	mustJSON(t, dnF.Payload, &dn)
	if !dn.OK || dn.Content != finalLine {
		t.Errorf("done = %+v, want ok with final content", dn)
	}
	if dn.Evidence.DiffRef != "thread:"+tid || dn.Evidence.ToolCalls != 1 {
		t.Errorf("done evidence = %+v", dn.Evidence)
	}

	var st payloadSessionStopped
	mustJSON(t, stF.Payload, &st)
	if st.Reason != "finished" {
		t.Errorf("session_stopped reason = %q, want finished", st.Reason)
	}

	// The session's effect landed in the worktree and nowhere else. NOTE
	// (flagged at Task 2.3, D39): the engine's write-tool auto-stage finds
	// the repo root by `.git` *directory* only (pkg/tools/file.go
	// findGitRepoRoot) — a linked worktree's `.git` is a file, so the
	// Phase 1 proof's staging behavior does not apply here. v2's diff
	// surface reports the change in the untracked field instead.
	got, err := os.ReadFile(filepath.Join(str(th, "worktree_path"), writePath))
	if err != nil || string(got) != writeContent {
		t.Fatalf("file in worktree = %q, err %v", got, err)
	}
	status := gitOut(t, str(th, "worktree_path"), "status", "--porcelain", "-uall")
	if !strings.Contains(status, writePath) {
		t.Errorf("git status after the session = %q, want %s listed as a change", status, writePath)
	}

	// The record is terminal with the final content.
	code, rec := h.reqJSON(http.MethodGet, "/api/v1/sessions/"+sid, nil)
	if code != http.StatusOK || str(rec, "status") != "finished" ||
		str(rec, "final_content") != finalLine || str(rec, "finished_at") == "" {
		t.Fatalf("session record = %v", rec)
	}

	// The thread's live summary cleared (contract: null while none runs).
	_, thGet := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid, nil)
	if thGet["session"] != nil {
		t.Errorf("thread.session must be null after the run, got %v", thGet["session"])
	}

	// The diff surface shows the session's work end to end. The file is
	// untracked (the engine's auto-stage is inert in linked worktrees —
	// see above), so it must appear in the D39 untracked field.
	_, diff := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/diff", nil)
	if !strings.Contains(str(diff, "untracked"), writePath) {
		t.Errorf("untracked diff after the session = %q, want %s present", str(diff, "untracked"), writePath)
	}
}

func TestOneRunningSessionPerThread(t *testing.T) {
	repo := newCommittedRepo(t)
	args, _ := json.Marshal(map[string]string{"path": "f.txt", "content": "x\n"})
	stub := newStubModel(t, 2, // block the second inference call: A stays running
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}},
		scriptedReply{content: "done"},
	)
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	_, a := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "A", "mode": "unmanaged"})
	if str(a, "id") == "" {
		t.Fatalf("start A failed: %v", a)
	}
	sidA := str(a, "id")
	// Settle A before temp-dir cleanup touches the worktree.
	t.Cleanup(func() {
		h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sidA+"/stop", nil)
		waitTerminal(t, h, sidA)
	})
	waitRunning(t, h, tid)

	code, b := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "B", "mode": "unmanaged"})
	if code != http.StatusConflict {
		t.Fatalf("second start: status = %d, want 409", code)
	}
	if !strings.Contains(str(b, "error"), str(a, "id")) {
		t.Errorf("409 must name the running session, got %v", b)
	}
}

func TestStopSessionIsDistinguishableOnTheStream(t *testing.T) {
	repo := newCommittedRepo(t)
	args, _ := json.Marshal(map[string]string{"path": "f.txt", "content": "x\n"})
	stub := newStubModel(t, 2,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}},
		scriptedReply{content: "never reached"},
	)
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "slow one", "mode": "unmanaged"})
	sid := str(ses, "id")
	waitForWSFrame(t, conn, "tool_end", 30*time.Second) // session is now mid-round

	code, st := h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil)
	if code != http.StatusOK || str(st, "status") != "stopping" {
		t.Fatalf("stop: status = %d, body = %v", code, st)
	}

	dn := waitForWSFrame(t, conn, "done", 30*time.Second)
	var p payloadDone
	mustJSON(t, dn.Payload, &p)
	// Approved design D: an operator stop reads as an operator stop on the
	// wire, not as the engine's cancellation text.
	if p.OK || p.Error != "session stopped by operator" {
		t.Errorf("done after stop = %+v", p)
	}
	if p.Evidence.DiffRef != "thread:"+tid {
		t.Errorf("stopped done must still carry evidence, got %+v", p.Evidence)
	}
	sf := waitForWSFrame(t, conn, "session_stopped", 30*time.Second)
	var sp payloadSessionStopped
	mustJSON(t, sf.Payload, &sp)
	if sp.Reason != "stopped_by_operator" {
		t.Errorf("session_stopped reason = %q, want stopped_by_operator", sp.Reason)
	}

	_, rec := h.reqJSON(http.MethodGet, "/api/v1/sessions/"+sid, nil)
	if str(rec, "status") != "error" || str(rec, "error") == "" {
		t.Errorf("stopped session record = %v, want error status with text", rec)
	}

	// A second stop is a 409 (already terminal).
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil)
	if code != http.StatusConflict {
		t.Errorf("stop after terminal: status = %d, want 409", code)
	}

	// The stopped turn persists why it stopped: an operator stop, not the
	// engine's cancellation text (otherwise the turn looks like it ignored
	// the message).
	turns := h.srv.store.ListTurns(tid)
	if len(turns) != 1 || turns[0].State != "stopped" {
		t.Fatalf("turns = %+v, want one in state stopped", turns)
	}
	if turns[0].StopReason == nil || *turns[0].StopReason != "stopped_by_operator" {
		t.Errorf("turn stop_reason = %v, want stopped_by_operator", turns[0].StopReason)
	}
}

func TestSessionStartValidation(t *testing.T) {
	// Each server instance gets its own repo: the id-shaped branch
	// namespace (wb/p_1/t_2...) is per-repo, and three fresh stores over
	// one repo would collide on identical ids.

	// Missing inference config: 400 naming the variable (approved design B).
	h1 := newTestServerWith(t, nil) // no URL/key
	proj1 := h1.openProject(newCommittedRepo(t), nil)
	th1 := h1.createThread(str(proj1, "id"), nil)
	code, body := h1.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th1, "id")+"/sessions",
		map[string]any{"task": "x"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "HIRDFORGE_WORKBENCH_INFERENCE_URL") {
		t.Fatalf("missing URL: status = %d, body = %v", code, body)
	}

	// URL but no key.
	h2 := newTestServerWith(t, func(c *Config) { c.InferenceURL = "http://127.0.0.1:1" })
	proj2 := h2.openProject(newCommittedRepo(t), nil)
	th2 := h2.createThread(str(proj2, "id"), nil)
	code, body = h2.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th2, "id")+"/sessions",
		map[string]any{"task": "x"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "HIRDFORGE_WORKBENCH_INFERENCE_API_KEY") {
		t.Fatalf("missing key: status = %d, body = %v", code, body)
	}

	// Unknown model_override names the list; empty task is invalid; unknown
	// thread is 404.
	stub := newStubModel(t, 0, scriptedReply{content: "done"})
	h3 := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj3 := h3.openProject(newCommittedRepo(t), nil)
	th3 := h3.createThread(str(proj3, "id"), nil)
	tid := str(th3, "id")

	code, body = h3.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "x", "model_override": "nope"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "qwen") {
		t.Fatalf("unknown model: status = %d, body = %v", code, body)
	}
	code, body = h3.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "  "})
	if code != http.StatusBadRequest || str(body, "code") != "invalid" {
		t.Fatalf("empty task: status = %d, body = %v", code, body)
	}
	code, _ = h3.reqJSON(http.MethodPost, "/api/v1/threads/t_999/sessions", map[string]any{"task": "x"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown thread: status = %d, want 404", code)
	}
}

func TestModelPrecedenceSessionThreadProject(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen", "proj-model", "thr-model", "ses-model"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, map[string]any{"default_model": "proj-model"})
	pid := str(proj, "id")

	thOver := h.createThread(pid, map[string]any{"model_override": "thr-model"})
	thPlain := h.createThread(pid, nil)

	// session > thread
	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(thOver, "id")+"/sessions",
		map[string]any{"task": "x", "model_override": "ses-model"})
	if str(ses, "model") != "ses-model" {
		t.Fatalf("session override precedence: got %v", ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	// thread > project (same thread, now free)
	_, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(thOver, "id")+"/sessions",
		map[string]any{"task": "x"})
	if str(ses, "model") != "thr-model" {
		t.Fatalf("thread override precedence: got %v", ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	// project default
	_, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(thPlain, "id")+"/sessions",
		map[string]any{"task": "x"})
	if str(ses, "model") != "proj-model" {
		t.Fatalf("project default precedence: got %v", ses)
	}
	waitTerminal(t, h, str(ses, "id"))
}

// --- helpers ----------------------------------------------------------------

func mustJSON(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode payload %s: %v", raw, err)
	}
}

func keys(m map[string]bool) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

// waitTerminal polls a session record until it is terminal.
func waitTerminal(t *testing.T, h *testServer, sid string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		code, ses := h.reqJSON(http.MethodGet, "/api/v1/sessions/"+sid, nil)
		if code != http.StatusOK {
			t.Fatalf("GET session: status = %d", code)
		}
		if st := str(ses, "status"); st == "finished" || st == "error" {
			return ses
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("session %s never reached terminal", sid)
	return nil
}

// waitRunning waits until a thread carries a live session summary.
func waitRunning(t *testing.T, h *testServer, tid string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, th := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid, nil)
		if obj(th, "session") != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("thread %s never showed a running session", tid)
}

// A native turn that runs into the tool-round cap still returns handoff text
// and no error. It must not read as an ordinary finish: the turn records why
// it stopped, and the event log carries it.
func TestNativeTurnAtRoundCapRecordsStopReason(t *testing.T) {
	repo := newCommittedRepo(t)
	replies := make([]scriptedReply, 0, sessionMaxToolRounds+2)
	for i := 0; i < sessionMaxToolRounds; i++ {
		args, _ := json.Marshal(map[string]string{"path": fmt.Sprintf("step-%02d.txt", i), "content": "x\n"})
		replies = append(replies, scriptedReply{toolCalls: []agent.ToolCall{{
			ID: fmt.Sprintf("c%d", i), Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}})
	}
	replies = append(replies, scriptedReply{content: "Wrote thirty files; more remain."})
	stub := newStubModel(t, 0, replies...)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "Write many files.", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("start session: status = %d, body = %v", code, ses)
	}
	waitTurnSettled(t, h, tid)

	turns := waitTurnCount(t, h.srv, tid, 1)
	if turns[0].StopReason == nil || *turns[0].StopReason != "max_turns_reached" {
		t.Fatalf("turn stop_reason = %v, want max_turns_reached", turns[0].StopReason)
	}
	ev, ok := durableEventPayload(h.srv, "turn.ended_abnormally")
	if !ok || ev["reason"] != "max_turns_reached" {
		t.Fatalf("turn.ended_abnormally event = %v (present=%v), want reason max_turns_reached", ev, ok)
	}
	// The event carries the cap that ended the turn, so the UI can print the
	// real number instead of a guess.
	if ev["max_rounds"] != float64(sessionMaxToolRounds) {
		t.Fatalf("turn.ended_abnormally max_rounds = %v, want %d", ev["max_rounds"], sessionMaxToolRounds)
	}
	code, view := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: status = %d, body = %v", code, view)
	}
	turnsView, _ := view["turns"].([]any)
	if len(turnsView) != 1 {
		t.Fatalf("messages view turns = %d, want 1", len(turnsView))
	}
	tv := turnsView[0].(map[string]any)
	if tv["max_tool_rounds"] != float64(sessionMaxToolRounds) || tv["tool_rounds_used"] != float64(sessionMaxToolRounds) {
		t.Fatalf("turn view max_tool_rounds=%v tool_rounds_used=%v, want %d and %d",
			tv["max_tool_rounds"], tv["tool_rounds_used"], sessionMaxToolRounds, sessionMaxToolRounds)
	}
}

// The round cap is a configuration, not a constant: a lower cap cuts the
// turn sooner, and every surface that reports it — the durable event, the
// turn view, /health — carries the configured number.
func TestNativeTurnRoundCapIsConfigurable(t *testing.T) {
	const cap = 6
	repo := newCommittedRepo(t)
	replies := make([]scriptedReply, 0, cap+4)
	for i := 0; i < cap+3; i++ {
		args, _ := json.Marshal(map[string]string{"path": fmt.Sprintf("step-%02d.txt", i), "content": "x\n"})
		replies = append(replies, scriptedReply{toolCalls: []agent.ToolCall{{
			ID: fmt.Sprintf("c%d", i), Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}})
	}
	stub := newStubModel(t, 0, replies...)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
		c.MaxToolRounds = cap
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "Write files under a tight round cap.", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("start session: status = %d, body = %v", code, ses)
	}
	waitTurnSettled(t, h, tid)

	turns := waitTurnCount(t, h.srv, tid, 1)
	if turns[0].StopReason == nil || *turns[0].StopReason != "max_turns_reached" {
		t.Fatalf("turn stop_reason = %v, want max_turns_reached", turns[0].StopReason)
	}
	ev, ok := durableEventPayload(h.srv, "turn.ended_abnormally")
	if !ok || ev["max_rounds"] != float64(cap) {
		t.Fatalf("turn.ended_abnormally event = %v (present=%v), want max_rounds %d", ev, ok, cap)
	}
	if _, view := h.reqJSON(http.MethodGet, "/health", nil); view["max_tool_rounds"] != fmt.Sprint(cap) {
		t.Fatalf("/health max_tool_rounds = %v, want %q", view["max_tool_rounds"], fmt.Sprint(cap))
	}
	_, view := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	turnsView, _ := view["turns"].([]any)
	if len(turnsView) != 1 {
		t.Fatalf("messages view turns = %d, want 1", len(turnsView))
	}
	tv := turnsView[0].(map[string]any)
	if tv["max_tool_rounds"] != float64(cap) || tv["tool_rounds_used"] != float64(cap) {
		t.Fatalf("turn view max_tool_rounds=%v tool_rounds_used=%v, want %d and %d",
			tv["max_tool_rounds"], tv["tool_rounds_used"], cap, cap)
	}
}

// The operator's Stop reaches a command that is already running: the session
// settles promptly instead of waiting out the command.
func TestStopInterruptsARunningCommand(t *testing.T) {
	repo := newCommittedRepo(t)
	args, _ := json.Marshal(map[string]string{"command": "sleep 25.37"})
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "exec", Arguments: string(args)},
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

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "Sleep.", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("start session: status = %d, body = %v", code, ses)
	}
	sid := str(ses, "id")

	// Wait until the command is actually running.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if out, _ := exec.Command("pgrep", "-f", "sleep 25.37").Output(); len(out) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never started")
		}
		time.Sleep(50 * time.Millisecond)
	}

	start := time.Now()
	if code, body := h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil); code >= 300 {
		t.Fatalf("stop: status = %d, body = %v", code, body)
	}
	waitTurnSettled(t, h, tid)
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("the session took %s to settle after Stop with a 25s command running", took)
	}
}

// What the native loop did instead of what was asked reaches the durable
// event log, not only the process log.
func TestAgentDegradesReachTheEventLog(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "read", Arguments: `{"path": "a.txt"`}, // truncated JSON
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
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "Read a file.", "mode": "unmanaged"})
	if code != http.StatusAccepted {
		t.Fatalf("start session: status = %d, body = %v", code, ses)
	}
	waitTurnSettled(t, h, tid)

	ev, ok := durableEventPayload(h.srv, "agent.tool_args_malformed")
	if !ok {
		t.Fatal("no agent.tool_args_malformed event for a tool call with unparseable arguments")
	}
	if ev["tool"] != "read" {
		t.Errorf("event = %v, want tool=read", ev)
	}
}

// A Config built by hand — a test, an embedding caller — may leave the round
// cap zero. Zero means the built-in default, never "no rounds"; a cap past
// the bound is a refuse-to-start, and /health always reports the effective
// number.
func TestNewServerNormalizesMaxToolRounds(t *testing.T) {
	srv, err := NewServer(Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), Models: []string{"qwen"}, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("NewServer with a zero cap: %v", err)
	}
	stopServerBackground(t, srv)
	if got := srv.cfg.MaxToolRounds; got != sessionMaxToolRounds {
		t.Errorf("zero cap resolved to %d, want the default %d", got, sessionMaxToolRounds)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if body["max_tool_rounds"] != fmt.Sprint(sessionMaxToolRounds) {
		t.Errorf("/health max_tool_rounds = %q, want %q", body["max_tool_rounds"], fmt.Sprint(sessionMaxToolRounds))
	}

	if _, err := NewServer(Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), MaxToolRounds: sessionMaxToolRoundsBound + 1}); err == nil {
		t.Error("NewServer accepted a cap past the bound, want a refusal")
	} else if !strings.Contains(err.Error(), envMaxToolRounds) {
		t.Errorf("refusal = %v, want it to name %s", err, envMaxToolRounds)
	}
}
